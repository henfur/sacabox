package web

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// serveTCP runs the harness's UI on a real loopback socket and returns its address. The server
// stops at the end of the test, and must do so promptly.
func serveTCP(t *testing.T, h *harness) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.srv.Port = l.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.srv.Serve(ctx, l) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Serve did not stop")
		}
	})
	return l.Addr().String()
}

// shorten sets a duration variable for one test.
func shorten(t *testing.T, v *time.Duration, d time.Duration) {
	old := *v
	*v = d
	t.Cleanup(func() { *v = old })
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// status reads one response's status code, waiting at most d; 0 means none came.
func status(c net.Conn, d time.Duration) (int, *http.Response) {
	_ = c.SetReadDeadline(time.Now().Add(d))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return 0, nil
	}
	return resp.StatusCode, resp
}

func TestServerTimeouts(t *testing.T) {
	hs := newHarness(t).srv.httpServer()
	// no WriteTimeout, and ReadTimeout only until the body is read (TestLongActionKeepsRunning)
	// or, in uploads, replaced by uploadIdle (TestUploadIdle)
	if hs.ReadHeaderTimeout != 10*time.Second || hs.IdleTimeout != idleTimeout || hs.ReadTimeout != bodyTimeout || hs.WriteTimeout != 0 ||
		hs.MaxHeaderBytes != maxHeaderBytes {
		t.Errorf("server %+v", hs)
	}
	if maxConns != 64 || idleTimeout > time.Minute || bodyTimeout > time.Minute || uploadIdle > 5*time.Minute {
		t.Errorf("limits %d %v %v %v", maxConns, idleTimeout, bodyTimeout, uploadIdle)
	}
}

// TestConnLimit: at most maxConns connections are served at once; others wait until one closes,
// and stopping the server does not hang on a waiting Accept (F-216).
func TestConnLimit(t *testing.T) {
	h := newHarness(t)
	addr := serveTCP(t, h)
	get := "GET /static/style.css HTTP/1.1\r\nHost: " + addr + "\r\n\r\n"
	conns := make([]net.Conn, maxConns)
	for i := range conns {
		conns[i] = dial(t, addr)
	}
	// every slot is taken once the first maxConns are accepted: this proves they are
	if _, err := io.WriteString(conns[0], get); err != nil {
		t.Fatal(err)
	}
	if code, _ := status(conns[0], 5*time.Second); code != 200 {
		t.Fatalf("first connection: %d", code)
	}
	extra := dial(t, addr)
	if _, err := io.WriteString(extra, get); err != nil {
		t.Fatal(err)
	}
	if code, _ := status(extra, 300*time.Millisecond); code != 0 {
		t.Fatalf("connection %d served: %d", maxConns+1, code)
	}
	conns[1].Close()
	if code, _ := status(extra, 5*time.Second); code != 200 {
		t.Errorf("waiting connection after a slot freed: %d", code)
	}
}

const testHostUID = 1000

// testPeerUID stands in for /proc/net/tcp (proctcp has the fixture tests): the peer's uid
// follows from the loopback address it connects from, so tests choose it with dialFrom.
func testPeerUID(_, remote net.Addr) (uint32, error) {
	switch remote.(*net.TCPAddr).IP.String() {
	case "127.0.0.1":
		return testHostUID, nil
	case "127.0.0.2":
		return 2000, nil
	case "127.0.0.4":
		return 0, nil
	}
	return 0, errors.New("no peer socket")
}

func dialFrom(t *testing.T, addr, ip string) net.Conn {
	t.Helper()
	d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(ip)}}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// closed reports whether the server closed c within d.
func closed(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	_, err := c.Read(make([]byte, 1))
	var ne net.Error
	return err != nil && !(errors.As(err, &ne) && ne.Timeout())
}

// TestOtherUsersConnLimit: at most maxOtherConns connections of uids other than the host user and
// root (or of unknown uid) are kept; one more is closed at once and logged, while the host user
// and root still get the remaining slots and wait for one beyond them (F-220).
func TestOtherUsersConnLimit(t *testing.T) {
	h := newHarness(t)
	addr := serveTCP(t, h)
	get := "GET /static/style.css HTTP/1.1\r\nHost: " + addr + "\r\n\r\n"
	served := func(c net.Conn) bool {
		t.Helper()
		if _, err := io.WriteString(c, get); err != nil {
			return false
		}
		code, _ := status(c, 5*time.Second)
		return code == 200
	}
	others := make([]net.Conn, maxOtherConns)
	for i := range others {
		// the last one has no socket in the table: unknown counts as another user
		ip := "127.0.0.2"
		if i == len(others)-1 {
			ip = "127.0.0.3"
		}
		others[i] = dialFrom(t, addr, ip)
		if !served(others[i]) {
			t.Fatalf("other connection %d not served", i+1)
		}
	}
	for _, ip := range []string{"127.0.0.2", "127.0.0.3"} {
		extra := dialFrom(t, addr, ip)
		if !closed(extra, 5*time.Second) {
			t.Errorf("%s: connection %d of other users not closed", ip, maxOtherConns+1)
		}
	}
	// one line for the first refusal, the second only counted (service.Audit)
	if n := strings.Count(h.logs.String(), `reason="too many connections from other users"`); n != 1 {
		t.Errorf("%d refusal lines: %s", n, h.logs)
	}
	if !strings.Contains(h.logs.String(), "uid=2000") {
		t.Errorf("refusal without uid: %s", h.logs)
	}
	// the host user and root fill the remaining slots
	own := make([]net.Conn, maxConns-maxOtherConns)
	for i := range own {
		ip := "127.0.0.1"
		if i == 0 {
			ip = "127.0.0.4"
		}
		own[i] = dialFrom(t, addr, ip)
		if !served(own[i]) {
			t.Fatalf("host connection %d not served with the other users at their limit", i+1)
		}
	}
	// beyond every slot, the host user waits instead of being refused
	wait := dialFrom(t, addr, "127.0.0.1")
	if _, err := io.WriteString(wait, get); err != nil {
		t.Fatal(err)
	}
	if code, _ := status(wait, 300*time.Millisecond); code != 0 {
		t.Fatalf("connection %d served: %d", maxConns+1, code)
	}
	// a closed connection of another user frees its slot for the waiting one, and then the
	// other users' allowance for a new connection
	others[0].Close()
	if code, _ := status(wait, 5*time.Second); code != 200 {
		t.Errorf("waiting host connection after a slot freed: %d", code)
	}
	own[1].Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if c := dialFrom(t, addr, "127.0.0.2"); served(c) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("other users' slot not reusable after a close")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLimitListenerClose(t *testing.T) {
	inner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := limitListen(inner, 1, 1, testPeerUID, func(uint32) bool { return true }, func(string) {})
	dial(t, inner.Addr().String())
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := l.Accept(); done <- err }()
	select {
	case err := <-done:
		t.Fatalf("second Accept returned with the slot taken: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	l.Close()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("Accept after Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not end a waiting Accept")
	}
	// closing a connection twice frees one slot only
	c.Close()
	c.Close()
	if n := len(l.(*limitListener).sem); n != 0 {
		t.Errorf("%d slots held", n)
	}
}

// TestBodyDeadline: a body that never arrives, read or not, holds the connection for at most
// bodyTimeout.
func TestBodyDeadline(t *testing.T) {
	shorten(t, &bodyTimeout, 200*time.Millisecond)
	h := newHarness(t)
	c, csrf := h.login()
	addr := serveTCP(t, h)
	for _, req := range []string{
		// no session: the body is never read, the server discards it
		"POST /logout HTTP/1.1\r\nHost: %s\r\nOrigin: http://%[1]s\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 100000\r\n\r\ncsrf=",
		// a session whose form never ends
		"POST /m/dev/collect HTTP/1.1\r\nHost: %s\r\nOrigin: http://%[1]s\r\nCookie: " + c.Name + "=" + c.Value +
			"\r\nContent-Type: application/x-www-form-urlencoded\r\nContent-Length: 100000\r\n\r\ncsrf=" + csrf,
	} {
		conn := dial(t, addr)
		start := time.Now()
		if _, err := fmt.Fprintf(conn, req, addr); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err := io.Copy(io.Discard, conn)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			t.Errorf("%.40q: connection still open after 5 s", req)
		} else if d := time.Since(start); d > 3*time.Second {
			t.Errorf("%.40q: closed after %v", req, d)
		}
	}
	if len(h.store.calls) != 0 {
		t.Errorf("store calls %v", h.store.calls)
	}
}

// TestLongActionKeepsRunning: once the form is read net/http lifts the read deadline, so an
// action that runs longer than ReadTimeout is not cancelled.
func TestLongActionKeepsRunning(t *testing.T) {
	shorten(t, &bodyTimeout, 100*time.Millisecond)
	h := newHarness(t)
	h.store.collectTakes = 600 * time.Millisecond
	c, csrf := h.login()
	addr := serveTCP(t, h)
	form := url.Values{"csrf": {csrf}}.Encode()
	conn := dial(t, addr)
	fmt.Fprintf(conn, "POST /m/dev/collect HTTP/1.1\r\nHost: %s\r\nOrigin: http://%[1]s\r\nCookie: %s=%s\r\n"+
		"Content-Type: application/x-www-form-urlencoded\r\nContent-Length: %d\r\n\r\n%s", addr, c.Name, c.Value, len(form), form)
	code, resp := status(conn, 5*time.Second)
	if code != 200 {
		t.Fatalf("collect: %d", code)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "collected/x/r.pdf") {
		t.Errorf("collect page: %s", body)
	}
}

// TestUploadIdle: an upload may take longer than bodyTimeout while data keeps coming, and ends
// when it stalls for uploadIdle.
func TestUploadIdle(t *testing.T) {
	shorten(t, &bodyTimeout, 300*time.Millisecond)
	shorten(t, &uploadIdle, 300*time.Millisecond)
	h := newHarness(t)
	c, csrf := h.login()
	addr := serveTCP(t, h)
	send := func(name string, stall bool) (int, time.Duration) {
		content := strings.Repeat("0123456789", 2)
		body, ct := multipartBody(t, [][3]string{{"csrf", csrf, ""}, {"destPrefix", "in/", ""}, {"file", name, content}})
		b := body.Bytes()
		i := bytes.Index(b, []byte(content))
		conn := dial(t, addr)
		start := time.Now()
		fmt.Fprintf(conn, "POST /m/dev/upload HTTP/1.1\r\nHost: %s\r\nOrigin: http://%[1]s\r\nCookie: %s=%s\r\nContent-Type: %s\r\nContent-Length: %s\r\n\r\n",
			addr, c.Name, c.Value, ct, strconv.Itoa(len(b)))
		_, _ = conn.Write(b[:i])
		// 20 bytes, one every 50 ms: a second in all, over three times bodyTimeout
		for j := i; j < i+len(content); j++ {
			if stall && j == i+5 {
				break
			}
			time.Sleep(50 * time.Millisecond)
			_, _ = conn.Write(b[j : j+1])
		}
		if !stall {
			_, _ = conn.Write(b[i+len(content):])
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		code, _ := status(conn, 5*time.Second)
		if code == 0 {
			// no response: the connection must at least be closed
			_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var ne net.Error
			if _, err := io.Copy(io.Discard, conn); errors.As(err, &ne) && ne.Timeout() {
				return -1, time.Since(start)
			}
		}
		return code, time.Since(start)
	}
	if code, d := send("slow.txt", false); code != 200 || d < time.Second || h.store.objects["dev"]["in/slow.txt"] == "" {
		t.Errorf("slow upload: %d after %v, stored %q", code, d, h.store.objects["dev"]["in/slow.txt"])
	}
	if code, d := send("stalled.txt", true); code == 200 || code == -1 || d > 3*time.Second {
		t.Errorf("stalled upload: %d after %v", code, d)
	}
	if _, ok := h.store.objects["dev"]["in/stalled.txt"]; ok {
		t.Error("stalled upload stored")
	}
}
