package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/keys"
	"sacabox/internal/files/mover"
	"sacabox/internal/files/tarsafe"
)

// Mover is the client of sacabox-files-mover (mover.Client).
type Mover interface {
	Status(ctx context.Context, name string) (bool, error)
	Push(ctx context.Context, name string, tar io.Reader) (*mover.PushResult, error)
	Collect(ctx context.Context, name string) (*mover.Collection, error)
	Clear(ctx context.Context, name string, files []mover.ClearFile) (*mover.ClearResult, error)
}

var (
	// StatusWait is the one deadline shared by the running-state queries of a listing.
	StatusWait = 10 * time.Second
	// TransferDeadline bounds a push or a collect (the mover kills the guest side at the same).
	TransferDeadline = time.Hour
	// IdleTimeout stops a collect whose guest sends nothing for this long.
	IdleTimeout = 60 * time.Second
)

// maxSkippedListed bounds the skipped entries a collect lists; the rest is only counted.
const maxSkippedListed = 100

var errNoMover = &Error{Code: "unavailable", Msg: "sacabox-files-mover is not running (systemctl status sacabox-files-mover)"}

// moverErr passes the mover's refusals on with their code; anything else means it is unreachable.
func moverErr(err error) *Error {
	var e *mover.Error
	switch {
	case errors.As(err, &e):
		return &Error{Code: e.Code, Msg: e.Msg}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return errorf("internal", "operation cancelled")
	}
	return errNoMover
}

// running fills in the running state of active compartments, all queried at once under one
// deadline: a stopped machine or one without an instance is false, no answer (mover down,
// unmanaged instance, timeout) is null.
func (s *Service) running(ctx context.Context, infos []Info) {
	if s.Mover == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, StatusWait)
	defer cancel()
	var wg sync.WaitGroup
	for i := range infos {
		if infos[i].State != "active" {
			continue
		}
		wg.Add(1)
		go func(info *Info) {
			defer wg.Done()
			r, err := s.Mover.Status(ctx, info.Name)
			var e *mover.Error
			switch {
			case err == nil:
				info.Running = &r
			case errors.As(err, &e) && e.Code == "not_found":
				info.Running = new(bool)
			}
		}(&infos[i])
	}
	wg.Wait()
}

// transferable checks what push and collect share: an active compartment and a mover.
func (s *Service) transferable(ctx context.Context, name string) (*comp, error) {
	c, err := s.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := writable(c); err != nil {
		return nil, err
	}
	if s.Mover == nil {
		return nil, errNoMover
	}
	return c, nil
}

// PushRequest selects what goes to the inbox: one key, a prefix with Recursive, or explicit
// Keys below Root (Send). A single key lands as its base name, others at their path relative
// to the prefix or Root.
type PushRequest struct {
	Key       string   `json:"key"`
	Recursive bool     `json:"recursive"`
	Keys      []string `json:"keys"`
	Root      string   `json:"root"`
}

type PushResult struct {
	Pushed []string        `json:"pushed"`
	Failed []mover.Failure `json:"failed"`
}

type pushItem struct {
	obj  garage.Object
	path string
}

// Push copies objects of a compartment into its machine's inbox.
func (s *Service) Push(ctx context.Context, caller Caller, name string, req PushRequest) (res *PushResult, err error) {
	res = &PushResult{Pushed: []string{}, Failed: []mover.Failure{}}
	var bytes int64
	defer func() {
		logged := err
		if logged == nil && len(res.Failed) > 0 {
			logged = errorf(res.Failed[0].Reason, "%d of %d files failed", len(res.Failed), len(res.Failed)+len(res.Pushed))
		}
		src := name + ":" + req.Key
		if req.Keys != nil {
			src = name + ":" + req.Root
		}
		s.Audit.Op(caller, "push", src, name+":inbox", res.Pushed, bytes, logged)
	}()
	c, err := s.transferable(ctx, name)
	if err != nil {
		return res, err
	}
	ctx, cancel := context.WithTimeout(ctx, TransferDeadline)
	defer cancel()
	c.purge.RLock()
	defer c.purge.RUnlock()
	if err := s.alive(c); err != nil {
		return res, err
	}
	items, err := s.pushItems(ctx, c, req, res)
	if err != nil {
		return res, err
	}
	paths := make([]string, len(items))
	for i, it := range items {
		paths[i] = it.path
	}
	if p := tarsafe.Conflicts(paths); p != "" {
		return res, errorf("conflict", "%s is both a file and a directory in the inbox: nothing pushed", keys.Display(p))
	}
	running, err := s.Mover.Status(ctx, name)
	if err != nil {
		return res, moverErr(err)
	}
	if !running {
		return res, errorf("not_running", "%s is not running; start it with `sacabox sh %s`", name, name)
	}

	// objects are fetched one by one while the mover streams them into the guest
	pr, pw := io.Pipe()
	type built struct {
		failed []mover.Failure
		bytes  int64
		err    error
	}
	done := make(chan built, 1)
	go func() {
		var b built
		b.failed, b.bytes, b.err = s.writePush(ctx, c, pw, items)
		pw.CloseWithError(b.err)
		done <- b
	}()
	mres, merr := s.Mover.Push(ctx, name, pr)
	pr.CloseWithError(io.ErrClosedPipe)
	b := <-done
	if b.err != nil && !errors.Is(b.err, io.ErrClosedPipe) {
		return res, s.storeErr(name, b.err)
	}
	if merr != nil {
		return res, moverErr(merr)
	}
	res.Pushed = mres.Written
	res.Failed = append(res.Failed, b.failed...)
	res.Failed = append(res.Failed, mres.Failed...)
	bytes = b.bytes
	return res, nil
}

// pushItems resolves a push request to objects and inbox paths, refusing it as a whole when
// it is invalid, too large or matches nothing. Explicit keys that are gone fail alone.
func (s *Service) pushItems(ctx context.Context, c *comp, req PushRequest, res *PushResult) ([]pushItem, error) {
	var items []pushItem
	switch {
	case req.Keys != nil || req.Root != "":
		if req.Key != "" || req.Recursive {
			return nil, errorf("invalid_key", "give either key or keys, not both")
		}
		if err := keys.CheckPrefix(req.Root); err != nil {
			return nil, errorf("invalid_key", "invalid root %q: %s", keys.Display(req.Root), err)
		}
		if len(req.Keys) > s.files.MaxEntries {
			return nil, errorf("too_many_entries", "more than %d keys to push", s.files.MaxEntries)
		}
		for _, k := range req.Keys {
			rel, ok := cutRoot(k, req.Root)
			if err := keys.Check(k); err != nil || !ok || keys.Check(rel) != nil {
				return nil, errorf("invalid_key", "invalid key %q below %q", keys.Display(k), keys.Display(req.Root))
			}
		}
		for _, k := range req.Keys {
			o, err := s.head(ctx, c, k)
			if err != nil {
				return nil, err
			}
			rel, _ := cutRoot(k, req.Root)
			if o == nil {
				res.Failed = append(res.Failed, mover.Failure{Name: rel, Reason: "not_found"})
				continue
			}
			items = append(items, pushItem{obj: *o, path: rel})
		}
	case keys.IsPrefix(req.Key):
		if !req.Recursive {
			return nil, errorf("invalid_key", "%s is a prefix: push it recursively", keys.Display(req.Key))
		}
		if err := keys.CheckPrefix(req.Key); err != nil {
			return nil, errorf("invalid_key", "invalid prefix %q: %s", keys.Display(req.Key), err)
		}
		objs, err := s.listAll(ctx, c, req.Key)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			items = append(items, pushItem{obj: o, path: o.Key[len(req.Key):]})
		}
	default:
		if err := keys.Check(req.Key); err != nil {
			return nil, errorf("invalid_key", "invalid key %q: %s", keys.Display(req.Key), err)
		}
		o, err := s.head(ctx, c, req.Key)
		if err != nil {
			return nil, err
		}
		if o != nil {
			items = append(items, pushItem{obj: *o, path: keys.Base(req.Key)})
		}
	}
	if len(items) == 0 {
		return nil, errorf("not_found", "nothing to push")
	}
	return items, nil
}

func cutRoot(key, root string) (string, bool) {
	if len(key) <= len(root) || key[:len(root)] != root {
		return "", false
	}
	return key[len(root):], true
}

// writePush writes the push tar. Each object is fetched only if it still has the ETag of the
// listing, and its header carries the size of that answer, so the tar stays well-formed: an
// object deleted or rewritten meanwhile fails alone (not_found, changed).
func (s *Service) writePush(ctx context.Context, c *comp, w io.Writer, items []pushItem) ([]mover.Failure, int64, error) {
	var failed []mover.Failure
	var total int64
	pw := tarsafe.NewPushWriter(w)
	for _, it := range items {
		body, o, err := s.s3.Get(ctx, c.bucket, it.obj.Key, it.obj.ETag)
		switch {
		case errors.Is(err, garage.ErrNotFound):
			failed = append(failed, mover.Failure{Name: it.path, Reason: "not_found"})
			continue
		case errors.Is(err, garage.ErrChanged):
			failed = append(failed, mover.Failure{Name: it.path, Reason: "changed"})
			continue
		case err != nil:
			return failed, total, err
		}
		err = pw.Add(it.path, o.Size, o.Modified, body)
		body.Close()
		if err != nil {
			return failed, total, err
		}
		total += o.Size
	}
	return failed, total, pw.Close()
}

// Skipped is an outbox entry a collect did not store.
type Skipped struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

type CollectResult struct {
	Prefix       string    `json:"prefix"`
	Stored       []string  `json:"stored"`
	Skipped      []Skipped `json:"skipped"`
	SkippedCount int       `json:"skippedCount"`
	// Changed and Cleared are outbox paths.
	Changed    []string `json:"changed"`
	Cleared    []string `json:"cleared"`
	Truncated  string   `json:"truncated"`
	TarStatus  *int     `json:"tarStatus"`
	ClearError string   `json:"clearError"`
}

// idleReader cancels the stream when no byte arrived for a while, so a stalled guest frees
// its write slot.
type idleReader struct {
	r     io.Reader
	d     time.Duration
	t     *time.Timer
	fired atomic.Bool
}

func newIdleReader(r io.Reader, d time.Duration, cancel func()) *idleReader {
	ir := &idleReader{r: r, d: d}
	ir.t = time.AfterFunc(d, func() { ir.fired.Store(true); cancel() })
	return ir
}

func (ir *idleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	if n > 0 && !ir.fired.Load() {
		ir.t.Reset(ir.d)
	}
	return n, err
}

// Collect stores every regular file of a readwrite machine's outbox under a fresh
// collected/<stamp>/ prefix, then (unless keep) removes from the outbox the files that did not
// change since they were read. The guest's tar stream is parsed here, never in the mover.
func (s *Service) Collect(ctx context.Context, caller Caller, name string, keep bool) (res *CollectResult, err error) {
	res = &CollectResult{Stored: []string{}, Skipped: []Skipped{}, Changed: []string{}, Cleared: []string{}}
	var bytes int64
	defer func() {
		skipped := make([]string, len(res.Skipped))
		for i, sk := range res.Skipped {
			skipped[i] = field(sk.Name) + " (" + sk.Reason + ")"
		}
		s.Audit.Op(caller, "collect", name+":outbox", name+":"+res.Prefix, res.Stored, bytes, err,
			"skipped", skipped[:min(len(skipped), maxLoggedKeys)], "skippedCount", res.SkippedCount,
			"changed", len(res.Changed), "truncated", res.Truncated, "clearError", res.ClearError)
	}()
	c, err := s.transferable(ctx, name)
	if err != nil {
		return res, err
	}
	if c.access != "readwrite" {
		return res, errorf("readonly", "collect not allowed: %s is readonly", name)
	}
	ctx, cancel := context.WithTimeout(ctx, TransferDeadline)
	defer cancel()
	c.purge.RLock()
	defer c.purge.RUnlock()
	if err := s.alive(c); err != nil {
		return res, err
	}
	// one slot for the whole run: its entries are written one at a time
	release, err := s.slot(ctx)
	if err != nil {
		return res, err
	}
	defer release()
	prefix, err := s.freshPrefix(ctx, c, time.Now().UTC().Format("20060102T150405Z"))
	if err != nil {
		return res, err
	}
	res.Prefix = prefix

	rctx, stopRead := context.WithCancel(ctx)
	defer stopRead()
	col, err := s.Mover.Collect(rctx, name)
	if err != nil {
		return res, moverErr(err)
	}
	defer col.Body.Close()
	idle := newIdleReader(col.Body, IdleTimeout, stopRead)
	defer idle.t.Stop()
	tr := tarsafe.NewCollectReader(idle, prefix, s.files.MaxEntries, garage.MaxObjectSize)
	// why the stream broke: a stall, the deadline, or the stream itself
	broken := func() string {
		switch {
		case idle.fired.Load():
			return "idle"
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return "deadline"
		}
		return "stream_error"
	}

	var stored []mover.ClearFile
	sizes := map[string]int64{}
	complete := false
	for res.Truncated == "" {
		e, err := tr.Next()
		var stop *tarsafe.Stop
		switch {
		case err == io.EOF:
			complete = true
		case errors.As(err, &stop) && stop.Reason == "stream_error":
			res.Truncated = broken()
		case errors.As(err, &stop):
			res.Truncated = stop.Reason
		case err != nil:
			res.Truncated = broken()
		}
		if err != nil {
			break
		}
		switch e.Kind {
		case tarsafe.Dir:
			continue
		case tarsafe.Skipped:
			res.SkippedCount++
			if len(res.Skipped) < maxSkippedListed {
				res.Skipped = append(res.Skipped, Skipped{Name: keys.Display(e.Name), Reason: e.Reason})
			}
			continue
		}
		key := prefix + e.Name
		n, err := s.storeCollected(ctx, c, key, e.Size, tr)
		var qe *Error
		var se *sourceError
		switch {
		case errors.Is(err, garage.ErrKeyTooLong):
			// unreachable with the key rules; if it happens, the file is skipped and stays
			res.SkippedCount++
			if len(res.Skipped) < maxSkippedListed {
				res.Skipped = append(res.Skipped, Skipped{Name: keys.Display(e.Name), Reason: "invalid_name"})
			}
		case errors.As(err, &qe) && qe.Code == "quota_exceeded":
			res.Truncated = "quota_exceeded"
		case errors.As(err, &se), err != nil && ctx.Err() != nil:
			res.Truncated = broken()
		case err != nil:
			s.log.Error("collect: storing failed", "machine", name, "key", field(key), "err", err)
			res.Truncated = "store_error"
		default:
			res.Stored = append(res.Stored, key)
			stored = append(stored, mover.ClearFile{Name: e.Name, Size: n, Mtime: e.Mtime})
			sizes[e.Name] = n
			bytes += n
		}
	}
	if complete {
		rep, err := col.Report()
		switch {
		case err != nil:
			res.Truncated = broken()
		case rep.Ended == "deadline":
			res.Truncated = "deadline"
		case rep.Ended != "eof" || rep.TarStatus == nil:
			res.Truncated = "stream_error"
		default:
			res.TarStatus = rep.TarStatus
		}
	}
	// a stopped stream closes the request: the mover kills the guest's tar
	stopRead()
	col.Body.Close()

	if keep || len(stored) == 0 {
		return res, nil
	}
	removed, changedPaths, clearErr := s.clearAll(ctx, name, stored)
	res.Cleared, res.ClearError = removed, clearErr
	changed := map[string]bool{}
	for _, p := range changedPaths {
		size, ok := sizes[p]
		if !ok {
			continue
		}
		// it may be incomplete: the file stays in the outbox for the next collect
		key := prefix + p
		unlock := s.locks.lock(c.bucket, key)
		err := s.s3.Delete(ctx, c.bucket, key)
		unlock()
		if err != nil {
			s.log.Error("collect: deleting a changed file's object failed", "machine", name, "key", field(key), "err", err)
			continue
		}
		s.removed(c, size, 1)
		bytes -= size
		res.Changed = append(res.Changed, p)
		changed[key] = true
	}
	if len(changed) > 0 {
		kept := res.Stored[:0]
		for _, k := range res.Stored {
			if !changed[k] {
				kept = append(kept, k)
			}
		}
		res.Stored = kept
	}
	return res, nil
}

var (
	// ClearBatchEntries and ClearBatchBytes bound one clear request: each batch is a request of
	// its own, with its own 60 s deadline in the mover, well under its 16 MiB body limit even
	// for names whose every byte JSON escapes to six.
	ClearBatchEntries = 1000
	ClearBatchBytes   = 4 << 20
	// ClearBusyWait is how long a clear retries while the mover still holds the machine (it
	// releases it only once it noticed the end of the collect).
	ClearBusyWait = 5 * time.Second
)

// clearAll clears the stored files batch by batch. A failed batch leaves its files in the
// outbox (their objects are complete) and does not stop the next ones; clearErr is the code of
// the first failure.
func (s *Service) clearAll(ctx context.Context, name string, files []mover.ClearFile) (removed, changed []string, clearErr string) {
	removed = []string{}
	for _, batch := range clearBatches(files, ClearBatchEntries, ClearBatchBytes) {
		cr, err := s.clearBatch(ctx, name, batch)
		if err != nil {
			if clearErr == "" {
				clearErr = moverErr(err).Code
			}
			continue
		}
		removed = append(removed, cr.Removed...)
		changed = append(changed, cr.Changed...)
	}
	return removed, changed, clearErr
}

// clearBatches splits files into batches of at most maxEntries files whose JSON encoding (as
// the mover client sends it) stays under maxBytes.
func clearBatches(files []mover.ClearFile, maxEntries, maxBytes int) [][]mover.ClearFile {
	const overhead = 64 // {"files":[...]} and separators
	var out [][]mover.ClearFile
	var cur []mover.ClearFile
	size := overhead
	for _, f := range files {
		b, _ := json.Marshal(f)
		n := len(b) + 1
		if len(cur) > 0 && (len(cur) == maxEntries || size+n > maxBytes) {
			out = append(out, cur)
			cur, size = nil, overhead
		}
		cur = append(cur, f)
		size += n
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// clearBatch sends one clear, retrying for a short while when the mover answers busy.
func (s *Service) clearBatch(ctx context.Context, name string, files []mover.ClearFile) (*mover.ClearResult, error) {
	deadline := time.Now().Add(ClearBusyWait)
	for {
		cr, err := s.Mover.Clear(ctx, name, files)
		var e *mover.Error
		if err == nil || !errors.As(err, &e) || e.Code != "busy" || time.Now().After(deadline) {
			return cr, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// storeCollected writes one collected file of known size under the quota.
func (s *Service) storeCollected(ctx context.Context, c *comp, key string, size int64, r io.Reader) (int64, error) {
	res, err := s.reserve(c, size, true, 0)
	if err != nil {
		return 0, err
	}
	unlock := s.locks.lock(c.bucket, key)
	defer unlock()
	n, err := s.s3.Put(ctx, c.bucket, key, &exactReader{r: r, left: size})
	if err != nil {
		res.release()
		return 0, err
	}
	res.commit(n, 0)
	return n, nil
}

// freshPrefix returns collected/<stamp>/, or with -2, -3... appended when that prefix exists, so a
// collect never overwrites an earlier one.
func (s *Service) freshPrefix(ctx context.Context, c *comp, stamp string) (string, error) {
	for i := 1; ; i++ {
		p := "collected/" + stamp
		if i > 1 {
			p += "-" + strconv.Itoa(i)
		}
		p += "/"
		_, objs, _, err := s.s3.List(ctx, c.bucket, p, false, "", 1)
		if err != nil {
			return "", s.storeErr(c.name, err)
		}
		if len(objs) == 0 {
			return p, nil
		}
	}
}
