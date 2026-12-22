package peercred

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func socketpair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	conn := func(fd int) net.Conn {
		f := os.NewFile(uintptr(fd), "sp")
		defer f.Close()
		c, err := net.FileConn(f)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	a, b := conn(fds[0]), conn(fds[1])
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func TestUIDOfSocketpair(t *testing.T) {
	a, _ := socketpair(t)
	uid, err := UID(a)
	if err != nil || uid != uint32(os.Getuid()) {
		t.Fatalf("UID = %d, %v; want %d", uid, err, os.Getuid())
	}
	ctx := ConnContext(context.Background(), a)
	if got, ok := FromContext(ctx); !ok || got != uint32(os.Getuid()) {
		t.Errorf("FromContext = %d, %v", got, ok)
	}
}

func TestUnknownPeerNeverMatches(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	ctx := ConnContext(context.Background(), c1)
	if _, ok := FromContext(ctx); ok {
		t.Error("a non-unix connection got a uid")
	}
	if _, ok := FromContext(context.Background()); ok {
		t.Error("a context without a connection got a uid")
	}
}

func TestListenMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.sock")
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	l, err := Listen(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o666 {
		t.Errorf("socket mode %v, want 0666", fi.Mode().Perm())
	}
	l.Close()
	// a regular file in the way is never removed
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(path); err == nil {
		t.Error("Listen replaced a regular file")
	}
}
