// Package movertest is a fake Incus for the mover's tests: instances are entries in a map and
// commands "in the guest" run on the host, as the test's user, in a temporary home. So the
// mover's real scripts and argv run against real tools (GNU by default; set
// SACABOX_TEST_BUSYBOX to a busybox binary to run them with BusyBox applets instead).
package movertest

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"sacabox/internal/incus"
)

// Call is one command the mover ran.
type Call struct {
	Cmd        []string
	User, Grp  uint32
	Cwd        string
	Stdin      bool
	Cancelable bool
}

type Fake struct {
	mu        sync.Mutex
	instances map[string]*api.Instance
	calls     []Call
	// Path is the PATH guest commands run with.
	Path string
	// Before runs before each command, e.g. to change the "guest" between two steps.
	Before func(cmd []string)
}

// applets are the guest tools the mover and the prepare step need (architecture 4.4).
var applets = []string{"sh", "tar", "find", "mv", "mkdir", "chmod", "rm", "test", "dirname", "stat", "printf", "cat", "sleep"}

func New(t testing.TB) *Fake {
	f := &Fake{instances: map[string]*api.Instance{}, Path: os.Getenv("PATH")}
	if bb := os.Getenv("SACABOX_TEST_BUSYBOX"); bb != "" {
		dir := t.TempDir()
		for _, a := range applets {
			if err := os.Symlink(bb, filepath.Join(dir, a)); err != nil {
				t.Fatal(err)
			}
		}
		f.Path = dir
	}
	return f
}

// Add declares an instance.
func (f *Fake) Add(name string, running, managed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst := &api.Instance{Name: name, StatusCode: api.Stopped}
	inst.Config = map[string]string{}
	if running {
		inst.StatusCode = api.Running
	}
	if managed {
		inst.Config["user.sacabox.managed"] = "true"
	}
	f.instances[name] = inst
}

func (f *Fake) GetInstance(name string) (*api.Instance, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	inst, ok := f.instances[name]
	if !ok {
		return nil, "", api.StatusErrorf(http.StatusNotFound, "not found")
	}
	out := *inst
	return &out, "", nil
}

// Calls returns the commands run so far.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Call(nil), f.calls...)
}

// Reset forgets the recorded calls.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
}

// ErrNotGuestUser: the fake refuses any command that would not run as uid/gid 1000.
var ErrNotGuestUser = errors.New("movertest: command not run as uid/gid 1000")

func (f *Fake) lookPath(file string) (string, error) {
	for _, dir := range filepath.SplitList(f.Path) {
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in the guest PATH", file)
}

func (f *Fake) Exec(name string, o incus.ExecOpts) (int, error) {
	f.mu.Lock()
	f.calls = append(f.calls, Call{Cmd: append([]string(nil), o.Cmd...), User: o.User, Grp: o.Group, Cwd: o.Cwd,
		Stdin: o.Stdin != nil, Cancelable: o.Ctx != nil})
	_, ok := f.instances[name]
	before := f.Before
	f.mu.Unlock()
	if !ok {
		return -1, api.StatusErrorf(http.StatusNotFound, "not found")
	}
	if o.User != 1000 || o.Group != 1000 {
		return -1, ErrNotGuestUser
	}
	if before != nil {
		before(o.Cmd)
	}
	ctx := o.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	bin, err := f.lookPath(o.Cmd[0])
	if err != nil {
		// like a guest without the tool: the shell's "not found" status
		if o.Stderr != nil {
			fmt.Fprintln(o.Stderr, err)
		}
		return 127, nil
	}
	cmd := exec.CommandContext(ctx, bin, o.Cmd[1:]...)
	cmd.Args[0] = o.Cmd[0]
	cmd.Dir = o.Cwd
	cmd.Env = []string{"PATH=" + f.Path, "LC_ALL=C"}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = o.Stdin, o.Stdout, o.Stderr
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	if err != nil {
		return -1, fmt.Errorf("movertest: %w", err)
	}
	return 0, nil
}
