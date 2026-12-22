package control

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sacabox/internal/files/peercred"
	"sacabox/internal/files/service"
	"sacabox/internal/files/web"
	"sacabox/internal/manifest"
)

func serveLogin(t *testing.T, login Login) (*Client, *logBuf) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sbl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "control.sock")
	l, err := peercred.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuf{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	srv := &Server{S: service.New(manifest.Files{}, nil, dir, log), Log: log, Login: login,
		Allowed: func(uid uint32) bool { return uid == uint32(os.Getuid()) }}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return NewClient(sock, "you"), logs
}

func TestLoginCodes(t *testing.T) {
	auth := web.NewAuth(9480)
	c, logs := serveLogin(t, auth)
	ctx := context.Background()
	g, err := c.Login(ctx, "/m/dev/")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`^http://127\.0\.0\.1:9480/login\?code=([0-9a-f]{64})$`).FindStringSubmatch(g.URL)
	if m == nil || len(g.ID) != 32 || strings.Contains(g.URL, g.ID) {
		t.Fatalf("grant %+v", g)
	}
	if s, err := c.LoginState(ctx, g.ID); err != nil || s != "pending" {
		t.Errorf("state %q %v", s, err)
	}
	if _, _, _, ok := auth.Redeem(m[1]); !ok {
		t.Fatal("code not redeemable")
	}
	if s, _ := c.LoginState(ctx, g.ID); s != "used" {
		t.Errorf("state after use %q", s)
	}
	if s, _ := c.LoginState(ctx, "0123"); s != "expired" {
		t.Errorf("unknown id %q", s)
	}
	// issuance is logged, the code never
	if l := logs.String(); !strings.Contains(l, "action=login-code") || !strings.Contains(l, "login="+g.ID) || strings.Contains(l, m[1]) {
		t.Errorf("log: %s", l)
	}
}

func TestLoginWithoutUI(t *testing.T) {
	c, _ := serveLogin(t, nil)
	if _, err := c.Login(context.Background(), "/"); Code(err) != "unavailable" {
		t.Errorf("login without UI: %v", err)
	}
	if s, err := c.LoginState(context.Background(), "x"); err != nil || s != "expired" {
		t.Errorf("state without UI: %q %v", s, err)
	}
}

// TestWorstCaseJSON: maxEntries keys of 400 bytes in which every character needs a JSON escape
// still fit the 16 MiB body limit, because clients do not HTML-escape (D-70, SR-3).
func TestWorstCaseJSON(t *testing.T) {
	quotes := strings.Repeat(`"`, 200) + "/" + strings.Repeat(`\`, 199)
	angles := strings.Repeat("<", 200) + "/" + strings.Repeat("&", 199)
	for _, key := range []string{quotes, angles} {
		if len(key) != 400 {
			t.Fatal(len(key))
		}
		ks := make([]string, 10000)
		for i := range ks {
			ks[i] = key
		}
		req := service.PushRequest{Keys: ks}
		b, err := encodeJSON(req)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) > maxJSONBody {
			t.Errorf("%d bytes, more than %d", len(b), maxJSONBody)
		}
		var got service.PushRequest
		r := httptest.NewRequest("POST", "/v1/compartments/dev/push", bytes.NewReader(b))
		if w := httptest.NewRecorder(); !readJSON(w, r, &got) || len(got.Keys) != 10000 || got.Keys[0] != key {
			t.Errorf("server refused the body: %d %s", w.Code, w.Body)
		}
	}
	// with HTML escaping the same request would not fit
	ks := make([]string, 10000)
	for i := range ks {
		ks[i] = angles
	}
	b, _ := json.Marshal(service.PushRequest{Keys: ks})
	if len(b) <= maxJSONBody {
		t.Errorf("HTML-escaped worst case is only %d bytes", len(b))
	}
}
