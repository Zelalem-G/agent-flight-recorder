// Package proxy implements the AFR reverse proxy that sits between an agent
// and the upstream APIs it calls.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Zelalem-G/agent-flight-recorder/internal/config"
	"github.com/Zelalem-G/agent-flight-recorder/internal/match"
	"github.com/Zelalem-G/agent-flight-recorder/internal/redact"
	"github.com/Zelalem-G/agent-flight-recorder/internal/store"
)

// HealthPath is answered by the proxy itself and never forwarded.
const HealthPath = "/_afr/health"

// Redacted replaces secret values in recordings.
const Redacted = redact.Placeholder

// Recorder saves completed interactions. *store.SessionRecorder implements it.
type Recorder interface {
	Record(ctx context.Context, ix *store.Interaction) error
}

// Options configures a Proxy.
type Options struct {
	Logger *slog.Logger
	// Recorder, if set, receives every proxied interaction. Nil means pure
	// pass-through.
	Recorder Recorder

	// SecretHeaders and SecretQueryParams extend the default redaction lists.
	SecretHeaders     []string
	SecretQueryParams []string

	// Maximum bytes of each body kept in a recording; 0 means
	// DefaultMaxBodyBytes. Larger bodies are still forwarded in full.
	MaxRequestBodyBytes  int64
	MaxResponseBodyBytes int64
}

// DefaultMaxBodyBytes is the default recording limit for each body (32 MiB).
const DefaultMaxBodyBytes = 32 << 20

// Reasons an interaction is stored with Complete == false.
const (
	ReasonUpstreamDisconnected = "upstream_disconnected" // upstream broke off mid-response
	ReasonClientDisconnected   = "client_disconnected"   // the agent went away mid-exchange
	ReasonShutdown             = "shutdown"              // afr was stopping and cut the exchange off
	ReasonUpstreamError        = "upstream_error"        // no response from upstream (afr sent a 502)
	ReasonTruncated            = "truncated"             // a body exceeded the recording size limit
)

// Proxy routes requests to upstreams by longest matching path prefix.
type Proxy struct {
	routes   []*route // sorted by prefix length, longest first
	logger   *slog.Logger
	recorder Recorder
	redactor *redact.Redactor
	maxReq   int64
	maxResp  int64

	seq          atomic.Int64
	shuttingDown atomic.Bool
	inflight     sync.WaitGroup // ServeHTTP calls still running
}

type route struct {
	config.Route
	target *url.URL
	rp     *httputil.ReverseProxy
}

// New builds a proxy for the given routes. Routes are expected to have been
// validated by config.Validate; New re-checks the upstream URLs.
func New(routes []config.Route, opts Options) (*Proxy, error) {
	p := &Proxy{
		logger:   opts.Logger,
		recorder: opts.Recorder,
		redactor: redact.New(opts.SecretHeaders, opts.SecretQueryParams),
		maxReq:   opts.MaxRequestBodyBytes,
		maxResp:  opts.MaxResponseBodyBytes,
	}
	if p.logger == nil {
		p.logger = slog.Default()
	}
	if p.maxReq <= 0 {
		p.maxReq = DefaultMaxBodyBytes
	}
	if p.maxResp <= 0 {
		p.maxResp = DefaultMaxBodyBytes
	}
	for _, cr := range routes {
		target, err := url.Parse(cr.Upstream)
		if err != nil {
			return nil, fmt.Errorf("route %q: invalid upstream URL", cr.Name)
		}
		cr.Prefix = config.NormalizePrefix(cr.Prefix)
		r := &route{Route: cr, target: target}
		r.rp = &httputil.ReverseProxy{
			Rewrite: p.rewriter(r),
			// Flush every write immediately so streamed (SSE) responses reach
			// the agent chunk by chunk instead of being buffered.
			FlushInterval: -1,
			ErrorHandler:  p.upstreamError(r),
			// Without this, errors such as an upstream breaking off mid-body
			// go to the standard logger, bypassing p.logger.
			ErrorLog: slog.NewLogLogger(p.logger.With("route", r.Name).Handler(), slog.LevelError),
		}
		p.routes = append(p.routes, r)
	}
	sort.SliceStable(p.routes, func(i, j int) bool {
		return len(p.routes[i].Prefix) > len(p.routes[j].Prefix)
	})
	return p, nil
}

// rewriter strips the route prefix and points the request at the upstream.
// Using Rewrite (rather than Director) means hop-by-hop and X-Forwarded-*
// headers from the client are dropped, and the Host header is set to the
// upstream host, which hosted APIs require.
func (p *Proxy) rewriter(r *route) func(*httputil.ProxyRequest) {
	return func(pr *httputil.ProxyRequest) {
		// Keep the escaped form: /files/x%2Fy must not become /files/x/y.
		pr.Out.URL.Path, pr.Out.URL.RawPath = stripPrefix(pr.In.URL, r.Prefix)
		pr.SetURL(r.target)

		if ex := exchangeFrom(pr.In.Context()); ex != nil {
			ex.upstreamURL = pr.Out.URL.String()
			// Let Go's transport negotiate and transparently decode gzip, so
			// recorded bodies are plain text rather than compressed bytes.
			pr.Out.Header.Del("Accept-Encoding")
		}
	}
}

// match returns the route for path, or nil. A prefix matches only on a path
// segment boundary: "/openai" matches "/openai" and "/openai/v1", not "/openaix".
func (p *Proxy) match(path string) *route {
	for _, r := range p.routes {
		if path == r.Prefix || strings.HasPrefix(path, r.Prefix+"/") {
			return r
		}
	}
	return nil
}

// stripPrefix removes the route prefix from u's path and returns the
// remainder as a decoded path and its escaped form (for url.URL.Path and
// RawPath). The prefix is cut from the escaped path segment by segment, so
// escapes such as %2F after the prefix survive. If the prefix itself was
// sent in an unusual escaped form, it falls back to the decoded path.
func stripPrefix(u *url.URL, prefix string) (path, rawPath string) {
	escaped := u.EscapedPath()
	segments := strings.Count(prefix, "/")
	cut := len(escaped)
	for i, seen := 0, 0; i < len(escaped); i++ {
		if escaped[i] == '/' {
			if seen == segments {
				cut = i
				break
			}
			seen++
		}
	}
	if head, err := url.PathUnescape(escaped[:cut]); err == nil && head == prefix {
		rest := escaped[cut:]
		if rest == "" {
			rest = "/"
		}
		if dec, err := url.PathUnescape(rest); err == nil {
			return dec, rest
		}
	}
	rest := strings.TrimPrefix(u.Path, prefix)
	if rest == "" {
		rest = "/"
	}
	return rest, ""
}

// exchange carries per-request recording state from ServeHTTP into the
// ReverseProxy callbacks.
type exchange struct {
	upstreamURL string
	err         error
}

type exchangeKey struct{}

func exchangeFrom(ctx context.Context) *exchange {
	ex, _ := ctx.Value(exchangeKey{}).(*exchange)
	return ex
}

// MarkShutdown tells the proxy that afr is about to cut off the connections
// of requests still running, so they are recorded with reason "shutdown"
// rather than "client_disconnected".
func (p *Proxy) MarkShutdown() { p.shuttingDown.Store(true) }

// Wait blocks until every in-flight request has finished, including its
// recording, or until ctx ends.
func (p *Proxy) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		p.inflight.Wait()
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
func (p *Proxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	p.inflight.Add(1)
	defer p.inflight.Done() // registered first, so it runs after recording
	start := time.Now()

	if req.URL.Path == HealthPath {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "recording": p.recorder != nil})
		return
	}

	r := p.match(req.URL.Path)
	if r == nil {
		p.logger.Warn("no route", "method", req.Method, "path", req.URL.Path)
		writeJSON(w, http.StatusNotFound, errorBody("afr_no_route",
			fmt.Sprintf("no route configured for path %q", req.URL.Path)))
		return
	}

	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	if p.recorder == nil {
		defer p.logDone(r, req, sw, start, 0, nil)
		r.rp.ServeHTTP(sw, req)
		return
	}

	// Recording.
	seq := p.seq.Add(1)
	reqHeaders := req.Header.Clone() // before the proxy rewrites anything
	reqBody, reqTruncated, err := p.captureRequestBody(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("afr_bad_request", "could not read request body: "+err.Error()))
		return
	}

	ex := &exchange{}
	req = req.WithContext(context.WithValue(req.Context(), exchangeKey{}, ex))
	sw.capture = &bytes.Buffer{}
	sw.captureLimit = p.maxResp
	sw.start = start

	// Record in a deferred call so it also runs when ReverseProxy aborts the
	// exchange by panicking with http.ErrAbortHandler (the upstream or the
	// client disconnected mid-response). It runs exactly once, records what
	// was captured as incomplete, then re-panics so net/http still drops the
	// connection and the client sees the failure.
	defer func() {
		v := recover()
		reasons := p.incompleteReasons(req, sw, ex, v, reqTruncated)
		recorded := p.record(r, req, sw, ex, seq, start, reqHeaders, reqBody, reqTruncated, reasons)
		p.logDone(r, req, sw, start, seq, &recorded)
		if v != nil {
			panic(v)
		}
	}()
	r.rp.ServeHTTP(sw, req)
}

// captureRequestBody reads up to the limit plus one byte. A body within the
// limit is buffered and replayed to the upstream. A larger one is forwarded
// as the bytes already read followed by the rest of the stream, so it is
// never held in memory whole; only the first limit bytes are recorded.
func (p *Proxy) captureRequestBody(req *http.Request) (captured []byte, truncated bool, err error) {
	if req.Body == nil || req.Body == http.NoBody {
		return nil, false, nil
	}
	buf, err := io.ReadAll(io.LimitReader(req.Body, p.maxReq+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(buf)) <= p.maxReq {
		req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(buf))
		return buf, false, nil
	}
	orig := req.Body
	req.Body = readCloser{Reader: io.MultiReader(bytes.NewReader(buf), orig), Closer: orig}
	return buf[:p.maxReq], true, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

// incompleteReasons explains why an exchange is incomplete; nil means complete.
func (p *Proxy) incompleteReasons(req *http.Request, sw *statusWriter, ex *exchange, panicked any, reqTruncated bool) []string {
	var reasons []string
	clientGone := req.Context().Err() != nil || sw.writeErr != nil
	cut := ""
	switch {
	case clientGone && p.shuttingDown.Load():
		cut = ReasonShutdown
	case clientGone:
		cut = ReasonClientDisconnected
	}
	switch {
	case panicked != nil && cut != "":
		reasons = append(reasons, cut)
	case panicked == http.ErrAbortHandler:
		reasons = append(reasons, ReasonUpstreamDisconnected)
	case panicked != nil:
		reasons = append(reasons, fmt.Sprintf("panic: %v", panicked))
	case ex.err != nil && cut != "":
		reasons = append(reasons, cut)
	case ex.err != nil:
		reasons = append(reasons, ReasonUpstreamError)
	}
	if reqTruncated || sw.truncated {
		reasons = append(reasons, ReasonTruncated)
	}
	return reasons
}

// record builds the interaction and saves it, reporting whether it was saved.
func (p *Proxy) record(r *route, req *http.Request, sw *statusWriter, ex *exchange, seq int64,
	start time.Time, reqHeaders http.Header, reqBody []byte, reqTruncated bool, reasons []string) bool {

	// Secrets are replaced before the query is stored or hashed.
	query := match.CanonicalQuery(p.redactor.Query(req.URL.RawQuery))
	upstreamURL := ex.upstreamURL
	if u, err := url.Parse(upstreamURL); err == nil {
		u.RawQuery = query
		upstreamURL = u.String()
	}
	path := req.URL.EscapedPath()

	ix := &store.Interaction{
		Seq:              int(seq),
		Route:            r.Name,
		Method:           req.Method,
		Path:             path,
		Query:            query,
		UpstreamURL:      upstreamURL,
		RequestHeaders:   p.redactor.Headers(reqHeaders),
		RequestBody:      reqBody,
		Status:           sw.status,
		ResponseHeaders:  p.redactor.Headers(sw.Header().Clone()),
		ResponseBody:     sw.capture.Bytes(),
		Streamed:         isEventStream(sw.Header()),
		TTFBMs:           sw.ttfbMs(),
		Chunks:           sw.chunks,
		Complete:         len(reasons) == 0,
		IncompleteReason: strings.Join(reasons, ","),
		StartedAt:        start,
		Duration:         time.Since(start),
	}
	// A truncated body has no valid hash; replay must never match on "".
	if !reqTruncated {
		ix.BodyHash = match.BodyHash(reqBody)
		ix.Fingerprint = match.Fingerprint(req.Method, path, query, reqBody)
	}
	if ex.err != nil {
		ix.Error = ex.err.Error()
	}

	// Use a fresh context: a client that disconnected mid-stream must still
	// get its partial exchange recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 10*time.Second)
	defer cancel()
	if err := p.recorder.Record(ctx, ix); err != nil {
		p.logger.Error("record failed", "route", r.Name, "seq", seq, "error", err)
		return false
	}
	return true
}

// logDone logs one line per proxied request. It never logs bodies, query
// strings, headers or credentials. seq and recorded are only set when recording.
func (p *Proxy) logDone(r *route, req *http.Request, sw *statusWriter, start time.Time, seq int64, recorded *bool) {
	attrs := []any{
		"route", r.Name,
		"method", req.Method,
		"path", req.URL.Path,
		"status", sw.status,
		"bytes", sw.bytes,
		"duration", time.Since(start).Round(time.Millisecond),
	}
	if recorded != nil {
		attrs = append(attrs, "seq", seq, "recorded", *recorded)
	}
	p.logger.Info("proxied", attrs...)
}

func (p *Proxy) upstreamError(r *route) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, req *http.Request, err error) {
		if ex := exchangeFrom(req.Context()); ex != nil {
			ex.err = err
		}
		p.logger.Error("upstream error", "route", r.Name, "upstream", r.Upstream, "error", err)
		writeJSON(w, http.StatusBadGateway, errorBody("afr_upstream_error",
			fmt.Sprintf("upstream %q failed: %v", r.Name, err)))
	}
}

func errorBody(code, msg string) map[string]any {
	return map[string]any{"error": map[string]string{"type": code, "message": msg}}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func isEventStream(h http.Header) bool {
	return strings.HasPrefix(h.Get("Content-Type"), "text/event-stream")
}

// statusWriter records the final status code and byte count for logging
// and, when capture is set, a copy of the response body up to captureLimit
// bytes, the time of its first byte and, for an event stream, one chunk per
// Write. It keeps streaming working: Flush passes through, and Unwrap lets
// http.ResponseController reach the underlying writer.
type statusWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
	writeErr    error // first error writing to the client

	capture      *bytes.Buffer
	captureLimit int64
	truncated    bool // the body went past captureLimit

	start     time.Time // when the request started
	firstByte time.Time // zero until the first body byte is written
	streaming bool      // decided at the first byte: Content-Type is text/event-stream
	chunks    []store.Chunk
}

// ttfbMs is the time from the request starting to the first body byte, or -1
// if no body was written.
func (w *statusWriter) ttfbMs() int64 {
	if w.firstByte.IsZero() {
		return -1
	}
	return w.firstByte.Sub(w.start).Milliseconds()
}

func (w *statusWriter) WriteHeader(code int) {
	// 1xx informational responses (100 Continue, 103 Early Hints) come
	// before the real response: forward them, but they are not the status.
	// 101 Switching Protocols is the exception: it is final.
	informational := code >= 100 && code <= 199 && code != http.StatusSwitchingProtocols
	if !w.wroteHeader && !informational {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	if w.capture != nil && !w.truncated && n > 0 {
		now := time.Now()
		if w.firstByte.IsZero() {
			w.firstByte = now
			w.streaming = isEventStream(w.Header())
		}
		// One chunk per write the upstream made (as ReverseProxy relays it),
		// covering only the captured bytes, so chunks always tile the
		// recorded body. Capture, and so chunking, stops at the size limit.
		kept := int64(n)
		if room := w.captureLimit - int64(w.capture.Len()); kept > room {
			kept = room
			w.truncated = true
		}
		if w.streaming && kept > 0 {
			w.chunks = append(w.chunks, store.Chunk{
				OffsetMs:   now.Sub(w.firstByte).Milliseconds(),
				ByteOffset: int64(w.capture.Len()),
				ByteLen:    kept,
			})
		}
		w.capture.Write(b[:kept])
	}
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
