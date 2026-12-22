package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"sacabox/internal/bin"
	"sacabox/internal/files/keys"
	"sacabox/internal/files/peercred"
	"sacabox/internal/files/proctcp"
)

var (
	// procNetTCP are the kernel's TCP socket tables (IPv4, IPv6); tests point them at fixtures.
	procNetTCP = [2]string{"/proc/net/tcp", "/proc/net/tcp6"}
	loginPoll  = 500 * time.Millisecond
	loginWait  = 60 * time.Second
)

const launcherPrefix = "sacabox-files-login-"

var errNotOpened = errors.New("the browser did not open the login page; run `sacabox files --print-url` and open the URL yourself")

// openUI is `sacabox files [open] [NAME] [--print-url]`: it gets a single-use login code from
// sacabox-files and hands it to the browser through a private launcher page. The code never
// appears in a command line or an environment (SR-22).
func (f *filesCLI) openUI(name string, printURL bool) error {
	path := "/"
	if name != "" {
		if !keys.ValidName(name) {
			return fmt.Errorf("invalid machine name %q", keys.Display(name))
		}
		path = "/m/" + name + "/"
	}
	dir, dirOK := runtimeDir()
	if dirOK {
		cleanLaunchers(dir, time.Now())
	}
	port := f.m.Files.UI.Port
	allowed := map[uint32]bool{0: true}
	if uid, err := peercred.LookupUID(f.m.Files.FilesUser); err == nil {
		allowed[uid] = true
	}
	// before any code exists: the browser must reach systemd's socket, not another user's (SR-25)
	if err := checkPort(procNetTCP, port, allowed); err != nil {
		return err
	}
	grant, err := f.c.Login(f.ctx, path)
	if err != nil {
		return err
	}
	if printURL || !dirOK {
		fmt.Fprintln(f.out, grant.URL)
		return nil
	}
	page, err := writeLauncher(dir, grant.URL)
	if err != nil {
		fmt.Fprintln(f.out, grant.URL)
		return nil
	}
	defer os.Remove(page)

	cmd := exec.Command(bin.XdgOpen, page)
	// the browser may outlive us; it must not get our terminal or our signals
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		os.Remove(page)
		fmt.Fprintln(f.out, grant.URL)
		return nil
	}
	opened := make(chan error, 1)
	go func() { opened <- cmd.Wait() }()

	tick := time.NewTicker(loginPoll)
	defer tick.Stop()
	deadline := time.NewTimer(loginWait)
	defer deadline.Stop()
	for {
		select {
		case err := <-opened:
			opened = nil
			if err != nil {
				os.Remove(page)
				fmt.Fprintln(os.Stderr, "sacabox: xdg-open failed; open this URL yourself:")
				fmt.Fprintln(f.out, grant.URL)
				return nil
			}
		case <-tick.C:
			state, err := f.c.LoginState(f.ctx, grant.ID)
			if err != nil {
				return err
			}
			switch state {
			case "used":
				return nil
			case "expired":
				return errNotOpened
			}
		case <-deadline.C:
			return errNotOpened
		case <-f.ctx.Done():
			return errors.New("interrupted")
		}
	}
}

// runtimeDir is $XDG_RUNTIME_DIR when only the user can enter it: owned by them, no group or
// other access, not a symlink.
func runtimeDir() (string, bool) {
	d := os.Getenv("XDG_RUNTIME_DIR")
	if d == "" || !filepath.IsAbs(d) {
		return "", false
	}
	fi, err := os.Lstat(d)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		return "", false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return "", false
	}
	return d, true
}

// writeLauncher creates the page that sends the browser to the login URL: a new file (never
// an existing one or a symlink), readable by the user only.
func writeLauncher(dir, loginURL string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	p := filepath.Join(dir, launcherPrefix+hex.EncodeToString(b)+".html")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", err
	}
	u := html.EscapeString(loginURL)
	_, err = fmt.Fprintf(f, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="referrer" content="no-referrer">
<meta http-equiv="refresh" content="0; url=%s"><title>sacabox files</title></head>
<body><p><a href="%s">Open sacabox files</a></p></body></html>
`, u, u)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(p)
		return "", err
	}
	return p, nil
}

// cleanLaunchers removes launcher pages older than the code lifetime, left by a killed CLI.
func cleanLaunchers(dir string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, launcherPrefix+"*.html"))
	for _, p := range matches {
		fi, err := os.Lstat(p)
		if err != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) <= loginWait {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) == os.Getuid() {
			os.Remove(p)
		}
	}
}

// checkPort reads the kernel's TCP tables: some socket of an allowed uid (root, i.e. systemd, or
// sacabox-files) must listen on the UI port, and every socket that could receive connections to
// 127.0.0.1 must belong to an allowed uid. In the IPv4 table that is a socket bound to 127.0.0.1 or
// 0.0.0.0. In the IPv6 table it is one bound to ::ffff:127.0.0.1 or ::ffff:0.0.0.0, and one bound
// to :: unless an allowed IPv4 socket holds the port: Linux refuses a dual-stack :: next to it, so
// such a :: socket is IPV6_V6ONLY (which the tables do not show) and never sees IPv4 (F-217).
func checkPort(tables [2]string, port int, allowed map[uint32]bool) error {
	var ls [2][]listener
	for i, t := range tables {
		f, err := os.Open(t)
		if err != nil {
			if i == 1 && errors.Is(err, os.ErrNotExist) {
				// no IPv6 on this host
				continue
			}
			return fmt.Errorf("checking port %d: %w", port, err)
		}
		ls[i], err = listeners(f, i == 1)
		f.Close()
		if err != nil {
			return fmt.Errorf("checking port %d: %s: %w", port, t, err)
		}
	}
	lo := net.IPv4(127, 0, 0, 1)
	heldV4 := false
	for _, l := range ls[0] {
		if l.port != port || !(l.ip.Equal(lo) || l.ip.IsUnspecified()) {
			continue
		}
		if !allowed[l.uid] {
			return heldBy(port, l.uid)
		}
		heldV4 = true
	}
	found := heldV4
	for _, l := range ls[1] {
		if l.port != port {
			continue
		}
		// To4 is non-nil only for IPv4-mapped addresses, which do receive IPv4 connections
		mapped := l.ip.To4() != nil && (l.ip.Equal(lo) || l.ip.Equal(net.IPv4zero))
		if !mapped && !(l.ip.Equal(net.IPv6unspecified) && !heldV4) {
			continue
		}
		if !allowed[l.uid] {
			return heldBy(port, l.uid)
		}
		found = true
	}
	if !found {
		return fmt.Errorf("nothing listens on 127.0.0.1:%d (systemctl status sacabox-files.socket)", port)
	}
	return nil
}

func heldBy(port int, uid uint32) error {
	return fmt.Errorf("port %d is held by another user (uid %d): not opening the login page", port, uid)
}

type listener struct {
	ip   net.IP
	port int
	uid  uint32
}

// listeners parses /proc/net/tcp or tcp6 and returns the sockets in state LISTEN.
func listeners(r io.Reader, v6 bool) ([]listener, error) {
	socks, err := proctcp.Parse(r, v6)
	if err != nil {
		return nil, err
	}
	var out []listener
	for _, s := range socks {
		if s.State == proctcp.Listen {
			out = append(out, listener{ip: s.LocalIP, port: s.LocalPort, uid: s.UID})
		}
	}
	return out, nil
}
