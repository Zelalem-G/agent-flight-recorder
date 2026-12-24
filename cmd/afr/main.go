// Command afr is the Agent Flight Recorder CLI.
//
//	afr record  -config afr.yaml   run the proxy, forwarding and recording traffic
//	afr sessions [show ID [SEQ]]   inspect recorded sessions
//	afr replay  -session ID|NAME   serve a recorded session's responses, offline
//	afr stats   SESSION            latency, sizes and token usage of one session
//	afr diff    A B                where two sessions diverge
//	afr mock    -addr :9090        run the mock LLM server for local development
//	afr version                    print the version, commit and build date
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/mock"
	"github.com/Zelalem-G/agent-flight-recorder/internal/proxy"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

const (
	defaultDB     = "afr.db"
	defaultConfig = "afr.yaml"
)

// Set at build time by the release workflow and the Dockerfile, with
// -ldflags "-X main.version=... -X main.commit=... -X main.date=...".
var (
	version = "dev"
	commit  = ""
	date    = ""
)

// versionText describes a build. "go install ...@v0.1.0" cannot stamp anything,
// but leaves the version in the build info, with the checksum of the module. A
// local "go build" has no checksum there and stays "dev".
func versionText(version, commit, date string, info *debug.BuildInfo) string {
	if version == "dev" && info != nil && info.Main.Sum != "" {
		version = info.Main.Version
	}
	if commit == "" {
		return "afr " + version
	}
	return fmt.Sprintf("afr %s (commit %s, built %s)", version, commit, date)
}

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
		err = cmdReplay(args[1:], stdout, logger)
	case "sessions":
		err = cmdSessions(args[1:], stdout)
	case "stats":
		err = cmdStats(args[1:], stdout)
	case "diff":
		return cmdDiff(args[1:], stdout, stderr) // has its own exit codes
	case "mock":
		err = cmdMock(args[1:], logger)
	case "version", "-v", "--version":
		info, _ := debug.ReadBuildInfo()
		fmt.Fprintln(stdout, versionText(version, commit, date, info))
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
  replay    Serve a recorded session's responses; never calls an upstream
  stats     Show one session's latency, sizes and token usage
  diff      Show where two sessions diverge, field by field
  mock      Run a mock LLM server (OpenAI- and Anthropic-style endpoints)
  version   Print the version, commit and build date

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

	// Bind first: a port conflict must fail before a session is created.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	defer ln.Close() // already closed after a normal shutdown; harmless

	opts := proxy.Options{
		Logger:               logger,
		SecretHeaders:        cfg.Redact.Headers,
		SecretQueryParams:    cfg.Redact.QueryParams,
		MaxRequestBodyBytes:  cfg.Limits.MaxRequestBodyBytes,
		MaxResponseBodyBytes: cfg.Limits.MaxResponseBodyBytes,
	}
	if !*noRecord {
		st, err := store.Open(*dbPath)
		if err != nil {
			return err
		}
		// Deferred calls run in reverse order: the session is ended first and
		// the store is closed last, after serve has drained all handlers.
		defer st.Close()
		sess, err := st.CreateSession(context.Background(), *name)
		if err != nil {
			return err
		}
		rec := &store.SessionRecorder{Store: st, SessionID: sess.ID}
		defer func() {
			if err := rec.End(context.Background()); err != nil {
				logger.Error("end session", "session_id", sess.ID, "error", err)
			}
			if n := rec.Failures(); n > 0 {
				logger.Warn(fmt.Sprintf("%d interaction(s) could not be saved: session %d is missing recordings", n, sess.ID),
					"session_id", sess.ID, "unsaved", n)
			}
			logger.Info("session saved", "session_id", sess.ID, "name", sess.Name, "db", *dbPath)
		}()
		opts.Recorder = rec
		// Every proxy log line (including "record failed") carries the session ID.
		opts.Logger = logger.With("session_id", sess.ID)
		logger.Info("recording", "session_id", sess.ID, "session", sess.Name, "db", *dbPath)
	}

	handler, err := newProxy(cfg.Routes, opts)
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
	logger.Info("afr record listening", "addr", ln.Addr().String(), "mode", mode)
	return serve(ln, handler, logger)
}

func cmdMock(args []string, logger *slog.Logger) error {
	fs := flag.NewFlagSet("mock", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:9090", "listen address")
	delay := fs.Duration("chunk-delay", 20*time.Millisecond, "delay between streamed chunks")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", *addr, err)
	}
	srv := mock.New(mock.Options{ChunkDelay: *delay})
	logger.Info("afr mock LLM listening", "addr", ln.Addr().String())
	return serve(ln, srv, logger)
}

// Test seams.
var (
	// newProxy builds the record handler.
	newProxy = proxy.New
	// gracefulTimeout is how long shutdown waits for in-flight requests to
	// finish before cutting their connections.
	gracefulTimeout = 5 * time.Second
	// drainTimeout is how long shutdown then waits for cut-off handlers to
	// record their partial exchanges.
	drainTimeout = 10 * time.Second
)

// stopContext is done when the process should shut down. Tests replace it.
var stopContext = func() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// drainer is implemented by handlers that track their in-flight requests
// (the proxy), so shutdown can wait for their recordings.
type drainer interface {
	MarkShutdown()
	Wait(ctx context.Context) error
}

// serve runs an HTTP server on ln until SIGINT/SIGTERM, then shuts down:
//
//  1. stop accepting and wait up to gracefulTimeout for requests to finish;
//  2. if some are still running, cut their connections (they are recorded
//     as incomplete with reason "shutdown");
//  3. wait up to drainTimeout for those handlers to finish recording.
//
// The caller closes the store only after serve returns, so it is the last
// thing closed. There is deliberately no WriteTimeout: streamed LLM
// responses can be long.
func serve(ln net.Listener, h http.Handler, logger *slog.Logger) error {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := stopContext()
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	logger.Info("shutting down")
	d, _ := h.(drainer)
	graceCtx, cancel := context.WithTimeout(context.Background(), gracefulTimeout)
	defer cancel()
	if err := srv.Shutdown(graceCtx); err != nil {
		logger.Warn("requests still running after the grace period; closing their connections",
			"grace", gracefulTimeout)
		if d != nil {
			d.MarkShutdown()
		}
		_ = srv.Close()
	}
	if d != nil {
		drainCtx, cancel := context.WithTimeout(context.Background(), drainTimeout)
		defer cancel()
		if err := d.Wait(drainCtx); err != nil {
			logger.Error("requests still running after the drain timeout; their recordings may be lost",
				"timeout", drainTimeout)
		}
	}
	return nil
}
