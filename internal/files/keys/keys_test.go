package keys

import (
	"errors"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	long := strings.Repeat("a", 255)
	stamp := "collected/20261217T120000Z/"
	cases := []struct {
		key string
		ok  bool
	}{
		{"a.txt", true},
		{"docs/a b/ c .txt", true},
		{"é/日本/\\ quotes\"'$()", true},
		{"-leading-dash", true},
		{long, true},
		{"", false},
		{"..", false},
		{"a/../b", false},
		{"./a", false},
		{"/a", false},
		{"a/", false},
		{"a//b", false},
		{"a\x00b", false},
		{"a\x1bb", false},
		{"a\tb", false},
		{"a\nb", false},
		{"a\x7fb", false},
		{"a\u009bb", false},
		{"a\xffb", false},
		{"report‮fdp.exe", false},
		{"a⁦b", false},
		{"zero​width", false},
		{"\ufeffbom", false},
		{"line sep", false},
		{"para sep", false},
		{strings.Repeat("a", 401), false},
		{strings.Repeat("a", 255) + "/" + strings.Repeat("b", 144), true},
		{strings.Repeat("a", 255) + "/" + strings.Repeat("b", 145), false},
		{strings.Repeat("a/", 32) + "a", false},
		{strings.Repeat("a/", 31) + "a", true},
		{long + "a", false},
	}
	for _, c := range cases {
		if err := Check(c.key); (err == nil) != c.ok {
			t.Errorf("Check(%q) = %v, want ok=%v", c.key, err, c.ok)
		}
	}
	// limits apply to the complete final key
	rel := strings.Repeat("a", 250) + "/" + strings.Repeat("b", 149)
	if Check(rel) != nil || Check(stamp+rel) == nil {
		t.Errorf("a relative path that only overflows once %s is added must fail as a final key", stamp)
	}
	if !errors.Is(Check(long+"a"), ErrComponentTooLong) {
		t.Error("long component not reported as such")
	}
}

func TestPrefixAndNames(t *testing.T) {
	for _, p := range []string{"", "a/", "a/b/"} {
		if CheckPrefix(p) != nil {
			t.Errorf("prefix %q refused", p)
		}
	}
	for _, p := range []string{"a", "/", "a//", "../"} {
		if CheckPrefix(p) == nil {
			t.Errorf("prefix %q accepted", p)
		}
	}
	for n, ok := range map[string]bool{"dev": true, "a": true, "a-1": true, "dev-": false, "1a": false,
		"Dev": false, strings.Repeat("a", 60): true, strings.Repeat("a", 61): false, "": false} {
		if ValidName(n) != ok {
			t.Errorf("ValidName(%q) != %v", n, ok)
		}
	}
	if n, ok := NameOfBucket("ws-dev"); !ok || n != "dev" {
		t.Error("ws-dev not recognised")
	}
	for _, b := range []string{"dev", "ws-", "ws-Dev", "other-ws-dev"} {
		if _, ok := NameOfBucket(b); ok {
			t.Errorf("bucket %q taken for a compartment", b)
		}
	}
	if Base("a/b/c") != "c" || Base("a/b/") != "b" || Base("c") != "c" {
		t.Error("Base")
	}
}

func TestDisplay(t *testing.T) {
	got := Display("a\x1b[31mb\u009b‮\xffc")
	if got != "a?[31mb???c" {
		t.Errorf("Display = %q", got)
	}
	if Display("é日本") != "é日本" {
		t.Error("Display mangles printable text")
	}
}
