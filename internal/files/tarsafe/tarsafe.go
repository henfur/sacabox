// Package tarsafe builds, checks and parses the tar streams of push and collect. Every name
// passes the key rules; only regular files ever become objects or guest files.
//
// Collected streams come from guests and are parsed only here, by the unprivileged
// sacabox-files: the mover relays them unparsed. The mover uses CopyPush on push tars, which
// sacabox-files built, never on anything a guest produced.
package tarsafe

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"sacabox/internal/files/keys"
)

// MaxHeaderBytes bounds the header of one collected entry, PAX and GNU long names included.
const MaxHeaderBytes = 64 << 10

// Error is a refusal with an API error code (invalid_key, conflict, too_many_entries, too_large).
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

func errorf(code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// ClampTime keeps a pushed file's mtime within [1970, now + 1 day], in whole seconds.
func ClampTime(t, now time.Time) time.Time {
	lo, hi := time.Unix(0, 0), now.Add(24*time.Hour)
	switch {
	case t.Before(lo):
		t = lo
	case t.After(hi):
		t = hi
	}
	return t.Truncate(time.Second).UTC()
}

func pushHeader(name string, size int64, mtime, now time.Time) *tar.Header {
	// archive/tar writes ustar, and PAX path/size records only where ustar can't hold them
	return &tar.Header{Typeflag: tar.TypeReg, Name: name, Size: size, Mode: 0o600, ModTime: ClampTime(mtime, now)}
}

// PushWriter writes the tar of a push: regular files only, mode 0600, owner 0, no other attribute.
type PushWriter struct {
	tw  *tar.Writer
	now time.Time
}

func NewPushWriter(w io.Writer) *PushWriter {
	return &PushWriter{tw: tar.NewWriter(w), now: time.Now()}
}

// Add writes one file of exactly size bytes from body.
func (p *PushWriter) Add(name string, size int64, mtime time.Time, body io.Reader) error {
	if err := keys.Check(name); err != nil {
		return errorf("invalid_key", "invalid inbox path %q: %s", keys.Display(name), err)
	}
	if err := p.tw.WriteHeader(pushHeader(name, size, mtime, p.now)); err != nil {
		return err
	}
	n, err := io.CopyN(p.tw, body, size)
	if err == io.EOF {
		return fmt.Errorf("%s: object ended after %d of %d bytes", keys.Display(name), n, size)
	}
	return err
}

func (p *PushWriter) Close() error { return p.tw.Close() }

// pushPAX are the only PAX records a push tar may carry (what archive/tar writes for long or
// non-ASCII names, large sizes and out-of-range times).
var pushPAX = map[string]bool{"path": true, "mtime": true, "size": true}

// paths tracks the files of a push, so a file and a directory of the same name are refused.
type paths struct{ files, dirs map[string]bool }

func newPaths() *paths { return &paths{files: map[string]bool{}, dirs: map[string]bool{}} }

// add records p, or reports that it clashes with an earlier path (same name, or file vs directory).
func (s *paths) add(p string) bool {
	if s.files[p] || s.dirs[p] {
		return false
	}
	for d := parent(p); d != ""; d = parent(d) {
		if s.files[d] {
			return false
		}
	}
	s.files[p] = true
	for d := parent(p); d != "" && !s.dirs[d]; d = parent(d) {
		s.dirs[d] = true
	}
	return true
}

func parent(p string) string {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return ""
	}
	return p[:i]
}

// Conflicts reports the first path that is both a file and a parent directory of another, or ""
// (sacabox-files refuses such a push before sending anything).
func Conflicts(list []string) string {
	s := newPaths()
	for _, p := range list {
		if !s.add(p) {
			return p
		}
	}
	return ""
}

// CopyPush is the mover's re-check of a push tar: it reads src entry by entry, refuses
// anything but a plain regular file with a valid name and the records archive/tar writes, and
// writes a normalised copy of every entry to dst. If dst stops accepting data (the guest's tar
// exited), it goes on checking src to its end, discarding the data, so the verdict always
// covers the whole request. It returns the paths in order.
func CopyPush(dst io.Writer, src io.Reader, maxEntries int, maxSize int64) ([]string, error) {
	out := &stickyWriter{w: dst}
	tw := tar.NewWriter(out)
	tr := tar.NewReader(src)
	seen := newPaths()
	var list []string
	now := time.Now()
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return list, errorf("invalid_key", "malformed push tar: %s", err)
		}
		if h.Typeflag != tar.TypeReg {
			return list, errorf("invalid_key", "push tar entry %q is not a regular file", keys.Display(h.Name))
		}
		for k := range h.PAXRecords {
			if !pushPAX[k] {
				return list, errorf("invalid_key", "push tar entry %q carries a %q record", keys.Display(h.Name), keys.Display(k))
			}
		}
		if err := keys.Check(h.Name); err != nil {
			return list, errorf("invalid_key", "invalid push path %q: %s", keys.Display(h.Name), err)
		}
		if h.Size < 0 || h.Size > maxSize {
			return list, errorf("too_large", "push entry %q is larger than %d bytes", keys.Display(h.Name), maxSize)
		}
		if len(list) == maxEntries {
			return list, errorf("too_many_entries", "push tar holds more than %d files", maxEntries)
		}
		if !seen.add(h.Name) {
			return list, errorf("conflict", "push path %q clashes with another file or directory", keys.Display(h.Name))
		}
		list = append(list, h.Name)
		if err := tw.WriteHeader(pushHeader(h.Name, h.Size, h.ModTime, now)); err != nil {
			return list, err
		}
		if n, err := io.Copy(tw, tr); err != nil {
			return list, errorf("invalid_key", "push tar entry %q: %s", keys.Display(h.Name), err)
		} else if n != h.Size {
			return list, errorf("invalid_key", "push tar entry %q is short", keys.Display(h.Name))
		}
	}
	if err := tw.Close(); err != nil {
		return list, err
	}
	return list, nil
}

// stickyWriter turns into a sink after the first failed write: the reader side is gone, but
// the input must still be checked to its end.
type stickyWriter struct {
	w      io.Writer
	failed bool
}

func (s *stickyWriter) Write(p []byte) (int, error) {
	if !s.failed {
		if _, err := s.w.Write(p); err != nil {
			s.failed = true
		}
	}
	return len(p), nil
}

// Kind of a collected entry.
type Kind int

const (
	Regular Kind = iota
	Dir
	Skipped
)

// Entry is one collected tar entry after canonicalisation.
type Entry struct {
	// Name is the path relative to the outbox ("report/x.pdf"); for a skipped entry, the name as
	// the guest sent it (display it with keys.Display).
	Name   string
	Kind   Kind
	Reason string
	Size   int64
	// Mtime is the raw header time in whole seconds, what the clear step compares with stat %Y.
	Mtime int64
}

// Stop ends a collect: too_many_entries, header_too_large or stream_error.
type Stop struct {
	Reason string
	Err    error
}

func (s *Stop) Error() string { return fmt.Sprintf("%s: %v", s.Reason, s.Err) }
func (s *Stop) Unwrap() error { return s.Err }

var errHeaderTooLarge = errors.New("tar header larger than 64 KiB")

// budgetReader fails once more than budget bytes are read, while a header is being parsed.
type budgetReader struct {
	r      io.Reader
	budget int64
	limit  bool
}

func (b *budgetReader) Read(p []byte) (int, error) {
	if b.limit {
		if b.budget <= 0 {
			return 0, errHeaderTooLarge
		}
		if int64(len(p)) > b.budget {
			p = p[:b.budget]
		}
	}
	n, err := b.r.Read(p)
	if b.limit {
		b.budget -= int64(n)
	}
	return n, err
}

// CollectReader parses the tar of an outbox (`tar -c -C outbox .`), untrusted guest data.
type CollectReader struct {
	src        *budgetReader
	tr         *tar.Reader
	prefix     string
	maxEntries int
	maxSize    int64
	entries    int
	accepted   map[string]bool
	cur        *Entry
}

// NewCollectReader parses r. prefix ("collected/<stamp>/") is prepended to every name for the
// key-rule check; at most maxEntries entries are read; files over maxSize are skipped.
func NewCollectReader(r io.Reader, prefix string, maxEntries int, maxSize int64) *CollectReader {
	src := &budgetReader{r: r}
	return &CollectReader{src: src, tr: tar.NewReader(src), prefix: prefix, maxEntries: maxEntries,
		maxSize: maxSize, accepted: map[string]bool{}}
}

// headerSlack covers the padding of the previous entry and the header block itself.
const headerSlack = 2 * 512

// Next returns the next entry, io.EOF at the end of the archive, or a *Stop.
func (c *CollectReader) Next() (*Entry, error) {
	for {
		// skip what is left of the previous entry outside the header budget
		if c.cur != nil {
			if _, err := io.Copy(io.Discard, c.tr); err != nil {
				return nil, &Stop{Reason: "stream_error", Err: err}
			}
			c.cur = nil
		}
		c.src.limit, c.src.budget = true, MaxHeaderBytes+headerSlack
		h, err := c.tr.Next()
		c.src.limit = false
		switch {
		case err == io.EOF:
			return nil, io.EOF
		case errors.Is(err, errHeaderTooLarge):
			return nil, &Stop{Reason: "header_too_large", Err: err}
		case err != nil:
			return nil, &Stop{Reason: "stream_error", Err: err}
		}
		if h.Name == "." || h.Name == "./" {
			c.cur = &Entry{Kind: Dir}
			continue
		}
		if c.entries == c.maxEntries {
			return nil, &Stop{Reason: "too_many_entries", Err: fmt.Errorf("more than %d entries", c.maxEntries)}
		}
		c.entries++
		c.cur = c.classify(h)
		return c.cur, nil
	}
}

func (c *CollectReader) classify(h *tar.Header) *Entry {
	skip := func(reason string) *Entry { return &Entry{Name: h.Name, Kind: Skipped, Reason: reason} }
	var kind Kind
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeGNUSparse:
		kind = Regular
	case tar.TypeDir:
		kind = Dir
	case tar.TypeSymlink:
		return skip("symlink")
	case tar.TypeLink:
		return skip("hard link")
	case tar.TypeChar, tar.TypeBlock:
		return skip("device")
	case tar.TypeFifo:
		return skip("fifo")
	default:
		return skip("unsupported type")
	}
	name, ok := strings.CutPrefix(h.Name, "./")
	if !ok {
		return skip("invalid_name")
	}
	if kind == Dir {
		name = strings.TrimSuffix(name, "/")
	}
	if keys.Check(c.prefix+name) != nil {
		return skip("invalid_name")
	}
	if c.accepted[name] {
		return skip("duplicate")
	}
	if kind == Regular {
		if h.Size > c.maxSize {
			return skip("too_large")
		}
		if h.ModTime.Unix() < 0 {
			return skip("invalid_mtime")
		}
	}
	c.accepted[name] = true
	if kind == Dir {
		return &Entry{Name: name, Kind: Dir}
	}
	return &Entry{Name: name, Kind: Regular, Size: h.Size, Mtime: h.ModTime.Unix()}
}

// Read reads the data of the current regular entry.
func (c *CollectReader) Read(p []byte) (int, error) {
	if c.cur == nil || c.cur.Kind != Regular {
		return 0, io.EOF
	}
	return c.tr.Read(p)
}
