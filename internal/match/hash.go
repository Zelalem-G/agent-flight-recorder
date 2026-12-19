// Package match holds the request-matching rules shared by recording and
// replay: a request is identified by its HTTP method, its path and a hash of
// its body.
package match

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
)

// BodyHash returns a stable hash of a request body.
//
// A JSON body is canonicalized first (object keys sorted, insignificant
// whitespace removed, numbers kept exactly as written), so two bodies that
// differ only in key order or formatting hash the same. Any other body,
// including invalid JSON, is hashed byte for byte. The empty body has its
// own fixed hash.
func BodyHash(body []byte) string {
	if c, ok := canonicalJSON(body); ok {
		return digest(c)
	}
	return digest(body)
}

func canonicalJSON(body []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber() // keep 1.0 vs 1 and large integers exactly as sent
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF { // reject trailing content
		return nil, false
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // encoding/json sorts map keys
		return nil, false
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
