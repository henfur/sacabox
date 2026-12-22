package tarsafe

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"sacabox/internal/files/keys"
)

const prefix = "collected/20261217T120000Z/"

type ent struct {
	h    tar.Header
	data string
}

func reg(name, data string) ent {
	return ent{h: tar.Header{Typeflag: tar.TypeReg, Name: name, Size: int64(len(data)), Mode: 0o644, ModTime: time.Unix(1700000000, 0)}, data: data}
}

func build(t testing.TB, es ...ent) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, e := range es {
		h := e.h
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(tw, e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type got struct {
	entries []Entry
	data    map[string]string
	err     error
}

func collect(r io.Reader, max int) got {
	c := NewCollectReader(r, prefix, max, 1<<40)
	g := got{data: map[string]string{}}
	for {
		e, err := c.Next()
		if err != nil {
			if err != io.EOF {
				g.err = err
			}
			return g
		}
		g.entries = append(g.entries, *e)
		if e.Kind == Regular {
			b, err := io.ReadAll(c)
			if err != nil {
				g.err = err
				return g
			}
			g.data[e.Name] = string(b)
		}
	}
}

func (g got) find(name string) *Entry {
	for i := range g.entries {
		if g.entries[i].Name == name {
			return &g.entries[i]
		}
	}
	return nil
}

func TestCollectTypes(t *testing.T) {
	dir := ent{h: tar.Header{Typeflag: tar.TypeDir, Name: "./report/", Mode: 0o755}}
	root := ent{h: tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: 0o755}}
	b := build(t, root, dir, reg("./report/x.pdf", "pdf"),
		ent{h: tar.Header{Typeflag: tar.TypeSymlink, Name: "./evil", Linkname: "/etc/shadow"}},
		ent{h: tar.Header{Typeflag: tar.TypeLink, Name: "./hard", Linkname: "./report/x.pdf"}},
		ent{h: tar.Header{Typeflag: tar.TypeChar, Name: "./tty", Devmajor: 4}},
		ent{h: tar.Header{Typeflag: tar.TypeBlock, Name: "./sda", Devmajor: 8}},
		ent{h: tar.Header{Typeflag: tar.TypeFifo, Name: "./fifo"}},
		reg("noprefix", "x"),
		reg("./a/../b", "x"),
		reg("./ctl\x1b[31m", "x"),
		reg("./bidi‮fdp.exe", "x"),
		reg("./report/x.pdf", "second"),
	)
	g := collect(bytes.NewReader(b), 100)
	if g.err != nil {
		t.Fatal(g.err)
	}
	if e := g.find("report/x.pdf"); e == nil || e.Kind != Regular || e.Size != 3 || e.Mtime != 1700000000 {
		t.Errorf("regular file: %+v", e)
	}
	if g.data["report/x.pdf"] != "pdf" {
		t.Errorf("data %q", g.data["report/x.pdf"])
	}
	if e := g.find("report"); e == nil || e.Kind != Dir {
		t.Errorf("directory: %+v", e)
	}
	want := map[string]string{"./evil": "symlink", "./hard": "hard link", "./tty": "device", "./sda": "device",
		"./fifo": "fifo", "noprefix": "invalid_name", "./a/../b": "invalid_name", "./ctl\x1b[31m": "invalid_name",
		"./bidi‮fdp.exe": "invalid_name", "./report/x.pdf": "duplicate"}
	for name, reason := range want {
		e := g.find(name)
		if e == nil || e.Kind != Skipped || e.Reason != reason {
			t.Errorf("%q: got %+v, want skipped %s", name, e, reason)
		}
	}
	// the root entry is not an entry
	if len(g.entries) != 12 {
		t.Errorf("%d entries: %+v", len(g.entries), g.entries)
	}
}

// A relative path that is valid alone but too long once collected/<stamp>/ is added.
func TestCollectPrefixCountsInKeyLength(t *testing.T) {
	// 400 bytes alone, over 400 with collected/<stamp>/: skipped, so it stays in the outbox
	name := strings.Repeat("a", 200) + "/" + strings.Repeat("b", 199)
	fits := strings.Repeat("c", 200) + "/" + strings.Repeat("d", 400-len(prefix)-201)
	if keys.Check(name) != nil || len(name) != 400 || len(prefix+fits) != 400 {
		t.Fatal("test names wrong")
	}
	g := collect(bytes.NewReader(build(t, reg("./"+name, "x"), reg("./"+fits, "y"))), 100)
	if e := g.find("./" + name); e == nil || e.Reason != "invalid_name" {
		t.Errorf("got %+v", g.entries)
	}
	if e := g.find(fits); e == nil || e.Kind != Regular {
		t.Errorf("a 400-byte final key was refused: %+v", g.entries)
	}
}

func TestCollectPAXAndLongNames(t *testing.T) {
	long := "./" + strings.Repeat("n", 200) + "/café.txt"
	ignored := ent{data: "x", h: tar.Header{Typeflag: tar.TypeReg, Name: "./x", Size: 1, ModTime: time.Unix(5, 0),
		Format: tar.FormatPAX, Uname: "root", Gname: "root", AccessTime: time.Unix(9, 0),
		PAXRecords: map[string]string{"SCHILY.xattr.user.a": "v", "LIBARCHIVE.creationtime": "1"}}}
	g := collect(bytes.NewReader(build(t, reg(long, "long"), ignored)), 100)
	if g.err != nil {
		t.Fatal(g.err)
	}
	if g.data[strings.TrimPrefix(long, "./")] != "long" || g.data["x"] != "x" {
		t.Errorf("entries %+v", g.entries)
	}
}

func TestCollectFractionalAndFutureMtime(t *testing.T) {
	frac := ent{h: tar.Header{Typeflag: tar.TypeReg, Name: "./f", Size: 1, Format: tar.FormatPAX,
		ModTime: time.Unix(12, 700_000_000)}, data: "f"}
	future := reg("./y", "y")
	future.h.ModTime = time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	old := reg("./old", "o")
	old.h.ModTime = time.Unix(-10, 0)
	old.h.Format = tar.FormatPAX
	g := collect(bytes.NewReader(build(t, frac, future, old)), 100)
	if e := g.find("f"); e == nil || e.Mtime != 12 {
		t.Errorf("fractional mtime: %+v", e)
	}
	if e := g.find("y"); e == nil || e.Mtime != future.h.ModTime.Unix() {
		t.Errorf("future mtime: %+v", e)
	}
	if e := g.find("./old"); e == nil || e.Reason != "invalid_mtime" {
		t.Errorf("negative mtime: %+v", e)
	}
}

// headerOnly writes a header for a large entry without its data, as a fake stream would start.
func headerOnly(t *testing.T, format tar.Format, size int64) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "./big", Size: size, Format: format, ModTime: time.Unix(1, 0)}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestCollectLargeSizeEncodings(t *testing.T) {
	const nine = 9 << 30
	for _, f := range []tar.Format{tar.FormatPAX, tar.FormatGNU} {
		c := NewCollectReader(bytes.NewReader(headerOnly(t, f, nine)), prefix, 10, 156<<30)
		e, err := c.Next()
		if err != nil || e.Kind != Regular || e.Size != nine {
			t.Errorf("%v: %+v %v", f, e, err)
		}
		// beyond the maximum object size the entry is skipped, not stored
		c = NewCollectReader(bytes.NewReader(headerOnly(t, f, nine)), prefix, 10, 8<<30)
		if e, err := c.Next(); err != nil || e.Reason != "too_large" {
			t.Errorf("%v over the limit: %+v %v", f, e, err)
		}
	}
}

func TestCollectLimits(t *testing.T) {
	// entry maxEntries+1 stops the collect; directories and skipped entries count too
	b := build(t, reg("./a", "1"), ent{h: tar.Header{Typeflag: tar.TypeDir, Name: "./d/"}},
		ent{h: tar.Header{Typeflag: tar.TypeSymlink, Name: "./l", Linkname: "x"}}, reg("./b", "2"))
	g := collect(bytes.NewReader(b), 3)
	var stop *Stop
	if !errors.As(g.err, &stop) || stop.Reason != "too_many_entries" || len(g.entries) != 3 {
		t.Errorf("too many: %v %+v", g.err, g.entries)
	}

	big := ent{h: tar.Header{Typeflag: tar.TypeReg, Name: "./p", Size: 1, Format: tar.FormatPAX,
		PAXRecords: map[string]string{"SCHILY.xattr.user.big": strings.Repeat("v", 70<<10)}}, data: "p"}
	g = collect(bytes.NewReader(build(t, reg("./a", "1"), big)), 100)
	if !errors.As(g.err, &stop) || stop.Reason != "header_too_large" || g.data["a"] != "1" {
		t.Errorf("large header: %v %+v", g.err, g.entries)
	}

	full := build(t, reg("./a", "1"), reg("./b", strings.Repeat("b", 4000)))
	// cut inside the data of b, then inside its header
	for _, cut := range []int{2048, 1024 + 100} {
		g = collect(bytes.NewReader(full[:cut]), 100)
		if g.err == nil {
			t.Errorf("cut at %d: no error, %+v", cut, g.entries)
		}
		if g.data["a"] != "1" {
			t.Errorf("cut at %d: complete entry lost", cut)
		}
	}
	// garbage is a stream error, never a panic
	g = collect(strings.NewReader(strings.Repeat("\xff", 2048)), 100)
	if !errors.As(g.err, &stop) || stop.Reason != "stream_error" {
		t.Errorf("garbage: %v", g.err)
	}
}

func TestPushWriterRoundTrip(t *testing.T) {
	var b bytes.Buffer
	pw := NewPushWriter(&b)
	long := strings.Repeat("dir/", 20) + strings.Repeat("n", 100) + "café"
	for _, f := range []struct {
		name string
		t    time.Time
	}{{"a.txt", time.Unix(1700000000, 123)}, {long, time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)}, {"old", time.Unix(-5, 0)}} {
		if err := pw.Add(f.name, 3, f.t, strings.NewReader("abcdef")); err != nil {
			t.Fatal(err)
		}
	}
	if err := pw.Add("../x", 1, time.Now(), strings.NewReader("x")); err == nil {
		t.Error("invalid name written")
	}
	if err := pw.Add("short", 10, time.Now(), strings.NewReader("x")); err == nil {
		t.Error("short body accepted")
	}
	var out bytes.Buffer
	list, err := CopyPush(&out, bytes.NewReader(b.Bytes()[:b.Len()]), 10, 1<<30)
	// the failed "short" entry left a broken tail: only the three good entries are complete
	if len(list) < 3 || list[0] != "a.txt" || list[1] != long || list[2] != "old" {
		t.Fatalf("paths %v %v", list, err)
	}
	tr := tar.NewReader(&out)
	for i := 0; i < 3; i++ {
		h, err := tr.Next()
		if err != nil {
			t.Fatal(err)
		}
		if h.Mode != 0o600 || h.Uid != 0 || h.Gid != 0 || h.Typeflag != tar.TypeReg || h.Size != 3 {
			t.Errorf("%s: mode %o uid %d type %c size %d", h.Name, h.Mode, h.Uid, h.Typeflag, h.Size)
		}
		if h.ModTime.After(time.Now().Add(25*time.Hour)) || h.ModTime.Before(time.Unix(0, 0)) || h.ModTime.Nanosecond() != 0 {
			t.Errorf("%s: mtime %v not clamped", h.Name, h.ModTime)
		}
		for k := range h.PAXRecords {
			if !pushPAX[k] {
				t.Errorf("%s: record %s", h.Name, k)
			}
		}
	}
}

func TestCopyPushRefuses(t *testing.T) {
	cases := map[string]struct {
		es   []ent
		code string
	}{
		"symlink":   {[]ent{{h: tar.Header{Typeflag: tar.TypeSymlink, Name: "a", Linkname: "/etc"}}}, "invalid_key"},
		"directory": {[]ent{{h: tar.Header{Typeflag: tar.TypeDir, Name: "a/"}}}, "invalid_key"},
		"dotdot":    {[]ent{reg("../a", "x")}, "invalid_key"},
		"absolute":  {[]ent{reg("/etc/passwd", "x")}, "invalid_key"},
		"control":   {[]ent{reg("a\nb", "x")}, "invalid_key"},
		"xattr": {[]ent{{h: tar.Header{Typeflag: tar.TypeReg, Name: "a", Format: tar.FormatPAX,
			PAXRecords: map[string]string{"SCHILY.xattr.security.capability": "x"}}}}, "invalid_key"},
		"file and dir": {[]ent{reg("a", "x"), reg("a/b", "y")}, "conflict"},
		"dir and file": {[]ent{reg("a/b", "x"), reg("a", "y")}, "conflict"},
		"duplicate":    {[]ent{reg("a", "x"), reg("a", "y")}, "conflict"},
		"too many":     {[]ent{reg("a", "x"), reg("b", "y"), reg("c", "z")}, "too_many_entries"},
		"too large":    {[]ent{reg("a", strings.Repeat("x", 200))}, "too_large"},
	}
	for name, c := range cases {
		_, err := CopyPush(io.Discard, bytes.NewReader(build(t, c.es...)), 2, 100)
		var e *Error
		if !errors.As(err, &e) || e.Code != c.code {
			t.Errorf("%s: got %v, want %s", name, err, c.code)
		}
	}
	if _, err := CopyPush(io.Discard, strings.NewReader("not a tar at all, not a tar at all"), 2, 100); err == nil {
		t.Error("garbage accepted")
	}
}

type failingWriter struct{ n int }

func (f *failingWriter) Write(p []byte) (int, error) {
	if f.n += len(p); f.n > 1024 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

// When the guest stops reading, the rest of the request is still checked.
func TestCopyPushChecksAfterReaderGone(t *testing.T) {
	b := build(t, reg("a", strings.Repeat("x", 4096)), reg("b", "y"), reg("b/c", "z"))
	_, err := CopyPush(&failingWriter{}, bytes.NewReader(b), 10, 1<<20)
	var e *Error
	if !errors.As(err, &e) || e.Code != "conflict" {
		t.Errorf("got %v, want conflict", err)
	}
	if list, err := CopyPush(&failingWriter{}, bytes.NewReader(build(t, reg("a", strings.Repeat("x", 4096)), reg("b", "y"))), 10, 1<<20); err != nil || len(list) != 2 {
		t.Errorf("valid tar: %v %v", list, err)
	}
}

func TestConflicts(t *testing.T) {
	for list, want := range map[string]string{"a b c/d": "", "a a/b": "a/b", "a/b a": "a", "x/y x/y": "x/y", "a/b a/c a/b/c": "a/b/c"} {
		if got := Conflicts(strings.Fields(list)); got != want {
			t.Errorf("%s: got %q, want %q", list, got, want)
		}
	}
}

func FuzzCollect(f *testing.F) {
	f.Add(build(f, reg("./a", "1"), ent{h: tar.Header{Typeflag: tar.TypeDir, Name: "./d/"}}, reg("./d/b", "22")))
	f.Add(build(f, ent{h: tar.Header{Typeflag: tar.TypeSymlink, Name: "./l", Linkname: "/etc"}}))
	f.Add(build(f, ent{h: tar.Header{Typeflag: tar.TypeReg, Name: "./" + strings.Repeat("p", 120), Size: 1, Format: tar.FormatPAX,
		PAXRecords: map[string]string{"SCHILY.xattr.user.a": "v"}}, data: "x"}))
	f.Add(build(f, ent{h: tar.Header{Typeflag: tar.TypeReg, Name: "./" + strings.Repeat("g", 120), Size: 1, Format: tar.FormatGNU}, data: "x"}))
	f.Fuzz(func(t *testing.T, data []byte) {
		c := NewCollectReader(bytes.NewReader(data), prefix, 50, 1<<20)
		n := 0
		for {
			e, err := c.Next()
			if err != nil {
				var stop *Stop
				if err != io.EOF && !errors.As(err, &stop) {
					t.Fatalf("unexpected error type %T: %v", err, err)
				}
				return
			}
			n++
			if n > 50 {
				t.Fatal("more entries than the limit")
			}
			switch e.Kind {
			case Regular, Dir:
				if err := keys.Check(prefix + e.Name); err != nil {
					t.Fatalf("accepted invalid name %q: %v", e.Name, err)
				}
				if e.Kind == Regular && (e.Size < 0 || e.Size > 1<<20 || e.Mtime < 0) {
					t.Fatalf("accepted entry %+v", e)
				}
				if e.Kind == Regular {
					got, _ := io.Copy(io.Discard, c)
					if got > e.Size {
						t.Fatalf("%q: read %d bytes, header says %d", e.Name, got, e.Size)
					}
				}
			case Skipped:
				if e.Reason == "" {
					t.Fatal("skipped without a reason")
				}
			}
		}
	})
}

func FuzzCopyPush(f *testing.F) {
	f.Add(build(f, reg("a", "1"), reg("d/b", "22")))
	f.Add(build(f, reg("a", "1"), reg("a/b", "22")))
	f.Fuzz(func(t *testing.T, data []byte) {
		var out bytes.Buffer
		list, err := CopyPush(&out, bytes.NewReader(data), 20, 1<<20)
		if err != nil {
			return
		}
		if c := Conflicts(list); c != "" {
			t.Fatalf("accepted conflicting path %q", c)
		}
		// what reaches the guest is exactly the checked list
		tr := tar.NewReader(&out)
		for i := 0; ; i++ {
			h, err := tr.Next()
			if err == io.EOF {
				if i != len(list) {
					t.Fatalf("%d entries written, %d checked", i, len(list))
				}
				return
			}
			if err != nil {
				t.Fatalf("normalised tar unreadable: %v", err)
			}
			if h.Name != list[i] || h.Typeflag != tar.TypeReg || h.Mode != 0o600 || keys.Check(h.Name) != nil {
				t.Fatalf("written %+v", h)
			}
		}
	})
}
