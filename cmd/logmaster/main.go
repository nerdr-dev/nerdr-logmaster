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
	"strings"
	"syscall"
	"time"

	"logmaster/internal/engine"
	"logmaster/internal/nerdr"
	"logmaster/internal/store"
	"logmaster/internal/triage"
	"logmaster/internal/web"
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
	return "", fmt.Errorf("the database from before the rename may be at %s, and that cannot be seen: %w. Name the database with -db", old, err)
}

func main() {
	home, _ := os.UserHomeDir()
	listen := flag.String("listen", env("LOGMASTER_LISTEN", "127.0.0.1:8377"), "address the web client is served on")
	dbPath := flag.String("db", env("LOGMASTER_DB", ""), "the database file (default ~/.local/share/logmaster/logmaster.db)")
	folder := flag.String("nerdr-folder", env("LOGMASTER_NERDR_FOLDER", ""), "the folder nerdr runs for; without it nothing can be sent to nerdr")
	bin := flag.String("nerdr-bin", env("LOGMASTER_NERDR_BIN", "nerdr"), "the nerdr command")
	noTriage := flag.Bool("no-triage", false, "never run an agent to judge errors: every new error goes to the error list unjudged")
	sandbox := flag.String("triage-sandbox", env("LOGMASTER_TRIAGE_SANDBOX", ""), "a command the triage agent is started through, such as \"my-sandbox --\": your own sandbox round it")
	flag.Parse()
	if *dbPath == "" {
		path, err := defaultDB(home)
		if err != nil {
			fmt.Fprintln(os.Stderr, "logmaster:", err)
			os.Exit(1)
		}
		*dbPath = path
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log, *listen, *dbPath, *folder, *bin, strings.Fields(*sandbox), *noTriage); err != nil {
		fmt.Fprintln(os.Stderr, "logmaster:", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, listen, dbPath, folder, bin string, sandbox []string, noTriage bool) error {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		return err
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	eng := &engine.Engine{Store: st, Log: log}
	if !noTriage {
		eng.Triager = &triage.CLI{Dir: filepath.Join(filepath.Dir(dbPath), "triage"), Sandbox: sandbox}
	}
	if folder != "" {
		client := nerdr.New(bin, folder)
		eng.Nerdr = client
		go client.Run(ctx)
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
	} else {
		log.Warn("no -nerdr-folder given: errors can be approved, but not sent to nerdr")
	}
	go eng.Run(ctx)

	srv := &http.Server{Addr: listen, Handler: (&web.Server{Engine: eng, Store: st}).Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	log.Info("logmaster is up", "listen", "http://"+listen, "db", dbPath, "nerdr", folder)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
