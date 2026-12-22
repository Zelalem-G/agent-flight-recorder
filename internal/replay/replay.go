// Package replay serves recorded responses in place of the real APIs.
//
// The Handler has no HTTP client, transport or upstream address: it can only
// read the database, so a replay can never reach the network (see
// construction_test.go). A request is matched on the same fingerprint the
// recorder stored; the Nth request with a given fingerprint gets the Nth
// recording with it, in seq order. Anything else is a miss: a 404 that SDKs
// do not retry, never a guess.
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

	"github.com/agent-flight-recorder/afr/internal/match"
	"github.com/agent-flight-recorder/afr/internal/redact"
	"github.com/agent-flight-recorder/afr/internal/store"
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

	mu      sync.Mutex         // guards claimed
	index   map[string][]int64 // fingerprint -> interaction IDs in seq order; read-only after New
	claimed map[string]int     // fingerprint -> occurrences already handed out
	total   int

	requests, hits, misses atomic.Int64
	inflight               sync.WaitGroup
}

// New loads the session's replay index: fingerprints and interaction IDs
// only. Bodies are read from the store on each hit.
func New(ctx context.Context, db *store.Store, sessionID int64, opts Options) (*Handler, error) {
	idx, err := db.ReplayIndex(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("load replay index: %w", err)
	}
	h := &Handler{
		logger:    opts.Logger,
		db:        db,
		sessionID: sessionID,
		redactor:  redact.New(nil, opts.SecretQueryParams),
		maxReq:    opts.MaxRequestBodyBytes,
		index:     idx,
		claimed:   map[string]int{},
	}
	if h.logger == nil {
		h.logger = slog.Default()
	}
	if h.maxReq <= 0 {
		h.maxReq = DefaultMaxBodyBytes
	}
	for _, ids := range idx {
		h.total += len(ids)
	}
	return h, nil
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
		h.miss(w, req, http.StatusBadRequest, "afr_bad_request", "", "unreadable_body",
			fmt.Sprintf("could not read the request body for %s %s", req.Method, path))
		return
	case oversized:
		h.miss(w, req, http.StatusNotFound, "afr_replay_miss", "", "body_over_limit",
			fmt.Sprintf("no recorded response for %s %s: the request body is larger than %d bytes, so it has no fingerprint and cannot match",
				req.Method, path, h.maxReq))
		return
	}

	// Exactly the recorder's computation: secrets replaced, then canonical query.
	query := match.CanonicalQuery(h.redactor.Query(req.URL.RawQuery))
	fp := match.Fingerprint(req.Method, path, query, body)

	id, used, ok := h.claim(fp)
	if !ok {
		msg := fmt.Sprintf("no recorded response in session %d for %s %s: no recording matched this method, path, query string and body",
			h.sessionID, req.Method, path)
		reason := "no_match"
		if used > 0 {
			msg = fmt.Sprintf("no recorded response left in session %d for %s %s: all %d recording(s) with this method, path, query string and body were already served",
				h.sessionID, req.Method, path, used)
			reason = "occurrences_used_up"
		}
		h.miss(w, req, http.StatusNotFound, "afr_replay_miss", fp, reason, msg)
		return
	}

	ix, err := h.db.InteractionByID(req.Context(), id)
	if err == nil && (!ix.Complete || ix.Fingerprint != fp) {
		err = fmt.Errorf("interaction %d is no longer a complete recording with this fingerprint", id)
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
	writeRecorded(w, ix)
	h.logger.Info("replayed", "method", req.Method, "path", path, "status", ix.Status,
		"seq", ix.Seq, "result", "hit", "duration", time.Since(start).Round(time.Millisecond))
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

// miss answers a request that has no recording. It logs the fingerprint,
// method and path only: never bodies, query strings or headers.
func (h *Handler) miss(w http.ResponseWriter, req *http.Request, status int, typ, fp, reason, msg string) {
	h.misses.Add(1)
	h.logger.Warn("replay miss", "method", req.Method, "path", req.URL.EscapedPath(),
		"fingerprint", fp, "reason", reason)
	w.Header().Set(HeaderReplay, "miss")
	writeJSON(w, status, errorBody(typ, msg))
}

// hopByHop headers describe one connection, not the response, and are
// never replayed (RFC 9110 section 7.6.1).
var hopByHop = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// writeRecorded sends the recorded status, headers and body.
func writeRecorded(w http.ResponseWriter, ix *store.Interaction) {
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
	_, _ = w.Write(ix.ResponseBody)
	if ix.Streamed {
		// Written in one piece; chunk timing is milestone C4.
		_ = http.NewResponseController(w).Flush()
	}
}

func errorBody(typ, msg string) map[string]any {
	return map[string]any{"error": map[string]string{"type": typ, "message": msg}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
