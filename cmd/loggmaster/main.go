// Command loggmaster watches logs for errors, has an agent judge which
// are bugs worth fixing, and sends those a person approves to nerdr.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loggmaster/internal/engine"
	"loggmaster/internal/nerdr"
	"loggmaster/internal/store"
	"loggmaster/internal/triage"
	"loggmaster/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	home, _ := os.UserHomeDir()
	listen := flag.String("listen", env("LOGGMASTER_LISTEN", "127.0.0.1:8377"), "address the web client is served on")
	dbPath := flag.String("db", env("LOGGMASTER_DB", filepath.Join(home, ".local", "share", "loggmaster", "loggmaster.db")), "the database file")
	folder := flag.String("nerdr-folder", env("LOGGMASTER_NERDR_FOLDER", ""), "the folder nerdr runs for; without it nothing can be sent to nerdr")
	bin := flag.String("nerdr-bin", env("LOGGMASTER_NERDR_BIN", "nerdr"), "the nerdr command")
	noTriage := flag.Bool("no-triage", false, "never run an agent to judge errors: every new error goes to the error list unjudged")
	sandbox := flag.String("triage-sandbox", env("LOGGMASTER_TRIAGE_SANDBOX", ""), "a command the triage agent is started through, such as \"my-sandbox --\": your own sandbox round it")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(log, *listen, *dbPath, *folder, *bin, strings.Fields(*sandbox), *noTriage); err != nil {
		fmt.Fprintln(os.Stderr, "loggmaster:", err)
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
	log.Info("loggmaster is up", "listen", "http://"+listen, "db", dbPath, "nerdr", folder)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
