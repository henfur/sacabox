package service

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type buf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (b *buf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestDenialsAggregated(t *testing.T) {
	out := &buf{}
	a := NewAudit(slog.New(slog.NewTextHandler(out, nil)))
	a.Window = 50 * time.Millisecond
	for range 1000 {
		a.Deny("cli", "peer uid not allowed", "uid=1001")
	}
	a.Deny("ui", "foreign origin", "127.0.0.1:5000")
	time.Sleep(150 * time.Millisecond)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("1001 denials gave %d lines:\n%s", len(lines), out)
	}
	if !strings.Contains(lines[0], "count=1") || !strings.Contains(out.String(), "count=999") {
		t.Errorf("counts:\n%s", out)
	}
}

func TestOpLogsBoundedSanitizedKeys(t *testing.T) {
	out := &buf{}
	a := NewAudit(slog.New(slog.NewTextHandler(out, nil)))
	ks := make([]string, 25)
	for i := range ks {
		ks[i] = "k\x1b[31m"
	}
	a.Op(Caller{Interface: "cli", ID: "uid=1000"}, "upload", "agent:a\x1b]0;x\x07", "dev:\u202eb", ks, 42, errorf("quota_exceeded", "x"))
	s := out.String()
	if strings.Contains(s, "\x1b") || strings.Contains(s, "\u202e") || strings.Contains(s, "\\x1b") || strings.Contains(s, "\\u202e") || !strings.Contains(s, "moreKeys=5") || !strings.Contains(s, "result=quota_exceeded") ||
		!strings.Contains(s, `caller="uid=1000"`) || !strings.Contains(s, "bytes=42") {
		t.Errorf("audit line: %q", s)
	}
}

func TestStatusAndHuman(t *testing.T) {
	for code, status := range map[string]int{"invalid_key": 400, "readonly": 403, "not_enabled": 404, "orphaned": 409,
		"quota_exceeded": 413, "too_large": 413, "unavailable": 503, "guest_error": 502, "internal": 500} {
		if Status(code) != status {
			t.Errorf("Status(%s) = %d", code, Status(code))
		}
	}
	for n, s := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 10 << 30: "10.0 GiB", 3 << 40: "3.0 TiB"} {
		if Human(n) != s {
			t.Errorf("Human(%d) = %s", n, Human(n))
		}
	}
}

func TestReservations(t *testing.T) {
	s := New(manifestFiles(), nil, "", slog.New(slog.DiscardHandler))
	c := s.comps["dev"]
	c.used, c.objects = 9, 1
	if _, err := s.reserve(c, 2, true, 0); err == nil {
		t.Error("9+2 > 10 reserved")
	}
	r, err := s.reserve(c, 3, false, 3) // replacing 3 with 3
	if err != nil {
		t.Fatalf("same-size replace refused: %v", err)
	}
	if _, err := s.reserve(c, 1, true, 0); err == nil {
		t.Error("reservation ignored the pending replace")
	}
	r.commit(3, 3)
	if c.used != 9 || c.reserved != 0 {
		t.Errorf("after commit: used %d reserved %d", c.used, c.reserved)
	}
	g, _ := s.reserve(c, 0, true, 0)
	if n := g.grow(8 << 20); n != 1 {
		t.Errorf("grow got %d, want the 1 byte left", n)
	}
	if n := g.grow(8 << 20); n != 0 {
		t.Errorf("grow beyond the quota got %d", n)
	}
	g.release()
	// object limit
	c.objects = 3
	if _, err := s.reserve(c, 0, true, 0); err == nil || !strings.Contains(err.Error(), "object limit") {
		t.Errorf("object limit: %v", err)
	}
	if _, err := s.reserve(c, 0, false, 0); err != nil {
		t.Errorf("replace at the object limit: %v", err)
	}
}

func TestAuditFieldsCapped(t *testing.T) {
	out := &buf{}
	a := NewAudit(slog.New(slog.NewTextHandler(out, nil)))
	long := "dev:" + strings.Repeat("é", 2000)
	a.Op(Caller{Interface: "cli", ID: "uid=1000"}, "copy", long, long, []string{strings.Repeat("k", 5000)}, 0, nil)
	a.Deny("ui", "foreign origin", strings.Repeat("p", 5000))
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if len(line) > 4*(maxField+50)+400 {
			t.Errorf("audit line of %d bytes", len(line))
		}
	}
	if strings.Count(out.String(), truncated) != 4 {
		t.Errorf("expected 4 truncated fields:\n%s", out)
	}
	if got := field(long); len(got) > maxField || !strings.HasSuffix(got, truncated) || !utf8.ValidString(got) {
		t.Errorf("field: %d bytes, valid=%v", len(got), utf8.ValidString(got))
	}
	if field("short") != "short" {
		t.Error("short field changed")
	}
}

func TestCopyTotalCountsOnce(t *testing.T) {
	r := &CopyResult{
		Copied: []Copied{{From: "a", To: "x/a"}, {From: "b", To: "x/b"}},
		Errors: []ItemError{{Key: "b", Error: "internal"}, {Key: "c", Error: "exists"}},
	}
	if r.Total() != 3 {
		t.Errorf("Total = %d, want 3 (b counted once)", r.Total())
	}
}
