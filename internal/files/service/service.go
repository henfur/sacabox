// Package service holds the operations of sacabox-files shared by the control API and the UI:
// compartment states, key rules, quotas and usage, Garage calls and audit logging.
// sacabox-files is the only writer of ws-* buckets, which is what makes its usage exact.
package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/keys"
	"sacabox/internal/manifest"
)

const (
	hostKeyName = "sacabox-files-host"
	// WriteSlots caps concurrent write streams into Garage (one 16 MiB buffer each).
	WriteSlots = 4
	purgeBatch = 1000
)

// SlotWait is how long a write waits for a free slot before failing with busy.
var SlotWait = 30 * time.Second

type Service struct {
	files    manifest.Files
	admin    *garage.Admin
	s3       *garage.S3
	log      *slog.Logger
	Audit    *Audit
	stateDir string
	// Mover runs the guest side of push and collect; nil means unreachable.
	Mover Mover

	slots chan struct{}
	locks keyLocks

	mu    sync.Mutex
	comps map[string]*comp
}

// comp is one compartment. Usage fields are guarded by Service.mu.
type comp struct {
	name, bucket string
	active       bool
	access       string
	quota        int64

	used, objects         int64
	reserved, reservedObj int64
	usageKnown            bool
	// gone: an orphan purged while another request was waiting for it
	gone bool

	// writes and deletes hold it shared, purge exclusively
	purge sync.RWMutex
}

// New prepares a service; Start connects it to Garage.
func New(files manifest.Files, admin *garage.Admin, stateDir string, log *slog.Logger) *Service {
	s := &Service{files: files, admin: admin, log: log, Audit: NewAudit(log), stateDir: stateDir,
		slots: make(chan struct{}, WriteSlots), comps: map[string]*comp{}}
	s.locks.m = map[string]*keyLock{}
	for name, c := range files.Compartments {
		s.comps[name] = &comp{name: name, bucket: keys.Bucket(name), active: true, access: c.Access, quota: c.QuotaBytes}
	}
	return s
}

// Start reconciles Garage with the manifest: layout, host key, buckets, quotas, grants,
// leftover multipart uploads and usage. It waits up to wait for Garage to answer.
func (s *Service) Start(ctx context.Context, wait time.Duration) error {
	status, err := s.waitGarage(ctx, wait)
	if err != nil {
		return err
	}
	if len(status.Nodes) != 1 {
		return fmt.Errorf("garage: expected a single node, got %d", len(status.Nodes))
	}
	node := status.Nodes[0]
	if err := s.ensureLayout(ctx, node.ID); err != nil {
		return err
	}
	key, err := s.ensureHostKey(ctx)
	if err != nil {
		return err
	}
	s.s3 = garage.NewS3(s.files.Garage.S3Socket, key.ID, key.Secret)

	buckets, err := s.wsBuckets(ctx)
	if err != nil {
		return err
	}
	for _, name := range sortedNames(s.comps) {
		c := s.comps[name]
		id, ok := buckets[name]
		if !ok {
			b, err := s.admin.CreateBucket(ctx, c.bucket)
			if err != nil {
				return fmt.Errorf("%s: create bucket: %w", name, err)
			}
			id = b.ID
			buckets[name] = id
		}
		// a backstop only: sacabox-files enforces the exact quota itself
		if err := s.admin.SetQuotas(ctx, id, 2*c.quota, 2*s.files.MaxObjects); err != nil {
			return fmt.Errorf("%s: set quotas: %w", name, err)
		}
	}
	// every ws-* bucket, orphans included, so they stay readable and purgeable after a new key
	for name, id := range buckets {
		if err := s.admin.AllowReadWrite(ctx, id, key.ID); err != nil {
			return fmt.Errorf("%s: grant host key: %w", name, err)
		}
	}
	for name := range buckets {
		n, err := s.s3.AbortUploads(ctx, keys.Bucket(name))
		if err != nil {
			return fmt.Errorf("%s: abort incomplete uploads: %w", name, err)
		}
		if n > 0 {
			s.log.Info("aborted incomplete uploads", "machine", name, "count", n)
		}
	}
	var total int64
	for _, c := range s.comps {
		if err := s.computeUsage(ctx, c); err != nil {
			return fmt.Errorf("%s: usage: %w", c.name, err)
		}
		total += c.used
	}
	s.checkCapacity(node.DataPartition, total)
	return nil
}

func (s *Service) waitGarage(ctx context.Context, wait time.Duration) (*garage.ClusterStatus, error) {
	deadline := time.Now().Add(wait)
	for {
		st, err := s.admin.ClusterStatus(ctx)
		if err == nil {
			return st, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("garage did not answer within %s: %w", wait, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func (s *Service) ensureLayout(ctx context.Context, node string) error {
	l, err := s.admin.Layout(ctx)
	if err != nil {
		return err
	}
	for _, r := range l.Roles {
		if r.ID == node && r.Capacity != nil && *r.Capacity == s.files.CapacityBytes {
			return nil
		}
	}
	capacity := s.files.CapacityBytes
	s.log.Info("applying garage layout", "capacity", capacity)
	return s.admin.SetRole(ctx, l.Version, garage.Role{ID: node, Zone: "local", Capacity: &capacity, Tags: []string{}})
}

type hostKeyFile struct {
	ID     string `json:"accessKeyId"`
	Secret string `json:"secretAccessKey"`
}

// ensureHostKey reuses the key in host-key.json while Garage still has it, otherwise creates
// one, then deletes every other key with the same name (stale keys of earlier runs).
func (s *Service) ensureHostKey(ctx context.Context) (*garage.Key, error) {
	path := filepath.Join(s.stateDir, "host-key.json")
	var key *garage.Key
	if data, err := os.ReadFile(path); err == nil {
		var f hostKeyFile
		if err := json.Unmarshal(data, &f); err == nil && f.ID != "" {
			if _, err := s.admin.KeyInfo(ctx, f.ID); err == nil {
				key = &garage.Key{ID: f.ID, Name: hostKeyName, Secret: f.Secret}
			} else if !garage.IsNotFound(err) {
				return nil, err
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if key == nil {
		k, err := s.admin.CreateKey(ctx, hostKeyName)
		if err != nil {
			return nil, fmt.Errorf("create host key: %w", err)
		}
		data, _ := json.Marshal(hostKeyFile{ID: k.ID, Secret: k.Secret})
		if err := writePrivate(path, data); err != nil {
			return nil, fmt.Errorf("store host key: %w", err)
		}
		s.log.Info("created garage host key")
		key = k
	}
	all, err := s.admin.ListKeys(ctx)
	if err != nil {
		return nil, err
	}
	for _, k := range all {
		if k.Name == hostKeyName && k.ID != key.ID {
			if err := s.admin.DeleteKey(ctx, k.ID); err != nil {
				return nil, fmt.Errorf("delete stale host key: %w", err)
			}
		}
	}
	return key, nil
}

// writePrivate writes a 0600 file atomically (temporary file, then rename).
func writePrivate(path string, data []byte) error {
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// wsBuckets maps machine name to bucket id for every bucket whose alias is ws-<valid name>.
func (s *Service) wsBuckets(ctx context.Context) (map[string]string, error) {
	list, err := s.admin.ListBuckets(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, b := range list {
		for _, alias := range b.GlobalAliases {
			if name, ok := keys.NameOfBucket(alias); ok {
				out[name] = b.ID
			}
		}
	}
	return out, nil
}

func (s *Service) computeUsage(ctx context.Context, c *comp) error {
	var used, n int64
	err := s.s3.Walk(ctx, c.bucket, "", func(o garage.Object) error {
		used += o.Size
		n++
		return nil
	})
	if err != nil {
		return err
	}
	s.mu.Lock()
	c.used, c.objects, c.usageKnown = used, n, true
	s.mu.Unlock()
	return nil
}

// checkCapacity warns when the declared capacity is not actually available on the disk.
func (s *Service) checkCapacity(p *garage.Partition, used int64) {
	if p == nil {
		return
	}
	if s.files.CapacityBytes > p.Available+used {
		s.log.Warn("files.capacity exceeds the free space of the store's disk plus current usage",
			"capacity", Human(s.files.CapacityBytes), "free", Human(p.Available), "used", Human(used))
	}
}

func sortedNames(m map[string]*comp) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// lookup returns an active or orphaned compartment, or not_enabled.
func (s *Service) lookup(ctx context.Context, name string) (*comp, error) {
	if !keys.ValidName(name) {
		return nil, errorf("invalid_name", "invalid machine name %q", keys.Display(name))
	}
	s.mu.Lock()
	c, ok := s.comps[name]
	s.mu.Unlock()
	if ok {
		return c, nil
	}
	_, err := s.admin.BucketByAlias(ctx, keys.Bucket(name))
	if garage.IsNotFound(err) {
		return nil, errorf("not_enabled", "files not enabled for %s", name)
	}
	if err != nil {
		return nil, s.storeErr(name, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if c, ok := s.comps[name]; ok {
		return c, nil
	}
	c = &comp{name: name, bucket: keys.Bucket(name)}
	s.comps[name] = c
	return c, nil
}

// alive refuses compartments whose bucket a purge deleted; call it holding c.purge.
func (s *Service) alive(c *comp) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.gone {
		return errorf("not_enabled", "files not enabled for %s", c.name)
	}
	return nil
}

// writable refuses writes into orphaned compartments.
func writable(c *comp) error {
	if !c.active {
		return errorf("orphaned", "%s is orphaned (no declared machine with files.enable): read, download, delete or purge only", c.name)
	}
	return nil
}

// usage returns a compartment's usage, listing an orphan the first time it is asked for.
func (s *Service) usage(ctx context.Context, c *comp) (used, objects int64, err error) {
	s.mu.Lock()
	known := c.usageKnown
	s.mu.Unlock()
	if !known {
		if err := s.computeUsage(ctx, c); err != nil {
			return 0, 0, s.storeErr(c.name, err)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return c.used, c.objects, nil
}

// reservation holds quota for one write until it completes or fails.
type reservation struct {
	s      *Service
	c      *comp
	bytes  int64
	obj    int64
	credit int64
}

// reserve claims size bytes (and one object slot when the key is new). credit is the size
// of the object being replaced, so a replace is not counted twice.
func (s *Service) reserve(c *comp, size int64, newObject bool, credit int64) (*reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &reservation{s: s, c: c, credit: credit}
	if newObject {
		if c.objects+c.reservedObj+1 > s.files.MaxObjects {
			return nil, errorf("quota_exceeded", "quota exceeded for %s: object limit (%d objects)", c.name, s.files.MaxObjects)
		}
		r.obj = 1
	}
	if !r.fits(size) {
		return nil, r.exceeded()
	}
	c.reserved += size
	c.reservedObj += r.obj
	r.bytes = size
	return r, nil
}

// fits must be called with s.mu held.
func (r *reservation) fits(more int64) bool {
	c := r.c
	return c.used+c.reserved+more-r.credit <= c.quota
}

func (r *reservation) exceeded() *Error {
	return errorf("quota_exceeded", "quota exceeded for %s (%s / %s)", r.c.name, Human(r.c.used), Human(r.c.quota))
}

// grow claims up to want more bytes and returns how many it got (0 when the quota is full).
func (r *reservation) grow(want int64) int64 {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	c := r.c
	avail := c.quota + r.credit - c.used - c.reserved
	n := min(want, max(avail, 0))
	c.reserved += n
	r.bytes += n
	return n
}

// commit records a completed write of written bytes that replaced an object of replaced bytes.
func (r *reservation) commit(written, replaced int64) {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.c.used += written - replaced
	r.c.objects += r.obj
	r.releaseLocked()
}

func (r *reservation) release() {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	r.releaseLocked()
}

func (r *reservation) releaseLocked() {
	r.c.reserved -= r.bytes
	r.c.reservedObj -= r.obj
	r.bytes, r.obj = 0, 0
}

// removed records deleted objects in a compartment's usage.
func (s *Service) removed(c *comp, bytes, objects int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.usageKnown {
		c.used -= bytes
		c.objects -= objects
	}
}

// slot takes one of the write slots, waiting at most SlotWait.
func (s *Service) slot(ctx context.Context) (func(), error) {
	t := time.NewTimer(SlotWait)
	defer t.Stop()
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-t.C:
		return nil, errorf("busy", "file store busy, try again")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// keyLocks serialise writes and deletes of one (bucket, key): the existence check, the
// write and the usage update happen as one step.
type keyLocks struct {
	mu sync.Mutex
	m  map[string]*keyLock
}

type keyLock struct {
	sync.Mutex
	n int
}

func (l *keyLocks) lock(bucket, key string) func() {
	id := bucket + "\x00" + key
	l.mu.Lock()
	k := l.m[id]
	if k == nil {
		k = &keyLock{}
		l.m[id] = k
	}
	k.n++
	l.mu.Unlock()
	k.Lock()
	return func() {
		k.Unlock()
		l.mu.Lock()
		if k.n--; k.n == 0 {
			delete(l.m, id)
		}
		l.mu.Unlock()
	}
}

// lockKeys takes several key locks in a fixed order, so two operations never deadlock.
func (l *keyLocks) lockKeys(ids ...[2]string) func() {
	sort.Slice(ids, func(i, j int) bool {
		return ids[i][0]+"\x00"+ids[i][1] < ids[j][0]+"\x00"+ids[j][1]
	})
	var unlocks []func()
	for i, id := range ids {
		if i > 0 && id == ids[i-1] {
			continue
		}
		unlocks = append(unlocks, l.lock(id[0], id[1]))
	}
	return func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
}

func (s *Service) head(ctx context.Context, c *comp, key string) (*garage.Object, error) {
	o, err := s.s3.Head(ctx, c.bucket, key)
	if errors.Is(err, garage.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, s.storeErr(c.name, err)
	}
	return o, nil
}
