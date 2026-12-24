// Package compare finds where two recorded sessions diverge. Field-level
// differences come from internal/diff.
package compare

import (
	"context"

	"github.com/Zelalem-G/agent-flight-recorder/internal/diff"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/stats"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// DefaultIgnoreResponsePaths are fields that providers fill with a new value
// on every call. The list was made by diffing identical live calls to Groq
// and Open-Meteo. Token counts vary too, but they mean something, so they
// are not on it.
var DefaultIgnoreResponsePaths = []string{
	"id",
	"created",
	"system_fingerprint", // which backend answered
	"usage.queue_time",
	"usage.prompt_time",
	"usage.completion_time",
	"usage.total_time",
	"x_groq.id",
	"x_groq.seed",
	"choices[*].message.tool_calls[*].id",
	"generationtime_ms", // Open-Meteo
}

// Options says which JSON paths do not count as differences. They are still
// counted in Report.Ignored.
type Options struct {
	IgnoreRequest  match.Paths // the list replay uses for matching
	IgnoreResponse match.Paths
}

// maxResponses is how many differing responses are shown field by field.
const maxResponses = 3

// Report compares session A with session B, position (seq) by position. The
// JSON names are part of the --json contract.
type Report struct {
	A         Side `json:"a"`
	B         Side `json:"b"`
	Identical bool `json:"identical"` // latency is not considered

	// StoppedEarly is set when one session has fewer positions.
	StoppedEarly *Stop `json:"stopped_early"`
	// MissingInA and MissingInB are positions before the end of both
	// sessions that only the other one has: recordings that were not saved.
	MissingInA []int `json:"missing_in_a"`
	MissingInB []int `json:"missing_in_b"`
	Positions  int   `json:"positions"` // positions both sessions have

	Requests  RequestDifferences  `json:"request_differences"`
	Responses ResponseDifferences `json:"response_differences"` // only where the requests match
	Ignored   Ignored             `json:"ignored_differences"`
	Deltas    Deltas              `json:"deltas"`

	opts Options
}

// Ignored counts the differences left out because their path is on a list.
type Ignored struct {
	Requests  int `json:"requests"`
	Responses int `json:"responses"`
}

// Side is one of the two sessions.
type Side struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Requests  int    `json:"requests"`
	LastSeq   int    `json:"last_seq"`
	LatencyMs int64  `json:"latency_ms"` // sum over all requests
}

// Stop says which session ended first ("a" or "b"), and where.
type Stop struct {
	Session      string `json:"session"`
	AfterSeq     int    `json:"after_seq"`
	OtherLastSeq int    `json:"other_last_seq"`
}

// Position is one seq at which the sessions differ. Old is A, new is B.
type Position struct {
	Seq         int               `json:"seq"`
	Note        string            `json:"note,omitempty"`
	Differences []diff.Difference `json:"differences"`
}

type RequestDifferences struct {
	Count int       `json:"count"`
	First *Position `json:"first"`
}

type ResponseDifferences struct {
	Count int        `json:"count"`
	First []Position `json:"first"` // at most maxResponses
}

// Deltas are B minus A.
type Deltas struct {
	Requests  int          `json:"requests"`
	LatencyMs int64        `json:"latency_ms"`
	Tokens    *TokenDeltas `json:"tokens"` // null if no position is known on both sides
}

// TokenDeltas covers only the positions where both responses report usage.
type TokenDeltas struct {
	Positions int   `json:"positions"`
	Input     Delta `json:"input"`
	Output    Delta `json:"output"`
	Total     Delta `json:"total"`
}

type Delta struct {
	A     int64 `json:"a"`
	B     int64 `json:"b"`
	Delta int64 `json:"delta"`
}

func (d *Delta) add(a, b int64) {
	d.A += a
	d.B += b
	d.Delta = d.B - d.A
}

// Sessions compares two sessions from the same database.
func Sessions(ctx context.Context, st *store.Store, a, b *store.Session, opts Options) (*Report, error) {
	r := &Report{opts: opts, MissingInA: []int{}, MissingInB: []int{}, Responses: ResponseDifferences{First: []Position{}}}
	var idsA, idsB map[int]int64
	var err error
	if r.A, idsA, err = side(ctx, st, a); err != nil {
		return nil, err
	}
	if r.B, idsB, err = side(ctx, st, b); err != nil {
		return nil, err
	}

	shared := min(r.A.LastSeq, r.B.LastSeq)
	switch {
	case r.A.LastSeq < r.B.LastSeq:
		r.StoppedEarly = &Stop{Session: "a", AfterSeq: shared, OtherLastSeq: r.B.LastSeq}
	case r.B.LastSeq < r.A.LastSeq:
		r.StoppedEarly = &Stop{Session: "b", AfterSeq: shared, OtherLastSeq: r.A.LastSeq}
	}

	for seq := 1; seq <= shared; seq++ {
		idA, inA := idsA[seq]
		idB, inB := idsB[seq]
		switch {
		case inA && inB:
			if err := r.position(ctx, st, seq, idA, idB); err != nil {
				return nil, err
			}
		case inA:
			r.MissingInB = append(r.MissingInB, seq)
		case inB:
			r.MissingInA = append(r.MissingInA, seq)
		}
	}

	r.Deltas.Requests = r.B.Requests - r.A.Requests
	r.Deltas.LatencyMs = r.B.LatencyMs - r.A.LatencyMs
	r.Identical = r.StoppedEarly == nil && len(r.MissingInA)+len(r.MissingInB) == 0 &&
		r.Requests.Count == 0 && r.Responses.Count == 0
	return r, nil
}

// side reads a session's outline: no bodies.
func side(ctx context.Context, st *store.Store, s *store.Session) (Side, map[int]int64, error) {
	out := Side{ID: s.ID, Name: s.Name}
	rows, err := st.Outline(ctx, s.ID)
	if err != nil {
		return out, nil, err
	}
	ids := make(map[int]int64, len(rows))
	for _, x := range rows {
		ids[x.Seq] = x.ID
		out.Requests++
		out.LastSeq = max(out.LastSeq, x.Seq)
		out.LatencyMs += x.DurationMs
	}
	return out, ids, nil
}

// position compares one request/response pair.
func (r *Report) position(ctx context.Context, st *store.Store, seq int, idA, idB int64) error {
	a, err := st.InteractionByID(ctx, idA)
	if err != nil {
		return err
	}
	b, err := st.InteractionByID(ctx, idB)
	if err != nil {
		return err
	}
	r.Positions++

	if ua, ok := stats.UsageOf(a); ok {
		if ub, ok := stats.UsageOf(b); ok {
			if r.Deltas.Tokens == nil {
				r.Deltas.Tokens = &TokenDeltas{}
			}
			t := r.Deltas.Tokens
			t.Positions++
			t.Input.add(ua.Input, ub.Input)
			t.Output.add(ua.Output, ub.Output)
			t.Total.add(ua.Total, ub.Total)
		}
	}

	// An empty fingerprint means the request body was cut at the recording
	// limit. It never matches anything, not even another empty one.
	cut := a.Fingerprint == "" || b.Fingerprint == ""
	var ds []diff.Difference
	if cut || a.Fingerprint != b.Fingerprint {
		var ignored int
		ds, ignored = diff.Ignore(diff.Requests(request(a), request(b)), diff.PartBody, r.opts.IgnoreRequest)
		r.Ignored.Requests += ignored
	}
	if cut || r.fingerprint(a) != r.fingerprint(b) {
		r.Requests.Count++
		if r.Requests.First == nil {
			p := &Position{Seq: seq, Differences: list(ds)}
			if cut {
				p.Note = "a request body was cut at the recording limit, so these requests cannot be shown to be the same"
			}
			r.Requests.First = p
		}
		return nil
	}
	d, ignored := diff.Ignore(diff.Responses(response(a), response(b)), diff.PartBody, r.opts.IgnoreResponse)
	r.Ignored.Responses += ignored
	if len(d) > 0 {
		r.Responses.Count++
		if len(r.Responses.First) < maxResponses {
			r.Responses.First = append(r.Responses.First, Position{Seq: seq, Differences: d})
		}
	}
	return nil
}

// fingerprint is the match key replay would use with the same ignore list.
func (r *Report) fingerprint(ix *store.Interaction) string {
	if len(r.opts.IgnoreRequest) == 0 {
		return ix.Fingerprint
	}
	return match.Fingerprint(ix.Method, ix.Path, ix.Query, r.opts.IgnoreRequest.Strip(ix.RequestBody))
}

func list(d []diff.Difference) []diff.Difference {
	if d == nil {
		return []diff.Difference{} // [] in JSON, not null
	}
	return d
}

func request(ix *store.Interaction) diff.Request {
	return diff.Request{Method: ix.Method, Path: ix.Path, Query: ix.Query, Body: ix.RequestBody}
}

func response(ix *store.Interaction) diff.Response {
	return diff.Response{Status: ix.Status, Body: ix.ResponseBody, Incomplete: ix.IncompleteReason}
}
