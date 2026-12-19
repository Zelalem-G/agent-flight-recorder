// Package proxy implements the AFR reverse proxy that sits between an agent
// and the upstream APIs it calls.
package proxy

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/agent-flight-recorder/afr/internal/config"
)

// HealthPath is answered by the proxy itself and never forwarded.
const HealthPath = "/_afr/health"

// Proxy routes requests to upstreams by longest matching path prefix.
type Proxy struct {
	routes []*route // sorted by prefix length, longest first
	logger *slog.Logger
}

type route struct {
	config.Route
	target *url.URL
	rp     *httputil.ReverseProxy
}

// New builds a proxy for the given routes. Routes are expected to have been
// validated by config.Validate; New re-checks the upstream URLs.
func New(routes []config.Route, logger *slog.Logger) (*Proxy, error) {
	if logger == nil {
		logger = slog.Default()
	}
	p := &Proxy{logger: logger}
	for _, cr := range routes {
		target, err := url.Parse(cr.Upstream)
		if err != nil {
			return nil, fmt.Errorf("route %q: %w", cr.Name, err)
		}
		cr.Prefix = config.NormalizePrefix(cr.Prefix)
		r := &route{Route: cr, target: target}
		r.rp = &httputil.ReverseProxy{
			Rewrite: r.rewrite,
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

// rewrite strips the route prefix and points the request at the upstream.
// Using Rewrite (rather than Director) means hop-by-hop and X-Forwarded-*
// headers from the client are dropped, and the Host header is set to the
// upstream host, which hosted APIs require.
func (r *route) rewrite(pr *httputil.ProxyRequest) {
	pr.Out.URL.Path = stripPrefix(pr.In.URL.Path, r.Prefix)
	pr.Out.URL.RawPath = ""
	pr.SetURL(r.target)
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

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()

	if req.URL.Path == HealthPath {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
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
	r.rp.ServeHTTP(sw, req)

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

// statusWriter records the status code and byte count for logging. It keeps
// streaming working: Flush passes through, and Unwrap lets
// http.ResponseController reach the underlying writer.
type statusWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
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
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
