// Package redact removes secrets (API keys, tokens, cookies) from recorded
// headers and query strings before anything is written to disk or hashed.
package redact

import (
	"net/http"
	"net/url"
	"strings"
)

// Placeholder replaces secret values.
const Placeholder = "[REDACTED]"

// DefaultHeaders are always treated as secret.
var DefaultHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"Set-Cookie",
	"X-Api-Key",      // Anthropic
	"Api-Key",        // Azure OpenAI
	"X-Goog-Api-Key", // Google
}

// DefaultQueryParams are API-key query parameters that are always treated as
// secret. Matching is case-insensitive.
var DefaultQueryParams = []string{
	"key", // Gemini
	"api_key",
	"apikey",
	"access_token",
	"token",
	"appid", // OpenWeatherMap
}

// Redactor knows which headers and query parameters are secret.
type Redactor struct {
	headers map[string]bool // canonical header keys
	params  map[string]bool // lower-case parameter names
}

// Default redacts the default lists only.
var Default = New(nil, nil)

// New returns a Redactor for the default lists plus the given extra header
// and query parameter names.
func New(extraHeaders, extraParams []string) *Redactor {
	r := &Redactor{headers: map[string]bool{}, params: map[string]bool{}}
	for _, h := range append(append([]string{}, DefaultHeaders...), extraHeaders...) {
		r.headers[http.CanonicalHeaderKey(strings.TrimSpace(h))] = true
	}
	for _, p := range append(append([]string{}, DefaultQueryParams...), extraParams...) {
		r.params[strings.ToLower(strings.TrimSpace(p))] = true
	}
	return r
}

// Headers replaces secret header values in place and returns h.
func (r *Redactor) Headers(h http.Header) http.Header {
	for k, vs := range h {
		if r.headers[http.CanonicalHeaderKey(k)] {
			for i := range vs {
				vs[i] = Placeholder
			}
		}
	}
	return h
}

// Query replaces the values of secret parameters in a raw query string. It
// works pair by pair on the raw text, so pairs it cannot decode are kept
// rather than dropped, and the order is unchanged.
func (r *Redactor) Query(raw string) string {
	if raw == "" {
		return ""
	}
	pieces := strings.Split(raw, "&")
	for i, piece := range pieces {
		k, _, _ := strings.Cut(piece, "=")
		name, err := url.QueryUnescape(k)
		if err != nil {
			name = k
		}
		if r.params[strings.ToLower(name)] {
			pieces[i] = k + "=" + url.QueryEscape(Placeholder)
		}
	}
	return strings.Join(pieces, "&")
}
