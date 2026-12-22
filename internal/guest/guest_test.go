package guest

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sacabox/internal/files/mover/movertest"
	"sacabox/internal/incus"
)

// execFake runs guest commands locally through movertest; nothing else of Incus is used.
type execFake struct {
	incus.Server
	f *movertest.Fake
}

func (e execFake) Exec(name string, o incus.ExecOpts) (int, error) { return e.f.Exec(name, o) }

func TestTreeTar(t *testing.T) {
	src, other := t.TempDir(), t.TempDir()
	must(t, os.MkdirAll(filepath.Join(src, ".config/fish"), 0o755))
	must(t, os.WriteFile(filepath.Join(other, "config.fish"), []byte("set x 1\n"), 0o444))
	must(t, os.Symlink(filepath.Join(other, "config.fish"), filepath.Join(src, ".config/fish/config.fish")))

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	must(t, addTreeContents(tw, src, "", uid))
	must(t, tw.Close())

	got := map[string]*tar.Header{}
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		must(t, err)
		got[h.Name] = h
	}
	f := got[".config/fish/config.fish"]
	if f == nil || f.Typeflag != tar.TypeReg {
		t.Fatalf("symlink not dereferenced: %v", got)
	}
	if f.Mode != 0o644 || f.Uid != uid {
		t.Errorf("mode %o uid %d", f.Mode, f.Uid)
	}
	if got[".config/"] == nil || got[".config/fish/"] == nil {
		t.Errorf("directories missing: %v", got)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSanitized(t *testing.T) {
	var buf bytes.Buffer
	w := &sanitized{w: &buf}
	// OSC 52 clipboard write, a C1 CSI split across writes, normal UTF-8 kept
	_, _ = w.Write([]byte("ok\x1b]52;c;aGk=\x07 \xc2"))
	_, _ = w.Write([]byte("\x9b31m caf\xc3\xa9 \xc2\xa0x\r\n"))
	if got, want := buf.String(), "ok]52;c;aGk= 31m caf\xc3\xa9 \xc2\xa0x\r\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// SR-4: the prepare step runs as uid/gid 1000 with fixed argv.
func TestPrepareCommands(t *testing.T) {
	rw := PrepareCommands("/home/you", true)
	ro := PrepareCommands("/home/you", false)
	want := [][]string{
		{"test", "-d", "/home/you", "-a", "-O", "/home/you"},
		{"mkdir", "-p", "--", "/home/you/sacabox/inbox", "/home/you/sacabox/.staging", "/home/you/sacabox/outbox"},
		{"chmod", "0700", "--", "/home/you/sacabox", "/home/you/sacabox/inbox", "/home/you/sacabox/.staging", "/home/you/sacabox/outbox"},
	}
	for i, o := range rw {
		if o.User != 1000 || o.Group != 1000 || o.Cwd != "/" {
			t.Errorf("%v runs as %d:%d in %q", o.Cmd, o.User, o.Group, o.Cwd)
		}
		if !slices.Equal(o.Cmd, want[i]) {
			t.Errorf("argv %q, want %q", o.Cmd, want[i])
		}
	}
	for _, o := range ro {
		if slices.Contains(o.Cmd, "/home/you/sacabox/outbox") {
			t.Errorf("readonly machine gets an outbox: %q", o.Cmd)
		}
	}
}

// The prepare step against real tools: modes, idempotence, readonly, a missing home.
func TestPrepareFiles(t *testing.T) {
	f := movertest.New(t)
	f.Add("dev", true, true)
	home := t.TempDir()
	g := &Guest{S: execFake{f: f}, Name: "dev", User: "you", Home: home}
	// a looser mode the guest left behind is tightened
	must(t, os.MkdirAll(filepath.Join(home, "sacabox/inbox"), 0o755))
	for range 2 {
		must(t, g.PrepareFiles(true))
	}
	for _, d := range []string{"sacabox", "sacabox/inbox", "sacabox/.staging", "sacabox/outbox"} {
		fi, err := os.Stat(filepath.Join(home, d))
		if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, fi, err)
		}
	}
	ro := &Guest{S: execFake{f: f}, Name: "dev", User: "you", Home: t.TempDir()}
	must(t, ro.PrepareFiles(false))
	if _, err := os.Stat(filepath.Join(ro.Home, "sacabox/outbox")); err == nil {
		t.Error("readonly machine got an outbox")
	}
	missing := &Guest{S: execFake{f: f}, Name: "dev", User: "you", Home: filepath.Join(t.TempDir(), "nope")}
	if err := missing.PrepareFiles(true); err == nil || !strings.Contains(err.Error(), "has no home") {
		t.Errorf("missing home: %v", err)
	}
	for _, c := range f.Calls() {
		if c.User != 1000 || c.Grp != 1000 || !c.Cancelable {
			t.Errorf("%v: %d:%d cancelable=%v", c.Cmd, c.User, c.Grp, c.Cancelable)
		}
	}
}

// SR-15: a guest flooding stderr (escape sequences, 1 MiB) during prepare shows nothing on
// success-path output and at most 4 KiB, sanitized, in the error.
func TestPrepareStderrBounded(t *testing.T) {
	f := movertest.New(t)
	f.Add("dev", true, true)
	dir := t.TempDir()
	flood := `i=0
while [ $i -lt 4096 ]; do
  printf '\033[2J\033]52;c;aGk=\007\302\233 31m %0200d\n' 0 >&2
  printf '\033]0;title\007 stdout noise\n'
  i=$((i+1))
done
exit 4
`
	must(t, os.WriteFile(filepath.Join(dir, "mkdir"), []byte("#!/bin/sh\n"+flood), 0o755))
	f.Path = dir + ":" + f.Path
	g := &Guest{S: execFake{f: f}, Name: "dev", User: "you", Home: t.TempDir()}

	// nothing may reach the terminal: capture the process's stdout and stderr
	var outs []*os.File
	for _, std := range []**os.File{&os.Stdout, &os.Stderr} {
		tmp, err := os.CreateTemp(t.TempDir(), "std")
		must(t, err)
		old := *std
		*std = tmp
		defer func() { *std = old }()
		outs = append(outs, tmp)
	}
	err := g.PrepareFiles(true)
	for _, tmp := range outs {
		if fi, _ := tmp.Stat(); fi.Size() != 0 {
			t.Errorf("guest output streamed to the terminal: %d bytes", fi.Size())
		}
	}
	if err == nil || !strings.Contains(err.Error(), "exited with status 4") {
		t.Fatalf("got %v", err)
	}
	msg := err.Error()
	if len(msg) > maxStderr+300 {
		t.Errorf("message of %d bytes", len(msg))
	}
	for _, b := range []byte(msg) {
		if b < 0x20 || b == 0x7f {
			t.Fatalf("control byte %#x in %.200q", b, msg)
		}
	}
	if strings.Contains(msg, "\u009b") {
		t.Error("C1 control in the message")
	}
}

// printFake stands in for a guest whose nix-store prints out (repeated forever with flood).
type printFake struct {
	incus.Server
	out      string
	flood    bool
	canceled *bool
}

func (p printFake) Exec(_ string, o incus.ExecOpts) (int, error) {
	for {
		if _, err := io.WriteString(o.Stdout, p.out); err != nil {
			break
		}
		if !p.flood {
			return 0, nil
		}
	}
	if o.Ctx == nil {
		return -1, errors.New("unbounded command")
	}
	<-o.Ctx.Done()
	*p.canceled = true
	return -1, o.Ctx.Err()
}

func TestMissingPathsBounded(t *testing.T) {
	a, b := "/nix/store/aaaa-a", "/nix/store/bbbb-b"
	for _, tc := range []struct {
		name  string
		out   string
		flood bool
		want  []string
		fail  bool
	}{
		{"subset in order", b + "\n" + a + "\n", false, []string{a, b}, false},
		{"unrequested lines ignored", "/nix/store/zzzz-z\n" + b, false, []string{b}, false},
		{"nothing missing", "", false, nil, false},
		{"too many lines", a + "\n" + b + "\n" + a + "\n" + b + "\n", false, nil, true},
		{"endless output", "x\n", true, nil, true},
		{"endless line", "xxxxxxxx", true, nil, true},
	} {
		canceled := false
		g := &Guest{S: printFake{out: tc.out, flood: tc.flood, canceled: &canceled}, Name: "dev"}
		got, err := g.missingPaths([]string{a, b})
		if (err != nil) != tc.fail || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v", tc.name, got, err)
		}
		if tc.flood && !canceled {
			t.Errorf("%s: command not stopped", tc.name)
		}
	}
}
