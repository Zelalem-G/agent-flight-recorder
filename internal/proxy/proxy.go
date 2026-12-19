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
	"sync/atomic"
	"time"

	"github.com/agent-flight-recorder/afr/internal/config"
	"github.com/agent-flight-recorder/afr/internal/match"
	"github.com/agent-flight-recorder/afr/internal/store"
)

// HealthPath is answered by the proxy itself and never forwarded.
const HealthPath = "/_afr/health"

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
}

// Proxy routes requests to upstreams by longest matching path prefix.
type Proxy struct {
	routes   []*route // sorted by prefix length, longest first
	logger   *slog.Logger
	recorder Recorder
	seq      atomic.Int64
}

type route struct {
	config.Route
	target *url.URL
	rp     *httputil.ReverseProxy
}

// New builds a proxy for the given routes. Routes are expected to have been
// validated by config.Validate; New re-checks the upstream URLs.
func New(routes []config.Route, opts Options) (*Proxy, error) {
	p := &Proxy{logger: opts.Logger, recorder: opts.Recorder}
	if p.logger == nil {
		p.logger = slog.Default()
	}
	for _, cr := range routes {
		target, err := url.Parse(cr.Upstream)
		if err != nil {
			return nil, fmt.Errorf("route %q: %w", cr.Name, err)
		}
		cr.Prefix = config.NormalizePrefix(cr.Prefix)
		r := &route{Route: cr, target: target}
		r.rp = &httputil.ReverseProxy{
			Rewrite: p.rewriter(r),
			// Flush every write immediately so streamed (SSE) responses reach
			// the agent chunk by chunk instead of being buffered.
			FlushInterval: -1,
			ErrorHandler:  p.upstreamError(r),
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
		pr.Out.URL.Path = stripPrefix(pr.In.URL.Path, r.Prefix)
		pr.Out.URL.RawPath = ""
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

func stripPrefix(path, prefix string) string {
	rest := strings.TrimPrefix(path, prefix)
	if rest == "" {
		return "/"
	}
	return rest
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

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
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
		r.rp.ServeHTTP(sw, req)
		p.logDone(r, req, sw, start)
		return
	}

	// Recording: buffer the request body so it can be both stored and sent.
	seq := p.seq.Add(1)
	reqBody, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody("afr_bad_request", "could not read request body: "+err.Error()))
		return
	}
	req.Body = io.NopCloser(bytes.NewReader(reqBody))
	reqHeaders := req.Header.Clone() // before the proxy rewrites anything

	ex := &exchange{}
	req = req.WithContext(context.WithValue(req.Context(), exchangeKey{}, ex))
	sw.capture = &bytes.Buffer{}

	r.rp.ServeHTTP(sw, req)
	p.logDone(r, req, sw, start)

	ix := &store.Interaction{
		Seq:             int(seq),
		Route:           r.Name,
		Method:          req.Method,
		Path:            req.URL.Path,
		Query:           redactQuery(req.URL.Query()),
		UpstreamURL:     ex.upstreamURL,
		RequestHeaders:  redactHeaders(reqHeaders),
		RequestBody:     reqBody,
		BodyHash:        match.BodyHash(reqBody),
		Status:          sw.status,
		ResponseHeaders: redactHeaders(sw.Header().Clone()),
		ResponseBody:    sw.capture.Bytes(),
		Streamed:        strings.HasPrefix(sw.Header().Get("Content-Type"), "text/event-stream"),
		StartedAt:       start,
		Duration:        time.Since(start),
	}
	if ex.err != nil {
		ix.Error = ex.err.Error()
	}
	if u, err := url.Parse(ix.UpstreamURL); err == nil && u.RawQuery != "" {
		u.RawQuery = ix.Query
		ix.UpstreamURL = u.String()
	}

	// The client already has its response; use a fresh context so a client
	// that disconnected mid-stream still gets its partial exchange recorded.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(req.Context()), 10*time.Second)
	defer cancel()
	if err := p.recorder.Record(ctx, ix); err != nil {
		p.logger.Error("record failed", "route", r.Name, "seq", seq, "error", err)
	}
}

func (p *Proxy) logDone(r *route, req *http.Request, sw *statusWriter, start time.Time) {
	p.logger.Info("proxied",
		"route", r.Name,
		"method", req.Method,
		"path", req.URL.Path,
		"status", sw.status,
		"bytes", sw.bytes,
		"duration", time.Since(start).Round(time.Millisecond),
	)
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

// statusWriter records the status code and byte count for logging and, when
// capture is set, a copy of the response body. It keeps streaming working:
// Flush passes through, and Unwrap lets http.ResponseController reach the
// underlying writer.
type statusWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
	capture     *bytes.Buffer
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	if w.capture != nil {
		w.capture.Write(b[:n])
	}
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
