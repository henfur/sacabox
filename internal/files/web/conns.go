package web

import (
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	// maxConns bounds the UI's open connections (SR-3, F-216): any local user can connect to the
	// port, and without a bound they could exhaust the file descriptors the control socket and
	// the Garage and mover clients of the same process need. Beyond it, connections wait in the
	// kernel's backlog until one closes; idle and slow ones are reaped by the timeouts below.
	maxConns = 64
	// maxOtherConns is how many of them may belong to uids other than the host user and root.
	maxOtherConns = 48
	// idleTimeout closes keep-alive connections between requests.
	idleTimeout = 30 * time.Second
)

// variables so tests can shorten them
var (
	// bodyTimeout is the server's ReadTimeout: a client trickling its request, or a body nobody
	// reads (the server discards it after the response), holds a connection for at most this
	// long. It does not limit what the handler does once the body is read: net/http lifts the
	// read deadline then, so long downloads, collects and copies run on. Uploads replace it with
	// uploadIdle once their token is checked.
	bodyTimeout = time.Minute
	// uploadIdle is how long an authenticated upload may go without receiving a byte.
	uploadIdle = 2 * time.Minute
)

// limitListener lets at most cap(sem) accepted connections be open at once; Accept waits for a
// free slot before taking the next connection from the kernel. Of those, at most cap(other) may
// belong to peers that privileged does not accept (or whose uid is unknown): one more is closed
// at once, so another local user cannot take every slot and lock the host user out (F-220).
type limitListener struct {
	net.Listener
	sem   chan struct{}
	other chan struct{}
	// peerUID finds the uid of the process at the other end of an accepted connection.
	peerUID    func(local, remote net.Addr) (uint32, error)
	privileged func(uid uint32) bool
	// refused is told about every connection closed for being over the other users' allowance.
	refused func(peer string)
	done    chan struct{}
	once    sync.Once
}

func limitListen(l net.Listener, n, others int, peerUID func(local, remote net.Addr) (uint32, error),
	privileged func(uint32) bool, refused func(string)) net.Listener {
	return &limitListener{Listener: l, sem: make(chan struct{}, n), other: make(chan struct{}, others),
		peerUID: peerUID, privileged: privileged, refused: refused, done: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			<-l.sem
			return nil, err
		}
		uid, err := l.peerUID(c.LocalAddr(), c.RemoteAddr())
		if err == nil && l.privileged(uid) {
			return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
		}
		select {
		case l.other <- struct{}{}:
			return &limitConn{Conn: c, release: func() { <-l.other; <-l.sem }}, nil
		default:
		}
		peer := "addr=" + c.RemoteAddr().String() + " uid=unknown"
		if err == nil {
			peer = "addr=" + c.RemoteAddr().String() + " uid=" + strconv.FormatUint(uint64(uid), 10)
		}
		c.Close()
		l.refused(peer)
		// the slot stays ours for the next connection
	}
}
func (l *limitListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// idleBody pushes the read deadline forward on every read once armed, so an upload of any size
// works as long as data keeps coming, and a stalled one ends after uploadIdle.
type idleBody struct {
	r     io.Reader
	rc    *http.ResponseController
	armed bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	if b.armed {
		// fails only where the connection has no deadlines (tests)
		_ = b.rc.SetReadDeadline(time.Now().Add(uploadIdle))
	}
	return b.r.Read(p)
}
