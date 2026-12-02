// Command tabularium is a read-only inventory of service endpoints.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dmakeienko/tabularium/internal/config"
	"github.com/dmakeienko/tabularium/internal/engine"
	"github.com/dmakeienko/tabularium/internal/store"
	"github.com/dmakeienko/tabularium/internal/web"
)

// Set by GoReleaser through -ldflags.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "tabularium:", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("tabularium", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		configPath  = fs.String("config", envOr("TABULARIUM_CONFIG", "/etc/tabularium/config.yaml"), "path of the configuration file (env TABULARIUM_CONFIG)")
		checkConfig = fs.String("check-config", "", "validate the given configuration file offline and exit")
		printSchema = fs.Bool("print-schema", false, "print the JSON Schema of the configuration and exit")
		showVersion = fs.Bool("version", false, "print the version and exit")
		logFormat   = fs.String("log-format", envOr("TABULARIUM_LOG_FORMAT", "text"), "log format: text or json")
		logLevel    = fs.String("log-level", envOr("TABULARIUM_LOG_LEVEL", "info"), "log level: debug, info, warn or error")
	)
	if err := fs.Parse(args); err != nil {
		return err
	}

	switch {
	case *showVersion:
		_, err := fmt.Fprintf(stdout, "tabularium %s (commit %s, built %s)\n", version, commit, date)
		return err
	case *printSchema:
		b, err := config.Schema()
		if err != nil {
			return err
		}
		_, err = stdout.Write(b)
		return err
	case *checkConfig != "":
		if _, err := config.LoadFile(*checkConfig); err != nil {
			return fmt.Errorf("%s is invalid:\n%w", *checkConfig, err)
		}
		_, err := fmt.Fprintf(stdout, "%s: ok\n", *checkConfig)
		return err
	}

	log, err := newLogger(*logFormat, *logLevel, stderr)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(*configPath)
	if err != nil {
		return fmt.Errorf("load %s: %w", *configPath, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, log, *configPath, cfg)
}

func serve(ctx context.Context, log *slog.Logger, configPath string, cfg *config.Config) error {
	st, err := store.Open(cfg.Storage.Path)
	if err != nil {
		return fmt.Errorf("open database %s: %w", cfg.Storage.Path, err)
	}
	defer func() { _ = st.Close() }()

	eng, err := engine.New(engine.Options{ConfigPath: configPath, Store: st, Logger: log})
	if err != nil {
		return err
	}
	handler, err := web.New(eng, log, version)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr: cfg.Server.Listen, Handler: handler,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute,
	}

	syncCtx, cancelSync := context.WithCancel(ctx)
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		eng.Run(syncCtx)
	}()

	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", srv.Addr, "version", version)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()

	select {
	case err = <-errc:
	case <-ctx.Done():
		log.Info("shutting down")
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	cancelSync()
	<-syncDone
	return err
}

func newLogger(format, level string, w io.Writer) (*slog.Logger, error) {
	var lvl slog.Level
	if err := lvl.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("invalid log level %q", level)
	}
	opts := &slog.HandlerOptions{Level: lvl}
	switch format {
	case "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	}
	return nil, fmt.Errorf("invalid log format %q (use text or json)", format)
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
