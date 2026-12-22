package control_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"sacabox/internal/files/control"
	"sacabox/internal/files/garage"
	"sacabox/internal/files/garagetest"
	"sacabox/internal/files/service"
	"sacabox/internal/manifest"
)

const MiB = 1 << 20

// env is one sacabox-files daemon in front of a throwaway Garage.
type env struct {
	t      *testing.T
	g      *garagetest.Garage
	dir    string
	files  manifest.Files
	c      *control.Client
	admin  *garage.Admin
	logs   *syncBuffer
	cancel context.CancelFunc
	done   chan error
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newEnv(t *testing.T, comps map[string]manifest.Compartment, opts ...func(*env)) *env {
	t.Helper()
	g := garagetest.Start(t)
	dir := g.Dir
	creds := filepath.Join(dir, "creds")
	state := filepath.Join(dir, "state")
	for _, d := range []string{creds, state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(creds, "admin-token"), []byte(g.AdminToken+"\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CREDENTIALS_DIRECTORY", creds)
	t.Setenv("STATE_DIRECTORY", state)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, g: g, dir: dir, logs: &syncBuffer{}, admin: garage.NewAdmin(g.AdminSocket, g.AdminToken)}
	e.files = manifest.Files{Enable: true, FilesUser: me.Username, MoverUser: me.Username,
		ControlSocket: filepath.Join(dir, "control.sock"), MaxEntries: 10000, MaxObjects: 100000,
		CapacityBytes: 1 << 30, Compartments: comps}
	e.files.Garage.S3Socket, e.files.Garage.AdminSocket = g.S3Socket, g.AdminSocket
	e.c = control.NewClient(e.files.ControlSocket, me.Username)
	for _, o := range opts {
		o(e)
	}
	e.start()
	t.Cleanup(e.stop)
	return e
}

func (e *env) start() {
	e.t.Helper()
	me, _ := user.Current()
	m := &manifest.Manifest{Version: manifest.Version, User: me.Username, Home: "/home/you", Files: e.files}
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.done = cancel, make(chan error, 1)
	_ = os.Remove(e.files.ControlSocket)
	log := slog.New(slog.NewTextHandler(e.logs, nil))
	go func() { e.done <- control.Run(ctx, m, log) }()
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, err := os.Stat(e.files.ControlSocket); err == nil {
			return
		}
		select {
		case err := <-e.done:
			e.t.Fatalf("daemon exited: %v\n%s", err, e.logs)
		default:
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("daemon not ready\n%s", e.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) stop() {
	if e.cancel != nil {
		e.cancel()
		<-e.done
		e.cancel = nil
	}
}

func (e *env) restart() {
	e.t.Helper()
	e.stop()
	e.start()
}

var ctx = context.Background()

func data(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func (e *env) put(name, key string, b []byte, force bool) error {
	return e.c.Put(ctx, name, key, bytes.NewReader(b), int64(len(b)), force)
}

// putStream uploads without a Content-Length, as a browser upload of unknown size would.
func (e *env) putStream(name, key string, b []byte) error {
	return e.c.Put(ctx, name, key, io.MultiReader(bytes.NewReader(b)), -1, false)
}

func (e *env) get(name, key string) []byte {
	e.t.Helper()
	rc, _, err := e.c.Get(ctx, name, key)
	if err != nil {
		e.t.Fatalf("get %s:%s: %v", name, key, err)
	}
	defer rc.Close()
	b, _ := io.ReadAll(rc)
	return b
}

func (e *env) info(name string) service.Info {
	e.t.Helper()
	infos, err := e.c.Compartments(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, i := range infos {
		if i.Name == name {
			return i
		}
	}
	e.t.Fatalf("no compartment %s in %+v", name, infos)
	return service.Info{}
}

func (e *env) keys(name, prefix string) []string {
	e.t.Helper()
	l, err := e.c.List(ctx, name, prefix, "", true)
	if err != nil {
		e.t.Fatal(err)
	}
	var ks []string
	for _, o := range l.Objects {
		ks = append(ks, o.Key)
	}
	return ks
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	if control.Code(err) != code {
		t.Errorf("got %v (code %q), want %s", err, control.Code(err), code)
	}
}

func rw(quota int64) manifest.Compartment {
	return manifest.Compartment{Access: "readwrite", QuotaBytes: quota}
}

func TestReconcileAndObjects(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(10 * MiB), "agent": rw(20 * MiB)})

	dev := e.info("dev")
	if dev.State != "active" || *dev.QuotaBytes != 10*MiB || *dev.Access != "readwrite" || dev.Running != nil {
		t.Errorf("dev: %+v", dev)
	}
	b, err := e.admin.BucketByAlias(ctx, "ws-dev")
	if err != nil {
		t.Fatal(err)
	}
	if *b.Quotas.MaxSize != 20*MiB || *b.Quotas.MaxObjects != 200000 {
		t.Errorf("garage backstop quotas: size %d objects %d", *b.Quotas.MaxSize, *b.Quotas.MaxObjects)
	}
	if len(b.Keys) != 1 || !b.Keys[0].Permissions.Read || !b.Keys[0].Permissions.Write || b.Keys[0].Permissions.Owner {
		t.Errorf("grants on ws-dev: %+v", b.Keys)
	}

	a := data(1000)
	if err := e.put("dev", "in/a.txt", a, false); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(e.get("dev", "in/a.txt"), a) {
		t.Error("read back differs")
	}
	wantCode(t, e.put("dev", "in/a.txt", a, false), "exists")
	if err := e.put("dev", "in/a.txt", data(10), true); err != nil {
		t.Errorf("--force replace: %v", err)
	}
	if err := e.putStream("dev", "in/stream", data(3*MiB)); err != nil {
		t.Errorf("unknown-length upload: %v", err)
	}
	if got := e.info("dev"); got.UsedBytes != 10+3*MiB || got.Objects != 2 {
		t.Errorf("usage after uploads: %+v", got)
	}

	// listing: one level, prefixes first
	for _, k := range []string{"l/a/x", "l/a/b/y", "l/c"} {
		if err := e.put("dev", k, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	l, err := e.c.List(ctx, "dev", "l/", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(l.Prefixes) != "[l/a/]" || len(l.Objects) != 1 || l.Objects[0].Key != "l/c" {
		t.Errorf("ls dev:l/ = %v %v", l.Prefixes, l.Objects)
	}
	if got := e.keys("dev", "l/a/"); fmt.Sprint(got) != "[l/a/b/y l/a/x]" {
		t.Errorf("ls -r dev:l/a/ = %v", got)
	}

	// refusals before any store call
	_, err = e.c.List(ctx, "ghost", "", "", false)
	wantCode(t, err, "not_enabled")
	if err == nil || !strings.Contains(err.Error(), "files not enabled for ghost") {
		t.Errorf("not enabled message: %v", err)
	}
	wantCode(t, e.put("dev", "a/../b", nil, false), "invalid_key")
	wantCode(t, e.put("dev", "bidi‮fdp.exe", nil, false), "invalid_key")
	wantCode(t, e.put("Dev", "a", nil, false), "invalid_name")
	_, err = e.c.Delete(ctx, "dev", "l/", false)
	wantCode(t, err, "invalid_key")
	res, err := e.c.Delete(ctx, "dev", "l/", true)
	if err != nil || res.DeletedCount != 3 {
		t.Errorf("rm -r dev:l/: %+v %v", res, err)
	}
	if got := e.keys("dev", ""); fmt.Sprint(got) != "[in/a.txt in/stream]" {
		t.Errorf("rm -r removed more than its prefix: %v", got)
	}
	_, err = e.c.Delete(ctx, "dev", "in/missing", false)
	wantCode(t, err, "not_found")

	// an encoded "/" inside a component is refused, never reinterpreted
	resp := rawRequest(t, e.files.ControlSocket, "GET /v1/compartments/dev/objects/in%2Fa.txt HTTP/1.1\r\nHost: x\r\n\r\n")
	if !strings.Contains(resp, "400") || !strings.Contains(resp, "invalid_key") {
		t.Errorf("%%2F in a key: %s", resp)
	}
	// a write larger than the maximum object size is refused before any byte is read
	resp = rawRequest(t, e.files.ControlSocket, fmt.Sprintf("PUT /v1/compartments/dev/objects/huge HTTP/1.1\r\nHost: x\r\nContent-Length: %d\r\n\r\n", garage.MaxObjectSize+1))
	if !strings.Contains(resp, "413") || !strings.Contains(resp, "too_large") {
		t.Errorf("oversized PUT: %s", resp)
	}

	// audit lines, and no secret anywhere in the logs
	logs := e.logs.String()
	if !strings.Contains(logs, "action=upload") || !strings.Contains(logs, "action=delete") || !strings.Contains(logs, "audit=true") {
		t.Errorf("audit lines missing:\n%s", logs)
	}
	hostKey, _ := os.ReadFile(filepath.Join(e.dir, "state", "host-key.json"))
	var hk struct{ AccessKeyID, SecretAccessKey string }
	_ = json.Unmarshal(hostKey, &hk)
	for _, secret := range []string{e.g.AdminToken, hk.SecretAccessKey} {
		if secret == "" || strings.Contains(logs, secret) {
			t.Errorf("a secret is in the logs (or the host key file is unreadable)")
		}
	}
	if fi, err := os.Stat(filepath.Join(e.dir, "state", "host-key.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("host-key.json: %v %v", fi.Mode(), err)
	}
	if fi, _ := os.Stat(e.files.ControlSocket); fi.Mode().Perm() != 0o666 {
		t.Errorf("control socket mode %v", fi.Mode().Perm())
	}
}

func rawRequest(t *testing.T, sock, req string) string {
	t.Helper()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 4096)
	n, _ := c.Read(b)
	return string(b[:n])
}

func TestQuota(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(10 * MiB), "agent": rw(100 * MiB)})
	if err := e.put("dev", "r", data(3*MiB), false); err != nil {
		t.Fatal(err)
	}
	if err := e.put("dev", "other", data(6*MiB), false); err != nil {
		t.Fatal(err)
	}
	two := data(2 * MiB)
	wantCode(t, e.put("dev", "two", two, false), "quota_exceeded")
	wantCode(t, e.putStream("dev", "two", two), "quota_exceeded")
	if err := e.put("agent", "two", two, false); err != nil {
		t.Fatal(err)
	}
	res, err := e.c.Copy(ctx, service.CopyRequest{From: service.Ref{Name: "agent", Key: "two"}, To: service.Ref{Name: "dev", Key: "two"}})
	if err != nil || len(res.Errors) != 1 || res.Errors[0].Error != "quota_exceeded" {
		t.Errorf("copy over quota: %+v %v", res, err)
	}
	if got := e.keys("dev", ""); fmt.Sprint(got) != "[other r]" {
		t.Errorf("objects after refused writes: %v", got)
	}
	if got := e.info("dev"); got.UsedBytes != 9*MiB {
		t.Errorf("usage after refused writes: %d", got.UsedBytes)
	}
	if len(e.keys("agent", "")) != 1 {
		t.Error("refused copy touched the source")
	}
	// replacing 3 MiB with 3 MiB in a compartment holding 9 of 10 MiB is fine
	if err := e.put("dev", "r", data(3*MiB), true); err != nil {
		t.Errorf("same-size replace: %v", err)
	}
	// a small stream of unknown length still fits in the last MiB
	if err := e.putStream("dev", "small", data(512<<10)); err != nil {
		t.Errorf("small stream into the remaining quota: %v", err)
	}

	// concurrent streams can't overshoot together
	var ok atomic.Int64
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if e.c.Put(ctx, "agent", fmt.Sprintf("c%d", i), io.MultiReader(bytes.NewReader(data(30*MiB))), -1, false) == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := e.info("agent"); got.UsedBytes > 100*MiB || ok.Load() > 3 {
		t.Errorf("concurrent uploads overshot the quota: %d bytes, %d succeeded", got.UsedBytes, ok.Load())
	}

	// lowering the quota below usage deletes nothing and refuses every write
	e.files.Compartments["dev"] = rw(1 * MiB)
	e.restart()
	b, _ := e.admin.BucketByAlias(ctx, "ws-dev")
	if *b.Quotas.MaxSize != 2*MiB {
		t.Errorf("quota change not applied to garage: %d", *b.Quotas.MaxSize)
	}
	if len(e.keys("dev", "")) != 3 {
		t.Error("lowering the quota deleted objects")
	}
	wantCode(t, e.put("dev", "tiny", nil, false), "quota_exceeded")

	// object limit
	e.files.Compartments["dev"] = rw(10 * MiB)
	e.files.MaxObjects = 4
	e.restart()
	if err := e.put("dev", "fourth", nil, false); err != nil {
		t.Fatal(err)
	}
	err = e.put("dev", "fifth", nil, false)
	wantCode(t, err, "quota_exceeded")
	if err == nil || !strings.Contains(err.Error(), "object limit") {
		t.Errorf("object limit message: %v", err)
	}
}

func TestCopyMoveDelete(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(100 * MiB), "agent": rw(100 * MiB)})
	x := data(5000)
	if err := e.put("agent", "outbox/x.pdf", x, false); err != nil {
		t.Fatal(err)
	}
	cp := func(from, to service.Ref, recursive, move, force bool) (*service.CopyResult, error) {
		return e.c.Copy(ctx, service.CopyRequest{From: from, To: to, Recursive: recursive, Move: move, Force: force})
	}
	ref := func(n, k string) service.Ref { return service.Ref{Name: n, Key: k} }

	if res, err := cp(ref("agent", "outbox/x.pdf"), ref("dev", "in/x.pdf"), false, false, false); err != nil || len(res.Copied) != 1 {
		t.Fatalf("copy: %+v %v", res, err)
	}
	if !bytes.Equal(e.get("dev", "in/x.pdf"), x) || len(e.keys("agent", "")) != 1 {
		t.Error("copy result")
	}
	res, err := cp(ref("agent", "outbox/x.pdf"), ref("dev", "in/x.pdf"), false, false, false)
	if err != nil || len(res.Errors) != 1 || res.Errors[0].Error != "exists" {
		t.Errorf("copy onto an existing object: %+v %v", res, err)
	}
	// directory target keeps the base name
	if _, err := cp(ref("agent", "outbox/x.pdf"), ref("dev", "dir/"), false, false, false); err != nil || len(e.keys("dev", "dir/")) != 1 {
		t.Errorf("copy to a directory target: %v %v", err, e.keys("dev", "dir/"))
	}
	// move within one compartment is a rename
	if _, err := cp(ref("dev", "dir/x.pdf"), ref("dev", "renamed.pdf"), false, true, false); err != nil {
		t.Fatal(err)
	}
	if got := e.keys("dev", ""); fmt.Sprint(got) != "[in/x.pdf renamed.pdf]" {
		t.Errorf("after rename: %v", got)
	}
	// move across compartments deletes the source after the copy
	if _, err := cp(ref("agent", "outbox/x.pdf"), ref("dev", "moved.pdf"), false, true, false); err != nil {
		t.Fatal(err)
	}
	if len(e.keys("agent", "")) != 0 {
		t.Error("move left the source")
	}
	if got := e.info("agent"); got.UsedBytes != 0 || got.Objects != 0 {
		t.Errorf("source usage after move: %+v", got)
	}

	// recursive
	for _, k := range []string{"x/a", "x/b/c"} {
		if err := e.put("dev", k, []byte(k), false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cp(ref("dev", "x/"), ref("dev", "x/y/"), true, false, false); control.Code(err) != "conflict" {
		t.Errorf("copy into its own prefix: %v", err)
	}
	if res, err := cp(ref("dev", "x/"), ref("agent", "in/"), true, false, false); err != nil || len(res.Copied) != 2 {
		t.Errorf("recursive copy: %+v %v", res, err)
	}
	if got := e.keys("agent", ""); fmt.Sprint(got) != "[in/a in/b/c]" {
		t.Errorf("recursive copy keys: %v", got)
	}
	if _, err := cp(ref("dev", "x/"), ref("agent", "in/"), false, false, false); control.Code(err) != "invalid_key" {
		t.Errorf("prefix without recursive: %v", err)
	}

	// maxEntries bounds recursive copy, move and delete before anything changes
	e.files.MaxEntries = 2
	e.restart()
	if err := e.put("dev", "x/d", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := cp(ref("dev", "x/"), ref("agent", "big/"), true, true, false); control.Code(err) != "too_many_entries" {
		t.Errorf("recursive move over maxEntries: %v", err)
	}
	if _, err := e.c.Delete(ctx, "dev", "x/", true); control.Code(err) != "too_many_entries" {
		t.Errorf("rm -r over maxEntries: %v", err)
	}
	if len(e.keys("dev", "x/")) != 3 || len(e.keys("agent", "big/")) != 0 {
		t.Error("a refused recursive operation changed something")
	}
	if !strings.Contains(e.logs.String(), "action=move") {
		t.Error("no audit line for move")
	}
}

func TestOrphansKeysAndPurge(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(100 * MiB), "agent": rw(100 * MiB)})
	if err := e.put("dev", "x", []byte("keep me"), false); err != nil {
		t.Fatal(err)
	}
	// dev removed from the configuration
	delete(e.files.Compartments, "dev")
	e.restart()
	dev := e.info("dev")
	if dev.State != "orphaned" || dev.UsedBytes != 7 || dev.Access != nil || dev.QuotaBytes != nil {
		t.Errorf("orphan: %+v", dev)
	}
	err := e.put("dev", "y", nil, false)
	wantCode(t, err, "orphaned")
	if err == nil || !strings.Contains(err.Error(), "dev is orphaned") {
		t.Errorf("orphan message: %v", err)
	}
	if string(e.get("dev", "x")) != "keep me" {
		t.Error("orphan not readable")
	}
	if _, err := e.c.Copy(ctx, service.CopyRequest{From: service.Ref{Name: "dev", Key: "x"}, To: service.Ref{Name: "agent", Key: "x"}}); err != nil {
		t.Errorf("copy out of an orphan: %v", err)
	}
	if _, err := e.c.Copy(ctx, service.CopyRequest{From: service.Ref{Name: "agent", Key: "x"}, To: service.Ref{Name: "dev", Key: "z"}}); control.Code(err) != "orphaned" {
		t.Errorf("copy into an orphan: %v", err)
	}

	// a lost host key: a new one is created, stale ones deleted, orphans granted again
	if err := os.Remove(filepath.Join(e.dir, "state", "host-key.json")); err != nil {
		t.Fatal(err)
	}
	e.restart()
	if string(e.get("dev", "x")) != "keep me" {
		t.Error("orphan unreadable after key recreation")
	}
	ks, _ := e.admin.ListKeys(ctx)
	if len(ks) != 1 {
		t.Errorf("keys after recreation: %+v", ks)
	}
	// a foreign bucket is never listed or touched
	if _, err := e.admin.CreateBucket(ctx, "someone-else"); err != nil {
		t.Fatal(err)
	}
	infos, _ := e.c.Compartments(ctx)
	if len(infos) != 2 {
		t.Errorf("compartments: %+v", infos)
	}

	// re-declaring brings the old objects back
	e.files.Compartments["dev"] = rw(100 * MiB)
	e.restart()
	if e.info("dev").State != "active" || string(e.get("dev", "x")) != "keep me" {
		t.Error("re-declared compartment lost its objects")
	}

	// purge of an active compartment keeps the bucket
	if _, err := e.c.Purge(ctx, "dev", "agent"); control.Code(err) != "invalid_name" || len(e.keys("dev", "")) != 1 {
		t.Errorf("purge with a wrong confirmation: %v", err)
	}
	if err := e.put("dev", "in-flight", nil, false); err != nil {
		t.Fatal(err)
	}
	res, err := e.c.Purge(ctx, "dev", "dev")
	if err != nil || res.DeletedObjects != 2 || res.BucketDeleted {
		t.Errorf("purge active: %+v %v", res, err)
	}
	if err := e.put("dev", "after", []byte("1"), false); err != nil {
		t.Errorf("upload right after purge: %v", err)
	}
	if got := e.info("dev"); got.UsedBytes != 1 {
		t.Errorf("usage after purge and upload: %+v", got)
	}
	if len(e.keys("agent", "")) != 1 {
		t.Error("purge touched another compartment")
	}

	// purge of an orphan deletes the bucket
	delete(e.files.Compartments, "dev")
	e.restart()
	if res, err := e.c.Purge(ctx, "dev", "dev"); err != nil || !res.BucketDeleted {
		t.Errorf("purge orphan: %+v %v", res, err)
	}
	_, err = e.c.List(ctx, "dev", "", "", false)
	wantCode(t, err, "not_enabled")
	if !strings.Contains(e.logs.String(), "action=purge") {
		t.Error("no audit line for purge")
	}
}

// s3Client gives the test the host key's direct access, to simulate crashes.
func (e *env) s3Client() *s3.Client {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, "state", "host-key.json"))
	if err != nil {
		e.t.Fatal(err)
	}
	var k struct {
		ID     string `json:"accessKeyId"`
		Secret string `json:"secretAccessKey"`
	}
	_ = json.Unmarshal(b, &k)
	sock := e.g.S3Socket
	return s3.New(s3.Options{Region: "garage", BaseEndpoint: aws.String("http://localhost"), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: k.ID, SecretAccessKey: k.Secret}, nil
		}),
		HTTPClient: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}})
}

func uploads(t *testing.T, c *s3.Client, bucket string) int {
	t.Helper()
	out, err := c.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Uploads)
}

func TestAtomicity(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(100 * MiB)})
	c := e.s3Client()
	// a crash mid-upload leaves an incomplete multipart upload: the next start aborts it
	if _, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("ws-dev"), Key: aws.String("crashed")}); err != nil {
		t.Fatal(err)
	}
	if uploads(t, c, "ws-dev") != 1 {
		t.Fatal("no incomplete upload to clean")
	}
	e.restart()
	if n := uploads(t, c, "ws-dev"); n != 0 {
		t.Errorf("%d incomplete uploads left after start", n)
	}

	// an upload whose client goes away mid-stream leaves no object and no upload
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write(data(20 * MiB))
		_ = pw.CloseWithError(errors.New("client gone"))
	}()
	if err := e.c.Put(ctx, "dev", "interrupted", pr, -1, false); err == nil {
		t.Error("interrupted upload succeeded")
	}
	time.Sleep(200 * time.Millisecond)
	if len(e.keys("dev", "")) != 0 || uploads(t, c, "ws-dev") != 0 || e.info("dev").UsedBytes != 0 {
		t.Error("an interrupted upload left state behind")
	}
}

// faultProxy puts a fault-injecting proxy between sacabox-files and Garage's S3 socket and
// restarts the daemon on it: fail makes multipart part uploads fail, failDelete object deletes.
func (e *env) faultProxy() (fail, failDelete *atomic.Bool) {
	t := e.t
	fail, failDelete = &atomic.Bool{}, &atomic.Bool{}
	real := e.g.S3Socket
	proxySock := filepath.Join(e.dir, "proxy.sock")
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "localhost" },
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", real)
		}},
	}
	l, err := net.Listen("unix", proxySock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (fail.Load() && r.Method == http.MethodPut && r.URL.Query().Has("partNumber")) ||
			(failDelete.Load() && r.Method == http.MethodDelete && !r.URL.Query().Has("uploadId")) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>injected</Message></Error>`)
			return
		}
		rp.ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { srv.Close() })

	e.files.Garage.S3Socket = proxySock
	e.restart()
	return fail, failDelete
}

func TestStoreFault(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(100 * MiB)})
	fail, failDelete := e.faultProxy()
	if err := e.put("dev", "ok", []byte("x"), false); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	err := e.put("dev", "big", data(40*MiB), false)
	wantCode(t, err, "internal")
	if err == nil || err.Error() != "file store error: InternalError" {
		t.Errorf("message: %v", err)
	}
	fail.Store(false)
	if got := e.keys("dev", ""); fmt.Sprint(got) != "[ok]" {
		t.Errorf("objects after a failed write: %v", got)
	}
	if n := uploads(t, e.s3Client(), "ws-dev"); n != 0 {
		t.Errorf("%d incomplete uploads after a failed write", n)
	}
	if got := e.info("dev"); got.UsedBytes != 1 {
		t.Errorf("usage after a failed write: %d", got.UsedBytes)
	}

	// a move whose source delete fails reports the copy as done and the source as kept
	failDelete.Store(true)
	res, err := e.c.Copy(ctx, service.CopyRequest{From: service.Ref{Name: "dev", Key: "ok"}, To: service.Ref{Name: "dev", Key: "moved"}, Move: true})
	failDelete.Store(false)
	if err != nil || len(res.Copied) != 1 || len(res.Errors) != 1 || res.Errors[0].Error != "internal" ||
		!strings.Contains(res.Errors[0].Message, "copied to dev:moved, but the source was not deleted") {
		t.Errorf("move with a failed source delete: %+v %v", res, err)
	}
	if got := e.keys("dev", ""); fmt.Sprint(got) != "[moved ok]" {
		t.Errorf("after a half-done move: %v", got)
	}
	if got := e.info("dev"); got.UsedBytes != 2 || got.Objects != 2 {
		t.Errorf("usage after a half-done move: %+v", got)
	}
}

func TestUnavailable(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(MiB)})
	e.g.Stop()
	_, err := e.c.List(ctx, "dev", "", "", false)
	wantCode(t, err, "unavailable")
	if err == nil || !strings.Contains(err.Error(), "systemctl status sacabox-garage") {
		t.Errorf("garage down: %v", err)
	}
	e.stop()
	_, err = e.c.Compartments(ctx)
	if err == nil || err.Error() != "sacabox-files is not running (systemctl status sacabox-files)" {
		t.Errorf("daemon down: %v", err)
	}
}

// TestStartupWith100kObjects checks NFR-6: ready within 30 s with 100 000 objects in total.
func TestStartupWith100kObjects(t *testing.T) {
	if testing.Short() {
		t.Skip("seeding 100 000 objects")
	}
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(MiB), "agent": rw(MiB)})
	c := e.s3Client()
	var wg sync.WaitGroup
	work := make(chan int)
	for range 64 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				bucket := "ws-dev"
				if i%2 == 1 {
					bucket = "ws-agent"
				}
				if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(fmt.Sprintf("seed/%06d", i)),
					Body: bytes.NewReader(nil)}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for i := range 100000 {
		work <- i
	}
	close(work)
	wg.Wait()
	e.stop()
	start := time.Now()
	e.start()
	took := time.Since(start)
	t.Logf("ready after %s with 100 000 objects", took)
	if took > 30*time.Second {
		t.Errorf("startup took %s", took)
	}
	if got := e.info("dev").Objects + e.info("agent").Objects; got != 100000 {
		t.Errorf("counted %d objects", got)
	}
}

func TestCapacityWarningAndLayout(t *testing.T) {
	e := newEnv(t, map[string]manifest.Compartment{"dev": rw(MiB)})
	if strings.Contains(e.logs.String(), "exceeds the free space") {
		t.Errorf("warning with a capacity that fits:\n%s", e.logs)
	}
	e.files.CapacityBytes = 1 << 50
	e.restart()
	if !strings.Contains(e.logs.String(), "files.capacity exceeds the free space") {
		t.Errorf("no capacity warning:\n%s", e.logs)
	}
	l, err := e.admin.Layout(ctx)
	if err != nil || len(l.Roles) != 1 || *l.Roles[0].Capacity != 1<<50 {
		t.Errorf("layout capacity not updated: %+v %v", l, err)
	}
}
