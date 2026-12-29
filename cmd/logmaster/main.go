// Command logmaster watches logs for errors, has an agent judge which
// are bugs worth fixing, and sends those a person approves to nerdr.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nerdr-dev/nerdr-logmaster/internal/engine"
	"github.com/nerdr-dev/nerdr-logmaster/internal/nerdr"
	"github.com/nerdr-dev/nerdr-logmaster/internal/store"
	"github.com/nerdr-dev/nerdr-logmaster/internal/triage"
	"github.com/nerdr-dev/nerdr-logmaster/internal/web"
)

// env is the environment's value for key, else def. A name from before the
// program was renamed, LOGGMASTER_ for LOGMASTER_, still counts.
func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	if v := os.Getenv(strings.Replace(key, "LOGMASTER_", "LOGGMASTER_", 1)); v != "" {
		return v
	}
	return def
}

// defaultDB is the database file when none is named: the one from before
// the program was renamed, if that is there and the new one is not. Only a
// file known to be missing is passed over: when it cannot be told whether
// the new file is there, the new path is given and opening it says why,
// and when that cannot be told of the old one, the error is given, so that
// no empty database is made beside one that only could not be reached.
func defaultDB(home string) (string, error) {
	path := filepath.Join(home, ".local", "share", "logmaster", "logmaster.db")
	old := filepath.Join(home, ".local", "share", "loggmaster", "loggmaster.db")
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	_, err := os.Stat(old)
	switch {
	case err == nil:
		return old, nil
	case errors.Is(err, fs.ErrNotExist):
		return path, nil
	}
	return "", fmt.Errorf("cannot check legacy database at %s: %w (specify a database with -db)", old, err)
}

// list reads a flag that names several things, comma separated; nil for
// none named, which leaves the default.
func list(v string) []string {
	var out []string
	for _, x := range strings.Split(v, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// releaseVersion is the release tag, such as "v0.1.0", set by the release
// build with -ldflags "-X main.releaseVersion=...".
var releaseVersion string

// version is the release tag for a release build; otherwise the commit
// logmaster was built from, as Go records it, with "+changes" when the tree
// had changes not committed; "unknown" when it was not built from a git
// checkout.
func version() string {
	if releaseVersion != "" {
		return releaseVersion
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	rev, modified, at := "", false, ""
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		case "vcs.time":
			at = s.Value
		}
	}
	if rev == "" {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
		return "unknown"
	}
	out := rev[:min(len(rev), 12)]
	if modified {
		out += "+changes"
	}
	if at != "" {
		out += " (" + at + ")"
	}
	return out
}

func main() {
	home, _ := os.UserHomeDir()
	// "logmaster doctor" and "logmaster backup FILE" take the same flags
	// as the program does, after the word.
	command := ""
	if len(os.Args) > 1 && (os.Args[1] == "doctor" || os.Args[1] == "backup") {
		command = os.Args[1]
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	listen := flag.String("listen", env("LOGMASTER_LISTEN", "127.0.0.1:8377"), "address for the web UI")
	dbPath := flag.String("db", env("LOGMASTER_DB", ""), "database file path (default ~/.local/share/logmaster/logmaster.db)")
	folder := flag.String("nerdr-folder", env("LOGMASTER_NERDR_FOLDER", ""), "nerdr workspace folder (defaults to the value in Settings)")
	bin := flag.String("nerdr-bin", env("LOGMASTER_NERDR_BIN", "nerdr"), "path to the nerdr binary")
	noTriage := flag.Bool("no-triage", false, "never run an agent, for triage, analysis, or Dig deeper; send all new issues straight to Needs review")
	sandbox := flag.String("triage-sandbox", env("LOGMASTER_TRIAGE_SANDBOX", ""), "command prefix to sandbox the triage agent (e.g. \"my-sandbox --\")")
	fileDirs := flag.String("allow-file-dir", env("LOGMASTER_ALLOW_FILE_DIR", ""), "comma-separated folders file sources may read from (default "+strings.Join(web.DefaultFileDirs, ",")+"); use * for any")
	tokenEnvs := flag.String("allow-token-env", env("LOGMASTER_ALLOW_TOKEN_ENV", ""), "comma-separated environment variables allowed as source tokens: NAME or NAME=host (default: "+web.DefaultTokenPrefix+"*); use * for any")
	hosts := flag.String("allow-host", env("LOGMASTER_ALLOW_HOST", ""), "comma-separated additional hostnames allowed to access the web UI (besides localhost, this hostname, and IP addresses)")
	triageAgents := flag.String("allow-triage-agent", env("LOGMASTER_ALLOW_TRIAGE_AGENT", ""), "comma-separated triage agents that can read files and may still be chosen in Settings: codex, opencode, or * for any (default none)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() {
		fmt.Fprint(flag.CommandLine.Output(), "logmaster [flags]              start the server\nlogmaster doctor [flags]       check configuration and dependencies\nlogmaster backup [flags] FILE  write a consistent copy of the database to FILE\nlogmaster version              print the version\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion || command == "" && flag.Arg(0) == "version" {
		fmt.Println("logmaster", version())
		return
	}
	if *dbPath == "" {
		path, err := defaultDB(home)
		if err != nil {
			fmt.Fprintln(os.Stderr, "logmaster:", err)
			os.Exit(1)
		}
		*dbPath = path
	}

	for _, a := range list(*triageAgents) {
		if a != "*" && !slices.Contains(triage.Agents, a) {
			fmt.Fprintf(os.Stderr, "logmaster: -allow-triage-agent: no triage agent is named %q\n", a)
			os.Exit(2)
		}
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	switch command {
	case "doctor":
		os.Exit(doctor(*dbPath, *folder, *bin, strings.Fields(*sandbox), *noTriage, fileDirsOr(list(*fileDirs)), list(*triageAgents)))
	case "backup":
		if flag.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "logmaster backup: specify a destination file")
			os.Exit(2)
		}
		// The database is read, not opened as the program does: nothing
		// is made or changed, and one that is not there is an error.
		if err := store.BackupFile(*dbPath, flag.Arg(0)); err != nil {
			fmt.Fprintln(os.Stderr, "logmaster:", err)
			os.Exit(1)
		}
		fmt.Println("Backed up", *dbPath, "to", flag.Arg(0))
		return
	}
	allow := web.Server{FileDirs: list(*fileDirs), TokenEnvs: list(*tokenEnvs), Hosts: list(*hosts)}
	if err := run(log, *listen, *dbPath, *folder, *bin, strings.Fields(*sandbox), *noTriage, list(*triageAgents), allow); err != nil {
		fmt.Fprintln(os.Stderr, "logmaster:", err)
		os.Exit(1)
	}
}

// doctor looks at what the program needs, with the database and the
// flags it is run with, and prints what it finds: 0 when nothing is
// missing.
// fileDirsOr gives the folders file sources are held to: those named at
// the start, else the default.
func fileDirsOr(named []string) []string {
	if named == nil {
		return web.DefaultFileDirs
	}
	return named
}

func doctor(dbPath, folder, bin string, sandbox []string, noTriage bool, fileDirs, triageAgents []string) int {
	fmt.Println("database:", dbPath)
	if _, err := os.Stat(dbPath); err != nil {
		fmt.Println("  MISSING  database does not exist yet (created on first run):", err)
		return 1
	}
	st, err := store.Open(dbPath)
	if err != nil {
		fmt.Println("  MISSING ", err)
		return 1
	}
	defer st.Close()
	eng := &engine.Engine{Store: st, Log: slog.New(slog.NewTextHandler(os.Stderr, nil)), FixedNerdrFolder: folder, FileDirs: fileDirs, AllowTriageAgents: triageAgents}
	if !noTriage {
		eng.Triager, eng.Analyst, eng.Digger = &triage.CLI{}, &triage.CLI{}, &triage.CLI{}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	missing := 0
	for _, c := range eng.Doctor(ctx, bin, sandbox) {
		mark := "  ok      "
		if !c.OK {
			mark, missing = "  MISSING ", missing+1
		}
		fmt.Println(mark + c.What + ": " + c.Text)
	}
	if missing == 1 {
		fmt.Println("\n1 problem found.")
		return 1
	}
	if missing > 1 {
		fmt.Printf("\n%d problems found.\n", missing)
		return 1
	}
	fmt.Println("\nAll checks passed.")
	return 0
}

func run(log *slog.Logger, listen, dbPath, folder, bin string, sandbox []string, noTriage bool, triageAgents []string, allow web.Server) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	if st.BackedUp != "" {
		log.Info("backed up database before schema migration", "copy", st.BackedUp)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	eng := &engine.Engine{Store: st, Log: log, FileDirs: fileDirsOr(allow.FileDirs), AllowTriageAgents: triageAgents}
	if !noTriage {
		eng.Triager = &triage.CLI{Dir: filepath.Join(filepath.Dir(dbPath), "triage"), Sandbox: sandbox, Allow: triageAgents}
		// A folder of its own: it runs beside triage.
		eng.Analyst = &triage.CLI{Dir: filepath.Join(filepath.Dir(dbPath), "analysis"), Sandbox: sandbox, Allow: triageAgents}
		eng.Digger = &triage.CLI{Dir: filepath.Join(filepath.Dir(dbPath), "dig"), Sandbox: sandbox, Allow: triageAgents}
	}
	if err := st.InterruptAnalyses(); err != nil {
		log.Error("analyses", "err", err)
	}
	if err := st.InterruptDigs(); err != nil {
		log.Error("closer looks", "err", err)
	}
	if on, why := eng.TriageOn(); !on {
		log.Warn("triage does not run", "why", why)
	}
	// The folder nerdr runs for is a setting, changed in the web client
	// while this runs; one given at the start stands whatever it says.
	client := nerdr.NewSwitch(ctx, bin)
	client.Lookup = func() bool { return st.Setting(engine.KeyTaskLookup, "0") == "1" }
	eng.Nerdr, eng.FixedNerdrFolder = client, folder
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev := <-client.Events():
				eng.HandleEvent(ctx, ev)
			}
		}
	}()
	eng.ApplyNerdrFolder()
	if folder = eng.NerdrFolder(); folder == "" {
		log.Warn("no task receiver is configured; approved issues cannot be sent until you configure one in Settings or pass -nerdr-folder")
	}
	go eng.Run(ctx)

	srv := &http.Server{Addr: listen, Handler: (&web.Server{Engine: eng, Store: st, FileDirs: allow.FileDirs, TokenEnvs: allow.TokenEnvs, Hosts: allow.Hosts}).Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	log.Info("logmaster listening", "version", version(), "listen", "http://"+listen, "db", dbPath, "nerdr", folder)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
