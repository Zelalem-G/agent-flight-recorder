package match

import "testing"

func TestFingerprintQueryIsPartOfIdentity(t *testing.T) {
	a := Fingerprint("GET", "/weather/data", "city=A", nil)
	b := Fingerprint("GET", "/weather/data", "city=B", nil)
	if a == b {
		t.Fatal("?city=A and ?city=B must have different fingerprints")
	}
}

func TestFingerprintQueryCanonicalization(t *testing.T) {
	same := [][2]string{
		{"b=2&a=1", "a=1&b=2"},         // keys sorted
		{"q=a+b", "q=a%20b"},           // same decoded value
		{"a=1&&b=2", "b=2&a=1"},        // empty pairs ignored
		{"x=1&a=1&x=2", "a=1&x=1&x=2"}, // sort is stable per key
	}
	for _, p := range same {
		if Fingerprint("GET", "/p", p[0], nil) != Fingerprint("GET", "/p", p[1], nil) {
			t.Errorf("%q and %q should match", p[0], p[1])
		}
	}
	differ := [][2]string{
		{"a=1&a=2", "a=2&a=1"}, // repeated values keep their order
		{"a=1", "a=1&a=1"},
		{"a=1;b=2", "a=1"}, // unparseable pieces are kept, not dropped
	}
	for _, p := range differ {
		if Fingerprint("GET", "/p", p[0], nil) == Fingerprint("GET", "/p", p[1], nil) {
			t.Errorf("%q and %q must differ", p[0], p[1])
		}
	}
}

func TestFingerprintPrefixMethodAndBody(t *testing.T) {
	if Fingerprint("GET", "/openai/v1/models", "", nil) == Fingerprint("GET", "/anthropic/v1/models", "", nil) {
		t.Error("route prefixes must keep same-path routes apart")
	}
	if Fingerprint("GET", "/p", "", nil) == Fingerprint("POST", "/p", "", nil) {
		t.Error("method must matter")
	}
	if Fingerprint("POST", "/p", "", []byte(`{"a":1,"b":2}`)) != Fingerprint("POST", "/p", "", []byte(`{ "b":2, "a":1 }`)) {
		t.Error("JSON body is compared canonically")
	}
	if Fingerprint("POST", "/p", "", []byte(`{"a":1}`)) == Fingerprint("POST", "/p", "", []byte(`{"a":2}`)) {
		t.Error("body must matter")
	}
	if Fingerprint("POST", "/p", "", []byte(`{"a":1,"a":2}`)) == Fingerprint("POST", "/p", "", []byte(`{"a":2}`)) {
		t.Error("duplicate-key bodies must not collide (item 12)")
	}
}

// Parts are length-prefixed, so moving characters between parts cannot
// produce the same input.
func TestFingerprintPartsCannotBeRearranged(t *testing.T) {
	cases := [][4]string{
		{"GET", "/ab", "", ""},
		{"GET", "/a", "b", ""},
		{"GET", "/a", "", "b"},
		{"GE", "T/a", "", ""},
		{"GET", "", "/a", ""},
	}
	seen := map[string][4]string{}
	for _, c := range cases {
		fp := Fingerprint(c[0], c[1], c[2], []byte(c[3]))
		if prev, ok := seen[fp]; ok {
			t.Errorf("%q and %q collide", c, prev)
		}
		seen[fp] = c
	}
}

func TestFingerprintNeverEmpty(t *testing.T) {
	if Fingerprint("", "", "", nil) == "" {
		t.Error("an empty fingerprint is reserved for 'no valid fingerprint'")
	}
}
