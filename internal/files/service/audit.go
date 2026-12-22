package service

import (
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"sacabox/internal/files/keys"
)

// Caller identifies who asked: the interface and, for the control socket, the peer uid
// (the UI uses a random session log id, never derived from the cookie).
type Caller struct {
	Interface string
	ID        string
}

// Audit writes one line per state-changing operation and aggregated lines for denials.
// It never logs contents, cookies, codes or keys of Garage.
type Audit struct {
	log  *slog.Logger
	mu   sync.Mutex
	deny map[string]*denial
	// Window is how often a flood of denials of one kind may produce a line.
	Window time.Duration
}

type denial struct {
	last    time.Time
	count   int
	peer    string
	pending bool
}

func NewAudit(log *slog.Logger) *Audit {
	return &Audit{log: log, deny: map[string]*denial{}, Window: time.Second}
}

const maxLoggedKeys = 20

// Op logs a state-changing operation. err nil means success. extra are further attributes
// (key, value pairs); string values in them must already pass through field.
func (a *Audit) Op(c Caller, action, source, dest string, ks []string, bytes int64, err error, extra ...any) {
	result := "ok"
	if err != nil {
		result = "error"
		if e, ok := err.(*Error); ok {
			result = e.Code
		}
	}
	shown := ks[:min(len(ks), maxLoggedKeys)]
	clean := make([]string, len(shown))
	for i, k := range shown {
		clean[i] = field(k)
	}
	attrs := []any{"audit", true, "interface", c.Interface, "caller", field(c.ID), "action", action,
		"source", field(source), "destination", field(dest), "keys", clean, "moreKeys", len(ks) - len(shown),
		"bytes", bytes, "result", result}
	a.log.Info("audit", append(attrs, extra...)...)
}

// Deny logs a refused request: at most one line per Window for each reason and interface,
// carrying how many denials it stands for, so a flood cannot fill the journal.
func (a *Audit) Deny(iface, reason, peer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := iface + "\x00" + reason
	d := a.deny[k]
	now := time.Now()
	if d == nil || (!d.pending && now.Sub(d.last) >= a.Window) {
		a.deny[k] = &denial{last: now}
		a.logDenial(iface, reason, peer, 1)
		return
	}
	d.count++
	d.peer = peer
	if !d.pending {
		d.pending = true
		time.AfterFunc(a.Window-now.Sub(d.last), func() { a.flush(iface, reason) })
	}
}

func (a *Audit) flush(iface, reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := a.deny[iface+"\x00"+reason]
	a.logDenial(iface, reason, d.peer, d.count)
	*d = denial{last: time.Now()}
}

func (a *Audit) logDenial(iface, reason, peer string, count int) {
	a.log.Warn("denied", "audit", true, "interface", iface, "reason", reason, "peer", field(peer), "count", count)
}

// maxField caps every user-controlled value in an audit line (a key is at most 400 bytes,
// a NAME:KEY a little more), so no request can make a line arbitrarily long.
const maxField = 1024

const truncated = "...[truncated]"

// field sanitizes a value for the journal and truncates it, on a character boundary, past maxField bytes.
func field(s string) string {
	s = keys.Display(s)
	if len(s) <= maxField {
		return s
	}
	cut := maxField - len(truncated)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncated
}
