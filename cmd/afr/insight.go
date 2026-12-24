package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/Zelalem-G/agent-flight-recorder/internal/compare"
	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/stats"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// openForReading opens an existing database read-only: reading must never
// create, migrate or change one.
func openForReading(path string) (*store.Store, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("database %s does not exist (record a session first, or pass -db)", path)
	}
	return store.OpenReadOnly(path)
}

// sessionRef identifies a session in --json output.
type sessionRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ---- afr stats ----

type statsOutput struct {
	Session sessionRef `json:"session"`
	stats.Report
	RecordFailures int   `json:"record_failures"`
	Cost           *cost `json:"estimated_cost,omitempty"`
}

type cost struct {
	Amount      *float64 `json:"amount"` // null if no response reported usage
	PriceInput  float64  `json:"price_per_1m_input"`
	PriceOutput float64  `json:"price_per_1m_output"`
	BasedOn     string   `json:"based_on"`
}

const pricesNote = "based on the prices you supplied"

func cmdStats(args []string, stdout io.Writer) error {
	fset := flag.NewFlagSet("stats", flag.ContinueOnError)
	dbPath := fset.String("db", defaultDB, "SQLite database to read (never written)")
	asJSON := fset.Bool("json", false, "print JSON instead of text")
	priceIn := fset.Float64("price-per-1m-input", 0, "your price for 1M input tokens; adds an estimated cost (needs both prices)")
	priceOut := fset.Float64("price-per-1m-output", 0, "your price for 1M output tokens")
	fset.Usage = func() {
		fmt.Fprint(fset.Output(), "Usage:\n  afr stats SESSION [flags]\n\nSESSION is an ID or a name from \"afr sessions\".\n\nFlags:\n")
		fset.PrintDefaults()
	}
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return errors.New("stats needs exactly one session: afr stats SESSION (an ID or a name)")
	}
	prices := 0
	fset.Visit(func(f *flag.Flag) {
		if strings.HasPrefix(f.Name, "price-") {
			prices++
		}
	})
	if prices == 1 {
		return errors.New("-price-per-1m-input and -price-per-1m-output must be given together")
	}
	for _, p := range []float64{*priceIn, *priceOut} {
		if !(p >= 0) || math.IsInf(p, 0) { // !(p >= 0) also catches NaN
			return fmt.Errorf("invalid price %v: prices must be zero or more", p)
		}
	}

	st, err := openForReading(*dbPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	sess, err := resolveSession(ctx, st, pos[0])
	if err != nil {
		return err
	}
	var c stats.Collector
	err = st.EachInteraction(ctx, sess.ID, func(ix *store.Interaction) error {
		c.Add(ix)
		return nil
	})
	if err != nil {
		return err
	}
	out := statsOutput{Session: sessionRef{sess.ID, sess.Name}, Report: c.Report(), RecordFailures: sess.RecordFailures}
	if prices == 2 {
		out.Cost = &cost{PriceInput: *priceIn, PriceOutput: *priceOut, BasedOn: pricesNote}
		if t := out.Tokens; t.Known > 0 {
			amount := (float64(*t.Input)**priceIn + float64(*t.Output)**priceOut) / 1e6
			out.Cost.Amount = &amount
		}
	}
	if *asJSON {
		return printJSON(stdout, out)
	}
	return printStats(stdout, out)
}

func printStats(w io.Writer, s statsOutput) error {
	fmt.Fprintf(w, "Session %d %q\n\n", s.Session.ID, s.Session.Name)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(name, format string, args ...any) {
		fmt.Fprintf(tw, "%s\t%s\n", name, fmt.Sprintf(format, args...))
	}

	row("requests", "%d (%d streamed, %d not streamed)", s.Requests, s.Streamed, s.NonStreamed)
	status := fmt.Sprintf("2xx %d, 4xx %d, 5xx %d", s.Status.S2xx, s.Status.S4xx, s.Status.S5xx)
	if s.Status.S3xx > 0 {
		status += fmt.Sprintf(", 3xx %d", s.Status.S3xx)
	}
	if s.Status.Other > 0 {
		status += fmt.Sprintf(", other %d", s.Status.Other)
	}
	row("status", "%s", status)
	incomplete := fmt.Sprint(s.Incomplete.Total)
	if s.Incomplete.Total > 0 {
		var parts []string
		for _, reason := range slices.Sorted(maps.Keys(s.Incomplete.ByReason)) {
			parts = append(parts, fmt.Sprintf("%s %d", reason, s.Incomplete.ByReason[reason]))
		}
		incomplete += " (" + strings.Join(parts, ", ") + ")"
	}
	row("incomplete", "%s", incomplete)
	row("record failures", "%d", s.RecordFailures)
	row("latency", "%s", durations(s.Latency, true))
	row("time to first byte", "%s", durations(s.TTFB, false))
	atLeast := ""
	if s.Incomplete.ByReason["truncated"] > 0 {
		atLeast = " (at least: some bodies were cut at the recording limit)"
	}
	row("bytes", "%s in (requests), %s out (responses)%s", byteSize(int(s.RequestBytes)), byteSize(int(s.ResponseBytes)), atLeast)

	t := s.Tokens
	tokens := "unknown"
	if t.Known > 0 {
		tokens = fmt.Sprintf("%d in, %d out, %d total", *t.Input, *t.Output, *t.Total)
	}
	if t.Unknown > 0 {
		tokens += fmt.Sprintf(" (unknown for %d of %d requests: the response reports no usage)", t.Unknown, s.Requests)
	}
	row("tokens", "%s", tokens)
	if c := s.Cost; c != nil {
		amount := "unknown"
		if c.Amount != nil {
			amount = fmt.Sprintf("%.6f", *c.Amount)
		}
		note := fmt.Sprintf("%s: %v per 1M input, %v per 1M output", c.BasedOn, c.PriceInput, c.PriceOutput)
		if t.Unknown > 0 {
			note += fmt.Sprintf("; leaves out %d requests with unknown tokens", t.Unknown)
		}
		row("estimated cost", "%s (%s)", amount, note)
	}
	return tw.Flush()
}

// durations prints percentiles, or the values themselves when there are too
// few for percentiles to mean anything.
func durations(d stats.Distribution, withMax bool) string {
	if d.Count == 0 {
		return "none"
	}
	if d.P50 == nil {
		vals := make([]string, len(d.Values))
		for i, v := range d.Values {
			vals[i] = fmt.Sprintf("%dms", v)
		}
		return fmt.Sprintf("%s (fewer than %d values, so no percentiles)", strings.Join(vals, ", "), stats.MinForPercentiles)
	}
	s := fmt.Sprintf("p50 %dms, p95 %dms", *d.P50, *d.P95)
	if withMax {
		s += fmt.Sprintf(", max %dms", *d.Max)
	}
	return s
}

// ---- afr diff ----

// cmdDiff returns the process exit code itself: 0 if the sessions are
// identical, 1 if they differ, 2 if they could not be compared.
func cmdDiff(args []string, stdout, stderr io.Writer) int {
	identical, err := diffSessions(args, stdout)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "afr: %v\n", err)
		return 2
	case !identical:
		return 1
	}
	return 0
}

func diffSessions(args []string, stdout io.Writer) (identical bool, err error) {
	fset := flag.NewFlagSet("diff", flag.ContinueOnError)
	cfgPath := fset.String("config", "", "YAML config: only the match and diff ignore paths are used (default afr.yaml, if it exists)")
	noIgnore := fset.Bool("no-ignore", false, "show every difference, also in fields that change on every call")
	dbPath := fset.String("db", defaultDB, "SQLite database to read (never written)")
	asJSON := fset.Bool("json", false, "print JSON instead of text")
	fset.Usage = func() {
		fmt.Fprint(fset.Output(), "Usage:\n  afr diff SESSION_A SESSION_B [flags]\n\n"+
			"A session is an ID or a name from \"afr sessions\".\n"+
			"Exit code: 0 identical, 1 different, 2 error.\n\nFlags:\n")
		fset.PrintDefaults()
	}
	pos, err := parseInterspersed(fset, args)
	if err != nil {
		return false, err
	}
	opts, err := ignoreOptions(*cfgPath, *noIgnore)
	if err != nil {
		return false, err
	}
	if len(pos) != 2 {
		return false, errors.New("diff needs two sessions: afr diff SESSION_A SESSION_B (IDs or names)")
	}
	st, err := openForReading(*dbPath)
	if err != nil {
		return false, err
	}
	defer st.Close()
	ctx := context.Background()
	a, err := resolveSession(ctx, st, pos[0])
	if err != nil {
		return false, err
	}
	b, err := resolveSession(ctx, st, pos[1])
	if err != nil {
		return false, err
	}
	r, err := compare.Sessions(ctx, st, a, b, opts)
	if err != nil {
		return false, err
	}
	if *asJSON {
		return r.Identical, printJSON(stdout, r)
	}
	return r.Identical, printDiff(stdout, r)
}

// ignoreOptions builds the ignore lists: the built-in response paths plus
// the config's. Without -config, a missing afr.yaml is fine.
func ignoreOptions(cfgPath string, noIgnore bool) (opts compare.Options, err error) {
	if noIgnore {
		return opts, nil
	}
	cfg := &config.Config{}
	if cfgPath == "" {
		if _, err := os.Stat(defaultConfig); err == nil {
			cfgPath = defaultConfig
		}
	}
	if cfgPath != "" {
		if cfg, err = config.Load(cfgPath); err != nil {
			return opts, err
		}
	}
	if opts.IgnoreRequest, err = match.ParsePaths(cfg.Match.IgnoreRequestPaths); err != nil {
		return opts, err
	}
	opts.IgnoreResponse, err = match.ParsePaths(slices.Concat(compare.DefaultIgnoreResponsePaths, cfg.Diff.IgnoreResponsePaths))
	return opts, err
}

func printDiff(w io.Writer, r *compare.Report) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "A:\tsession %d %q\t%d requests\n", r.A.ID, r.A.Name, r.A.Requests)
	fmt.Fprintf(tw, "B:\tsession %d %q\t%d requests\n", r.B.ID, r.B.Name, r.B.Requests)
	if err := tw.Flush(); err != nil {
		return err
	}
	if s := r.StoppedEarly; s != nil {
		short, long := "A", "B"
		if s.Session == "b" {
			short, long = "B", "A"
		}
		if s.AfterSeq == 0 {
			fmt.Fprintf(w, "%s has no requests; %s went on to seq %d.\n", short, long, s.OtherLastSeq)
		} else {
			fmt.Fprintf(w, "%s stopped after seq %d; %s went on to seq %d.\n", short, s.AfterSeq, long, s.OtherLastSeq)
		}
	}
	for _, m := range []struct {
		name string
		seqs []int
	}{{"A", r.MissingInA}, {"B", r.MissingInB}} {
		if len(m.seqs) > 0 {
			fmt.Fprintf(w, "Not recorded in %s: seq %s.\n", m.name, strings.Trim(fmt.Sprint(m.seqs), "[]"))
		}
	}

	if r.Identical {
		if r.Ignored == (compare.Ignored{}) {
			fmt.Fprintln(w, "\nThe sessions are identical: same requests, same responses.")
		} else {
			fmt.Fprintln(w, "\nThe sessions match: only ignored fields differ.")
		}
	}
	if p := r.Requests.First; p != nil {
		fmt.Fprintf(w, "\nFirst different request: seq %d (requests differ at %d of %d shared positions)\n", p.Seq, r.Requests.Count, r.Positions)
		printPosition(w, "  ", *p)
	} else if !r.Identical {
		fmt.Fprintf(w, "\nRequests are the same at all %d shared positions.\n", r.Positions)
	}
	if n := r.Responses.Count; n > 0 {
		shown := ""
		if n > len(r.Responses.First) {
			shown = fmt.Sprintf(", showing the first %d", len(r.Responses.First))
		}
		fmt.Fprintf(w, "\nSame request, different response: %d of %d shared positions%s\n", n, r.Positions, shown)
		for _, p := range r.Responses.First {
			fmt.Fprintf(w, "  seq %d\n", p.Seq)
			printPosition(w, "    ", p)
		}
	}

	if n := r.Ignored; n != (compare.Ignored{}) {
		fmt.Fprintf(w, "\n%s ignored in responses, %d in requests (-no-ignore shows them).\n",
			volatileFields(n.Responses), n.Requests)
	}

	fmt.Fprintln(w)
	tw = tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "\tA\tB\tB - A")
	fmt.Fprintf(tw, "requests\t%d\t%d\t%+d\n", r.A.Requests, r.B.Requests, r.Deltas.Requests)
	fmt.Fprintf(tw, "total latency\t%dms\t%dms\t%+dms\n", r.A.LatencyMs, r.B.LatencyMs, r.Deltas.LatencyMs)
	if t := r.Deltas.Tokens; t != nil {
		for _, x := range []struct {
			name string
			d    compare.Delta
		}{{"input", t.Input}, {"output", t.Output}, {"total", t.Total}} {
			fmt.Fprintf(tw, "%s tokens\t%d\t%d\t%+d\n", x.name, x.d.A, x.d.B, x.d.Delta)
		}
	} else {
		fmt.Fprintln(tw, "tokens\tunknown\tunknown\t")
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if t := r.Deltas.Tokens; t != nil {
		fmt.Fprintf(w, "Tokens cover the %d of %d shared positions where both responses report usage.\n", t.Positions, r.Positions)
	}
	return nil
}

func volatileFields(n int) string {
	if n == 1 {
		return "1 volatile field"
	}
	return fmt.Sprintf("%d volatile fields", n)
}

func printPosition(w io.Writer, indent string, p compare.Position) {
	if p.Note != "" {
		fmt.Fprintf(w, "%s(%s)\n", indent, p.Note)
	}
	for _, d := range p.Differences {
		fmt.Fprintf(w, "%s%s\n", indent, d.Describe("A", "B"))
	}
}
