// Package match holds the request-matching rules shared by recording and
// replay: a request is identified by its Fingerprint (method, path, query
// and canonical body). BodyHash covers the body alone.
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
	v, ok := DecodeJSON(body)
	if !ok {
		return nil, false
	}
	return encodeCanonical(v)
}

func encodeCanonical(v any) ([]byte, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // encoding/json sorts map keys
		return nil, false
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), true
}

// DecodeJSON parses a body that is matched as JSON: one object or array,
// without repeated keys. Numbers are json.Number, exactly as written. It
// returns false for any other body, which is matched byte for byte.
func DecodeJSON(body []byte) (any, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, false
	}
	// encoding/json keeps only the last value of a repeated key, so
	// {"a":1,"a":2} would canonicalize to {"a":2} and collide with it.
	if hasDuplicateKeys(trimmed) {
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
	return v, true
}

// hasDuplicateKeys reports whether any JSON object in b repeats a key.
// Keys are compared after unescaping, so "a" and "\u0061" are the same key.
// Invalid JSON reports false; the caller's decode rejects it.
func hasDuplicateKeys(b []byte) bool {
	type frame struct {
		object    bool
		keys      map[string]bool
		expectKey bool // in an object, the next token is a key (or '}')
	}
	var stack []*frame
	// valueDone is called after a complete value; in an object, a key comes next.
	valueDone := func() {
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expectKey = true
		}
	}

	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err != nil {
			return false // io.EOF, or invalid JSON
		}
		if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expectKey {
			if d, ok := tok.(json.Delim); ok && d == '}' {
				stack = stack[:n-1]
				valueDone()
				continue
			}
			key, ok := tok.(string)
			if !ok {
				return false
			}
			top := stack[n-1]
			if top.keys[key] {
				return true
			}
			top.keys[key] = true
			top.expectKey = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{object: true, keys: map[string]bool{}, expectKey: true})
		case json.Delim('['):
			stack = append(stack, &frame{})
		case json.Delim(']'), json.Delim('}'):
			if len(stack) == 0 {
				return false
			}
			stack = stack[:len(stack)-1]
			valueDone()
		default:
			valueDone()
		}
	}
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
