// Package proctcp reads the kernel's TCP socket tables (/proc/net/tcp and tcp6), which show
// every socket of the network namespace with its addresses, state and owner uid.
package proctcp

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

// States, as the tables print them.
const (
	Listen   = "0A"
	TimeWait = "06"
)

// Socket is one line of a table.
type Socket struct {
	LocalIP    net.IP
	LocalPort  int
	RemoteIP   net.IP
	RemotePort int
	State      string
	UID        uint32
	// Inode is 0 for a socket already closed by its owner, which the kernel shows as uid 0
	Inode string
}

// Parse reads a table; v6 says whether it is tcp6 (16-byte addresses).
func Parse(r io.Reader, v6 bool) ([]Socket, error) {
	var out []Socket
	sc := bufio.NewScanner(r)
	first := true
	for sc.Scan() {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(sc.Text())
		if len(fields) < 8 {
			return nil, fmt.Errorf("malformed line %q", sc.Text())
		}
		lip, lport, err := addrPort(fields[1], v6)
		if err != nil {
			return nil, err
		}
		rip, rport, err := addrPort(fields[2], v6)
		if err != nil {
			return nil, err
		}
		uid, err := strconv.ParseUint(fields[7], 10, 32)
		if err != nil {
			return nil, fmt.Errorf("malformed uid %q", fields[7])
		}
		s := Socket{LocalIP: lip, LocalPort: lport, RemoteIP: rip, RemotePort: rport, State: fields[3], UID: uint32(uid)}
		if len(fields) > 9 {
			s.Inode = fields[9]
		}
		out = append(out, s)
	}
	return out, sc.Err()
}

var errNoPeer = errors.New("no unique peer socket")

// PeerUID returns the owner of the socket at the other end of a local TCP connection whose
// accepted side has the addresses local and remote: the entry of the IPv4 table at path whose
// local address is remote and whose remote address is local. TIME_WAIT entries and sockets
// their owner already closed (inode 0) are ignored, since the kernel shows both as uid 0, and
// anything but exactly one owner is an error. It runs on every UI connection and another local
// user can grow the table, so lines are matched on their address text before anything is
// parsed (F-222).
func PeerUID(path string, local, remote net.Addr) (uint32, error) {
	l, ok1 := local.(*net.TCPAddr)
	r, ok2 := remote.(*net.TCPAddr)
	if !ok1 || !ok2 || l.IP.To4() == nil || r.IP.To4() == nil {
		return 0, fmt.Errorf("not a TCP/IPv4 connection: %v -> %v", remote, local)
	}
	want := []byte(procAddr(r) + " " + procAddr(l) + " ")
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var uid uint32
	found := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// "  sl: local remote st ...": the addresses follow the slot number
		line := sc.Bytes()
		_, rest, ok := bytes.Cut(line, []byte(": "))
		if !ok || !bytes.HasPrefix(rest, want) {
			continue
		}
		fields := strings.Fields(string(line))
		if len(fields) < 10 {
			return 0, fmt.Errorf("%s: malformed line %q", path, line)
		}
		if fields[3] == TimeWait || fields[3] == Listen || fields[9] == "0" {
			continue
		}
		u, err := strconv.ParseUint(fields[7], 10, 32)
		if err != nil {
			return 0, fmt.Errorf("%s: malformed uid %q", path, fields[7])
		}
		if found && uint32(u) != uid {
			return 0, errNoPeer
		}
		uid, found = uint32(u), true
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	if !found {
		return 0, errNoPeer
	}
	return uid, nil
}

// procAddr writes an IPv4 address and port the way the table prints them.
func procAddr(a *net.TCPAddr) string {
	return fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(a.IP.To4()), a.Port)
}

func addrPort(s string, v6 bool) (net.IP, int, error) {
	addr, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, fmt.Errorf("malformed address %q", s)
	}
	ip, err := procIP(addr, v6)
	if err != nil {
		return nil, 0, err
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return nil, 0, fmt.Errorf("malformed port %q", portHex)
	}
	return ip, int(port), nil
}

// procIP decodes the kernel's notation: the address as 32-bit words in host byte order.
func procIP(s string, v6 bool) (net.IP, error) {
	n := 4
	if v6 {
		n = 16
	}
	if len(s) != 2*n {
		return nil, fmt.Errorf("malformed address %q", s)
	}
	ip := make(net.IP, n)
	for i := 0; i < n; i += 4 {
		w, err := strconv.ParseUint(s[2*i:2*i+8], 16, 32)
		if err != nil {
			return nil, fmt.Errorf("malformed address %q", s)
		}
		binary.NativeEndian.PutUint32(ip[i:], uint32(w))
	}
	return ip, nil
}
