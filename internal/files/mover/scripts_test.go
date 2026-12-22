package mover

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"sacabox/internal/files/keys"
	"sacabox/internal/incus"
)

// SR-4 / SR-18: every guest command runs as uid/gid 1000, from fixed argv, in fixed directories.
func TestCommandBuilders(t *testing.T) {
	d := guestDirs("/home/you")
	if d.inbox != "/home/you/sacabox/inbox" || d.outbox != "/home/you/sacabox/outbox" || d.staging != "/home/you/sacabox/.staging" {
		t.Fatalf("dirs %+v", d)
	}
	id := "0123456789abcdef"
	cmds := map[string]incus.ExecOpts{
		"test":    testDirCmd(d.inbox),
		"rm":      rmStagingCmd(d),
		"mkdir":   mkStagingCmd(d, id),
		"chmod":   chmodStagingCmd(d, id),
		"extract": extractCmd(d, id),
		"move":    moveCmd(d, id),
		"collect": collectCmd(d),
		"clear":   clearCmd(d),
	}
	want := map[string][]string{
		"test":    {"test", "-d", "/home/you/sacabox/inbox"},
		"rm":      {"rm", "-rf", "--", "/home/you/sacabox/.staging"},
		"mkdir":   {"mkdir", "-p", "--", "/home/you/sacabox/.staging/" + id},
		"chmod":   {"chmod", "0700", "--", "/home/you/sacabox/.staging", "/home/you/sacabox/.staging/" + id},
		"extract": {"sh", "-c", extractScript, "sh", "/home/you/sacabox/.staging/" + id},
		"move":    {"sh", "-c", moveScript, "sh", "/home/you/sacabox/.staging/" + id, "/home/you/sacabox/inbox"},
		"collect": {"tar", "-c", "-f", "-", "-C", "/home/you/sacabox/outbox", "."},
		"clear":   {"sh", "-c", clearScript, "sh"},
	}
	for name, o := range cmds {
		if o.User != 1000 || o.Group != 1000 {
			t.Errorf("%s runs as %d:%d", name, o.User, o.Group)
		}
		if !slices.Equal(o.Cmd, want[name]) {
			t.Errorf("%s: argv %q", name, o.Cmd)
		}
	}
	if cmds["clear"].Cwd != d.outbox {
		t.Errorf("clear cwd %q", cmds["clear"].Cwd)
	}
	if got := clearInput([]ClearFile{{Name: " a b\\c ", Size: 3, Mtime: 12}, {Name: "-x", Size: 0, Mtime: 0}}); got != "3\t12\t a b\\c \n0\t0\t-x\n" {
		t.Errorf("clear input %q", got)
	}
}

// The scripts pass shellcheck in POSIX sh mode; ./ci/check.sh shell sets SHELLCHECK.
func TestScriptsShellcheck(t *testing.T) {
	sc := os.Getenv("SHELLCHECK")
	if sc == "" {
		t.Skip("SHELLCHECK is not set: run ./ci/check.sh shell")
	}
	dir := t.TempDir()
	for name, script := range map[string]string{"extract": extractScript, "move": moveScript, "clear": clearScript} {
		p := filepath.Join(dir, name+".sh")
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(sc, "-s", "sh", p).CombinedOutput(); err != nil {
			t.Errorf("%s: %v\n%s", name, err, out)
		}
	}
}

func TestOutputLimits(t *testing.T) {
	stopped := false
	o := newOutput(4, []string{"a", "b c", "d"}, func() { stopped = true }, "ok", "fail")
	// chunked arbitrarily, with lines the guest should not print
	for _, chunk := range []string{"ok a\nfa", "il b c\nok zzz\n", "ok a\n"} {
		if _, err := o.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	ok, _ := o.result("ok")
	fail, _ := o.result("fail")
	if !slices.Equal(ok, []string{"a"}) || !slices.Equal(fail, []string{"b c"}) {
		t.Errorf("ok %v fail %v", ok, fail)
	}
	// a fifth line is over the limit: the command is stopped and the operation fails
	if _, err := o.Write([]byte("ok d\n")); err == nil || !stopped {
		t.Error("line limit not enforced")
	}
	if _, err := o.result("ok"); err == nil || err.Code != "guest_error" {
		t.Errorf("result after overflow: %v", err)
	}

	stopped = false
	o = newOutput(10, nil, func() { stopped = true }, "ok")
	if _, err := o.Write([]byte(strings.Repeat("x", MaxLineBytes+1))); err == nil || !stopped {
		t.Error("an endless line is not stopped")
	}
}

func FuzzOutput(f *testing.F) {
	f.Add([]byte("ok a\nfail b\nok c/d\n"), uint8(3))
	f.Add([]byte("removed x\nchanged \x1b[31m\n"), uint8(1))
	f.Fuzz(func(t *testing.T, data []byte, split uint8) {
		want := []string{"a", "b", "c/d", "x", " sp ace"}
		o := newOutput(5, want, nil, "ok", "fail")
		step := int(split)%7 + 1
		for i := 0; i < len(data); i += step {
			if _, err := o.Write(data[i:min(i+step, len(data))]); err != nil {
				break
			}
		}
		seen := map[string]bool{}
		for _, verb := range []string{"ok", "fail"} {
			got, err := o.result(verb)
			if err != nil {
				return
			}
			for _, p := range got {
				if !slices.Contains(want, p) || seen[p] || keys.Check(p) != nil {
					t.Fatalf("accepted %q", p)
				}
				seen[p] = true
			}
		}
		if o.lines > 5 {
			t.Fatalf("%d lines accepted", o.lines)
		}
	})
}
