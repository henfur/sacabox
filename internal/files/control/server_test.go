package control

import (
	"context"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sacabox/internal/files/peercred"
	"sacabox/internal/files/service"
	"sacabox/internal/manifest"
)

type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// serve runs a Server whose Allowed check is the given function, without Garage:
// every request in these tests is refused before it reaches the store.
func serve(t *testing.T, allowed func(uint32) bool) (*Client, *logBuf) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sbc")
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
	srv := &Server{S: service.New(manifest.Files{}, nil, dir, log), Log: log, Allowed: allowed}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return NewClient(sock, "you"), logs
}

func TestPeerUIDChecked(t *testing.T) {
	me := uint32(os.Getuid())
	c, logs := serve(t, func(uid uint32) bool { return uid != me })
	_, err := c.Compartments(context.Background())
	if Code(err) != "forbidden" {
		t.Fatalf("other uid: %v, want forbidden", err)
	}
	if err.(*APIError).Status != 403 {
		t.Errorf("status %d", err.(*APIError).Status)
	}
	line := logs.String()
	if !strings.Contains(line, "reason=\"peer uid not allowed\"") || !strings.Contains(line, `peer="uid=`) || !strings.Contains(line, "count=1") {
		t.Errorf("denial log: %q", line)
	}
	// a request body never reaches the log
	_, _ = c.Purge(context.Background(), "dev", "secret-confirm-text")
	if strings.Contains(logs.String(), "secret-confirm-text") {
		t.Error("request body logged")
	}
}

func TestPeerUIDAllowedReachesRouting(t *testing.T) {
	c, _ := serve(t, func(uint32) bool { return true })
	// an allowed peer gets past the check: here, to a name refused before any store call
	err := c.Put(context.Background(), "Dev", "a", strings.NewReader(""), 0, false)
	if Code(err) != "invalid_name" {
		t.Errorf("allowed peer: %v, want invalid_name", err)
	}
}

func TestSegments(t *testing.T) {
	for path, want := range map[string]string{
		"/v1/compartments/dev/objects/a%20b/c":   "v1 compartments dev objects a b c",
		"/v1/compartments/dev/objects/%E2%80%AE": "v1 compartments dev objects ‮",
	} {
		req := mustURL(t, path)
		got, err := segments(req)
		if err != nil || strings.Join(got, " ") != want {
			t.Errorf("segments(%s) = %q, %v", path, got, err)
		}
	}
	if _, err := segments(mustURL(t, "/v1/compartments/dev/objects/a%2Fb")); err == nil {
		t.Error("%2F inside a segment accepted")
	}
	if ObjectPath("dev", "a b/c?d") != "/v1/compartments/dev/objects/a%20b/c%3Fd" {
		t.Errorf("ObjectPath = %s", ObjectPath("dev", "a b/c?d"))
	}
}

func TestSocketErrors(t *testing.T) {
	dir := t.TempDir()
	c := NewClient(filepath.Join(dir, "none.sock"), "you")
	_, err := c.Compartments(context.Background())
	if err == nil || err.Error() != "sacabox-files is not running (systemctl status sacabox-files)" {
		t.Errorf("missing socket: %v", err)
	}
	// a socket in a directory the user can't enter
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("unix", filepath.Join(locked, "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(locked, 0o700)
	c = NewClient(filepath.Join(locked, "s.sock"), "you")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = c.Compartments(ctx)
	if err == nil || !strings.Contains(err.Error(), "is you in group sacabox-files-users?") {
		t.Errorf("EACCES: %v", err)
	}
}

func mustURL(t *testing.T, p string) *url.URL {
	t.Helper()
	u, err := url.Parse("http://x" + p)
	if err != nil {
		t.Fatal(err)
	}
	return u
}
