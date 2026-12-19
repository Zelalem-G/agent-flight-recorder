// Command afr is the Agent Flight Recorder CLI.
//
//	afr record  -config afr.yaml   run the proxy, forwarding and recording traffic
//	afr sessions [show ID [SEQ]]   inspect recorded sessions
//	afr replay  -config afr.yaml   serve saved responses (available from C3)
//	afr mock    -addr :9090        run the mock LLM server for local development
//	afr version                    print the version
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

	"github.com/agent-flight-recorder/afr/internal/config"
	"github.com/agent-flight-recorder/afr/internal/mock"
	"github.com/agent-flight-recorder/afr/internal/proxy"
	"github.com/agent-flight-recorder/afr/internal/store"
)

const defaultDB = "afr.db"

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "0.1.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var err error
	switch args[0] {
	case "record":
		err = cmdRecord(args[1:], logger)
	case "replay":
		err = cmdReplay(args[1:])
	case "sessions":
		err = cmdSessions(args[1:], stdout)
	case "mock":
		err = cmdMock(args[1:], logger)
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "afr %s\n", version)
	case "help", "-h", "--help":
		usage(stdout)
	default:
		fmt.Fprintf(stderr, "afr: unknown command %q\n\n", args[0])
		usage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "afr: %v\n", err)
		return 1
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprint(w, `Agent Flight Recorder: record and replay agent <-> API traffic.

Usage:
  afr <command> [flags]

Commands:
  record    Run the proxy, forwarding requests upstream and recording them
  sessions  List recorded sessions, or show one session's interactions
  replay    Serve recorded responses instead of calling upstreams (coming in C3)
  mock      Run a mock LLM server (OpenAI- and Anthropic-style endpoints)
  version   Print the version

Run "afr <command> -h" for command flags.
`)
}

func cmdRecord(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("record", flag.ContinueOnError)
	cfgPath := fs.String("config", "afr.yaml", "path to the YAML config file")
	listen := fs.String("listen", "", "listen address (overrides the config file)")
	dbPath := fs.String("db", defaultDB, "SQLite database to record into")
	name := fs.String("session", "", "session name (default: session-<timestamp>)")
	noRecord := fs.Bool("no-record", false, "forward traffic without recording it")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	opts := proxy.Options{Logger: logger}
	var onShutdown func()
	if !*noRecord {
		st, err := store.Open(*dbPath)
		if err != nil {
			return err
		}
		defer st.Close()
		sess, err := st.CreateSession(context.Background(), *name)
		if err != nil {
			return err
		}
		opts.Recorder = &store.SessionRecorder{Store: st, SessionID: sess.ID}
		onShutdown = func() {
			if err := st.EndSession(context.Background(), sess.ID); err != nil {
				logger.Error("end session", "error", err)
			}
			logger.Info("session saved", "id", sess.ID, "name", sess.Name, "db", *dbPath)
		}
		logger.Info("recording", "session_id", sess.ID, "session", sess.Name, "db", *dbPath)
	}

	handler, err := proxy.New(cfg.Routes, opts)
	if err != nil {
		return err
	}

	for _, r := range cfg.Routes {
		logger.Info("route", "name", r.Name, "prefix", r.Prefix, "upstream", r.Upstream)
	}
	mode := "record"
	if *noRecord {
		mode = "pass-through"
	}
	logger.Info("afr record listening", "addr", cfg.Listen, "mode", mode)
	err = serve(cfg.Listen, handler, logger)
	if onShutdown != nil {
		onShutdown()
	}
	return err
}

func cmdReplay(args []string) error {
	fs := flag.NewFlagSet("replay", flag.ContinueOnError)
	_ = fs.String("config", "afr.yaml", "path to the YAML config file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return errors.New("replay mode is not implemented yet (planned for milestone C3)")
}

func cmdMock(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("mock", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:9090", "listen address")
	delay := fs.Duration("chunk-delay", 20*time.Millisecond, "delay between streamed chunks")
	if err := fs.Parse(args); err != nil {
		return err
	}

	srv := mock.New(mock.Options{ChunkDelay: *delay})
	logger.Info("afr mock LLM listening", "addr", *addr)
	return serve(*addr, srv, logger)
}

// stopContext is done when the process should shut down. Tests replace it.
var stopContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// serve runs an HTTP server until SIGINT/SIGTERM, then shuts down gracefully,
// letting in-flight requests (and their recordings) finish.
// There is deliberately no WriteTimeout: streamed LLM responses can be long.
func serve(addr string, h http.Handler, logger *slog.Logger) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := stopContext()
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}
