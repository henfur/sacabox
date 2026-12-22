package mover_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sacabox/internal/files/mover"
	"sacabox/internal/files/mover/movertest"
	"sacabox/internal/files/peercred"
	"sacabox/internal/files/tarsafe"
	"sacabox/internal/lock"
	"sacabox/internal/manifest"
)

type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type env struct {
	t      *testing.T
	f      *movertest.Fake
	home   string
	sock   string
	c      *mover.Client
	logs   *syncBuf
	mu     sync.Mutex
	denied []string
}

func (e *env) deniedReasons() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.denied...)
}

// newEnv serves a mover over a real Unix socket, in front of a fake Incus whose "guests" all
// share one temporary home. dev is running and readwrite, ro readonly, stopped is stopped,
// hand is not managed by sacabox, gone has no instance and ops has no compartment.
func newEnv(t *testing.T, allowed func(uint32) bool) *env {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "sbm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	t.Setenv("SACABOX_LOCK_DIR", t.TempDir())
	e := &env{t: t, f: movertest.New(t), home: t.TempDir(), logs: &syncBuf{}}
	rw := manifest.Compartment{Access: "readwrite", QuotaBytes: 1 << 30}
	m := &manifest.Manifest{Version: manifest.Version, User: "you", Home: e.home, Files: manifest.Files{
		Enable: true, MaxEntries: 20, Compartments: map[string]manifest.Compartment{
			"dev": rw, "ro": {Access: "readonly", QuotaBytes: 1 << 30}, "stopped": rw, "hand": rw, "gone": rw,
		}}}
	e.f.Add("dev", true, true)
	e.f.Add("ro", true, true)
	e.f.Add("stopped", false, true)
	e.f.Add("hand", true, false)
	e.f.Add("ops", true, true)
	srv := &mover.Server{Incus: e.f, Manifest: m, Log: slog.New(slog.NewTextHandler(e.logs, nil)), Allowed: allowed,
		Deny: func(iface, reason, peer string) {
			e.mu.Lock()
			e.denied = append(e.denied, iface+" "+reason+" "+peer)
			e.mu.Unlock()
		}}
	sock := filepath.Join(sockDir, "mover.sock")
	l, err := peercred.Listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	e.sock = sock
	e.c = mover.NewClient(sock, uint32(os.Getuid()))
	return e
}

func me(uid uint32) bool { return uid == uint32(os.Getuid()) }

var ctx = context.Background()

func (e *env) path(p string) string { return filepath.Join(e.home, "sacabox", p) }

func (e *env) prepare(outbox bool) {
	e.t.Helper()
	for _, d := range []string{"inbox", ".staging"} {
		if err := os.MkdirAll(e.path(d), 0o700); err != nil {
			e.t.Fatal(err)
		}
	}
	if outbox {
		if err := os.MkdirAll(e.path("outbox"), 0o700); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *env) write(p, data string) {
	e.t.Helper()
	full := e.path(p)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) read(p string) string {
	b, err := os.ReadFile(e.path(p))
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func pushTar(t *testing.T, files ...[2]string) []byte {
	var b bytes.Buffer
	pw := tarsafe.NewPushWriter(&b)
	for _, f := range files {
		if err := pw.Add(f[0], int64(len(f[1])), time.Unix(1700000000, 0), strings.NewReader(f[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func code(err error) string {
	var e *mover.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func wantCode(t *testing.T, what string, err error, want string) {
	t.Helper()
	if code(err) != want {
		t.Errorf("%s: got %v (%q), want %s", what, err, code(err), want)
	}
}

// SR-4: every command ran as uid/gid 1000 (the fake refuses anything else), from fixed argv.
func (e *env) checkCalls() {
	e.t.Helper()
	for _, c := range e.f.Calls() {
		if c.User != 1000 || c.Grp != 1000 {
			e.t.Errorf("%v ran as %d:%d", c.Cmd, c.User, c.Grp)
		}
		if !c.Cancelable {
			e.t.Errorf("%v ran without a deadline", c.Cmd)
		}
	}
}

func TestRefusals(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	for name, want := range map[string]string{"Bad": "invalid_name", "a-": "invalid_name", "ops": "not_enabled",
		"gone": "not_found", "hand": "forbidden"} {
		_, err := e.c.Status(ctx, name)
		wantCode(t, "status "+name, err, want)
		_, err = e.c.Push(ctx, name, bytes.NewReader(pushTar(t, [2]string{"a", "x"})))
		wantCode(t, "push "+name, err, want)
		_, err = e.c.Collect(ctx, name)
		wantCode(t, "collect "+name, err, want)
	}
	if running, err := e.c.Status(ctx, "stopped"); err != nil || running {
		t.Errorf("stopped: %v %v", running, err)
	}
	if running, err := e.c.Status(ctx, "dev"); err != nil || !running {
		t.Errorf("dev: %v %v", running, err)
	}
	_, err := e.c.Push(ctx, "stopped", bytes.NewReader(pushTar(t, [2]string{"a", "x"})))
	wantCode(t, "push stopped", err, "not_running")
	if err != nil && !strings.Contains(err.Error(), "stopped is not running") {
		t.Errorf("message %q", err)
	}
	_, err = e.c.Collect(ctx, "ro")
	wantCode(t, "collect readonly", err, "readonly")
	if err != nil && err.Error() != "collect not allowed: ro is readonly" {
		t.Errorf("message %q", err)
	}
	_, err = e.c.Clear(ctx, "ro", []mover.ClearFile{{Name: "a", Size: 1, Mtime: 1}})
	wantCode(t, "clear readonly", err, "readonly")
	// no refusal reached the guest
	if calls := e.f.Calls(); len(calls) != 0 {
		t.Errorf("commands ran for refused requests: %v", calls)
	}
	if !slices.Contains(e.deniedReasons(), "mover readonly uid="+strconv.Itoa(os.Getuid())) {
		t.Errorf("refusals not logged: %v", e.deniedReasons())
	}
}

func TestPeerRefused(t *testing.T) {
	e := newEnv(t, func(uint32) bool { return false })
	// the directory and the uid check are the gates, not the socket's mode
	if fi, err := os.Stat(e.sock); err != nil || fi.Mode().Perm() != 0o666 {
		t.Errorf("socket mode %v %v", fi.Mode(), err)
	}
	_, err := e.c.Status(ctx, "dev")
	wantCode(t, "status", err, "forbidden")
	if got := e.deniedReasons(); len(got) != 1 || !strings.HasPrefix(got[0], "mover peer uid not allowed uid=") {
		t.Errorf("denials %v", got)
	}
}

// The client refuses a socket that is not served by the mover's uid.
func TestClientChecksMoverUID(t *testing.T) {
	e := newEnv(t, me)
	other := mover.NewClient(e.sock, uint32(os.Getuid())+1)
	_, err := other.Status(ctx, "dev")
	wantCode(t, "status via wrong uid", err, "unavailable")
}

func TestPushDelivers(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	e.write("inbox/old.txt", "old")
	// a leftover of an interrupted push
	e.write(".staging/deadbeefdeadbeef/half", "half")
	tricky := []string{"-dash", " lead and trail ", "q'uo\"te", "back\\slash", "$(touch pwned)", "dir/sub/deep.txt"}
	files := [][2]string{{"old.txt", "new"}}
	for _, n := range tricky {
		files = append(files, [2]string{n, "data of " + n})
	}
	res, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, files...)))
	if err != nil {
		t.Fatalf("%v\n%s", err, e.logs)
	}
	if len(res.Failed) != 0 || len(res.Written) != len(files) {
		t.Fatalf("result %+v", res)
	}
	for _, f := range files {
		if got := e.read("inbox/" + f[0]); got != f[1] {
			t.Errorf("%q: %q", f[0], got)
		}
		fi, err := os.Stat(e.path("inbox/" + f[0]))
		if err != nil || fi.Mode().Perm() != 0o600 || fi.ModTime().Unix() != 1700000000 {
			t.Errorf("%q: %v %v", f[0], fi.Mode(), err)
		}
	}
	for _, d := range []string{"inbox/dir", "inbox/dir/sub"} {
		if fi, err := os.Stat(e.path(d)); err != nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi.Mode(), err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, "pwned")); err == nil {
		t.Error("a file name was run as a command")
	}
	if entries, _ := os.ReadDir(e.path(".staging")); len(entries) != 0 {
		t.Errorf("staging not cleaned: %v", entries)
	}
	e.checkCalls()
	// SR-18: the names only ever travelled inside the tar, never in an argv
	for _, c := range e.f.Calls() {
		for _, a := range c.Cmd {
			for _, n := range tricky {
				if strings.Contains(a, n) && !strings.HasPrefix(a, e.home) {
					t.Errorf("name %q in argv %q", n, c.Cmd)
				}
			}
		}
	}
}

func TestPushThroughSymlinks(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	outside := t.TempDir()
	// the inbox itself a symlink: nothing is delivered, nothing written outside
	if err := os.RemoveAll(e.path("inbox")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, e.path("inbox")); err != nil {
		t.Fatal(err)
	}
	res, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"a.txt", "x"}, [2]string{"d/b.txt", "y"})))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Written) != 0 || len(res.Failed) != 2 {
		t.Errorf("symlinked inbox: %+v", res)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written through the symlinked inbox: %v", entries)
	}

	// a symlinked target, a symlinked parent, a directory where a file goes, a file where a directory goes
	if err := os.Remove(e.path("inbox")); err != nil {
		t.Fatal(err)
	}
	e.prepare(true)
	if err := os.Symlink(filepath.Join(outside, "target"), e.path("inbox/link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, e.path("inbox/linkdir")); err != nil {
		t.Fatal(err)
	}
	e.write("inbox/adir/keep", "keep")
	e.write("inbox/afile", "file")
	res, err = e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"link.txt", "x"}, [2]string{"linkdir/x", "x"},
		[2]string{"adir", "x"}, [2]string{"afile/y", "y"}, [2]string{"fine.txt", "ok"})))
	if err != nil {
		t.Fatal(err)
	}
	var failed []string
	for _, f := range res.Failed {
		failed = append(failed, f.Name)
	}
	slices.Sort(failed)
	if !slices.Equal(failed, []string{"adir", "afile/y", "link.txt", "linkdir/x"}) || !slices.Equal(res.Written, []string{"fine.txt"}) {
		t.Errorf("result %+v", res)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("written through a symlink: %v", entries)
	}
	if e.read("inbox/adir/keep") != "keep" || e.read("inbox/afile") != "file" {
		t.Error("existing entries changed")
	}
	if l, err := os.Readlink(e.path("inbox/link.txt")); err != nil || l != filepath.Join(outside, "target") {
		t.Errorf("symlink changed: %q %v", l, err)
	}
	e.checkCalls()
}

// A push tar that sacabox-files would never build is refused by the mover and changes nothing.
func TestPushRechecksTar(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	build := func(hs ...tar.Header) []byte {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for _, h := range hs {
			_ = tw.WriteHeader(&h)
			_, _ = tw.Write(make([]byte, h.Size))
		}
		_ = tw.Close()
		return b.Bytes()
	}
	for what, c := range map[string]struct {
		tar  []byte
		code string
	}{
		"symlink":  {build(tar.Header{Typeflag: tar.TypeSymlink, Name: "a", Linkname: "/etc/passwd"}), "invalid_key"},
		"dotdot":   {build(tar.Header{Typeflag: tar.TypeReg, Name: "../../.bashrc", Size: 1, Mode: 0o600}), "invalid_key"},
		"conflict": {build(tar.Header{Typeflag: tar.TypeReg, Name: "a", Size: 1}, tar.Header{Typeflag: tar.TypeReg, Name: "a/b", Size: 1}), "conflict"},
		"garbage":  {[]byte(strings.Repeat("x", 1500)), "invalid_key"},
	} {
		_, err := e.c.Push(ctx, "dev", bytes.NewReader(c.tar))
		wantCode(t, what, err, c.code)
	}
	many := make([][2]string, 21)
	for i := range many {
		many[i] = [2]string{"f" + strconv.Itoa(i), "x"}
	}
	_, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, many...)))
	wantCode(t, "too many", err, "too_many_entries")
	if entries, _ := os.ReadDir(e.path("inbox")); len(entries) != 0 {
		t.Errorf("inbox changed: %v", entries)
	}
	if entries, _ := os.ReadDir(e.path(".staging")); len(entries) != 0 {
		t.Errorf("staging left behind: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(e.home, ".bashrc")); err == nil {
		t.Error("escaped the inbox")
	}
}

func TestNotPrepared(t *testing.T) {
	e := newEnv(t, me)
	_, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"a", "x"})))
	wantCode(t, "push", err, "not_prepared")
	if err != nil && !strings.Contains(err.Error(), "run `sacabox provision dev`") {
		t.Errorf("message %q", err)
	}
	_, err = e.c.Collect(ctx, "dev")
	wantCode(t, "collect", err, "not_prepared")
}

func readTar(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		switch h.Typeflag {
		case tar.TypeReg:
			out[h.Name] = string(b)
		case tar.TypeSymlink:
			out[h.Name] = "-> " + h.Linkname
		}
	}
}

func TestCollectRelaysAndClears(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	e.write("outbox/report/x.pdf", "pdf")
	e.write("outbox/-dash name ", "dash")
	e.write("outbox/changes", "v1")
	e.write("outbox/frac", "f")
	e.write("outbox/future", "y")
	if err := os.Symlink("/etc/shadow", e.path("outbox/evil")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(e.path("outbox/frac"), time.Now(), time.Unix(12, 700_000_000)); err != nil {
		t.Fatal(err)
	}
	future := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(e.path("outbox/future"), time.Now(), future); err != nil {
		t.Fatal(err)
	}
	col, err := e.c.Collect(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	got := readTar(t, col.Body)
	rep, err := col.Report()
	col.Body.Close()
	if err != nil || rep.Ended != "eof" || rep.TarStatus == nil || *rep.TarStatus != 0 {
		t.Fatalf("report %+v %v", rep, err)
	}
	// relayed as the guest made it, symlink included: sacabox-files decides
	if got["./report/x.pdf"] != "pdf" || got["./evil"] != "-> /etc/shadow" || got["./-dash name "] != "dash" {
		t.Errorf("stream %v", got)
	}

	e.write("outbox/changes", "v2 longer")
	files := []mover.ClearFile{
		{Name: "report/x.pdf", Size: 3, Mtime: mtime(t, e.path("outbox/report/x.pdf"))},
		{Name: "-dash name ", Size: 4, Mtime: mtime(t, e.path("outbox/-dash name "))},
		{Name: "changes", Size: 2, Mtime: 1},
		{Name: "frac", Size: 1, Mtime: 12},
		{Name: "future", Size: 1, Mtime: future.Unix()},
		{Name: "missing", Size: 1, Mtime: 1},
	}
	res, err := e.c.Clear(ctx, "dev", files)
	if err != nil {
		t.Fatalf("%v\n%s", err, e.logs)
	}
	slices.Sort(res.Removed)
	if !slices.Equal(res.Removed, []string{"-dash name ", "frac", "future", "report/x.pdf"}) ||
		!slices.Equal(res.Changed, []string{"changes", "missing"}) {
		t.Errorf("clear %+v", res)
	}
	if e.read("outbox/changes") != "v2 longer" {
		t.Error("changed file removed")
	}
	if _, err := os.Lstat(e.path("outbox/report")); err != nil {
		t.Error("directories are kept")
	}
	if _, err := os.Lstat(e.path("outbox/evil")); err != nil {
		t.Error("symlink touched")
	}
	e.checkCalls()
}

func mtime(t *testing.T, p string) int64 {
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi.ModTime().Unix()
}

func TestClearValidatesFirst(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	many := make([]mover.ClearFile, 21)
	for i := range many {
		many[i] = mover.ClearFile{Name: "f" + strconv.Itoa(i)}
	}
	for what, files := range map[string][]mover.ClearFile{
		"too many": many, "dotdot": {{Name: "../x"}}, "newline": {{Name: "a\nb"}}, "tab": {{Name: "a\tb"}},
		"negative": {{Name: "a", Size: -1}},
	} {
		_, err := e.c.Clear(ctx, "dev", files)
		wantCode(t, what, err, "invalid_key")
	}
	// floats are no integers; the check runs before the machine is even looked up
	for _, body := range []string{`{"files":[{"name":"a","size":1.5,"mtime":1}]}`, `{"files":[{"name":"a","size":1,"mtime":1e3}]}`,
		`{"files":[],"extra":1}`} {
		resp := rawPost(t, e, "/v1/clear/gone", body)
		if resp != http.StatusBadRequest {
			t.Errorf("%s: status %d", body, resp)
		}
	}
	if calls := e.f.Calls(); len(calls) != 0 {
		t.Errorf("commands ran: %v", calls)
	}
}

func rawPost(t *testing.T, e *env, path, body string) int {
	t.Helper()
	var d net.Dialer
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return d.DialContext(ctx, "unix", e.sock)
	}}}
	resp, err := c.Post("http://mover"+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestBusy(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	release, err := lock.Acquire("dev")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"a", "x"})))
	wantCode(t, "push while provisioning", err, "busy")
	release()

	// a collect in progress makes the next one busy until it ends
	e.write("outbox/big", strings.Repeat("x", 4<<20))
	col, err := e.c.Collect(ctx, "dev")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.c.Collect(ctx, "dev")
	wantCode(t, "second collect", err, "busy")
	_, err = e.c.Clear(ctx, "dev", []mover.ClearFile{{Name: "big", Size: 1, Mtime: 1}})
	wantCode(t, "clear during collect", err, "busy")
	// sacabox-files stops reading: the guest tar is killed and the machine is free again
	buf := make([]byte, 1024)
	_, _ = col.Body.Read(buf)
	col.Body.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := e.c.Status(ctx, "dev")
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.c.Clear(ctx, "dev", nil)
		if err == nil && res != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still busy after the reader went away: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A guest command that never ends is killed at its deadline.
func TestDeadlines(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	slow := t.TempDir()
	script := "#!/bin/sh\nexec sleep 30\n"
	for _, n := range []string{"stat", "test"} {
		if err := os.WriteFile(filepath.Join(slow, n), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldPath := e.f.Path
	e.f.Path = slow + ":" + oldPath
	defer func() { e.f.Path = oldPath }()
	defer setVar(&mover.AgentWait, 300*time.Millisecond)()
	start := time.Now()
	_, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"a", "x"})))
	wantCode(t, "agent not answering", err, "guest_error")
	if err != nil && !strings.Contains(err.Error(), "did not answer") {
		t.Errorf("message %q", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
}

func setVar(p *time.Duration, v time.Duration) func() {
	old := *p
	*p = v
	return func() { *p = old }
}

func TestClearDeadline(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	e.write("outbox/a", "a")
	slow := t.TempDir()
	if err := os.WriteFile(filepath.Join(slow, "stat"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e.f.Path = slow + ":" + e.f.Path
	defer setVar(&mover.ClearDeadline, 500*time.Millisecond)()
	start := time.Now()
	_, err := e.c.Clear(ctx, "dev", []mover.ClearFile{{Name: "a", Size: 1, Mtime: 1}})
	wantCode(t, "clear", err, "guest_error")
	if time.Since(start) > 10*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
	if e.read("outbox/a") != "a" {
		t.Error("file removed")
	}
}

// fakeTool puts a script named name first on the guest PATH.
func fakeTool(t *testing.T, e *env, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	e.f.Path = dir + ":" + e.f.Path
}

// SR-15: guest stderr reaches users and logs truncated to 4 KiB and without control characters.
func TestGuestStderrBounded(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	// 1 MiB of stderr full of escape sequences (CSI, OSC, C1), then a failure
	fakeTool(t, e, "chmod", `i=0
while [ $i -lt 4096 ]; do
  printf '\033[2J\033]52;c;aGk=\007\302\233 31m %0200d\n' 0 >&2
  i=$((i+1))
done
exit 3
`)
	_, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"a", "x"})))
	wantCode(t, "push", err, "guest_error")
	if err == nil {
		return
	}
	msg := err.Error()
	if len(msg) > 4096+200 || !strings.Contains(msg, "exited with status 3") {
		t.Errorf("message of %d bytes: %.200q", len(msg), msg)
	}
	for _, b := range []byte(msg) {
		if b < 0x20 || b == 0x7f {
			t.Fatalf("control byte %#x in %.200q", b, msg)
		}
	}
	if strings.Contains(msg, "\u009b") {
		t.Error("C1 control in the message")
	}
	for _, line := range strings.Split(e.logs.String(), "\n") {
		if len(line) > 4096+512 || strings.Contains(line, "\x1b") {
			t.Errorf("log line of %d bytes", len(line))
		}
	}
}

// F-211: a guest that stops reading the push is cut off, its staging removed, the machine freed.
func TestPushStall(t *testing.T) {
	e := newEnv(t, me)
	e.prepare(true)
	defer setVar(&mover.PushIdle, 500*time.Millisecond)()
	stall := t.TempDir()
	if err := os.WriteFile(filepath.Join(stall, "sh"), []byte("#!/bin/sh\ncase \"$2\" in *'tar -x'*) exec sleep 60;; esac\nexec /bin/sh \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldPath := e.f.Path
	e.f.Path = stall + ":" + oldPath
	start := time.Now()
	_, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"big", strings.Repeat("x", 1<<20)})))
	wantCode(t, "stalled push", err, "guest_error")
	if err != nil && !strings.Contains(err.Error(), "accepted no data") {
		t.Errorf("message %q", err)
	}
	if time.Since(start) > 15*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
	if entries, _ := os.ReadDir(e.path(".staging")); len(entries) != 0 {
		t.Errorf("staging left behind: %v", entries)
	}
	e.f.Path = oldPath
	if res, err := e.c.Push(ctx, "dev", bytes.NewReader(pushTar(t, [2]string{"a", "x"}))); err != nil || len(res.Written) != 1 {
		t.Errorf("machine not freed: %+v %v", res, err)
	}
}

// F-210: refusals are only aggregated; a status for a machine without an instance is none.
func TestRefusalLogging(t *testing.T) {
	e := newEnv(t, me)
	for range 50 {
		_, err := e.c.Status(ctx, "gone")
		wantCode(t, "status", err, "not_found")
		_, _ = e.c.Status(ctx, "hand")
	}
	for _, d := range e.deniedReasons() {
		if strings.Contains(d, "not_found") {
			t.Fatalf("status of a machine without instance counted as refusal: %s", d)
		}
	}
	if n := len(e.deniedReasons()); n != 50 {
		t.Errorf("%d denials passed to the aggregator, want 50", n)
	}
	if strings.Contains(e.logs.String(), "refused") {
		t.Errorf("a refusal logged on its own line:\n%s", e.logs)
	}
}
