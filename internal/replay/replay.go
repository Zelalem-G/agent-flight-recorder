// Package replay serves recorded responses in place of the real APIs.
//
// The Handler has no HTTP client, transport or upstream address: it can only
// read the database, so a replay can never reach the network (see
// construction_test.go). A request is matched on the same fingerprint the
// recorder stored; the Nth request with a given fingerprint gets the Nth
// recording with it, in seq order. Anything else is a miss: a 404 that SDKs
// do not retry, never a guess. A miss is explained by comparing it with the
// nearest recording (see divergence.go).
package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/diff"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/redact"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// HealthPath is answered by the handler itself, like in record mode.
const HealthPath = "/_afr/health"

// HeaderReplay is set on every replayed response: "hit" or "miss" (or
// "error" when a matched recording could not be read).
const HeaderReplay = "X-AFR-Replay"

// DefaultMaxBodyBytes matches the recording default (32 MiB).
const DefaultMaxBodyBytes = 32 << 20

// Options configures a Handler. The redaction lists and the request body
// limit must be the ones used when recording, or fingerprints will differ.
type Options struct {
	Logger *slog.Logger
	// SecretQueryParams extends the default list of query parameters whose
	// values are replaced before fingerprinting.
	SecretQueryParams []string
	// MaxRequestBodyBytes: a larger request body has no fingerprint and is
	// a miss. 0 means DefaultMaxBodyBytes.
	MaxRequestBodyBytes int64
	// Timing says how streamed bodies are paced. "" means TimingFast.
	Timing Timing
	// IgnoreRequestPaths are removed from request bodies, recorded and
	// received, before matching. The recording itself is not changed.
	IgnoreRequestPaths match.Paths
	// HideValues replaces the values in miss reports with their length and a
	// short hash, for logs that other people can read.
	HideValues bool
}

// Timing is how a streamed recording is written back.
type Timing string

const (
	// TimingFast writes the whole body at once.
	TimingFast Timing = "fast"
	// TimingOriginal writes each recorded chunk at its recorded offset from
	// the first byte, flushing after each, so the client sees the pacing it
	// saw live. The wait before the first byte is not reproduced.
	TimingOriginal Timing = "original"
)

// ParseTiming accepts exactly "fast" or "original".
func ParseTiming(s string) (Timing, error) {
	switch t := Timing(s); t {
	case TimingFast, TimingOriginal:
		return t, nil
	}
	return "", fmt.Errorf("invalid timing %q: use fast or original", s)
}

// Stats summarizes a replay run. Health checks are not counted.
type Stats struct {
	Requests int // requests answered, hits plus misses
	Hits     int
	Misses   int // includes matched recordings that could not be read
	Unused   int // replayable recordings never served
	Total    int // replayable recordings in the session
}

// Handler answers requests from one recorded session.
type Handler struct {
	logger    *slog.Logger
	db        *store.Store
	sessionID int64
	redactor  *redact.Redactor
	maxReq    int64
	timing    Timing
	ignore    match.Paths
	differ    diff.Options

	noChunksOnce sync.Once // logs the first streamed recording without chunk timing

	mu      sync.Mutex         // guards claimed
	index   map[string][]int64 // fingerprint -> interaction IDs in seq order; read-only after New
	claimed map[string]int     // fingerprint -> occurrences already handed out
	total   int

	missMu    sync.Mutex     // guards missIndex and missList
	missIndex map[string]int // fingerprint -> position in missList
	missList  []Miss         // distinct misses, in the order first seen

	requests, hits, misses atomic.Int64
	inflight               sync.WaitGroup
}

// New loads the session's replay index: fingerprints and interaction IDs
// only. Bodies are read from the store on each hit.
func New(ctx context.Context, db *store.Store, sessionID int64, opts Options) (*Handler, error) {
	timing := opts.Timing
	if timing == "" {
		timing = TimingFast
	}
	if _, err := ParseTiming(string(timing)); err != nil {
		return nil, err
	}
	h := &Handler{
		logger:    opts.Logger,
		db:        db,
		sessionID: sessionID,
		redactor:  redact.New(nil, opts.SecretQueryParams),
		maxReq:    opts.MaxRequestBodyBytes,
		timing:    timing,
		ignore:    opts.IgnoreRequestPaths,
		differ:    diff.Options{HideValues: opts.HideValues},
		claimed:   map[string]int{},
		missIndex: map[string]int{},
	}
	if h.logger == nil {
		h.logger = slog.Default()
	}
	if h.maxReq <= 0 {
		h.maxReq = DefaultMaxBodyBytes
	}
	var err error
	if h.index, err = h.loadIndex(ctx); err != nil {
		return nil, fmt.Errorf("load replay index: %w", err)
	}
	for _, ids := range h.index {
		h.total += len(ids)
	}
	return h, nil
}

// loadIndex maps each fingerprint to its recordings in seq order. The stored
// fingerprints identify the request exactly as it was sent; with an ignore
// list they are recomputed here from the stored requests, so changing the
// list never needs a new recording.
func (h *Handler) loadIndex(ctx context.Context) (map[string][]int64, error) {
	if len(h.ignore) == 0 {
		return h.db.ReplayIndex(ctx, h.sessionID)
	}
	idx := map[string][]int64{}
	err := h.db.EachReplayable(ctx, h.sessionID, func(ix *store.Interaction) error {
		fp := h.fingerprint(ix.Method, ix.Path, ix.Query, ix.RequestBody)
		idx[fp] = append(idx[fp], ix.ID)
		return nil
	})
	return idx, err
}

// fingerprint is the match key, without the ignored paths. With no ignore
// list it equals the stored fingerprint.
func (h *Handler) fingerprint(method, path, query string, body []byte) string {
	return match.Fingerprint(method, path, query, h.ignore.Strip(body))
}

// Interactions returns how many recordings this handler can serve.
func (h *Handler) Interactions() int { return h.total }

// Stats returns the counts so far.
func (h *Handler) Stats() Stats {
	hits := int(h.hits.Load())
	return Stats{
		Requests: int(h.requests.Load()),
		Hits:     hits,
		Misses:   int(h.misses.Load()),
		Unused:   h.total - hits,
		Total:    h.total,
	}
}

// MarkShutdown is part of the shutdown protocol shared with record mode.
// Replay writes nothing, so there is nothing to mark.
func (h *Handler) MarkShutdown() {}

// Wait blocks until every in-flight request has been answered, or ctx ends,
// so the summary counts every request.
func (h *Handler) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		h.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	h.inflight.Add(1)
	defer h.inflight.Done()
	start := time.Now()

	if req.URL.Path == HealthPath {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": "ok", "mode": "replay", "session": h.sessionID, "interactions": h.total,
		})
		return
	}
	h.requests.Add(1)
	path := req.URL.EscapedPath()

	body, oversized, err := h.readBody(req)
	switch {
	case err != nil:
		h.miss(w, req, http.StatusBadRequest, "afr_bad_request", "", Divergence{Reason: ReasonUnreadableBody,
			headline: fmt.Sprintf("could not read the request body for %s %s", req.Method, path)})
		return
	case oversized:
		h.miss(w, req, http.StatusNotFound, "afr_replay_miss", "", Divergence{Reason: ReasonBodyOverLimit,
			headline: fmt.Sprintf("no recorded response for %s %s: the request body is larger than %d bytes, so it has no fingerprint and cannot match",
				req.Method, path, h.maxReq)})
		return
	}

	// Exactly the recorder's computation: secrets replaced, then canonical query.
	query := match.CanonicalQuery(h.redactor.Query(req.URL.RawQuery))
	fp := h.fingerprint(req.Method, path, query, body)

	id, used, ok := h.claim(fp)
	if !ok {
		h.miss(w, req, http.StatusNotFound, "afr_replay_miss", fp,
			h.divergence(req, diff.Request{Method: req.Method, Path: path, Query: query, Body: body}, used))
		return
	}

	ix, err := h.db.InteractionByID(req.Context(), id)
	if err == nil && (!ix.Complete || h.fingerprint(ix.Method, ix.Path, ix.Query, ix.RequestBody) != fp) {
		err = fmt.Errorf("interaction %d is no longer a complete recording with this fingerprint", id)
	}
	paced := err == nil && h.timing == TimingOriginal && ix.Streamed
	if paced {
		if ix.Chunks, err = h.db.Chunks(req.Context(), ix.ID); err == nil {
			err = store.ValidateChunks(ix.Chunks, len(ix.ResponseBody))
		}
	}
	if err != nil {
		// Never a 5xx: an SDK would retry and claim the next occurrence.
		h.misses.Add(1)
		h.logger.Error("replay read failed", "method", req.Method, "path", path, "fingerprint", fp, "error", err)
		w.Header().Set(HeaderReplay, "error")
		writeJSON(w, http.StatusNotFound, errorBody("afr_replay_error",
			fmt.Sprintf("the recording for %s %s could not be read from the database", req.Method, path)))
		return
	}

	h.hits.Add(1)
	if paced && len(ix.Chunks) == 0 {
		h.noChunksOnce.Do(func() {
			h.logger.Info("streamed recording has no chunk timing (recorded before schema v3): replayed as one chunk at offset 0; logged once",
				"seq", ix.Seq)
		})
	}
	writeHead(w, ix)
	completed := true
	if paced && len(ix.Chunks) > 0 {
		completed = writePaced(req.Context(), w, ix)
	} else {
		_, _ = w.Write(ix.ResponseBody)
		if ix.Streamed {
			_ = http.NewResponseController(w).Flush()
		}
	}
	attrs := []any{"method", req.Method, "path", path, "status", ix.Status,
		"seq", ix.Seq, "result", "hit", "duration", time.Since(start).Round(time.Millisecond)}
	if !completed {
		h.logger.Warn("replay cut short: the client went away", attrs...)
		return
	}
	h.logger.Info("replayed", attrs...)
}

// writePaced writes each chunk at its recorded offset from the first one,
// flushing after each. It stops, returning false, as soon as the client is
// gone: it never sleeps through the remaining chunks.
func writePaced(ctx context.Context, w http.ResponseWriter, ix *store.Interaction) bool {
	rc := http.NewResponseController(w)
	begin := time.Now()
	for _, c := range ix.Chunks {
		if wait := time.Until(begin.Add(time.Duration(c.OffsetMs) * time.Millisecond)); wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				t.Stop()
				return false
			case <-t.C:
			}
		}
		if ctx.Err() != nil {
			return false
		}
		if _, err := w.Write(ix.ResponseBody[c.ByteOffset : c.ByteOffset+c.ByteLen]); err != nil {
			return false
		}
		if err := rc.Flush(); err != nil {
			return false
		}
	}
	return true
}

// claim hands out the next unused recording for fp. used is how many
// recordings exist for fp when none is left.
func (h *Handler) claim(fp string) (id int64, used int, ok bool) {
	ids := h.index[fp]
	h.mu.Lock()
	defer h.mu.Unlock()
	n := h.claimed[fp]
	if n >= len(ids) {
		return 0, len(ids), false
	}
	h.claimed[fp] = n + 1
	return ids[n], 0, true
}

// readBody reads the body up to the limit plus one byte, like the recorder.
func (h *Handler) readBody(req *http.Request) (body []byte, oversized bool, err error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, false, nil
	}
	b, err := io.ReadAll(io.LimitReader(req.Body, h.maxReq+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(b)) > h.maxReq {
		return nil, true, nil
	}
	return b, false, nil
}

// divergence explains why a request had no recording left. used is how many
// recordings match it exactly.
func (h *Handler) divergence(req *http.Request, got diff.Request, used int) Divergence {
	if used > 0 {
		return Divergence{Reason: ReasonUsedUp, Candidates: used,
			headline: fmt.Sprintf("no recorded response left in session %d for %s %s: %s with this method, path, query string and body already served",
				h.sessionID, got.Method, got.Path, plural(used, "recording", "recordings"))}
	}
	// The report is for the log and the summary too, so it is finished even
	// if the client has gone.
	d, err := h.explain(context.WithoutCancel(req.Context()), got)
	if err != nil {
		h.logger.Error("could not compare the miss with the recordings", "method", got.Method, "path", got.Path, "error", err)
		return Divergence{Reason: ReasonNotCompared,
			headline: fmt.Sprintf("no recorded response in session %d for %s %s; the recordings could not be read to find out what changed",
				h.sessionID, got.Method, got.Path)}
	}
	return d
}

// miss answers a request that has no recording, with a compact report in the
// body and the full one in the log. The report shows the request body fields
// that differ (that is its purpose), but never query values or headers.
func (h *Handler) miss(w http.ResponseWriter, req *http.Request, status int, typ, fp string, d Divergence) {
	if d.Differences == nil {
		d.Differences = []diff.Difference{} // [] in JSON, not null
	}
	n := h.misses.Add(1)
	path := req.URL.EscapedPath()
	h.remember(req.Method, path, fp, d)

	h.logger.Warn("replay miss", "miss", n, "method", req.Method, "path", path, "fingerprint", fp,
		"reason", d.Reason, "candidates", d.Candidates, "nearest_seq", d.NearestSeq,
		"differences", d.DifferenceCount, "ignored", d.Ignored, "detail", d.headline)
	for _, x := range d.Differences {
		h.logger.Warn("replay difference", "miss", n, "nearest_seq", d.NearestSeq,
			"where", x.Label(), "kind", x.Kind, "recorded", x.Old, "received", x.New)
	}

	w.Header().Set(HeaderReplay, "miss")
	type missError struct {
		Type       string     `json:"type"`
		Message    string     `json:"message"`
		Divergence Divergence `json:"divergence"`
	}
	writeJSON(w, status, map[string]missError{"error": {typ, d.message(), d.compact()}})
}

// hopByHop headers describe one connection, not the response, and are
// never replayed (RFC 9110 section 7.6.1).
var hopByHop = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// writeHead sends the recorded status and headers.
func writeHead(w http.ResponseWriter, ix *store.Interaction) {
	hdr := w.Header()
	for k, vs := range ix.ResponseHeaders {
		hdr[k] = append([]string(nil), vs...)
	}
	for _, v := range hdr.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				hdr.Del(name)
			}
		}
	}
	for _, k := range hopByHop {
		hdr.Del(k)
	}
	// The stored body is sent as is, so its length is recomputed by net/http.
	hdr.Del("Content-Length")
	// Go's transport decodes gzip (and only gzip) while recording, so a body
	// recorded with Content-Encoding: gzip is stored decoded. Any other
	// encoding was stored still encoded, and its header must stay.
	if ce := hdr.Values("Content-Encoding"); len(ce) == 1 && strings.EqualFold(strings.TrimSpace(ce[0]), "gzip") {
		hdr.Del("Content-Encoding")
	}
	hdr.Set(HeaderReplay, "hit")

	w.WriteHeader(ix.Status)
}

func errorBody(typ, msg string) map[string]any {
	return map[string]any{"error": map[string]string{"type": typ, "message": msg}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // keep <, > and & readable in divergence reports
	_ = enc.Encode(v)
}
