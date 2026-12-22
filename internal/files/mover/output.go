package mover

import (
	"bytes"
	"strings"
	"sync"

	"sacabox/internal/files/keys"
)

// MaxLineBytes bounds one line of script output: a key (at most 400 bytes) plus its verb, with
// room to spare (SR-3).
const MaxLineBytes = 1100

// output reads the stdout of the move or clear script, untrusted guest output: at most max
// lines of at most MaxLineBytes each (more kills the command through stop and fails the
// operation). Only `VERB PATH` lines whose verb is expected and whose path passes the key rules
// and is one the request named count, the first answer for a path wins; everything else is
// ignored, since a compromised guest can print anything.
type output struct {
	verbs map[string]bool
	want  map[string]bool
	max   int
	stop  func()

	mu    sync.Mutex
	lines int
	buf   []byte
	got   map[string][]string
	seen  map[string]bool
	err   *Error
}

func newOutput(max int, want []string, stop func(), verbs ...string) *output {
	o := &output{verbs: map[string]bool{}, want: map[string]bool{}, max: max, stop: stop,
		got: map[string][]string{}, seen: map[string]bool{}}
	for _, v := range verbs {
		o.verbs[v] = true
	}
	for _, w := range want {
		o.want[w] = true
	}
	return o
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return 0, o.err
	}
	o.buf = append(o.buf, p...)
	for {
		i := bytes.IndexByte(o.buf, '\n')
		if i < 0 {
			break
		}
		if i > MaxLineBytes {
			return 0, o.overflow()
		}
		if o.lines++; o.lines > o.max {
			return 0, o.overflow()
		}
		o.parse(string(o.buf[:i]))
		o.buf = o.buf[i+1:]
	}
	if len(o.buf) > MaxLineBytes {
		return 0, o.overflow()
	}
	// keep the remainder small and unshared
	o.buf = append([]byte(nil), o.buf...)
	return len(p), nil
}

func (o *output) overflow() *Error {
	o.err = errorf("guest_error", "the guest script printed more than %d lines or a line over %d bytes", o.max, MaxLineBytes)
	o.buf = nil
	if o.stop != nil {
		o.stop()
	}
	return o.err
}

func (o *output) parse(line string) {
	verb, p, ok := strings.Cut(line, " ")
	if !ok || !o.verbs[verb] || !o.want[p] || o.seen[p] || keys.Check(p) != nil {
		return
	}
	o.seen[p] = true
	o.got[verb] = append(o.got[verb], p)
}

// result returns the paths reported with verb, or the overflow error.
func (o *output) result(verb string) ([]string, *Error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return nil, o.err
	}
	return append([]string{}, o.got[verb]...), nil
}
