package match

import "testing"

func TestBodyHashCanonicalJSON(t *testing.T) {
	a := BodyHash([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	b := BodyHash([]byte("{\n  \"stream\": false,\n  \"messages\": [ {\"content\":\"hi\", \"role\":\"user\"} ],\n  \"model\": \"m\"\n}\n"))
	if a != b {
		t.Error("key order / whitespace should not change the hash")
	}
}

func TestBodyHashDistinguishes(t *testing.T) {
	pairs := [][2]string{
		{`{"a":1}`, `{"a":2}`},
		{`{"a":1}`, `{"a":1.0}`},            // numbers kept as written
		{`[1,2]`, `[2,1]`},                  // array order matters
		{`{"a":"<b>"}`, `{"a":"\u003cb>"}`}, // same value, but see below
		{``, `{}`},
		{`not json`, `not  json`},
	}
	for _, p := range pairs[:3] {
		if BodyHash([]byte(p[0])) == BodyHash([]byte(p[1])) {
			t.Errorf("%s and %s should hash differently", p[0], p[1])
		}
	}
	// Escaped and unescaped forms of the same string are the same JSON value.
	if BodyHash([]byte(pairs[3][0])) != BodyHash([]byte(pairs[3][1])) {
		t.Error("equivalent JSON string escapes should hash the same")
	}
	for _, p := range pairs[4:] {
		if BodyHash([]byte(p[0])) == BodyHash([]byte(p[1])) {
			t.Errorf("%q and %q should hash differently", p[0], p[1])
		}
	}
}

func TestBodyHashInvalidJSONFallsBackToBytes(t *testing.T) {
	for _, s := range []string{`{"a":1} trailing`, `{"a":1} }`, `{"a":1}{"a":1}`} {
		if BodyHash([]byte(s)) == BodyHash([]byte(`{"a":1}`)) {
			t.Errorf("trailing content in %q must not be ignored", s)
		}
	}
}

// Item 12: encoding/json keeps only the last value of a duplicated key, so
// such bodies must not be canonicalized: they would collide with others.
func TestBodyHashDuplicateKeys(t *testing.T) {
	pairs := [][2]string{
		{`{"a":1,"a":2}`, `{"a":2}`},
		{`{"x":{"a":1,"a":2}}`, `{"x":{"a":2}}`},
		{`[{"a":1,"b":{"c":1,"c":1}}]`, `[{"a":1,"b":{"c":1}}]`},
		{`{"a":1,"\u0061":2}`, `{"a":2}`}, // same key, different spelling
	}
	for _, p := range pairs {
		if BodyHash([]byte(p[0])) == BodyHash([]byte(p[1])) {
			t.Errorf("%s must not hash like %s", p[0], p[1])
		}
	}
	// The same key in different objects is not a duplicate: still canonical.
	if BodyHash([]byte(`[{"a":1},{"a":2}]`)) != BodyHash([]byte(`[ {"a":1}, {"a":2} ]`)) {
		t.Error("equal keys in sibling objects should still be canonicalized")
	}
	if BodyHash([]byte(`{"a":1}`)) == BodyHash([]byte(`{"a":1.0}`)) {
		t.Error("1 and 1.0 must stay different")
	}
}
