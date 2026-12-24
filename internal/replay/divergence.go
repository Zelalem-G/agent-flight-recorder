package replay

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Zelalem-G/agent-flight-recorder/internal/diff"
)

// Why a request missed. The values are part of the --json contract.
const (
	ReasonRequestChanged = "request_changed"  // compared with the nearest recording
	ReasonNoCandidate    = "no_recording"     // nothing recorded for this method and path
	ReasonUsedUp         = "already_served"   // matched, but every recording was served
	ReasonBodyOverLimit  = "body_over_limit"  // too large to have a fingerprint
	ReasonUnreadableBody = "unreadable_body"  // the request body could not be read
	ReasonNotCompared    = "comparison_error" // the database could not be read
)

const (
	maxCandidates      = 50 // recordings compared per miss
	compactDifferences = 3  // differences listed in the 404 body
)

// Divergence explains a miss: which recording came closest, and which fields
// differ from it. It is an explanation only. The nearest recording is never
// served, and only its request is ever read.
type Divergence struct {
	Reason string `json:"reason"`
	// Candidates is how many recordings have the same method and path;
	// Compared is how many were looked at (at most maxCandidates).
	Candidates int `json:"candidates"`
	Compared   int `json:"compared"`
	// NearestSeq is the recording compared against; 0 if there is none.
	NearestSeq      int               `json:"nearest_seq,omitempty"`
	DifferenceCount int               `json:"difference_count"`
	Differences     []diff.Difference `json:"differences"` // old is recorded, new is received
	// Ignored counts the differences left out by match.ignore_request_paths.
	Ignored int `json:"ignored,omitempty"`

	headline string // one sentence, without values
}

// Miss is one distinct request that had no recording. Repeats of the same
// request are counted, not listed again.
type Miss struct {
	Method     string     `json:"method"`
	Path       string     `json:"path"`
	Count      int        `json:"count"`
	Divergence Divergence `json:"divergence"`
}

// Summary is one line for the end-of-run report: the paths that differ, no
// values.
func (m Miss) Summary() string {
	d := m.Divergence
	var what string
	switch d.Reason {
	case ReasonRequestChanged:
		what = d.headline
		if d.DifferenceCount > 0 {
			var parts []string
			for _, x := range d.Differences[:min(len(d.Differences), compactDifferences)] {
				parts = append(parts, x.Summary())
			}
			what = strings.Join(parts, "; ") + more(d.DifferenceCount-len(parts)) +
				fmt.Sprintf(" (compared with seq %d)", d.NearestSeq)
		}
	case ReasonNoCandidate:
		what = "no recording for this method and path"
	default:
		what = d.headline
	}
	line := fmt.Sprintf("%s %s: %s", m.Method, m.Path, what)
	if m.Count > 1 {
		line += fmt.Sprintf(" (%d times)", m.Count)
	}
	return line
}

func more(n int) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("; and %d more", n)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// message is the text of the 404 body. SDKs put it in the exception they
// raise, so it has to explain the miss by itself.
func (d Divergence) message() string {
	msg := d.headline
	for i, x := range d.Differences[:min(len(d.Differences), compactDifferences)] {
		sep := "; "
		if i == 0 {
			sep = ": "
		}
		msg += sep + x.Describe("recorded", "received")
	}
	return msg + more(d.DifferenceCount-compactDifferences)
}

// compact keeps only the first differences, for the 404 body.
func (d Divergence) compact() Divergence {
	d.Differences = d.Differences[:min(len(d.Differences), compactDifferences)]
	return d
}

// explain finds the recording nearest to a request that did not match: the
// fewest differences, then the lowest seq.
func (h *Handler) explain(ctx context.Context, got diff.Request) (Divergence, error) {
	cands, err := h.db.FindCandidates(ctx, h.sessionID, got.Method, got.Path, len(got.Body), maxCandidates)
	if err != nil {
		return Divergence{}, err
	}
	d := Divergence{Candidates: cands.Total, Compared: len(cands.IDs), Differences: []diff.Difference{}}
	if len(cands.IDs) == 0 {
		d.Reason = ReasonNoCandidate
		d.headline = fmt.Sprintf("No recording for %s %s in session %d", got.Method, got.Path, h.sessionID)
		if cands.Incomplete > 0 {
			d.headline += " (" + plural(cands.Incomplete, "incomplete recording exists, which is", "incomplete recordings exist, which are") + " never used)"
		}
		return d, nil
	}

	var best []diff.Difference
	for _, id := range cands.IDs {
		seq, query, body, err := h.db.RecordedRequest(ctx, id)
		if err != nil {
			return Divergence{}, err
		}
		diffs, ignored := diff.Ignore(
			h.differ.Requests(diff.Request{Method: got.Method, Path: got.Path, Query: query, Body: body}, got),
			diff.PartBody, h.ignore)
		if d.NearestSeq == 0 || nearer(diffs, seq, best, d.NearestSeq) {
			best, d.NearestSeq, d.Ignored = diffs, seq, ignored
		}
	}
	for i := range best {
		// Query strings are never logged: they are where unlisted API keys
		// turn up. The parameter name is enough to find the change.
		if best[i].Part == diff.PartQuery {
			best[i].Old, best[i].New = "", ""
		}
	}

	d.Reason = ReasonRequestChanged
	d.Differences = append(d.Differences, best...)
	d.DifferenceCount = len(best)
	d.headline = fmt.Sprintf("No recording in session %d matches %s %s; the nearest of %s is seq %d, with %s",
		h.sessionID, got.Method, got.Path, plural(cands.Total, "candidate", "candidates"), d.NearestSeq,
		plural(len(best), "difference", "differences"))
	if d.Ignored > 0 {
		d.headline += fmt.Sprintf(" (%d ignored)", d.Ignored)
	}
	if d.Compared < d.Candidates {
		d.headline += fmt.Sprintf(" (compared only the %d of %d candidates closest in body length)", d.Compared, d.Candidates)
	}
	if len(best) == 0 {
		d.headline += "; was it recorded with other redact settings?"
	}
	return d, nil
}

// nearer reports whether a beats b. A body that could not be compared field
// by field is a single entry that says nothing, so it ranks after any list
// of fields.
func nearer(a []diff.Difference, seqA int, b []diff.Difference, seqB int) bool {
	whole := func(ds []diff.Difference) bool {
		return slices.ContainsFunc(ds, func(d diff.Difference) bool { return d.Part == diff.PartBody && d.Path == "" })
	}
	if wa, wb := whole(a), whole(b); wa != wb {
		return wb
	}
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return seqA < seqB
}

// remember adds a miss to the end-of-run summary.
func (h *Handler) remember(method, path, fp string, d Divergence) {
	key := fp
	if key == "" { // no fingerprint: one line per method, path and reason
		key = strings.Join([]string{d.Reason, method, path}, " ")
	}
	h.missMu.Lock()
	defer h.missMu.Unlock()
	if i, ok := h.missIndex[key]; ok {
		h.missList[i].Count++
		return
	}
	h.missIndex[key] = len(h.missList)
	h.missList = append(h.missList, Miss{Method: method, Path: path, Count: 1, Divergence: d})
}

// Misses returns each distinct request that missed, in the order first seen.
func (h *Handler) Misses() []Miss {
	h.missMu.Lock()
	defer h.missMu.Unlock()
	return slices.Clone(h.missList)
}
