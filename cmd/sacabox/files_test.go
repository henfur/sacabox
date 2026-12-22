package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"sacabox/internal/files/control"
	"sacabox/internal/files/garage"
	"sacabox/internal/files/service"
	"sacabox/internal/manifest"
)

// fakeFiles is a minimal sacabox-files: an in-memory compartment "dev". It does not apply
// the key rules, so the CLI's own checks are what these tests exercise.
type fakeFiles struct {
	mu      sync.Mutex
	objects map[string][]byte
	puts    int
	// broken keys answer with a body shorter than their Content-Length
	broken map[string]bool
	// stalled keys send half their body, then wait until the client goes away
	stalled map[string]bool
	// canned answers of push and collect, and the request bodies they got
	reply    string
	requests []string
	// answer of GET /v1/compartments, and its status
	compartments       string
	compartmentsStatus int
}

func (f *fakeFiles) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/v1/compartments" {
		if f.compartmentsStatus != 0 {
			w.WriteHeader(f.compartmentsStatus)
		}
		_, _ = io.WriteString(w, f.compartments)
		return
	}
	if r.URL.Path == "/v1/compartments/dev/push" || r.URL.Path == "/v1/compartments/dev/collect" {
		b, _ := io.ReadAll(r.Body)
		f.requests = append(f.requests, r.URL.Path+" "+string(b))
		_, _ = io.WriteString(w, f.reply)
		return
	}
	if r.URL.Path == "/v1/copy" {
		// a recursive move of a, b, c: b's source could not be deleted, c already exists
		_, _ = io.WriteString(w, `{"copied":[{"from":"m/a","to":"n/a"},{"from":"m/b","to":"n/b"}],
		  "errors":[{"key":"m/b","error":"internal","message":"copied to dev:n/b, but the source was not deleted"},
		  {"key":"m/c","error":"exists","message":"exists"}]}`)
		return
	}
	p := strings.TrimPrefix(r.URL.EscapedPath(), "/v1/compartments/dev/objects")
	if p == "" && r.Method == http.MethodGet {
		prefix := r.URL.Query().Get("prefix")
		recursive := r.URL.Query().Get("recursive") == "true"
		l := service.Listing{Prefixes: []string{}, Objects: []garage.Object{}}
		var ks []string
		for k := range f.objects {
			if strings.HasPrefix(k, prefix) {
				ks = append(ks, k)
			}
		}
		sort.Strings(ks)
		seen := map[string]bool{}
		for _, k := range ks {
			if rest := strings.TrimPrefix(k, prefix); !recursive && strings.Contains(rest, "/") {
				p := prefix + rest[:strings.Index(rest, "/")+1]
				if !seen[p] {
					seen[p] = true
					l.Prefixes = append(l.Prefixes, p)
				}
				continue
			}
			l.Objects = append(l.Objects, garage.Object{Key: k, Size: int64(len(f.objects[k])), Modified: time.Unix(0, 0)})
		}
		_ = json.NewEncoder(w).Encode(l)
		return
	}
	key, _ := url.PathUnescape(strings.TrimPrefix(p, "/"))
	switch r.Method {
	case http.MethodGet:
		b, ok := f.objects[key]
		if !ok {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":"not_found","message":"not found"}`)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		if f.stalled[key] {
			_, _ = w.Write(b[:len(b)/2])
			w.(http.Flusher).Flush()
			f.mu.Unlock()
			<-r.Context().Done()
			f.mu.Lock()
			return
		}
		if f.broken[key] {
			_, _ = w.Write(b[:len(b)/2])
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(b)
	case http.MethodPost:
		f.puts++
		_, _ = io.WriteString(w, `{"deletedObjects":3,"bucketDeleted":false}`)
	case http.MethodPut:
		b, _ := io.ReadAll(r.Body)
		f.objects[key] = b
		f.puts++
		_, _ = io.WriteString(w, `{}`)
	}
}

func newFake(t *testing.T, objects map[string]string) (*filesCLI, *fakeFiles) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "sbf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "control.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFiles{objects: map[string][]byte{}, broken: map[string]bool{}, stalled: map[string]bool{}}
	for k, v := range objects {
		f.objects[k] = []byte(v)
	}
	srv := &http.Server{Handler: f}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	m := &manifest.Manifest{Files: manifest.Files{Enable: true, MaxEntries: 3}}
	return &filesCLI{m: m, c: control.NewClient(sock, "you"), ctx: context.Background(), out: io.Discard}, f
}

// captureStderr returns what fn wrote to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	defer func() { os.Stderr = saved }()
	fn()
	w.Close()
	return string(<-done)
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func noTemp(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.Walk(dir, func(p string, _ os.FileInfo, _ error) error {
		if strings.HasSuffix(p, ".part") {
			t.Errorf("temporary file left: %s", p)
		}
		return nil
	})
}

func TestParseRef(t *testing.T) {
	cases := []struct {
		arg, name, key string
		remote, bad    bool
	}{
		{arg: "./a:b"},
		{arg: "/abs:x"},
		{arg: "Dev:x"},
		{arg: "a:b", name: "a", key: "b", remote: true},
		{arg: "dev:", name: "dev", key: "", remote: true},
		{arg: "dev:in/", name: "dev", key: "in/", remote: true},
		{arg: "a-:x", remote: true, bad: true},
		{arg: "dev:a/../b", remote: true, bad: true},
		{arg: "dev:a//", remote: true, bad: true},
		{arg: "dev:‮exe", remote: true, bad: true},
	}
	for _, c := range cases {
		name, key, remote, err := parseRef(c.arg)
		if remote != c.remote || (err != nil) != c.bad || (!c.bad && (name != c.name || key != c.key)) {
			t.Errorf("parseRef(%q) = %q %q %v %v", c.arg, name, key, remote, err)
		}
	}
}

func TestUsageErrors(t *testing.T) {
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	stderr := os.Stderr
	os.Stderr = devnull
	defer func() { os.Stderr = stderr }()
	for _, args := range [][]string{
		{"--move", "./a.txt", "dev:a.txt"},
		{"./a", "./b"},
		{"dev:a"},
		{"--bogus", "dev:a", "./a"},
	} {
		if err := cpCmd(args); err != exitError(2) {
			t.Errorf("cp %v: %v, want a usage error", args, err)
		}
	}
	f, _ := newFake(t, nil)
	if err := f.rm("dev:tmp/", false); err != exitError(2) {
		t.Errorf("rm of a prefix without -r: %v", err)
	}
}

func TestDownloadSingle(t *testing.T) {
	f, fake := newFake(t, map[string]string{"in/a.txt": "new content"})
	dir := t.TempDir()
	if err := f.download("dev", "in/a.txt", filepath.Join(dir, "b.txt"), false, false); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(dir, "b.txt")) != "new content" {
		t.Error("content")
	}
	if fi, _ := os.Stat(filepath.Join(dir, "b.txt")); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	// existing file: refused without --force
	if err := f.download("dev", "in/a.txt", filepath.Join(dir, "b.txt"), false, false); err != errExists {
		t.Errorf("existing target: %v", err)
	}
	// a directory target keeps the key's base name
	if err := f.download("dev", "in/a.txt", dir+"/", false, false); err != nil || read(t, filepath.Join(dir, "a.txt")) != "new content" {
		t.Errorf("directory target: %v", err)
	}
	// an interrupted download with --force leaves the old file and no temporary file
	if err := os.WriteFile(filepath.Join(dir, "b.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake.broken["in/a.txt"] = true
	if err := f.download("dev", "in/a.txt", filepath.Join(dir, "b.txt"), false, true); err == nil {
		t.Error("interrupted download succeeded")
	}
	if read(t, filepath.Join(dir, "b.txt")) != "old" {
		t.Error("interrupted --force download replaced the old file")
	}
	noTemp(t, dir)
}

func TestDownloadForceOntoSymlink(t *testing.T) {
	f, _ := newFake(t, map[string]string{"k": "from the store"})
	dir, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "authorized_keys")
	if err := os.WriteFile(victim, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(dir, "inside.txt")
	if err := os.WriteFile(inside, []byte("inside"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{victim, inside} {
		link := filepath.Join(dir, "link-"+filepath.Base(target))
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := f.download("dev", "k", link, false, false); err != errExists {
			t.Errorf("onto a symlink without --force: %v", err)
		}
		if err := f.download("dev", "k", link, false, true); err != nil {
			t.Fatalf("--force onto a symlink: %v", err)
		}
		fi, _ := os.Lstat(link)
		if fi.Mode()&os.ModeSymlink != 0 || read(t, link) != "from the store" {
			t.Errorf("%s: the symlink was followed instead of replaced", link)
		}
	}
	if read(t, victim) != "precious" || read(t, inside) != "inside" {
		t.Error("a symlink target was overwritten")
	}
}

func TestDownloadRecursiveConfined(t *testing.T) {
	f, _ := newFake(t, map[string]string{
		"c/ok.txt":                      "ok",
		"c/sub/escape":                  "evil",
		"c/../../etc/x":                 "evil",
		"c/a":                           "file",
		"c/a/b":                         "under a file",
		"c/" + strings.Repeat("n", 256): "long",
	})
	dl, elsewhere := filepath.Join(t.TempDir(), "dl"), t.TempDir()
	if err := os.MkdirAll(dl, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(dl, "sub")); err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	devnull, _ := os.Open(os.DevNull)
	os.Stderr = devnull
	err := f.download("dev", "c/", dl+"/", true, false)
	os.Stderr = stderr
	devnull.Close()
	if err != exitError(1) {
		t.Errorf("download with refused items: %v, want exit 1", err)
	}
	if read(t, filepath.Join(dl, "ok.txt")) != "ok" || read(t, filepath.Join(dl, "a")) != "file" {
		t.Error("valid items were not downloaded")
	}
	entries, _ := os.ReadDir(elsewhere)
	if len(entries) != 0 {
		t.Errorf("wrote through a symlink: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dl), "etc")); err == nil {
		t.Error("a .. key escaped the target")
	}
	noTemp(t, dl)
	// conflicts and long names are reported per item
	files, dirs := map[string]bool{"a": true}, map[string]bool{"x": true}
	if !conflicts("a/b", files, dirs) || !conflicts("x", files, dirs) || conflicts("y/z", files, dirs) {
		t.Error("conflicts")
	}
}

// Into the home directory (matched by identity, here through a symlink), a recursive download
// skips keys whose first component is hidden; elsewhere they are written.
func TestDownloadHiddenIntoHome(t *testing.T) {
	objects := map[string]string{
		"c/.bash_profile":               "evil",
		"c/.config/autostart/x.desktop": "evil",
		"c/ok.txt":                      "ok",
		"c/sub/.hidden":                 "fine below a visible directory",
	}
	home := t.TempDir()
	alias := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	f, _ := newFake(t, objects)
	f.homes = func() []string { return []string{"/nonexistent", alias} }
	var err error
	stderr := captureStderr(t, func() { err = f.download("dev", "c/", home+"/", true, false) })
	if err != exitError(1) {
		t.Errorf("download with skipped items: %v, want exit 1", err)
	}
	if read(t, filepath.Join(home, "ok.txt")) != "ok" || read(t, filepath.Join(home, "sub/.hidden")) == "" {
		t.Error("valid items were not downloaded")
	}
	for _, p := range []string{".bash_profile", ".config"} {
		if _, err := os.Lstat(filepath.Join(home, p)); err == nil {
			t.Errorf("%s created in the home directory", p)
		}
	}
	if strings.Count(stderr, "hidden_name") != 2 {
		t.Errorf("stderr: %q", stderr)
	}
	noTemp(t, home)

	// F-246: an existing visible symlink to a hidden directory is not a way in
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".config", filepath.Join(home, "cfg")); err != nil {
		t.Fatal(err)
	}
	f, _ = newFake(t, map[string]string{"c/cfg/autostart/x.desktop": "evil"})
	f.homes = func() []string { return []string{home} }
	stderr = captureStderr(t, func() { err = f.download("dev", "c/", home+"/", true, false) })
	if err != exitError(1) || !strings.Contains(stderr, "hidden_name") {
		t.Errorf("download through ~/cfg -> .config: %v, stderr %q", err, stderr)
	}
	if _, err := os.Lstat(filepath.Join(home, ".config/autostart")); err == nil {
		t.Error("written below .config through a symlink")
	}

	other := t.TempDir()
	f, _ = newFake(t, objects)
	f.homes = func() []string { return []string{home} }
	if err := f.download("dev", "c/", other+"/", true, false); err != nil {
		t.Fatal(err)
	}
	if read(t, filepath.Join(other, ".bash_profile")) != "evil" {
		t.Error("hidden names are only skipped in the home directory")
	}
}

// F-243: a guest-planted .git with core.fsmonitor would run commands on the host as soon as git
// (or a git-aware prompt) looks at the download, so no recursive download recreates it, wherever
// it goes.
func TestDownloadNoVCSMetadata(t *testing.T) {
	objects := map[string]string{
		"c/.git/HEAD":         "ref: refs/heads/main",
		"c/.git/config":       "[core]\n\tfsmonitor = touch /tmp/pwned",
		"c/sub/.GIT/config":   "evil",
		"c/sub/.git./config":  "evil",
		"c/sub/GIT~1/config":  "evil",
		"c/deep/x/.hg/hgrc":   "evil",
		"c/deep/.svn/entries": "evil",
		"c/.git":              "gitdir: /elsewhere",
		"c/ok/.gitignore":     "fine",
		"c/ok/notes.git.txt":  "fine",
		"c/ok/git/config":     "fine",
	}
	dir := t.TempDir()
	f, _ := newFake(t, objects)
	f.homes = func() []string { return nil }
	var err error
	stderr := captureStderr(t, func() { err = f.download("dev", "c/", dir+"/", true, false) })
	if err != exitError(1) {
		t.Errorf("download with skipped items: %v, want exit 1", err)
	}
	for _, p := range []string{".git", "sub/.GIT", "sub/.git.", "sub/GIT~1", "deep/x/.hg", "deep/.svn"} {
		if _, err := os.Lstat(filepath.Join(dir, p)); err == nil {
			t.Errorf("%s was created", p)
		}
	}
	for _, p := range []string{"ok/.gitignore", "ok/notes.git.txt", "ok/git/config"} {
		if read(t, filepath.Join(dir, p)) != "fine" {
			t.Errorf("%s was not downloaded", p)
		}
	}
	if n := strings.Count(stderr, "version control metadata"); n != 8 {
		t.Errorf("%d refusals, want 8; stderr: %q", n, stderr)
	}
	noTemp(t, dir)
}

func TestUpload(t *testing.T) {
	f, fake := newFake(t, nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.upload(filepath.Join(dir, "a.txt"), "dev", "in/", false, false); err != nil {
		t.Fatal(err)
	}
	if string(fake.objects["in/a.txt"]) != "A" {
		t.Errorf("objects: %v", fake.objects)
	}
	// a top-level symlink to a regular file is followed
	if err := os.Symlink(filepath.Join(dir, "a.txt"), filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if err := f.upload(filepath.Join(dir, "ln"), "dev", "ln", false, false); err != nil || string(fake.objects["ln"]) != "A" {
		t.Errorf("top-level symlink: %v", err)
	}
	// FIFOs and devices are refused
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.upload(fifo, "dev", "fifo", false, false); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("FIFO source: %v", err)
	}
	if err := f.upload("/dev/zero", "dev", "zero", false, false); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("device source: %v", err)
	}
	// invalid key from a local name is refused before anything is sent
	bad := filepath.Join(dir, "bad‮name")
	if err := os.WriteFile(bad, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := fake.puts
	if err := f.upload(bad, "dev", "in/", false, false); err == nil || fake.puts != before {
		t.Errorf("invalid name uploaded: %v", err)
	}
}

func TestUploadRecursive(t *testing.T) {
	f, fake := newFake(t, nil)
	proj := t.TempDir()
	for _, p := range []string{"a", "sub/b"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(proj, p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(proj, p), []byte(p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(proj, "sub/ln")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(proj, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	devnull, _ := os.Open(os.DevNull)
	stderr := os.Stderr
	os.Stderr = devnull
	err := f.upload(proj, "dev", "src/", true, false)
	os.Stderr = stderr
	devnull.Close()
	if err != nil {
		t.Fatal(err)
	}
	var ks []string
	for k := range fake.objects {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	if strings.Join(ks, " ") != "src/a src/sub/b" {
		t.Errorf("uploaded %v", ks)
	}
	// more than maxEntries (3) files: refused before anything is uploaded
	for _, p := range []string{"c", "d"} {
		if err := os.WriteFile(filepath.Join(proj, p), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := fake.puts
	os.Stderr, _ = os.Open(os.DevNull)
	err = f.upload(proj, "dev", "again/", true, false)
	os.Stderr = stderr
	if err == nil || !strings.Contains(err.Error(), "too_many_entries") || fake.puts != before {
		t.Errorf("over maxEntries: %v, %d uploads", err, fake.puts-before)
	}
	if err := f.upload(proj, "dev", "src", true, false); err != exitError(2) {
		t.Errorf("recursive upload to a non-directory target: %v", err)
	}
}

func TestLsOutput(t *testing.T) {
	f, _ := newFake(t, map[string]string{"a/x": "1", "a/b/y": "22", "c": "333", "e\x1b[2Jvil": ""})
	var out strings.Builder
	f.out = &out
	devnull, _ := os.Open(os.DevNull)
	stderr := os.Stderr
	os.Stderr = devnull
	defer func() { os.Stderr = stderr; devnull.Close() }()
	if err := f.ls("dev:", false); err != nil {
		t.Fatal(err)
	}
	want := "a/\n3 1970-01-01T00:00:00Z c\n0 1970-01-01T00:00:00Z e?[2Jvil\n"
	if out.String() != want {
		t.Errorf("ls dev: =\n%s\nwant\n%s", out.String(), want)
	}
	out.Reset()
	if err := f.ls("dev:a/", false); err != nil || out.String() != "a/b/\n1 1970-01-01T00:00:00Z a/x\n" {
		t.Errorf("ls dev:a/ = %q %v", out.String(), err)
	}
	out.Reset()
	if err := f.ls("dev:a/", true); err != nil || out.String() != "2 1970-01-01T00:00:00Z a/b/y\n1 1970-01-01T00:00:00Z a/x\n" {
		t.Errorf("ls -r dev:a/ = %q %v", out.String(), err)
	}
	if err := f.ls("dev:a", false); err != exitError(2) {
		t.Errorf("prefix without /: %v", err)
	}
}

func TestPurgeConfirmation(t *testing.T) {
	f, fake := newFake(t, nil)
	devnull, _ := os.Open(os.DevNull)
	stderr := os.Stderr
	os.Stderr = devnull
	defer func() { os.Stderr = stderr; devnull.Close() }()
	if err := f.purge("dev", false, strings.NewReader("agent\n")); err == nil || fake.puts != 0 {
		t.Errorf("wrong name: %v, %d requests", err, fake.puts)
	}
	if err := f.purge("dev", false, strings.NewReader("dev\n")); err != nil || fake.puts != 1 {
		t.Errorf("typed name: %v", err)
	}
	if err := f.purge("dev", true, strings.NewReader("")); err != nil || fake.puts != 2 {
		t.Errorf("--yes: %v", err)
	}
}

// TestInterruptRemovesTemp: SIGTERM, Ctrl-C or SIGHUP during a download leaves no partial file.
func TestInterruptRemovesTemp(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) { interruptDownload(t, sig) })
	}
}

func interruptDownload(t *testing.T, sig syscall.Signal) {
	f, fake := newFake(t, map[string]string{"big": strings.Repeat("x", 1<<20)})
	fake.stalled["big"] = true
	dir := t.TempDir()
	stop := f.interruptible()
	defer stop()
	done := make(chan error, 1)
	go func() { done <- f.download("dev", "big", filepath.Join(dir, "big"), false, false) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		m, _ := filepath.Glob(filepath.Join(dir, ".sacabox-*.part"))
		if len(m) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("download never started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), sig); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Error("interrupted download succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("download did not stop on %s", sig)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestMoveSummaryCountsOnce(t *testing.T) {
	f, _ := newFake(t, nil)
	var out strings.Builder
	f.out = &out
	devnull, _ := os.Open(os.DevNull)
	stderr := os.Stderr
	os.Stderr = devnull
	defer func() { os.Stderr = stderr; devnull.Close() }()
	if err := f.copyRemote("dev", "m/", "dev", "n/", true, false, true); err != exitError(1) {
		t.Errorf("partly failed move: %v, want exit 1", err)
	}
	if out.String() != "moved 1 objects, 2 of 3 items failed\n" {
		t.Errorf("summary %q", out.String())
	}
}

// quiet sends the CLI's stderr to a file the test can read.
func quiet(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = f
	return func() string {
		os.Stderr = stderr
		f.Close()
		b, _ := os.ReadFile(f.Name())
		return string(b)
	}
}

func TestPushOutput(t *testing.T) {
	f, fake := newFake(t, nil)
	var out strings.Builder
	f.out = &out
	fake.reply = `{"pushed":["a.txt","x/e\u001b[2Jvil"],"failed":[]}`
	if err := f.push("dev", "docs/"); err != nil {
		t.Fatal(err)
	}
	if out.String() != "pushed inbox/a.txt\npushed inbox/x/e?[2Jvil\n" {
		t.Errorf("output %q", out.String())
	}
	if fake.requests[0] != `/v1/compartments/dev/push {"key":"docs/","recursive":true,"keys":null,"root":""}` {
		t.Errorf("request %q", fake.requests[0])
	}
	fake.reply = `{"pushed":[],"failed":[{"name":"a.txt","reason":"not delivered"}]}`
	done := quiet(t)
	err := f.push("dev", "docs/a.txt")
	if stderr := done(); err != exitError(1) || !strings.Contains(stderr, "inbox/a.txt: not delivered") {
		t.Errorf("failed push: %v %q", err, stderr)
	}
	if !strings.Contains(fake.requests[1], `"key":"docs/a.txt","recursive":false`) {
		t.Errorf("request %q", fake.requests[1])
	}
	for _, bad := range [][2]string{{"Dev", "a"}, {"dev", "../a"}, {"dev", "a//"}} {
		if err := f.push(bad[0], bad[1]); err == nil {
			t.Errorf("push %q %q accepted", bad[0], bad[1])
		}
	}
	if len(fake.requests) != 2 {
		t.Error("an invalid push reached the server")
	}
}

// FR-7: collect exits 1 whenever anything was not collected.
func TestCollectExitStatus(t *testing.T) {
	f, fake := newFake(t, nil)
	var out strings.Builder
	f.out = &out
	ok := `{"prefix":"collected/20261217T120000Z/","stored":["collected/20261217T120000Z/r.pdf"],` +
		`"skipped":[],"skippedCount":0,"changed":[],"cleared":["r.pdf"],"truncated":"","tarStatus":0,"clearError":""}`
	fake.reply = ok
	if err := f.collect("dev", true); err != nil {
		t.Errorf("clean collect: %v", err)
	}
	if out.String() != "stored collected/20261217T120000Z/r.pdf\n" || !strings.HasSuffix(fake.requests[0], `{"keep":true}`) {
		t.Errorf("output %q, request %q", out.String(), fake.requests[0])
	}
	for what, c := range map[string]struct{ old, new, msg string }{
		"skipped":   {`"skipped":[],"skippedCount":0`, `"skipped":[{"name":"./evil","reason":"symlink"}],"skippedCount":1`, "skipped symlink: ./evil"},
		"changed":   {`"changed":[]`, `"changed":["g"]`, "changed during collect, kept in the outbox: g"},
		"truncated": {`"truncated":""`, `"truncated":"too_many_entries"`, "truncated: too_many_entries"},
		"tar":       {`"tarStatus":0`, `"tarStatus":1`, "tar in dev exited with status 1"},
		"killed":    {`"tarStatus":0,`, `"tarStatus":null,"truncated":"idle",`, "truncated: idle"},
		"clear":     {`"cleared":["r.pdf"],"truncated":"","tarStatus":0,"clearError":""`, `"cleared":[],"truncated":"","tarStatus":0,"clearError":"busy"`, "stored 1 files; outbox not cleared: busy"},
		"partly":    {`"clearError":""`, `"clearError":"guest_error"`, "outbox only partly cleared (1 files removed): guest_error"},
	} {
		if !strings.Contains(ok, c.old) {
			t.Fatalf("%s: fixture does not contain %s", what, c.old)
		}
		fake.reply = strings.Replace(ok, c.old, c.new, 1)
		if what == "killed" {
			fake.reply = strings.Replace(fake.reply, `"truncated":"",`, "", 1)
		}
		done := quiet(t)
		err := f.collect("dev", false)
		if stderr := done(); err != exitError(1) || !strings.Contains(stderr, c.msg) {
			t.Errorf("%s: %v, stderr %q", what, err, stderr)
		}
	}
}

func TestLsFilesStatus(t *testing.T) {
	f, fake := newFake(t, nil)
	f.m.Files.Compartments = map[string]manifest.Compartment{
		"dev": {Access: "readwrite", QuotaBytes: 10 << 20}, "agent": {Access: "readonly", QuotaBytes: 1 << 20}, "new": {}}
	// orphaned compartments are not machines of the manifest and are left out
	fake.compartments = `[{"name":"dev","state":"active","access":"readwrite","quotaBytes":10485760,"usedBytes":1536,"objects":2,"running":true},
	  {"name":"agent","state":"active","access":"readonly","quotaBytes":1048576,"usedBytes":2097152,"objects":1,"running":null},
	  {"name":"old","state":"orphaned","access":null,"quotaBytes":null,"usedBytes":5,"objects":1,"running":null}]`
	status := func() string {
		var out strings.Builder
		filesStatus(context.Background(), &out, f.m, f.c)
		return out.String()
	}
	want := "\nfiles (used / quota):\n" +
		"  agent  2.0 MiB / 1.0 MiB (over quota)\n" +
		"  dev    1.5 KiB / 10.0 MiB\n" +
		"  new    not reported by sacabox-files\n"
	if got := status(); got != want {
		t.Errorf("status =\n%q\nwant\n%q", got, want)
	}

	const unavailable = "\nfiles service unavailable\n"
	// an error answered by sacabox-files (here: the peer uid check)
	fake.compartmentsStatus = 403
	fake.compartments = `{"error":"forbidden","message":"forbidden"}`
	if got := status(); got != unavailable {
		t.Errorf("forbidden: %q", got)
	}
	// an answer that is not a listing
	fake.compartmentsStatus = 0
	fake.compartments = `not json`
	if got := status(); got != unavailable {
		t.Errorf("garbage: %q", got)
	}

	// the socket refuses the user (not yet in sacabox-files-users): EACCES on connect, from a
	// new client since the old one keeps its connection
	fake.compartments = "[]"
	f.c = control.NewClient(f.c.Socket, "you")
	if os.Geteuid() != 0 {
		if err := os.Chmod(f.c.Socket, 0); err != nil {
			t.Fatal(err)
		}
		if _, err := f.c.Compartments(context.Background()); control.Code(err) != "forbidden" {
			t.Fatalf("connect after chmod 0: %v, want the EACCES hint", err)
		}
		if got := status(); got != unavailable {
			t.Errorf("EACCES: %q", got)
		}
	}

	// the service is not running: no socket
	f.c = control.NewClient(filepath.Join(t.TempDir(), "missing.sock"), "you")
	if got := status(); got != unavailable {
		t.Errorf("no socket: %q", got)
	}

	// nothing at all without files-enabled machines or with the store off on the host
	f.m.Files.Compartments = nil
	if got := status(); got != "" {
		t.Errorf("no compartments: %q", got)
	}
	f.m.Files = manifest.Files{}
	if got := status(); got != "" {
		t.Errorf("store disabled: %q", got)
	}
}

func TestLsFilesStatusTimeout(t *testing.T) {
	f, fake := newFake(t, nil)
	f.m.Files.Compartments = map[string]manifest.Compartment{"dev": {}}
	// a sacabox-files that accepts but never answers: ls gives up and still succeeds
	fake.mu.Lock()
	defer fake.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var out strings.Builder
	filesStatus(ctx, &out, f.m, f.c)
	if out.String() != "\nfiles service unavailable\n" {
		t.Errorf("timeout: %q", out.String())
	}
}
