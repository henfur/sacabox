// Package peercred identifies the process at the other end of a Unix socket by its
// SO_PEERCRED uid, which the kernel sets at connect time and the client cannot forge.
package peercred

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"strconv"
	"syscall"
)

// LookupUID resolves a user named in the manifest. The daemons do it once at start and refuse
// to start without the user.
func LookupUID(name string) (uint32, error) {
	u, err := user.Lookup(name)
	if err != nil {
		return 0, fmt.Errorf("user %q: %w", name, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("user %q: uid %q", name, u.Uid)
	}
	return uint32(uid), nil
}

// UID returns the peer uid of a Unix socket connection.
func UID(c net.Conn) (uint32, error) {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

type ctxKey struct{}

// unknown marks a connection whose uid could not be read; it never matches an allowed uid.
const unknown = ^uint32(0)

// ConnContext is an http.Server ConnContext hook that records the peer uid of each connection.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	uid, err := UID(c)
	if err != nil {
		uid = unknown
	}
	return context.WithValue(ctx, ctxKey{}, uid)
}

// FromContext returns the uid recorded by ConnContext.
func FromContext(ctx context.Context) (uint32, bool) {
	uid, ok := ctx.Value(ctxKey{}).(uint32)
	return uid, ok && uid != unknown
}

// Listen creates a Unix socket at path (replacing a stale one) with mode 0666: the
// directory around it and the uid check are the gates, and a daemon cannot chgrp the
// socket to a group it is not in.
func Listen(path string) (net.Listener, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	// the unit's umask would otherwise strip it
	if err := os.Chmod(path, 0o666); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}
