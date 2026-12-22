package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

const sessionsUsage = `Usage:
  afr sessions [-db afr.db]                  list sessions
  afr sessions show ID [-db afr.db]          list a session's interactions
  afr sessions show ID SEQ [-db afr.db]      print one interaction in full
`

func cmdSessions(args []string, stdout io.Writer) error {
	fset := flag.NewFlagSet("sessions", flag.ContinueOnError)
	dbPath := fset.String("db", defaultDB, "SQLite database to read")
	fset.Usage = func() {
		fmt.Fprint(fset.Output(), sessionsUsage, "\nFlags:\n")
		fset.PrintDefaults()
	}
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return err
	}

	// Reading must not create an empty database as a side effect.
	if _, err := os.Stat(*dbPath); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("database %s does not exist (record a session first, or pass -db)", *dbPath)
	}
	st, err := store.Open(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	switch {
	case len(pos) == 0 || (len(pos) == 1 && pos[0] == "list"):
		return listSessions(ctx, st, stdout)
	case pos[0] == "show" && len(pos) == 2:
		id, err := parseID(pos[1])
		if err != nil {
			return err
		}
		return showSession(ctx, st, stdout, id)
	case pos[0] == "show" && len(pos) == 3:
		id, err := parseID(pos[1])
		if err != nil {
			return err
		}
		seq, err := strconv.Atoi(pos[2])
		if err != nil || seq < 1 {
			return fmt.Errorf("invalid sequence number %q", pos[2])
		}
		return showInteraction(ctx, st, stdout, id, seq)
	default:
		return fmt.Errorf("unexpected arguments %q\n\n%s", pos, sessionsUsage)
	}
}

// parseInterspersed parses flags that may appear before, between or after
// positional arguments (the standard flag package stops at the first one).
func parseInterspersed(fset *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fset.Parse(args); err != nil {
			return nil, err
		}
		if fset.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fset.Arg(0))
		args = fset.Args()[1:]
	}
}

func parseID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("invalid session ID %q", s)
	}
	return id, nil
}

func listSessions(ctx context.Context, st *store.Store, w io.Writer) error {
	sessions, err := st.ListSessions(ctx)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		fmt.Fprintln(w, "No sessions recorded yet.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTARTED\tDURATION\tREQUESTS\tERRORS\tUNSAVED\tSTATE")
	for _, s := range sessions {
		// "open" means afr record is still running, or it was killed before
		// it could close the session; then the duration runs to the last request.
		end, state := s.LastActivity, "open"
		if s.EndedAt != nil {
			end, state = *s.EndedAt, "ended"
		}
		dur := end.Sub(s.StartedAt).Round(time.Second).String()
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%d\t%d\t%d\t%s\n",
			s.ID, s.Name, s.StartedAt.Local().Format("2006-01-02 15:04:05"), dur, s.Requests, s.Errors, s.RecordFailures, state)
	}
	return tw.Flush()
}

func showSession(ctx context.Context, st *store.Store, w io.Writer, id int64) error {
	s, err := st.GetSession(ctx, id)
	if err != nil {
		return err
	}
	ixs, err := st.ListInteractions(ctx, id)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "Session %d %q, started %s, %d requests, %d errors\n",
		s.ID, s.Name, s.StartedAt.Local().Format("2006-01-02 15:04:05"), s.Requests, s.Errors)
	if s.RecordFailures > 0 {
		fmt.Fprintf(w, "WARNING: %d interaction(s) were proxied but could not be saved; this session is incomplete.\n", s.RecordFailures)
	}
	fmt.Fprintln(w)
	if len(ixs) == 0 {
		fmt.Fprintln(w, "No interactions recorded.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SEQ\tAT\tROUTE\tMETHOD\tPATH\tSTATUS\tDURATION\tSTREAM\tREQ\tRESP\tCOMPLETE")
	for _, ix := range ixs {
		stream := ""
		if ix.Streamed {
			stream = "yes"
		}
		status := strconv.Itoa(ix.Status)
		if ix.Error != "" {
			status += " (error)"
		}
		fmt.Fprintf(tw, "%d\t+%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			ix.Seq, ix.StartedAt.Sub(s.StartedAt).Round(time.Millisecond), ix.Route, ix.Method,
			ix.Path, status, ix.Duration, stream, byteSize(len(ix.RequestBody)), byteSize(len(ix.ResponseBody)),
			completeLabel(ix))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(w, "\nRun \"afr sessions show %d SEQ\" to see one interaction in full.\n", id)
	return nil
}

func showInteraction(ctx context.Context, st *store.Store, w io.Writer, id int64, seq int) error {
	ix, err := st.GetInteraction(ctx, id, seq)
	if err != nil {
		return err
	}
	path := ix.Path
	if ix.Query != "" {
		path += "?" + ix.Query
	}
	fmt.Fprintf(w, "#%d %s %s -> %s\n", ix.Seq, ix.Method, path, ix.UpstreamURL)
	fmt.Fprintf(w, "route: %s  started: %s  duration: %s  streamed: %t\n",
		ix.Route, ix.StartedAt.Local().Format("2006-01-02 15:04:05.000"), ix.Duration, ix.Streamed)
	if ix.Streamed {
		if n := len(ix.Chunks); n > 0 {
			span := time.Duration(ix.Chunks[n-1].OffsetMs) * time.Millisecond
			fmt.Fprintf(w, "stream: %d chunks, time to first byte %s, span %s\n",
				n, time.Duration(ix.TTFBMs)*time.Millisecond, span)
		} else if len(ix.ResponseBody) == 0 {
			fmt.Fprintln(w, "stream: no body")
		} else {
			fmt.Fprintln(w, "stream: no chunk timing (recorded before schema v3)")
		}
	}
	fmt.Fprintf(w, "body hash: %s\n", ix.BodyHash)
	fmt.Fprintf(w, "fingerprint: %s\n", ix.Fingerprint)
	if ix.Complete {
		fmt.Fprintln(w, "complete: true")
	} else {
		fmt.Fprintf(w, "complete: false (%s)\n", ix.IncompleteReason)
	}
	if ix.Error != "" {
		fmt.Fprintf(w, "error: %s\n", ix.Error)
	}

	fmt.Fprintln(w, "\n=== Request headers")
	writeHeaders(w, ix.RequestHeaders)
	fmt.Fprintln(w, "\n=== Request body")
	writeBody(w, ix.RequestBody)
	fmt.Fprintf(w, "\n=== Response %d %s\n", ix.Status, http.StatusText(ix.Status))
	writeHeaders(w, ix.ResponseHeaders)
	fmt.Fprintln(w, "\n=== Response body")
	writeBody(w, ix.ResponseBody)
	return nil
}

// completeLabel is "yes", or "no (reason)" for an interaction that was cut
// short; replay will never serve those.
func completeLabel(ix store.Interaction) string {
	if ix.Complete {
		return "yes"
	}
	return "no (" + ix.IncompleteReason + ")"
}

func writeHeaders(w io.Writer, h http.Header) {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, v := range h[k] {
			fmt.Fprintf(w, "%s: %s\n", k, v)
		}
	}
}

// writeBody pretty-prints JSON, prints other text as is, and summarizes binary data.
func writeBody(w io.Writer, b []byte) {
	switch {
	case len(b) == 0:
		fmt.Fprintln(w, "(empty)")
	case json.Valid(b):
		var buf bytes.Buffer
		if json.Indent(&buf, b, "", "  ") == nil {
			fmt.Fprintln(w, strings.TrimRight(buf.String(), "\n"))
			return
		}
		fallthrough
	case utf8.Valid(b):
		fmt.Fprintln(w, strings.TrimRight(string(b), "\n"))
	default:
		fmt.Fprintf(w, "(%s of binary data)\n", byteSize(len(b)))
	}
}

func byteSize(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%dB", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1fKB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1fMB", float64(n)/(1024*1024))
	}
}
