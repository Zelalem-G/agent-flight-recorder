package proxy

import (
	"net/http"
	"net/url"
	"strings"
)

// Redacted replaces secret values in recordings.
const Redacted = "[REDACTED]"

// secretHeaders are never written to the database. Keys are canonical form.
var secretHeaders = map[string]bool{
	"Authorization":       true,
	"Proxy-Authorization": true,
	"Cookie":              true,
	"Set-Cookie":          true,
	"X-Api-Key":           true, // Anthropic
	"Api-Key":             true, // Azure OpenAI
	"X-Goog-Api-Key":      true, // Google
}

// secretQueryParams are API-key query parameters (for example Gemini's ?key=).
var secretQueryParams = map[string]bool{
	"key":          true,
	"api_key":      true,
	"apikey":       true,
	"access_token": true,
	"token":        true,
}

// redactHeaders replaces secret header values in place and returns h.
func redactHeaders(h http.Header) http.Header {
	for k, vs := range h {
		if secretHeaders[http.CanonicalHeaderKey(k)] {
			for i := range vs {
				vs[i] = Redacted
			}
		}
	}
	return h
}

// redactQuery returns the encoded query with secret parameter values replaced.
func redactQuery(q url.Values) string {
	for k, vs := range q {
		if secretQueryParams[strings.ToLower(k)] {
			for i := range vs {
				vs[i] = Redacted
			}
		}
	}
	return q.Encode()
}
