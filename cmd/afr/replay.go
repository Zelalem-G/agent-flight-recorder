package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strconv"
	"strings"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/replay"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// cmdReplay serves one recorded session. It opens the database read-only
// and never contacts an upstream. It returns an error (exit code 1) if any
// request had no recording, so a CI run fails loudly when the agent drifts.
func cmdReplay(args []string, stdout io.Writer, logger *slog.Logger) error {
	fset := flag.NewFlagSet("replay", flag.ContinueOnError)
	ref := fset.String("session", "", "session to replay: an ID or a name from \"afr sessions\" (required)")
	dbPath := fset.String("db", defaultDB, "SQLite database to read (never written)")
	cfgPath := fset.String("config", "afr.yaml", "YAML config: only listen, redact, limits and match are used")
	listen := fset.String("listen", "", "listen address (overrides the config file)")
	timingFlag := fset.String("timing", "fast", "streamed responses: fast (whole body at once) or original (recorded chunk pacing)")
	asJSON := fset.Bool("json", false, "print the end-of-run summary as JSON instead of text")
	hide := fset.Bool("hide-values", false, "in miss reports, replace values with their length and a short hash (for public CI logs)")
	if err := fset.Parse(args); err != nil {
		return err
	}
	timing, err := replay.ParseTiming(*timingFlag)
	if err != nil {
		return err
	}
	if fset.NArg() > 0 {
		return fmt.Errorf("unexpected arguments %q", fset.Args())
	}
	if strings.TrimSpace(*ref) == "" {
		return errors.New(`-session is required: pass a session ID or name (see "afr sessions")`)
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}

	ignore, err := match.ParsePaths(cfg.Match.IgnoreRequestPaths)
	if err != nil {
		return err
	}

	st, err := openForReading(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close() // after serve has answered every request

	ctx := context.Background()
	sess, err := resolveSession(ctx, st, *ref)
	if err != nil {
		return err
	}
	h, err := replay.New(ctx, st, sess.ID, replay.Options{
		Logger:              logger.With("session_id", sess.ID),
		SecretQueryParams:   cfg.Redact.QueryParams,
		MaxRequestBodyBytes: cfg.Limits.MaxRequestBodyBytes,
		Timing:              timing,
		IgnoreRequestPaths:  ignore,
		HideValues:          *hide,
	})
	if err != nil {
		return err
	}
	if h.Interactions() == 0 {
		return fmt.Errorf("session %d %q has no replayable interactions: %d recorded, none complete with a fingerprint (incomplete recordings are never replayed)",
			sess.ID, sess.Name, sess.Requests)
	}

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Listen, err)
	}
	defer ln.Close()

	logger.Info("the upstreams in the config are ignored in replay mode; no request is forwarded",
		"routes", len(cfg.Routes))
	if len(ignore) > 0 {
		logger.Info("some request fields are ignored for matching", "match.ignore_request_paths", cfg.Match.IgnoreRequestPaths)
	}
	logger.Info("afr replay listening", "addr", ln.Addr().String(), "session_id", sess.ID, "session", sess.Name,
		"replayable", h.Interactions(), "timing", timing, "skipped_incomplete", sess.Requests-h.Interactions(), "db", *dbPath)

	serveErr := serve(ln, h, logger)

	s := h.Stats()
	if err := printReplaySummary(stdout, sessionRef{sess.ID, sess.Name}, s, h.Misses(), *asJSON); err != nil {
		return err
	}
	if serveErr != nil {
		return serveErr
	}
	if s.Misses > 0 {
		return fmt.Errorf("replay: %d request(s) had no recording in session %d", s.Misses, sess.ID)
	}
	return nil
}

// replayOutput is the --json form of the end-of-run summary.
type replayOutput struct {
	Session        sessionRef    `json:"session"`
	Requests       int           `json:"requests"`
	Hits           int           `json:"hits"`
	Misses         int           `json:"misses"`
	Unused         int           `json:"unused"`
	Recordings     int           `json:"recordings"`
	DistinctMisses []replay.Miss `json:"distinct_misses"`
}

func printReplaySummary(w io.Writer, sess sessionRef, s replay.Stats, misses []replay.Miss, asJSON bool) error {
	if asJSON {
		return printJSON(w, replayOutput{sess, s.Requests, s.Hits, s.Misses, s.Unused, s.Total,
			append([]replay.Miss{}, misses...)})
	}
	fmt.Fprintf(w, "Replay summary (session %d %q):\n", sess.ID, sess.Name)
	fmt.Fprintf(w, "  requests served: %d\n", s.Requests)
	fmt.Fprintf(w, "  hits:            %d\n", s.Hits)
	fmt.Fprintf(w, "  misses:          %d\n", s.Misses)
	fmt.Fprintf(w, "  unused:          %d of %d recordings\n", s.Unused, s.Total)
	if len(misses) > 0 {
		fmt.Fprintln(w, "Distinct misses:")
		for _, m := range misses {
			fmt.Fprintf(w, "  %s\n", m.Summary())
		}
	}
	return nil
}

// resolveSession finds a session by ID or by exact name. A reference that
// is both an ID and another session's name is ambiguous, as is a name shared
// by several sessions: both are errors rather than a guess.
func resolveSession(ctx context.Context, st *store.Store, ref string) (*store.Session, error) {
	byName, err := st.SessionsByName(ctx, ref)
	if err != nil {
		return nil, err
	}
	if id, perr := strconv.ParseInt(ref, 10, 64); perr == nil && id > 0 {
		for _, s := range byName {
			if s.ID != id {
				return nil, fmt.Errorf("%q is ambiguous: it is session ID %d and also the name of session %d; rename one, or pass the other's ID",
					ref, id, s.ID)
			}
		}
		s, err := st.GetSession(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			if len(byName) == 1 {
				return &byName[0], nil
			}
			return nil, fmt.Errorf("session %d not found (run \"afr sessions\" to list sessions)", id)
		}
		return s, err
	}
	switch len(byName) {
	case 0:
		return nil, fmt.Errorf("no session named %q (run \"afr sessions\" to list sessions)", ref)
	case 1:
		return &byName[0], nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "session name %q matches %d sessions; pass a session ID instead:", ref, len(byName))
	for _, s := range byName {
		fmt.Fprintf(&b, "\n  ID %d, started %s, %d requests", s.ID, s.StartedAt.Local().Format("2006-01-02 15:04:05"), s.Requests)
	}
	return nil, errors.New(b.String())
}
