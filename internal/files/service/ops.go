package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/keys"
)

// Info describes one compartment for `sacabox files ls` and the UI overview.
type Info struct {
	Name       string  `json:"name"`
	State      string  `json:"state"`
	Access     *string `json:"access"`
	QuotaBytes *int64  `json:"quotaBytes"`
	UsedBytes  int64   `json:"usedBytes"`
	Objects    int64   `json:"objects"`
	// Running is null for orphans and whenever the mover gives no answer.
	Running *bool `json:"running"`
}

// Compartments lists active compartments and orphaned ws-* buckets.
func (s *Service) Compartments(ctx context.Context) ([]Info, error) {
	buckets, err := s.wsBuckets(ctx)
	if err != nil {
		return nil, s.storeErr("", err)
	}
	s.mu.Lock()
	for name := range buckets {
		if _, ok := s.comps[name]; !ok {
			s.comps[name] = &comp{name: name, bucket: keys.Bucket(name)}
		}
	}
	// orphans purged meanwhile
	for name, c := range s.comps {
		if _, ok := buckets[name]; !ok && !c.active {
			delete(s.comps, name)
		}
	}
	names := sortedNames(s.comps)
	s.mu.Unlock()

	out := make([]Info, 0, len(names))
	for _, name := range names {
		s.mu.Lock()
		c := s.comps[name]
		s.mu.Unlock()
		if c == nil {
			continue
		}
		used, n, err := s.usage(ctx, c)
		if err != nil {
			return nil, err
		}
		info := Info{Name: name, State: "orphaned", UsedBytes: used, Objects: n}
		if c.active {
			access, quota := c.access, c.quota
			info.State, info.Access, info.QuotaBytes = "active", &access, &quota
		}
		out = append(out, info)
	}
	s.running(ctx, out)
	return out, nil
}

// Listing is one page of a compartment listing. Next is an opaque token for the next page.
type Listing struct {
	Prefixes []string        `json:"prefixes"`
	Objects  []garage.Object `json:"objects"`
	Next     string          `json:"next"`
}

const MaxListLimit = 1000

func (s *Service) List(ctx context.Context, name, prefix, after string, limit int, recursive bool) (*Listing, error) {
	c, err := s.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if err := keys.CheckPrefix(prefix); err != nil {
		return nil, errorf("invalid_key", "invalid prefix %q: %s", keys.Display(prefix), err)
	}
	if limit <= 0 || limit > MaxListLimit {
		limit = MaxListLimit
	}
	prefixes, objs, next, err := s.s3.List(ctx, c.bucket, prefix, !recursive, after, int32(limit))
	if err != nil {
		return nil, s.storeErr(name, err)
	}
	if prefixes == nil {
		prefixes = []string{}
	}
	if objs == nil {
		objs = []garage.Object{}
	}
	return &Listing{Prefixes: prefixes, Objects: objs, Next: next}, nil
}

// Get opens an object for download.
func (s *Service) Get(ctx context.Context, name, key string) (io.ReadCloser, *garage.Object, error) {
	c, err := s.lookup(ctx, name)
	if err != nil {
		return nil, nil, err
	}
	if err := keys.Check(key); err != nil {
		return nil, nil, errorf("invalid_key", "invalid key %q: %s", keys.Display(key), err)
	}
	rc, o, err := s.s3.Get(ctx, c.bucket, key, "")
	if errors.Is(err, garage.ErrNotFound) {
		return nil, nil, errorf("not_found", "%s:%s not found", name, keys.Display(key))
	}
	if err != nil {
		return nil, nil, s.storeErr(name, err)
	}
	return rc, o, nil
}

// Put stores r as name:key. size is the exact length, or -1 when unknown (the quota is then
// enforced while streaming). Without force an existing object is never replaced.
func (s *Service) Put(ctx context.Context, caller Caller, name, key string, r io.Reader, size int64, force bool) (written int64, err error) {
	defer func() { s.Audit.Op(caller, "upload", "", name, []string{key}, written, err) }()
	c, err := s.lookup(ctx, name)
	if err != nil {
		return 0, err
	}
	if err := writable(c); err != nil {
		return 0, err
	}
	if err := keys.Check(key); err != nil {
		return 0, errorf("invalid_key", "invalid key %q: %s", keys.Display(key), err)
	}
	if size > garage.MaxObjectSize {
		return 0, errorf("too_large", "object larger than the maximum of %s", Human(garage.MaxObjectSize))
	}
	c.purge.RLock()
	defer c.purge.RUnlock()
	release, err := s.slot(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	unlock := s.locks.lock(c.bucket, key)
	defer unlock()

	old, err := s.head(ctx, c, key)
	if err != nil {
		return 0, err
	}
	if old != nil && !force {
		return 0, errorf("exists", "%s:%s exists (use --force to replace it)", name, keys.Display(key))
	}
	var replaced int64
	if old != nil {
		replaced = old.Size
	}
	var body io.Reader
	var res *reservation
	if size >= 0 {
		if res, err = s.reserve(c, size, old == nil, replaced); err != nil {
			return 0, err
		}
		body = &exactReader{r: r, left: size}
	} else {
		if res, err = s.reserve(c, 0, old == nil, replaced); err != nil {
			return 0, err
		}
		body = &quotaReader{r: r, res: res}
	}
	n, err := s.s3.Put(ctx, c.bucket, key, body)
	if err != nil {
		res.release()
		return 0, s.storeErr(name, err)
	}
	res.commit(n, replaced)
	return n, nil
}

var errShortBody = errors.New("body shorter than its declared size")

// sourceError marks a failed read of the data being stored. Without it, an
// io.ErrUnexpectedEOF from the source (a truncated request body or tar stream) would pass
// through io.ReadFull unchanged and look like the short last part of a complete stream to the
// S3 writer, which would then store a truncated object.
type sourceError struct{ err error }

func (e *sourceError) Error() string { return "reading the data: " + e.err.Error() }
func (e *sourceError) Unwrap() error { return e.err }

func readErr(err error) error {
	if err == nil || err == io.EOF {
		return err
	}
	return &sourceError{err: err}
}

// exactReader delivers exactly left bytes or fails.
type exactReader struct {
	r    io.Reader
	left int64
}

func (e *exactReader) Read(p []byte) (int, error) {
	if e.left == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > e.left {
		p = p[:e.left]
	}
	n, err := e.r.Read(p)
	e.left -= int64(n)
	if err == io.EOF && e.left > 0 {
		return n, &sourceError{err: errShortBody}
	}
	if e.left == 0 && err == io.EOF {
		err = nil
	}
	return n, readErr(err)
}

// reserveStep is how much quota a stream of unknown length claims before reading on.
const reserveStep = 8 << 20

// quotaReader claims quota ahead of the bytes it lets through, so concurrent streams can
// never exceed the quota together; it fails with quota_exceeded once nothing is left.
type quotaReader struct {
	r    io.Reader
	res  *reservation
	left int64
	one  [1]byte
}

func (q *quotaReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if q.left == 0 {
		q.left = q.res.grow(reserveStep)
		if q.left == 0 {
			// the quota is full: fine only if the stream is over
			n, err := q.r.Read(q.one[:])
			if n == 0 && err == io.EOF {
				return 0, io.EOF
			}
			if n == 0 && err != nil {
				return 0, readErr(err)
			}
			return 0, q.res.exceeded()
		}
	}
	if int64(len(p)) > q.left {
		p = p[:q.left]
	}
	n, err := q.r.Read(p)
	q.left -= int64(n)
	return n, readErr(err)
}

// DeleteResult lists what a delete removed.
type DeleteResult struct {
	DeletedCount int      `json:"deletedCount"`
	Deleted      []string `json:"deleted"`
}

// Delete removes one object, or with recursive every object below a prefix (at most maxEntries).
func (s *Service) Delete(ctx context.Context, caller Caller, name, key string, recursive bool) (res *DeleteResult, err error) {
	res = &DeleteResult{Deleted: []string{}}
	var bytes int64
	defer func() { s.Audit.Op(caller, "delete", name, "", res.Deleted, bytes, err) }()
	c, err := s.lookup(ctx, name)
	if err != nil {
		return res, err
	}
	if keys.IsPrefix(key) {
		if !recursive {
			return res, errorf("invalid_key", "%s is a prefix: use -r", keys.Display(key))
		}
		if err := keys.CheckPrefix(key); err != nil {
			return res, errorf("invalid_key", "invalid prefix %q: %s", keys.Display(key), err)
		}
	} else if err := keys.Check(key); err != nil {
		return res, errorf("invalid_key", "invalid key %q: %s", keys.Display(key), err)
	}
	c.purge.RLock()
	defer c.purge.RUnlock()
	if err := s.alive(c); err != nil {
		return res, err
	}

	if !keys.IsPrefix(key) {
		unlock := s.locks.lock(c.bucket, key)
		defer unlock()
		o, err := s.head(ctx, c, key)
		if err != nil {
			return res, err
		}
		if o == nil {
			return res, errorf("not_found", "%s:%s not found", name, keys.Display(key))
		}
		if err := s.s3.Delete(ctx, c.bucket, key); err != nil {
			return res, s.storeErr(name, err)
		}
		s.removed(c, o.Size, 1)
		bytes = o.Size
		res.DeletedCount, res.Deleted = 1, []string{key}
		return res, nil
	}

	objs, err := s.listAll(ctx, c, key)
	if err != nil {
		return res, err
	}
	for start := 0; start < len(objs); start += purgeBatch {
		batch := objs[start:min(start+purgeBatch, len(objs))]
		ids := make([][2]string, len(batch))
		names := make([]string, len(batch))
		var size int64
		for i, o := range batch {
			ids[i] = [2]string{c.bucket, o.Key}
			names[i] = o.Key
			size += o.Size
		}
		unlock := s.locks.lockKeys(ids...)
		err := s.s3.DeleteMany(ctx, c.bucket, names)
		unlock()
		if err != nil {
			return res, s.storeErr(name, err)
		}
		s.removed(c, size, int64(len(batch)))
		bytes += size
		res.Deleted = append(res.Deleted, names...)
		res.DeletedCount += len(batch)
	}
	return res, nil
}

// listAll lists every object below prefix, refusing more than maxEntries before anything changes.
func (s *Service) listAll(ctx context.Context, c *comp, prefix string) ([]garage.Object, error) {
	var objs []garage.Object
	tooMany := errorf("too_many_entries", "more than %d objects below %s:%s", s.files.MaxEntries, c.name, keys.Display(prefix))
	err := s.s3.Walk(ctx, c.bucket, prefix, func(o garage.Object) error {
		if len(objs) == s.files.MaxEntries {
			return tooMany
		}
		objs = append(objs, o)
		return nil
	})
	if err != nil {
		return nil, s.storeErr(c.name, err)
	}
	return objs, nil
}

// Ref names a key (or prefix) in a compartment.
type Ref struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type CopyRequest struct {
	From      Ref  `json:"from"`
	To        Ref  `json:"to"`
	Recursive bool `json:"recursive"`
	Move      bool `json:"move"`
	Force     bool `json:"force"`
}

type Copied struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type ItemError struct {
	Key     string `json:"key"`
	Error   string `json:"error"`
	Message string `json:"message"`
}

type CopyResult struct {
	Copied []Copied    `json:"copied"`
	Errors []ItemError `json:"errors"`
}

// Total counts the items of a copy once each: a move whose copy succeeded but whose source
// could not be deleted is in both Copied and Errors.
func (r *CopyResult) Total() int {
	copied := map[string]bool{}
	for _, c := range r.Copied {
		copied[c.From] = true
	}
	n := len(r.Copied)
	for _, e := range r.Errors {
		if !copied[e.Key] {
			n++
		}
	}
	return n
}

// Copy copies (or moves) objects between compartments, or within one; it is the only way
// data crosses between machines. Targets follow the rules of FR-8.
func (s *Service) Copy(ctx context.Context, caller Caller, req CopyRequest) (res *CopyResult, err error) {
	res = &CopyResult{Copied: []Copied{}, Errors: []ItemError{}}
	var bytes int64
	action := "copy"
	if req.Move {
		action = "move"
	}
	defer func() {
		ks := make([]string, len(res.Copied))
		for i, c := range res.Copied {
			ks[i] = c.To
		}
		logged := err
		if logged == nil && len(res.Errors) > 0 {
			logged = errorf(res.Errors[0].Error, "%d of %d items failed", len(res.Errors), res.Total())
		}
		s.Audit.Op(caller, action, req.From.Name+":"+req.From.Key, req.To.Name+":"+req.To.Key, ks, bytes, logged)
	}()
	src, err := s.lookup(ctx, req.From.Name)
	if err != nil {
		return res, err
	}
	dst, err := s.lookup(ctx, req.To.Name)
	if err != nil {
		return res, err
	}
	if err := writable(dst); err != nil {
		return res, err
	}
	dirTarget := keys.IsPrefix(req.To.Key)
	if dirTarget {
		if err := keys.CheckPrefix(req.To.Key); err != nil {
			return res, errorf("invalid_key", "invalid destination %q: %s", keys.Display(req.To.Key), err)
		}
	} else if err := keys.Check(req.To.Key); err != nil {
		return res, errorf("invalid_key", "invalid destination %q: %s", keys.Display(req.To.Key), err)
	}

	type item struct {
		obj garage.Object
		to  string
	}
	var items []item
	if keys.IsPrefix(req.From.Key) {
		if !req.Recursive {
			return res, errorf("invalid_key", "%s is a prefix: use -r", keys.Display(req.From.Key))
		}
		if err := keys.CheckPrefix(req.From.Key); err != nil {
			return res, errorf("invalid_key", "invalid source %q: %s", keys.Display(req.From.Key), err)
		}
		if !dirTarget {
			return res, errorf("invalid_key", "copying a prefix needs a destination ending in /")
		}
		if src == dst && strings.HasPrefix(req.To.Key, req.From.Key) {
			return res, errorf("conflict", "destination %s lies inside the source %s", keys.Display(req.To.Key), keys.Display(req.From.Key))
		}
	} else if err := keys.Check(req.From.Key); err != nil {
		return res, errorf("invalid_key", "invalid source %q: %s", keys.Display(req.From.Key), err)
	}

	// lock both compartments against purge, in name order
	first, second := src, dst
	if second.name < first.name {
		first, second = second, first
	}
	first.purge.RLock()
	defer first.purge.RUnlock()
	if second != first {
		second.purge.RLock()
		defer second.purge.RUnlock()
	}
	if err := s.alive(src); err != nil {
		return res, err
	}

	if keys.IsPrefix(req.From.Key) {
		objs, err := s.listAll(ctx, src, req.From.Key)
		if err != nil {
			return res, err
		}
		for _, o := range objs {
			items = append(items, item{obj: o, to: req.To.Key + strings.TrimPrefix(o.Key, req.From.Key)})
		}
	} else {
		o, err := s.head(ctx, src, req.From.Key)
		if err != nil {
			return res, err
		}
		if o == nil {
			return res, errorf("not_found", "%s:%s not found", src.name, keys.Display(req.From.Key))
		}
		to := req.To.Key
		if dirTarget {
			to += keys.Base(req.From.Key)
		}
		if src == dst && to == req.From.Key {
			return res, errorf("conflict", "source and destination are the same object")
		}
		items = append(items, item{obj: *o, to: to})
	}

	for _, it := range items {
		n, err := s.copyOne(ctx, src, dst, it.obj, it.to, req.Force, req.Move)
		var kept *sourceKept
		if errors.As(err, &kept) {
			// the copy is done: retrying would only hit `exists`, so say what is left to do
			e := s.storeErr(src.name, kept.err)
			bytes += n
			res.Copied = append(res.Copied, Copied{From: it.obj.Key, To: it.to})
			res.Errors = append(res.Errors, ItemError{Key: it.obj.Key, Error: e.Code,
				Message: fmt.Sprintf("copied to %s:%s, but the source was not deleted (%s): delete it with sacabox files rm",
					dst.name, keys.Display(it.to), e.Msg)})
			continue
		}
		if err != nil {
			e := s.storeErr(dst.name, err)
			res.Errors = append(res.Errors, ItemError{Key: it.obj.Key, Error: e.Code, Message: e.Msg})
			continue
		}
		bytes += n
		res.Copied = append(res.Copied, Copied{From: it.obj.Key, To: it.to})
	}
	return res, nil
}

func (s *Service) copyOne(ctx context.Context, src, dst *comp, obj garage.Object, to string, force, move bool) (int64, error) {
	if err := keys.Check(to); err != nil {
		return 0, errorf("invalid_key", "invalid destination %q: %s", keys.Display(to), err)
	}
	unlock := s.locks.lockKeys([2]string{src.bucket, obj.Key}, [2]string{dst.bucket, to})
	defer unlock()
	// sizes under the lock: the listing may be older
	cur, err := s.head(ctx, src, obj.Key)
	if err != nil {
		return 0, err
	}
	if cur == nil {
		return 0, errorf("not_found", "%s:%s not found", src.name, keys.Display(obj.Key))
	}
	old, err := s.head(ctx, dst, to)
	if err != nil {
		return 0, err
	}
	if old != nil && !force {
		return 0, errorf("exists", "%s:%s exists (use --force to replace it)", dst.name, keys.Display(to))
	}
	var replaced int64
	if old != nil {
		replaced = old.Size
	}
	res, err := s.reserve(dst, cur.Size, old == nil, replaced)
	if err != nil {
		return 0, err
	}
	if err := s.s3.Copy(ctx, src.bucket, obj.Key, dst.bucket, to, cur.Size); err != nil {
		res.release()
		return 0, err
	}
	res.commit(cur.Size, replaced)
	if move {
		if err := s.s3.Delete(ctx, src.bucket, obj.Key); err != nil {
			return cur.Size, &sourceKept{err: err}
		}
		s.removed(src, cur.Size, 1)
	}
	return cur.Size, nil
}

// sourceKept: a move whose copy is in place but whose source could not be deleted.
type sourceKept struct{ err error }

func (e *sourceKept) Error() string { return e.err.Error() }

type PurgeResult struct {
	DeletedObjects int64 `json:"deletedObjects"`
	BucketDeleted  bool  `json:"bucketDeleted"`
}

// Purge deletes every object of a compartment; an orphan's bucket is deleted too, an active
// one keeps its (empty) bucket, quota and grant.
func (s *Service) Purge(ctx context.Context, caller Caller, name, confirm string) (res *PurgeResult, err error) {
	res = &PurgeResult{}
	defer func() { s.Audit.Op(caller, "purge", name, "", nil, 0, err) }()
	c, err := s.lookup(ctx, name)
	if err != nil {
		return res, err
	}
	if confirm != name {
		return res, errorf("invalid_name", "confirmation %q does not match %s: nothing deleted", keys.Display(confirm), name)
	}
	c.purge.Lock()
	defer c.purge.Unlock()
	if err := s.alive(c); err != nil {
		return res, err
	}
	for {
		_, objs, _, err := s.s3.List(ctx, c.bucket, "", false, "", purgeBatch)
		if err != nil {
			return res, s.storeErr(name, err)
		}
		if len(objs) == 0 {
			break
		}
		ks := make([]string, len(objs))
		for i, o := range objs {
			ks[i] = o.Key
		}
		if err := s.s3.DeleteMany(ctx, c.bucket, ks); err != nil {
			return res, s.storeErr(name, err)
		}
		res.DeletedObjects += int64(len(objs))
	}
	if _, err := s.s3.AbortUploads(ctx, c.bucket); err != nil {
		return res, s.storeErr(name, err)
	}
	s.mu.Lock()
	c.used, c.objects, c.usageKnown = 0, 0, true
	s.mu.Unlock()
	if c.active {
		return res, nil
	}
	b, err := s.admin.BucketByAlias(ctx, c.bucket)
	if err != nil {
		return res, s.storeErr(name, err)
	}
	if err := s.admin.DeleteBucket(ctx, b.ID); err != nil {
		return res, s.storeErr(name, err)
	}
	s.mu.Lock()
	c.gone = true
	delete(s.comps, name)
	s.mu.Unlock()
	res.BucketDeleted = true
	return res, nil
}
