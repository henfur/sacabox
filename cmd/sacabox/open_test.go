package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sacabox/internal/bin"
	"sacabox/internal/files/control"
	"sacabox/internal/manifest"
)

// procLine is one /proc/net/tcp(6) line for a socket in state st owned by uid.
func procLine(ip net.IP, port int, st string, uid int) string {
	b := ip.To4()
	if b == nil {
		b = ip.To16()
	}
	return procLineBytes(b, port, st, uid)
}

// procLine6 writes an IPv4-mapped address in tcp6 notation.
func procLine6(ip net.IP, port int, st string, uid int) string {
	return procLineBytes(ip.To16(), port, st, uid)
}

func procLineBytes(b []byte, port int, st string, uid int) string {
	var hex strings.Builder
	for i := 0; i < len(b); i += 4 {
		fmt.Fprintf(&hex, "%08X", binary.NativeEndian.Uint32(b[i:]))
	}
	rem := strings.Repeat("0", len(hex.String()))
	return fmt.Sprintf("   0: %s:%04X %s:0000 %s 00000000:00000000 00:00000000 00000000 %5d        0 12345 1 0000000000000000 100 0 0 10 0\n",
		hex.String(), port, rem, st, uid)
}

const procHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func procTables(t *testing.T, v4, v6 []string) [2]string {
	t.Helper()
	dir := t.TempDir()
	var out [2]string
	for i, lines := range [][]string{v4, v6} {
		out[i] = filepath.Join(dir, fmt.Sprintf("tcp%d", i))
		if err := os.WriteFile(out[i], []byte(procHeader+strings.Join(lines, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func TestCheckPort(t *testing.T) {
	lo, any4 := net.IPv4(127, 0, 0, 1), net.IPv4zero
	allowed := map[uint32]bool{0: true, 990: true}
	for _, tc := range []struct {
		name   string
		v4, v6 []string
		want   string
	}{
		{"systemd holds it", []string{procLine(lo, 9480, "0A", 0)}, nil, ""},
		{"sacabox-files holds it", []string{procLine(lo, 9480, "0A", 990)}, nil, ""},
		{"another user on 127.0.0.1", []string{procLine(lo, 9480, "0A", 1001)}, nil, "port 9480 is held by another user"},
		{"another user on 0.0.0.0", []string{procLine(lo, 9480, "0A", 0), procLine(any4, 9480, "0A", 1001)}, nil, "held by another user"},
		// F-217: next to an allowed IPv4 socket, a :: socket can only be IPV6_V6ONLY and never sees 127.0.0.1
		{"another user on :: next to systemd", []string{procLine(lo, 9480, "0A", 0)}, []string{procLine(net.IPv6unspecified, 9480, "0A", 1001)}, ""},
		{"another user on :: next to sacabox-files on 0.0.0.0", []string{procLine(any4, 9480, "0A", 990)},
			[]string{procLine(net.IPv6unspecified, 9480, "0A", 1001), procLine(net.IPv6loopback, 9480, "0A", 1001)}, ""},
		{"another user on :: alone", nil, []string{procLine(net.IPv6unspecified, 9480, "0A", 1001)}, "held by another user (uid 1001)"},
		{"another user on :: next to another user's IPv4", []string{procLine(lo, 9480, "0A", 1002)},
			[]string{procLine(net.IPv6unspecified, 9480, "0A", 1001)}, "held by another user (uid 1002)"},
		{"another user on ::ffff:127.0.0.1", nil, []string{procLine6(net.ParseIP("::ffff:127.0.0.1"), 9480, "0A", 1001)}, "held by another user"},
		{"another user on ::ffff:127.0.0.1 next to systemd", []string{procLine(lo, 9480, "0A", 0)},
			[]string{procLine6(net.ParseIP("::ffff:127.0.0.1"), 9480, "0A", 1001)}, "held by another user"},
		{"another user on ::ffff:0.0.0.0", nil, []string{procLine6(net.IPv4zero, 9480, "0A", 1001)}, "held by another user"},
		{"another user on ::1 alone", nil, []string{procLine(net.IPv6loopback, 9480, "0A", 1001)}, "nothing listens"},
		{"systemd on :: alone", nil, []string{procLine(net.IPv6unspecified, 9480, "0A", 0)}, ""},
		{"another user on 127.0.0.1 next to systemd on ::", []string{procLine(lo, 9480, "0A", 1001)},
			[]string{procLine(net.IPv6unspecified, 9480, "0A", 0)}, "held by another user (uid 1001)"},
		{"nobody listens", []string{procLine(lo, 9480, "01", 1001), procLine(lo, 9481, "0A", 0)}, nil, "nothing listens on 127.0.0.1:9480"},
		{"other addresses do not matter", []string{procLine(lo, 9480, "0A", 0), procLine(net.IPv4(10, 20, 0, 1), 9480, "0A", 1001)},
			[]string{procLine(net.IPv6loopback, 9480, "0A", 1001)}, ""},
	} {
		err := checkPort(procTables(t, tc.v4, tc.v6), 9480, allowed)
		if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	// a host without IPv6
	tables := procTables(t, []string{procLine(lo, 9480, "0A", 0)}, nil)
	tables[1] = filepath.Join(t.TempDir(), "missing")
	if err := checkPort(tables, 9480, allowed); err != nil {
		t.Errorf("no tcp6: %v", err)
	}
	// the real tables parse
	if _, err := os.Stat("/proc/net/tcp"); err == nil {
		f, _ := os.Open("/proc/net/tcp")
		defer f.Close()
		if _, err := listeners(f, false); err != nil {
			t.Errorf("/proc/net/tcp: %v", err)
		}
	}
}

func TestRuntimeDir(t *testing.T) {
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", d)
	if got, ok := runtimeDir(); !ok || got != d {
		t.Errorf("private dir refused")
	}
	for _, mode := range []os.FileMode{0o777, 0o750, 0o701} {
		_ = os.Chmod(d, mode)
		if _, ok := runtimeDir(); ok {
			t.Errorf("mode %o accepted", mode)
		}
	}
	_ = os.Chmod(d, 0o700)
	link := filepath.Join(t.TempDir(), "link")
	_ = os.Symlink(d, link)
	for _, v := range []string{"", "relative", link, filepath.Join(d, "missing")} {
		t.Setenv("XDG_RUNTIME_DIR", v)
		if _, ok := runtimeDir(); ok {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestLauncherFiles(t *testing.T) {
	d := t.TempDir()
	p, err := writeLauncher(d, `http://127.0.0.1:9480/login?code=abc&x="<y>"`)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 || !strings.HasPrefix(filepath.Base(p), launcherPrefix) || len(filepath.Base(p)) != len(launcherPrefix)+16+5 {
		t.Errorf("launcher %s mode %o", p, fi.Mode().Perm())
	}
	body := read(t, p)
	if !strings.Contains(body, `url=http://127.0.0.1:9480/login?code=abc&amp;x=&#34;&lt;y&gt;&#34;"`) {
		t.Errorf("launcher body: %s", body)
	}
	// stale pages of a killed CLI go, fresh ones and other files stay
	old := filepath.Join(d, launcherPrefix+"0000000000000000.html")
	other := filepath.Join(d, "other.html")
	for _, f := range []string{old, other} {
		_ = os.WriteFile(f, nil, 0o600)
		_ = os.Chtimes(f, time.Now().Add(-2*time.Minute), time.Now().Add(-2*time.Minute))
	}
	cleanLaunchers(d, time.Now())
	if _, err := os.Stat(old); err == nil {
		t.Error("stale launcher kept")
	}
	for _, f := range []string{p, other} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s removed", f)
		}
	}
}

// fakeLogin answers the login endpoints of the control API.
type fakeLogin struct {
	mu     sync.Mutex
	logins int
	polls  int
	// usedAfter: the state turns "used" at this poll (0: never)
	usedAfter int
}

const testCode = "c0dec0dec0dec0dec0dec0dec0dec0dec0dec0dec0dec0dec0dec0dec0dec0de"

func (f *fakeLogin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/v1/login":
		f.logins++
		_ = json.NewEncoder(w).Encode(control.LoginGrant{ID: "1d", URL: "http://127.0.0.1:9480/login?code=" + testCode})
	case r.URL.Path == "/v1/login/1d":
		f.polls++
		state := "pending"
		if f.usedAfter > 0 && f.polls >= f.usedAfter {
			state = "used"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"state": state})
	default:
		w.WriteHeader(404)
	}
}

type openEnv struct {
	f       *filesCLI
	fake    *fakeLogin
	runtime string
	record  string
	out     *bytes.Buffer
}

func newOpenEnv(t *testing.T, opener string) *openEnv {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sbo")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	e := &openEnv{fake: &fakeLogin{}, runtime: filepath.Join(dir, "run"), record: filepath.Join(dir, "record"), out: &bytes.Buffer{}}
	srv := &http.Server{Handler: e.fake}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	_ = os.Mkdir(e.runtime, 0o700)
	t.Setenv("XDG_RUNTIME_DIR", e.runtime)
	script := filepath.Join(dir, "xdg-open")
	_ = os.WriteFile(script, []byte("#!/bin/sh\necho \"$@\" > "+e.record+".argv\nenv > "+e.record+".env\n"+opener+"\n"), 0o700)
	old := bin.XdgOpen
	bin.XdgOpen = script
	t.Cleanup(func() { bin.XdgOpen = old })
	oldTables, oldPoll, oldWait := procNetTCP, loginPoll, loginWait
	procNetTCP = procTables(t, []string{procLine(net.IPv4(127, 0, 0, 1), 9480, "0A", 0)}, nil)
	loginPoll, loginWait = 10*time.Millisecond, 500*time.Millisecond
	t.Cleanup(func() { procNetTCP, loginPoll, loginWait = oldTables, oldPoll, oldWait })
	m := &manifest.Manifest{Files: manifest.Files{Enable: true, FilesUser: "nobody-sacabox-test", MaxEntries: 3}}
	m.Files.UI.Port = 9480
	e.f = &filesCLI{m: m, c: control.NewClient(sock, "you"), ctx: context.Background(), out: e.out}
	return e
}

func (e *openEnv) launchers(t *testing.T) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(e.runtime, "*"))
	return m
}

func TestOpenLogsIn(t *testing.T) {
	e := newOpenEnv(t, "exit 0")
	e.fake.usedAfter = 5
	if err := e.f.openUI("dev", false); err != nil {
		t.Fatal(err)
	}
	argv := read(t, e.record+".argv")
	if !strings.HasPrefix(argv, filepath.Join(e.runtime, launcherPrefix)) || strings.Contains(argv, testCode) {
		t.Errorf("xdg-open argv %q", argv)
	}
	if env := read(t, e.record+".env"); strings.Contains(env, testCode) {
		t.Error("code in the environment of xdg-open")
	}
	if l := e.launchers(t); len(l) != 0 {
		t.Errorf("launcher left: %v", l)
	}
	if e.out.Len() != 0 {
		t.Errorf("printed %q", e.out)
	}
}

func TestOpenNeverUsed(t *testing.T) {
	e := newOpenEnv(t, "exit 0")
	if err := e.f.openUI("", false); err != errNotOpened {
		t.Errorf("err %v", err)
	}
	if l := e.launchers(t); len(l) != 0 {
		t.Errorf("launcher left: %v", l)
	}
}

func TestOpenFallbacks(t *testing.T) {
	// xdg-open fails: no page left, the URL on stdout
	e := newOpenEnv(t, "exit 3")
	if err := e.f.openUI("", false); err != nil {
		t.Fatal(err)
	}
	if l := e.launchers(t); len(l) != 0 || !strings.Contains(e.out.String(), testCode) {
		t.Errorf("xdg-open failure: %v %q", l, e.out)
	}
	// --print-url: no page, no browser
	e = newOpenEnv(t, "exit 0")
	if err := e.f.openUI("", true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.record + ".argv"); err == nil || len(e.launchers(t)) != 0 || !strings.Contains(e.out.String(), testCode) {
		t.Error("--print-url opened a browser or wrote a page")
	}
	// a runtime directory others can enter
	e = newOpenEnv(t, "exit 0")
	_ = os.Chmod(e.runtime, 0o777)
	if err := e.f.openUI("", false); err != nil {
		t.Fatal(err)
	}
	if len(e.launchers(t)) != 0 || !strings.Contains(e.out.String(), testCode) {
		t.Error("launcher written into a shared directory")
	}
	// the port held by another user: no code is even asked for
	e = newOpenEnv(t, "exit 0")
	procNetTCP = procTables(t, []string{procLine(net.IPv4(127, 0, 0, 1), 9480, "0A", 4242)}, nil)
	err := e.f.openUI("", false)
	if err == nil || !strings.Contains(err.Error(), "port 9480 is held by another user") || e.fake.logins != 0 || e.out.Len() != 0 {
		t.Errorf("foreign port: %v, %d logins", err, e.fake.logins)
	}
	if err := e.f.openUI("Bad", false); err == nil {
		t.Error("invalid name accepted")
	}
}

func TestOpenInterrupted(t *testing.T) {
	e := newOpenEnv(t, "exit 0")
	loginWait = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	e.f.ctx = ctx
	go func() {
		for len(e.launchers(t)) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	if err := e.f.openUI("", false); err == nil {
		t.Error("no error after interrupt")
	}
	if l := e.launchers(t); len(l) != 0 {
		t.Errorf("launcher left after interrupt: %v", l)
	}
}
