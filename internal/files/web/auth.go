// Package web is the browser UI of sacabox-files: server-rendered pages on 127.0.0.1, no
// JavaScript. Sessions start only from single-use login codes that the control socket hands
// to the host user's `sacabox files`.
package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync"
	"time"
)

const (
	// CodeTTL is how long a login code can be redeemed.
	CodeTTL = 60 * time.Second
	// SessionTTL is the absolute lifetime of a session.
	SessionTTL = 12 * time.Hour
	// idKeep is how long a login id still reports its state (D-74).
	idKeep = 2 * time.Minute
	// maxCodes and maxSessions bound the in-memory tables; the oldest entry makes room (D-74).
	maxCodes    = 64
	maxSessions = 64
	maxPath     = 1024
)

// Session is one logged-in browser.
type Session struct {
	token   string
	CSRF    string
	LogID   string
	expires time.Time
}

type code struct {
	secret  string
	id      string
	path    string
	expires time.Time
}

type loginID struct {
	created time.Time
	used    bool
	// evicted: its code made room for a newer one before it was used
	evicted bool
}

// Auth holds login codes and sessions, in memory only: a restart logs everybody out.
type Auth struct {
	// Port is the UI port named in login URLs.
	Port int
	now  func() time.Time

	mu       sync.Mutex
	codes    []*code
	ids      map[string]*loginID
	sessions []*Session
}

func NewAuth(port int) *Auth {
	return &Auth{Port: port, now: time.Now, ids: map[string]*loginID{}}
}

func random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand never fails on Linux; refuse to go on with a weak token if it does
		panic(fmt.Sprintf("crypto/rand: %v", err))
	}
	return hex.EncodeToString(b)
}

// ValidPath accepts what POST /v1/login may name as the page after login: an absolute path
// (not //, which a browser reads as another host) of RFC 3986 path and query characters.
func ValidPath(p string) bool {
	if len(p) == 0 || len(p) > maxPath || p[0] != '/' || (len(p) > 1 && p[1] == '/') {
		return false
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case c == '%':
			if i+2 >= len(p) || !isHex(p[i+1]) || !isHex(p[i+2]) {
				return false
			}
		default:
			const allowed = "-._~!$&'()*+,;=:@/?"
			ok := false
			for j := 0; j < len(allowed); j++ {
				if c == allowed[j] {
					ok = true
				}
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

// Issue creates a single-use code (256 bits) that logs a browser in and then shows path
// (or / if path is not acceptable). The id (128 bits) only reports the code's state.
func (a *Auth) Issue(path string) (id, url string, err error) {
	if !ValidPath(path) {
		path = "/"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.expireLocked(now)
	if len(a.codes) == maxCodes {
		if l := a.ids[a.codes[0].id]; l != nil {
			l.evicted = true
		}
		a.codes = a.codes[1:]
	}
	c := &code{secret: random(32), id: random(16), path: path, expires: now.Add(CodeTTL)}
	a.codes = append(a.codes, c)
	a.ids[c.id] = &loginID{created: now}
	return c.id, "http://127.0.0.1:" + strconv.Itoa(a.Port) + "/login?code=" + c.secret, nil
}

// State reports "pending", "used" or "expired"; unknown ids are "expired".
func (a *Auth) State(id string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.expireLocked(now)
	l := a.ids[id]
	switch {
	case l == nil:
		return "expired"
	case l.used:
		return "used"
	case l.evicted || now.Sub(l.created) >= CodeTTL:
		return "expired"
	}
	return "pending"
}

// expireLocked drops expired codes and sessions, and ids past their reporting time.
func (a *Auth) expireLocked(now time.Time) {
	codes := a.codes[:0]
	for _, c := range a.codes {
		if now.Before(c.expires) {
			codes = append(codes, c)
		}
	}
	a.codes = codes
	for id, l := range a.ids {
		if now.Sub(l.created) >= idKeep {
			delete(a.ids, id)
		}
	}
	sessions := a.sessions[:0]
	for _, s := range a.sessions {
		if now.Before(s.expires) {
			sessions = append(sessions, s)
		}
	}
	a.sessions = sessions
}

// equal compares two tokens in constant time (for equal lengths; the length is not secret).
func equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Redeem exchanges a code for a new session, the path to show and the code's (non-secret) id.
// Every pending code is compared, in constant time, whatever matches.
func (a *Auth) Redeem(secret string) (*Session, string, string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.expireLocked(now)
	found := -1
	for i, c := range a.codes {
		if equal(c.secret, secret) {
			found = i
		}
	}
	if found < 0 || secret == "" {
		return nil, "", "", false
	}
	c := a.codes[found]
	a.codes = append(a.codes[:found], a.codes[found+1:]...)
	if l := a.ids[c.id]; l != nil {
		l.used = true
	}
	if len(a.sessions) == maxSessions {
		a.sessions = a.sessions[1:]
	}
	var logID [4]byte
	_, _ = rand.Read(logID[:])
	s := &Session{token: random(32), CSRF: random(32), expires: now.Add(SessionTTL),
		// for the audit log only, never derived from the cookie
		LogID: strconv.FormatUint(uint64(binary.BigEndian.Uint32(logID[:])), 16)}
	a.sessions = append(a.sessions, s)
	return s, c.path, c.id, true
}

// Session returns the live session of a cookie value, comparing every session in constant time.
func (a *Auth) Session(token string) *Session {
	if token == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expireLocked(a.now())
	var found *Session
	for _, s := range a.sessions {
		if equal(s.token, token) {
			found = s
		}
	}
	return found
}

// Drop ends a session (logout).
func (a *Auth) Drop(s *Session) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, x := range a.sessions {
		if x == s {
			a.sessions = append(a.sessions[:i], a.sessions[i+1:]...)
			return
		}
	}
}
