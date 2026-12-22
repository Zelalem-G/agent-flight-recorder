package match

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"net/url"
	"sort"
	"strings"
)

// fingerprintVersion is hashed first, so a future change to the rules
// produces different fingerprints instead of silently different matches.
const fingerprintVersion = "afr-fingerprint-v1"

// Fingerprint identifies a request for replay matching. It is a SHA-256 over,
// in order: the HTTP method, the escaped request path as received by the
// proxy (route prefix included), the canonical query string (see
// CanonicalQuery) and the canonical body (see BodyHash). Headers are not part
// of it.
//
// Each part is length-prefixed, so no rearrangement of characters between
// parts can produce the same input. The result is never empty; an empty
// fingerprint is reserved for "no valid fingerprint" (a truncated body).
//
// Callers must replace secret query values before calling, so that rotating
// an API key does not change the fingerprint.
func Fingerprint(method, escapedPath, query string, body []byte) string {
	h := sha256.New()
	writePart(h, []byte(fingerprintVersion))
	writePart(h, []byte(method))
	writePart(h, []byte(escapedPath))
	writePart(h, []byte(CanonicalQuery(query)))
	writePart(h, canonicalBody(body))
	return hex.EncodeToString(h.Sum(nil))
}

func writePart(h hash.Hash, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.Write(n[:])
	h.Write(b)
}

// canonicalBody is the byte form BodyHash hashes.
func canonicalBody(body []byte) []byte {
	if c, ok := canonicalJSON(body); ok {
		return c
	}
	return body
}

// CanonicalQuery normalizes a raw query string: parameters are sorted by key,
// repeated values for the same key keep their original order, and each
// "key=value" pair is re-encoded so equivalent spellings ("a+b", "a%20b")
// compare equal. Empty pairs ("&&") are dropped, as net/url does. Pairs that
// cannot be decoded are kept verbatim rather than dropped, so they still
// distinguish requests. The function is idempotent.
func CanonicalQuery(raw string) string {
	if raw == "" {
		return ""
	}
	type pair struct{ key, text string }
	var pairs []pair
	for _, piece := range strings.Split(raw, "&") {
		if piece == "" {
			continue
		}
		k, v, _ := strings.Cut(piece, "=")
		dk, errK := url.QueryUnescape(k)
		dv, errV := url.QueryUnescape(v)
		if errK != nil || errV != nil {
			key := k
			if errK == nil {
				key = dk
			}
			pairs = append(pairs, pair{key, piece})
			continue
		}
		pairs = append(pairs, pair{dk, url.QueryEscape(dk) + "=" + url.QueryEscape(dv)})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].key < pairs[j].key })
	out := make([]string, len(pairs))
	for i, p := range pairs {
		out[i] = p.text
	}
	return strings.Join(out, "&")
}
