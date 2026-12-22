package control_test

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"sacabox/internal/files/mover"
	"sacabox/internal/files/mover/movertest"
	"sacabox/internal/files/peercred"
	"sacabox/internal/files/service"
	"sacabox/internal/manifest"
)

// guest is the "inside" of the machines in transfer tests: a fake Incus that runs the mover's
// commands on the host, in a temporary home shared by all machines.
type guest struct {
	t    *testing.T
	f    *movertest.Fake
	home string
	logs *syncBuffer
}

// withMover starts a real mover (in front of the fake Incus) before the daemon.
func withMover(g *guest) func(*env) {
	return func(e *env) {
		t := e.t
		t.Setenv("SACABOX_LOCK_DIR", t.TempDir())
		g.t, g.f, g.home, g.logs = t, movertest.New(t), t.TempDir(), &syncBuffer{}
		e.files.MoverSocket = filepath.Join(e.dir, "mover.sock")
		m := &manifest.Manifest{Version: manifest.Version, User: "you", Home: g.home, Files: e.files}
		srv := &mover.Server{Incus: g.f, Manifest: m, Log: slog.New(slog.NewTextHandler(g.logs, nil)),
			Allowed: func(uid uint32) bool { return uid == uint32(os.Getuid()) },
			Deny:    service.NewAudit(slog.New(slog.NewTextHandler(g.logs, nil))).Deny}
		l, err := peercred.Listen(e.files.MoverSocket)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { _ = srv.Serve(ctx, l); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
	}
}

func (g *guest) path(p string) string { return filepath.Join(g.home, "sacabox", p) }

func (g *guest) prepare() {
	for _, d := range []string{"inbox", "outbox", ".staging"} {
		if err := os.MkdirAll(g.path(d), 0o700); err != nil {
			g.t.Fatal(err)
		}
	}
}

func (g *guest) write(p string, b []byte) {
	g.t.Helper()
	if err := os.MkdirAll(filepath.Dir(g.path(p)), 0o700); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(g.path(p), b, 0o644); err != nil {
		g.t.Fatal(err)
	}
}

func (g *guest) read(p string) string {
	b, err := os.ReadFile(g.path(p))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func (g *guest) exists(p string) bool {
	_, err := os.Lstat(g.path(p))
	return err == nil
}

func ro(quota int64) manifest.Compartment {
	return manifest.Compartment{Access: "readonly", QuotaBytes: quota}
}

func newTransferEnv(t *testing.T, comps map[string]manifest.Compartment, opts ...func(*env)) (*env, *guest) {
	g := &guest{}
	e := newEnv(t, comps, append([]func(*env){withMover(g)}, opts...)...)
	g.f.Add("dev", true, true)
	g.f.Add("agent", true, true)
	g.f.Add("reader", true, true)
	g.f.Add("stopped", false, true)
	g.f.Add("hand", true, false)
	g.prepare()
	return e, g
}

func defaultComps() map[string]manifest.Compartment {
	return map[string]manifest.Compartment{"dev": rw(100 * MiB), "agent": rw(100 * MiB), "reader": ro(100 * MiB),
		"stopped": rw(MiB), "hand": rw(MiB), "noinst": rw(MiB)}
}

func TestRunningState(t *testing.T) {
	e, _ := newTransferEnv(t, defaultComps())
	want := map[string]string{"dev": "true", "stopped": "false", "noinst": "false", "hand": "null"}
	for name, w := range want {
		i := e.info(name)
		got := "null"
		if i.Running != nil {
			got = fmt.Sprint(*i.Running)
		}
		if got != w {
			t.Errorf("%s: running %s, want %s", name, got, w)
		}
	}
}

func TestPush(t *testing.T) {
	e, g := newTransferEnv(t, defaultComps())
	a, b := data(1000), data(3*MiB)
	for k, v := range map[string][]byte{"docs/a.txt": a, "docs/x/b.bin": b, "in/c": []byte("c"), "in/sub/d": []byte("d")} {
		if err := e.put("dev", k, v, false); err != nil {
			t.Fatal(err)
		}
	}
	// FR-6: one key lands as its base name
	res, err := e.c.Push(ctx, "dev", service.PushRequest{Key: "docs/a.txt"})
	if err != nil || !slices.Equal(res.Pushed, []string{"a.txt"}) {
		t.Fatalf("%+v %v\n%s", res, err, g.logs)
	}
	if g.read("inbox/a.txt") != string(a) {
		t.Error("pushed bytes differ")
	}
	fi, _ := os.Stat(g.path("inbox/a.txt"))
	obj := e.keysInfo("dev", "docs/a.txt")
	if fi.Mode().Perm() != 0o600 || !fi.ModTime().Equal(obj.Modified.Truncate(time.Second)) {
		t.Errorf("mode %v mtime %v, object %v", fi.Mode(), fi.ModTime(), obj.Modified)
	}
	// a prefix keeps the paths below it, and replaces an existing file
	g.write("inbox/a.txt", []byte("old"))
	res, err = e.c.Push(ctx, "dev", service.PushRequest{Key: "docs/", Recursive: true})
	if err != nil || len(res.Pushed) != 2 || len(res.Failed) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if g.read("inbox/a.txt") != string(a) || g.read("inbox/x/b.bin") != string(b) {
		t.Error("prefix push content")
	}
	// explicit keys below a root (Send)
	res, err = e.c.Push(ctx, "dev", service.PushRequest{Keys: []string{"in/c", "in/sub/d", "in/gone"}, Root: "in/"})
	slices.Sort(res.Pushed)
	if err != nil || !slices.Equal(res.Pushed, []string{"c", "sub/d"}) || len(res.Failed) != 1 || res.Failed[0].Reason != "not_found" {
		t.Errorf("keys: %+v %v", res, err)
	}
	_, err = e.c.Push(ctx, "dev", service.PushRequest{Keys: []string{"docs/a.txt"}, Root: "in/"})
	wantCode(t, err, "invalid_key")

	// refusals before anything is sent
	_, err = e.c.Push(ctx, "stopped", service.PushRequest{Key: "x"})
	wantCode(t, err, "not_found")
	if err := e.put("stopped", "x", []byte("x"), false); err != nil {
		t.Fatal(err)
	}
	_, err = e.c.Push(ctx, "stopped", service.PushRequest{Key: "x"})
	wantCode(t, err, "not_running")
	if err == nil || !strings.Contains(err.Error(), "stopped is not running") {
		t.Errorf("message: %v", err)
	}
	_, err = e.c.Push(ctx, "dev", service.PushRequest{Key: "nothing/", Recursive: true})
	wantCode(t, err, "not_found")
	_, err = e.c.Push(ctx, "dev", service.PushRequest{Key: "docs/"})
	wantCode(t, err, "invalid_key")
	for _, k := range []string{"x/a", "x/a/b"} {
		if err := e.put("dev", k, []byte("x"), false); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadDir(g.path("inbox"))
	_, err = e.c.Push(ctx, "dev", service.PushRequest{Key: "x/", Recursive: true})
	wantCode(t, err, "conflict")
	if after, _ := os.ReadDir(g.path("inbox")); len(after) != len(before) {
		t.Error("a refused push changed the inbox")
	}
	// readonly machines receive files
	if err := e.put("reader", "r", []byte("r"), false); err != nil {
		t.Fatal(err)
	}
	if res, err := e.c.Push(ctx, "reader", service.PushRequest{Key: "r"}); err != nil || len(res.Pushed) != 1 {
		t.Errorf("readonly push: %+v %v", res, err)
	}
	// a directory where the file goes fails alone and is left as it was
	if err := os.Remove(g.path("inbox/c")); err != nil {
		t.Fatal(err)
	}
	g.write("inbox/c/keep", []byte("keep"))
	res, err = e.c.Push(ctx, "dev", service.PushRequest{Keys: []string{"in/c", "in/sub/d"}, Root: "in/"})
	if err != nil || len(res.Failed) != 1 || res.Failed[0].Name != "c" || g.read("inbox/c/keep") != "keep" {
		t.Errorf("dir in the way: %+v %v", res, err)
	}
	// a missing inbox
	if err := os.RemoveAll(g.path("inbox")); err != nil {
		t.Fatal(err)
	}
	_, err = e.c.Push(ctx, "dev", service.PushRequest{Key: "docs/a.txt"})
	wantCode(t, err, "not_prepared")

	if !strings.Contains(e.logs.String(), "action=push") {
		t.Errorf("no audit line for push:\n%s", e.logs)
	}
	for _, c := range g.f.Calls() {
		if c.User != 1000 || c.Grp != 1000 {
			t.Errorf("%v as %d", c.Cmd, c.User)
		}
	}
}

func (e *env) keysInfo(name, key string) (o struct {
	Modified time.Time
}) {
	e.t.Helper()
	l, err := e.c.List(ctx, name, key[:strings.LastIndexByte(key, '/')+1], "", false)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, obj := range l.Objects {
		if obj.Key == key {
			o.Modified = obj.Modified
		}
	}
	return o
}

var stampRe = regexp.MustCompile(`^collected/\d{8}T\d{6}Z(-\d+)?/$`)

func TestCollect(t *testing.T) {
	e, g := newTransferEnv(t, defaultComps())
	pdf := data(5000)
	g.write("outbox/report/x.pdf", pdf)
	g.write("outbox/keep me", []byte("k"))
	g.write("outbox/esc\x1b[31m", []byte("e"))
	if err := os.Symlink("/etc/shadow", g.path("outbox/evil")); err != nil {
		t.Fatal(err)
	}
	// valid alone, over 400 bytes once collected/<stamp>/ is added: skipped, kept in the outbox
	tooLong := strings.Repeat("a", 255) + "/" + strings.Repeat("b", 130)
	g.write("outbox/"+tooLong, []byte("t"))
	g.write("outbox/frac", []byte("f"))
	_ = os.Chtimes(g.path("outbox/frac"), time.Now(), time.Unix(12, 700_000_000))
	g.write("outbox/future", []byte("y"))
	_ = os.Chtimes(g.path("outbox/future"), time.Now(), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC))
	// the guest appends to this one between the read and the clear
	g.write("outbox/growing", []byte("v1"))
	g.f.Before = func(cmd []string) {
		if len(cmd) > 2 && cmd[0] == "sh" && strings.Contains(cmd[2], "stat -c") {
			f, _ := os.OpenFile(g.path("outbox/growing"), os.O_APPEND|os.O_WRONLY, 0)
			_, _ = f.WriteString(" more")
			f.Close()
		}
	}
	res, err := e.c.Collect(ctx, "dev", false)
	if err != nil {
		t.Fatalf("%v\n%s", err, g.logs)
	}
	g.f.Before = nil
	if !stampRe.MatchString(res.Prefix) {
		t.Fatalf("prefix %q", res.Prefix)
	}
	p := res.Prefix
	if string(e.get("dev", p+"report/x.pdf")) != string(pdf) {
		t.Error("stored bytes differ")
	}
	slices.Sort(res.Stored)
	want := []string{p + "frac", p + "future", p + "keep me", p + "report/x.pdf"}
	if !slices.Equal(res.Stored, want) {
		t.Errorf("stored %q", res.Stored)
	}
	skipped := map[string]string{}
	for _, s := range res.Skipped {
		skipped[s.Name] = s.Reason
	}
	if skipped["./evil"] != "symlink" || skipped["./esc?[31m"] != "invalid_name" || skipped["./"+tooLong] != "invalid_name" ||
		res.SkippedCount != 3 {
		t.Errorf("skipped %+v", res.Skipped)
	}
	if !slices.Equal(res.Changed, []string{"growing"}) || g.read("outbox/growing") != "v1 more" {
		t.Errorf("changed %v", res.Changed)
	}
	if slices.Contains(e.keys("dev", p), p+"growing") {
		t.Error("the object of a changed file was kept")
	}
	for _, gone := range []string{"report/x.pdf", "keep me", "frac", "future"} {
		if g.exists("outbox/" + gone) {
			t.Errorf("%s not cleared", gone)
		}
	}
	if !g.exists("outbox/evil") || !g.exists("outbox/report") || !g.exists("outbox/"+tooLong) {
		t.Error("symlink or directory removed")
	}
	if res.TarStatus == nil || *res.TarStatus != 0 || res.Truncated != "" || res.ClearError != "" {
		t.Errorf("report %+v", res)
	}
	if u := e.info("dev"); u.UsedBytes != int64(len(pdf))+3 || u.Objects != 4 {
		t.Errorf("usage %+v", u)
	}
	log := e.logs.String()
	if !strings.Contains(log, "action=collect") || !strings.Contains(log, "report/x.pdf") || !strings.Contains(log, "evil (symlink)") {
		t.Errorf("audit line:\n%s", log)
	}
	if strings.Contains(log, "\x1b") {
		t.Error("raw escape in the log")
	}

	// a second collect of the same name gets its own prefix; --keep leaves the file
	g.write("outbox/report/x.pdf", []byte("again"))
	res2, err := e.c.Collect(ctx, "dev", true)
	if err != nil || res2.Prefix == p || len(res2.Stored) == 0 || !g.exists("outbox/report/x.pdf") {
		t.Errorf("second collect %+v %v", res2, err)
	}
	if string(e.get("dev", p+"report/x.pdf")) != string(pdf) {
		t.Error("first collect overwritten")
	}

	_, err = e.c.Collect(ctx, "reader", false)
	wantCode(t, err, "readonly")
	if err == nil || err.Error() != "collect not allowed: reader is readonly" {
		t.Errorf("readonly message: %v", err)
	}
	_, err = e.c.Collect(ctx, "stopped", false)
	wantCode(t, err, "not_running")
	if err := os.RemoveAll(g.path("outbox")); err != nil {
		t.Fatal(err)
	}
	_, err = e.c.Collect(ctx, "dev", false)
	wantCode(t, err, "not_prepared")
	if err == nil || !strings.Contains(err.Error(), "run `sacabox provision dev`") {
		t.Errorf("not prepared: %v", err)
	}
}

// FR-4 / FR-7: a collect stops at the quota; what was stored stays and only that is cleared.
func TestCollectQuota(t *testing.T) {
	comps := defaultComps()
	comps["dev"] = rw(10 * MiB)
	e, g := newTransferEnv(t, comps)
	if err := e.put("dev", "held", data(9*MiB), false); err != nil {
		t.Fatal(err)
	}
	g.write("outbox/big", data(2*MiB))
	res, err := e.c.Collect(ctx, "dev", false)
	if err != nil || res.Truncated != "quota_exceeded" || len(res.Stored) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if !g.exists("outbox/big") || e.info("dev").UsedBytes != 9*MiB {
		t.Error("over-quota file lost or stored")
	}
}

// A guest whose tar stalls is cut off after the idle timeout and frees the machine.
func TestCollectIdle(t *testing.T) {
	defer func(d time.Duration) { service.IdleTimeout = d }(service.IdleTimeout)
	service.IdleTimeout = time.Second
	e, g := newTransferEnv(t, defaultComps())
	stall := t.TempDir()
	if err := os.WriteFile(filepath.Join(stall, "tar"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g.f.Path = stall + ":" + g.f.Path
	start := time.Now()
	res, err := e.c.Collect(ctx, "dev", false)
	if err != nil || res.Truncated != "idle" {
		t.Errorf("%+v %v", res, err)
	}
	if time.Since(start) > 20*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
	g.f.Path = g.f.Path[len(stall)+1:]
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := e.c.Collect(ctx, "dev", false)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("machine still busy: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// FR-4: a Garage failure mid-collect stops it with store_error; only stored files are cleared.
func TestCollectStoreError(t *testing.T) {
	e, g := newTransferEnv(t, defaultComps())
	fail, _ := e.faultProxy()
	g.write("outbox/big", data(20*MiB))
	fail.Store(true)
	res, err := e.c.Collect(ctx, "dev", false)
	fail.Store(false)
	if err != nil || res.Truncated != "store_error" || len(res.Stored) != 0 {
		t.Fatalf("%+v %v", res, err)
	}
	if !g.exists("outbox/big") || e.info("dev").UsedBytes != 0 || uploads(t, e.s3Client(), "ws-dev") != 0 {
		t.Error("state after a failed collect")
	}
}

// FR-7: exactly 10 001 files: the first 10 000 are stored and cleared, the last one stays.
func TestCollectTooManyEntries(t *testing.T) {
	if testing.Short() {
		t.Skip("10 001 files")
	}
	e, g := newTransferEnv(t, defaultComps())
	for i := range 10001 {
		if err := os.WriteFile(g.path(fmt.Sprintf("outbox/f%05d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	res, err := e.c.Collect(ctx, "dev", false)
	if err != nil || res.Truncated != "too_many_entries" || len(res.Stored) != 10000 || len(res.Cleared) != 10000 {
		t.Fatalf("stored %d cleared %d truncated %q err %v", len(res.Stored), len(res.Cleared), res.Truncated, err)
	}
	left, _ := os.ReadDir(g.path("outbox"))
	if len(left) != 1 {
		t.Errorf("%d files left in the outbox", len(left))
	}
}

func TestTransfersRefuseOrphans(t *testing.T) {
	e, _ := newTransferEnv(t, defaultComps())
	if _, err := e.admin.CreateBucket(ctx, "ws-old"); err != nil {
		t.Fatal(err)
	}
	_, err := e.c.Push(ctx, "old", service.PushRequest{Key: "x"})
	wantCode(t, err, "orphaned")
	_, err = e.c.Collect(ctx, "old", false)
	wantCode(t, err, "orphaned")
	_, err = e.c.Push(ctx, "nope", service.PushRequest{Key: "x"})
	wantCode(t, err, "not_enabled")
}

// F-207/F-209: a clear far over the mover's 16 MiB body limit in one piece goes through:
// 9 999 names (plus their directory: maxEntries entries) as long as the 400-byte key limit allows,
// almost all `<`, which JSON escapes sixfold, are sent in batches, each within its deadline.
func TestCollectClearWorstCaseNames(t *testing.T) {
	if testing.Short() {
		t.Skip("10 000 files")
	}
	e, g := newTransferEnv(t, defaultComps())
	dir := strings.Repeat("<", 255)
	base := g.path("outbox/" + dir)
	// collected/YYYYMMDDTHHMMSSZ/ is 27 bytes: the final keys are exactly 400 bytes
	fileLen := 400 - len("collected/20261217T120000Z/") - len(dir) - 1
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range 9999 {
		if err := os.WriteFile(filepath.Join(base, fmt.Sprintf("%s%05d", strings.Repeat("<", fileLen-5), i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	res, err := e.c.Collect(ctx, "dev", false)
	if err != nil || res.Truncated != "" || res.ClearError != "" || len(res.Stored) != 9999 || len(res.Cleared) != 9999 {
		t.Fatalf("stored %d cleared %d truncated %q clearError %q err %v", len(res.Stored), len(res.Cleared),
			res.Truncated, res.ClearError, err)
	}
	left, _ := os.ReadDir(base)
	if len(left) != 0 {
		t.Errorf("%d files left in the outbox", len(left))
	}
	if len(res.Stored[0]) != 400 {
		t.Errorf("keys of %d bytes, want 400", len(res.Stored[0]))
	}
	t.Logf("collect and clear of 9 999 escape-heavy names: %s", time.Since(start).Round(time.Second))
}

// D-69: a 400-byte key goes through the control API into Garage and back; 401 bytes are refused.
func TestKeyLimit(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(MiB)})
	key := strings.Repeat("k", 255) + "/" + strings.Repeat("v", 144)
	if err := e.put("dev", key, []byte("x"), false); err != nil {
		t.Fatalf("400-byte key: %v", err)
	}
	if string(e.get("dev", key)) != "x" {
		t.Error("content")
	}
	err := e.put("dev", key+"v", []byte("x"), false)
	wantCode(t, err, "invalid_key")
}
