package web

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
)

// listenFD is the first file descriptor systemd passes (SD_LISTEN_FDS_START).
const listenFD = 3

// SystemdListener returns the UI socket that sacabox-files.socket passes in, or nil when the
// daemon was started without one (D-74: it then serves the control API only). The daemon never
// opens a TCP socket itself (it may not: RestrictAddressFamilies=AF_UNIX), and refuses a passed
// socket that is not TCP on exactly 127.0.0.1:port.
func SystemdListener(port int) (net.Listener, error) {
	fds, pid := os.Getenv("LISTEN_FDS"), os.Getenv("LISTEN_PID")
	if fds == "" {
		return nil, nil
	}
	// not passed on to anything we start
	os.Unsetenv("LISTEN_FDS")
	os.Unsetenv("LISTEN_PID")
	os.Unsetenv("LISTEN_FDNAMES")
	if pid != strconv.Itoa(os.Getpid()) {
		return nil, fmt.Errorf("socket activation: LISTEN_PID %q is not this process", pid)
	}
	if fds != "1" {
		return nil, fmt.Errorf("socket activation: expected one socket, got LISTEN_FDS=%q", fds)
	}
	f := os.NewFile(listenFD, "sacabox-files.socket")
	defer f.Close()
	l, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("socket activation: %w", err)
	}
	if err := CheckAddr(l.Addr(), port); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// CheckAddr accepts only a TCP listener on 127.0.0.1:port (SR-6).
func CheckAddr(a net.Addr, port int) error {
	t, ok := a.(*net.TCPAddr)
	if !ok || !t.IP.Equal(net.IPv4(127, 0, 0, 1)) || t.IP.To4() == nil || t.Port != port {
		return errors.New("socket activation: the UI socket must be TCP on 127.0.0.1:" + strconv.Itoa(port) + ", got " + a.Network() + " " + a.String())
	}
	return nil
}
