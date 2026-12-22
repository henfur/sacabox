package proctcp

import (
	"encoding/binary"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

func hexAddr(ip net.IP, port int) string {
	b := ip.To4()
	var s strings.Builder
	for i := 0; i < len(b); i += 4 {
		fmt.Fprintf(&s, "%08X", binary.NativeEndian.Uint32(b[i:]))
	}
	return fmt.Sprintf("%s:%04X", s.String(), port)
}

func line(local, remote *net.TCPAddr, st string, uid int) string {
	return lineInode(local, remote, st, uid, 12345)
}

func lineInode(local, remote *net.TCPAddr, st string, uid, inode int) string {
	return fmt.Sprintf("   0: %s %s %s 00000000:00000000 00:00000000 00000000 %5d        0 %d 1 0000000000000000 100 0 0 10 0\n",
		hexAddr(local.IP, local.Port), hexAddr(remote.IP, remote.Port), st, uid, inode)
}

func table(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tcp")
	if err := os.WriteFile(p, []byte(header+strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPeerUID(t *testing.T) {
	addr := func(a string, port int) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP(a), Port: port} }
	server, client := addr("127.0.0.1", 9480), addr("127.0.0.1", 40000)
	listen := line(server, addr("0.0.0.0", 0), Listen, 990)
	// the accepted side, owned by the server
	accepted := line(server, client, "01", 990)
	for _, tc := range []struct {
		name  string
		lines []string
		uid   uint32
		ok    bool
	}{
		{"peer", []string{listen, accepted, line(client, server, "01", 1000)}, 1000, true},
		{"root peer", []string{accepted, line(client, server, "08", 0)}, 0, true},
		{"no peer", []string{listen, accepted}, 0, false},
		{"other port", []string{accepted, line(addr("127.0.0.1", 40001), server, "01", 1000)}, 0, false},
		{"other address", []string{accepted, line(addr("127.0.0.2", 40000), server, "01", 1000)}, 0, false},
		{"other server port", []string{line(client, addr("127.0.0.1", 9481), "01", 1000)}, 0, false},
		// the kernel shows TIME_WAIT sockets as uid 0
		{"time wait only", []string{line(client, server, TimeWait, 0)}, 0, false},
		{"time wait ignored", []string{line(client, server, TimeWait, 0), line(client, server, "01", 2000)}, 2000, true},
		// a client closed before accept: FIN_WAIT2, uid 0, inode 0
		{"closed client", []string{accepted, lineInode(client, server, "05", 0, 0)}, 0, false},
		{"closed client ignored", []string{lineInode(client, server, "05", 0, 0), line(client, server, "01", 2000)}, 2000, true},
		{"two owners", []string{line(client, server, "01", 1000), line(client, server, "01", 2000)}, 0, false},
		// only lines for this connection are parsed (F-222); a short or broken one is an error
		{"malformed other line", []string{line(client, server, "01", 1000), "   1: 0100007F:1F40 xyz 01\n"}, 1000, true},
		{"malformed peer line", []string{fmt.Sprintf("   0: %s %s 01 x\n", hexAddr(client.IP, client.Port), hexAddr(server.IP, server.Port))}, 0, false},
		{"malformed peer uid", []string{strings.Replace(line(client, server, "01", 1000), " 1000 ", " x ", 1)}, 0, false},
	} {
		uid, err := PeerUID(table(t, tc.lines...), server, client)
		if (err == nil) != tc.ok || uid != tc.uid {
			t.Errorf("%s: %d %v", tc.name, uid, err)
		}
	}
	if _, err := PeerUID(filepath.Join(t.TempDir(), "missing"), server, client); err == nil {
		t.Error("missing table: no error")
	}
	if _, err := PeerUID(table(t), &net.UnixAddr{Name: "x"}, client); err == nil {
		t.Error("unix address: no error")
	}
}

// TestPeerUIDReal finds this process as the peer of a loopback connection in the real table.
func TestPeerUIDReal(t *testing.T) {
	if _, err := os.Stat("/proc/net/tcp"); err != nil {
		t.Skip("no /proc/net/tcp")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	s, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	uid, err := PeerUID("/proc/net/tcp", s.LocalAddr(), s.RemoteAddr())
	if err != nil || uid != uint32(os.Getuid()) {
		t.Errorf("peer uid %d %v, want %d", uid, err, os.Getuid())
	}
}

func TestParse(t *testing.T) {
	local, remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9480}, &net.TCPAddr{IP: net.IPv4(10, 20, 0, 5), Port: 443}
	socks, err := Parse(strings.NewReader(header+line(local, remote, "01", 1000)), false)
	if err != nil || len(socks) != 1 {
		t.Fatalf("%v %v", socks, err)
	}
	s := socks[0]
	if !s.LocalIP.Equal(local.IP) || s.LocalPort != 9480 || !s.RemoteIP.Equal(remote.IP) || s.RemotePort != 443 || s.State != "01" || s.UID != 1000 {
		t.Errorf("%+v", s)
	}
	for _, bad := range []string{"   0: short\n", "   0: 0100007F 00000000:0000 01 0 0 0 1000\n", "   0: 0100007F:1F40 00000000:0000 01 0 0 0 x\n"} {
		if _, err := Parse(strings.NewReader(header+bad), false); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}
