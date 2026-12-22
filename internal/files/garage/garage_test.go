package garage_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/garagetest"
)

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// setup returns admin and S3 clients on a fresh single-node Garage with bucket ws-dev.
func setup(t *testing.T) (*garagetest.Garage, *garage.Admin, *garage.S3, *garage.Bucket) {
	t.Helper()
	g := garagetest.Start(t)
	ctx := context.Background()
	a := garage.NewAdmin(g.AdminSocket, g.AdminToken)
	st, err := a.ClusterStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	l, err := a.Layout(ctx)
	if err != nil {
		t.Fatal(err)
	}
	capacity := int64(1 << 30)
	if err := a.SetRole(ctx, l.Version, garage.Role{ID: st.Nodes[0].ID, Zone: "local", Capacity: &capacity, Tags: []string{}}); err != nil {
		t.Fatal(err)
	}
	k, err := a.CreateKey(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	b, err := a.CreateBucket(ctx, "ws-dev")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.AllowReadWrite(ctx, b.ID, k.ID); err != nil {
		t.Fatal(err)
	}
	return g, a, garage.NewS3(g.S3Socket, k.ID, k.Secret), b
}

// Phase 1 verification of Garage 2.x: Unix-socket APIs, the admin calls and every S3
// operation sacabox-files relies on, with checksums set to WhenRequired.
func TestGarageBehaviour(t *testing.T) {
	g, a, s, b := setup(t)
	ctx := context.Background()

	for _, sock := range []string{g.S3Socket, g.AdminSocket} {
		fi, err := os.Stat(sock)
		if err != nil {
			t.Fatal(err)
		}
		// connect needs write permission: group sacabox-garage must have it
		if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm()&0o020 == 0 {
			t.Errorf("%s: mode %v does not let the group connect", sock, fi.Mode())
		}
		t.Logf("%s mode %v", sock, fi.Mode())
	}

	small := random(1000)
	if n, err := s.Put(ctx, "ws-dev", "a/x", bytes.NewReader(small)); err != nil || n != 1000 {
		t.Fatalf("PutObject: %d %v", n, err)
	}
	// unknown length above one part: multipart upload
	big := random(2*garage.PartSize + 12345)
	if n, err := s.Put(ctx, "ws-dev", "big", io.MultiReader(bytes.NewReader(big))); err != nil || n != int64(len(big)) {
		t.Fatalf("multipart Put: %d %v", n, err)
	}
	// exactly one part's worth goes as a single PutObject
	exact := random(garage.PartSize)
	if n, err := s.Put(ctx, "ws-dev", "exact", bytes.NewReader(exact)); err != nil || n != garage.PartSize {
		t.Fatalf("one-part Put: %d %v", n, err)
	}
	for key, want := range map[string][]byte{"a/x": small, "big": big, "exact": exact} {
		rc, o, err := s.Get(ctx, "ws-dev", key, "")
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(rc)
		rc.Close()
		if !bytes.Equal(got, want) || o.Size != int64(len(want)) {
			t.Errorf("%s: read back %d bytes, size %d, want %d", key, len(got), o.Size, len(want))
		}
	}

	// If-Match on GetObject
	h, err := s.Head(ctx, "ws-dev", "a/x")
	if err != nil {
		t.Fatal(err)
	}
	if rc, _, err := s.Get(ctx, "ws-dev", "a/x", h.ETag); err != nil {
		t.Errorf("If-Match with the current ETag: %v", err)
	} else {
		rc.Close()
	}
	if _, _, err := s.Get(ctx, "ws-dev", "a/x", `"0123456789abcdef"`); !errors.Is(err, garage.ErrChanged) {
		t.Errorf("If-Match with a stale ETag: %v, want ErrChanged", err)
	}
	if _, err := s.Head(ctx, "ws-dev", "nope"); !errors.Is(err, garage.ErrNotFound) {
		t.Errorf("Head of a missing key: %v", err)
	}
	if _, _, err := s.Get(ctx, "ws-dev", "nope", ""); !errors.Is(err, garage.ErrNotFound) {
		t.Errorf("Get of a missing key: %v", err)
	}

	// CopyObject, and a multipart UploadPartCopy copy with a lowered threshold
	if err := s.Copy(ctx, "ws-dev", "a/x", "ws-dev", "copy of x", 1000); err != nil {
		t.Fatalf("CopyObject: %v", err)
	}
	oldT, oldP := garage.CopyThreshold, garage.CopyPartSize
	garage.CopyThreshold, garage.CopyPartSize = garage.PartSize, 5<<20+7
	defer func() { garage.CopyThreshold, garage.CopyPartSize = oldT, oldP }()
	if err := s.Copy(ctx, "ws-dev", "big", "ws-dev", "big copy", int64(len(big))); err != nil {
		t.Fatalf("UploadPartCopy: %v", err)
	}
	rc, _, err := s.Get(ctx, "ws-dev", "big copy", "")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if !bytes.Equal(got, big) {
		t.Error("multipart copy differs from its source")
	}

	// ListObjectsV2 pagination, with and without delimiter
	for i := range 5 {
		if _, err := s.Put(ctx, "ws-dev", "p/"+string(rune('a'+i)), bytes.NewReader(nil)); err != nil {
			t.Fatal(err)
		}
	}
	var keys []string
	token := ""
	for pages := 0; ; pages++ {
		_, objs, next, err := s.List(ctx, "ws-dev", "p/", false, token, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			keys = append(keys, o.Key)
		}
		if next == "" {
			if pages != 2 {
				t.Errorf("5 keys in pages of 2 took %d pages", pages+1)
			}
			break
		}
		token = next
	}
	if len(keys) != 5 {
		t.Errorf("paginated listing: %v", keys)
	}
	var top []string
	token = ""
	for {
		prefixes, objs, next, err := s.List(ctx, "ws-dev", "", true, token, 1)
		if err != nil {
			t.Fatal(err)
		}
		top = append(top, prefixes...)
		for _, o := range objs {
			top = append(top, o.Key)
		}
		if next == "" {
			break
		}
		token = next
	}
	want := []string{"a/", "big", "big copy", "copy of x", "exact", "p/"}
	if len(top) != len(want) {
		t.Errorf("delimited listing in pages of 1: %q, want %q", top, want)
	}
	for i := range want {
		if i < len(top) && top[i] != want[i] {
			t.Errorf("delimited listing in pages of 1: %q, want %q", top, want)
			break
		}
	}

	// DeleteObjects (needs a checksum header even with WhenRequired) and DeleteObject
	if err := s.DeleteMany(ctx, "ws-dev", []string{"p/a", "p/b", "p/c"}); err != nil {
		t.Fatalf("DeleteObjects: %v", err)
	}
	if err := s.Delete(ctx, "ws-dev", "p/d"); err != nil {
		t.Fatal(err)
	}
	_, objs, _, _ := s.List(ctx, "ws-dev", "p/", false, "", 100)
	if len(objs) != 1 || objs[0].Key != "p/e" {
		t.Errorf("after deletes: %v", objs)
	}

	// a failing stream aborts its multipart upload; AbortUploads finds nothing left
	bad := io.MultiReader(bytes.NewReader(random(garage.PartSize+10)), errReader{})
	if _, err := s.Put(ctx, "ws-dev", "broken", bad); err == nil {
		t.Error("Put of a failing stream succeeded")
	}
	if _, err := s.Head(ctx, "ws-dev", "broken"); !errors.Is(err, garage.ErrNotFound) {
		t.Errorf("failed Put left an object: %v", err)
	}
	if n, err := s.AbortUploads(ctx, "ws-dev"); err != nil || n != 0 {
		t.Errorf("incomplete uploads after a failed Put: %d, %v", n, err)
	}
	if err := garage.LeaveIncompleteUpload(ctx, s, "ws-dev", "left"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.AbortUploads(ctx, "ws-dev"); err != nil || n != 1 {
		t.Errorf("AbortUploads: %d, %v; want 1", n, err)
	}

	// backstop quotas: record how Garage refuses (its counters are asynchronous)
	if err := a.SetQuotas(ctx, b.ID, 1<<40, 3); err != nil {
		t.Fatal(err)
	}
	info, err := a.BucketByAlias(ctx, "ws-dev")
	if err != nil || info.Quotas.MaxObjects == nil || *info.Quotas.MaxObjects != 3 {
		t.Fatalf("quotas not set: %+v %v", info, err)
	}
	var qerr error
	for i := 0; i < 50 && qerr == nil; i++ {
		_, qerr = s.Put(ctx, "ws-dev", "q/"+time.Now().Format(time.RFC3339Nano), bytes.NewReader([]byte("x")))
		time.Sleep(50 * time.Millisecond)
	}
	if !garage.IsQuota(qerr) {
		t.Errorf("max_objects refusal not recognised as quota: %v", qerr)
	}
	t.Logf("max_objects refusal: %v", qerr)
	if err := a.SetQuotas(ctx, b.ID, 1<<20, 1<<20); err != nil {
		t.Fatal(err)
	}
	qerr = nil
	for i := 0; i < 50 && qerr == nil; i++ {
		_, qerr = s.Put(ctx, "ws-dev", "q2/"+time.Now().Format(time.RFC3339Nano), bytes.NewReader(random(200<<10)))
		time.Sleep(50 * time.Millisecond)
	}
	if !garage.IsQuota(qerr) {
		t.Errorf("max_size refusal not recognised as quota: %v", qerr)
	}
	t.Logf("max_size refusal: %v", qerr)
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("source failed") }

func TestUnavailable(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "sbn")
	defer os.RemoveAll(dir)
	s := garage.NewS3(dir+"/none.sock", "GK", "x")
	var u *garage.Unavailable
	if _, err := s.Head(context.Background(), "ws-dev", "k"); !errors.As(err, &u) {
		t.Errorf("missing socket: %v, want Unavailable", err)
	}
	a := garage.NewAdmin(dir+"/none.sock", "x")
	if _, err := a.ClusterStatus(context.Background()); !errors.As(err, &u) {
		t.Errorf("admin on a missing socket: %v, want Unavailable", err)
	}
}

// D-69: Garage with LMDB holds keys of the 400 bytes the key rules allow; a longer key it
// can't hold fails as ErrKeyTooLong after one request, never as an outage.
func TestKeyLength(t *testing.T) {
	g, a, s, b := setup(t)
	ctx := context.Background()
	key400 := strings.Repeat("k", 255) + "/" + strings.Repeat("v", 144)
	if _, err := s.Put(ctx, "ws-dev", key400, bytes.NewReader([]byte("x"))); err != nil {
		t.Fatalf("400-byte key: %v", err)
	}

	// count the requests reaching Garage
	sock := filepath.Join(g.Dir, "count.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var puts atomic.Int32
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "localhost" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", g.S3Socket)
		}},
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			puts.Add(1)
		}
		rp.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })
	k, err := a.CreateKey(ctx, "count")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.AllowReadWrite(ctx, b.ID, k.ID); err != nil {
		t.Fatal(err)
	}
	counted := garage.NewS3(sock, k.ID, k.Secret)
	_, err = counted.Put(ctx, "ws-dev", strings.Repeat("k", 255)+"/"+strings.Repeat("v", 300), bytes.NewReader([]byte("x")))
	var u *garage.Unavailable
	if !errors.Is(err, garage.ErrKeyTooLong) || errors.As(err, &u) {
		t.Errorf("over-long key: %v", err)
	}
	if n := puts.Load(); n != 1 {
		t.Errorf("%d attempts, want 1 (no retry)", n)
	}
}
