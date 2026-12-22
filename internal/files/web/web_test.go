package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/service"
)

const port = 9480

// fakeStore is an in-memory sacabox-files with compartments dev (active, readwrite, running),
// agent (active) and old (orphaned). It records every state-changing call.
type fakeStore struct {
	mu      sync.Mutex
	objects map[string]map[string]string
	calls   []string
	pushes  []service.PushRequest
	copies  []service.CopyRequest
	running map[string]bool
	// collectTakes makes Collect run this long, unless its context ends first
	collectTakes time.Duration
}

func newStore() *fakeStore {
	return &fakeStore{objects: map[string]map[string]string{
		"dev":   {"docs/a.txt": "A", "docs/a/x": "X", "docs/x/y/z.txt": "Z", "docs/x/w": "W", "in/old.txt": "O"},
		"agent": {}, "old": {"k": "v"},
	}, running: map[string]bool{"dev": true}}
}

func (f *fakeStore) Compartments(context.Context) ([]service.Info, error) {
	rw, q := "readwrite", int64(10<<20)
	run, stop := true, false
	return []service.Info{
		{Name: "agent", State: "active", Access: &rw, QuotaBytes: &q, Running: &stop},
		{Name: "dev", State: "active", Access: &rw, QuotaBytes: &q, Running: &run},
		{Name: "old", State: "orphaned"},
	}, nil
}

func (f *fakeStore) List(_ context.Context, name, prefix, _ string, _ int, recursive bool) (*service.Listing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	objs, ok := f.objects[name]
	if !ok {
		return nil, &service.Error{Code: "not_enabled", Msg: "files not enabled for " + name}
	}
	l := &service.Listing{Prefixes: []string{}, Objects: []garage.Object{}}
	var ks []string
	for k := range objs {
		if strings.HasPrefix(k, prefix) {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	seen := map[string]bool{}
	for _, k := range ks {
		rest := k[len(prefix):]
		if i := strings.IndexByte(rest, '/'); !recursive && i >= 0 {
			if p := prefix + rest[:i+1]; !seen[p] {
				seen[p] = true
				l.Prefixes = append(l.Prefixes, p)
			}
			continue
		}
		l.Objects = append(l.Objects, garage.Object{Key: k, Size: int64(len(objs[k])), Modified: time.Unix(0, 0)})
	}
	return l, nil
}

func (f *fakeStore) Get(_ context.Context, name, key string) (io.ReadCloser, *garage.Object, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.objects[name][key]
	if !ok {
		return nil, nil, &service.Error{Code: "not_found", Msg: "not found"}
	}
	return io.NopCloser(strings.NewReader(v)), &garage.Object{Key: key, Size: int64(len(v))}, nil
}

func (f *fakeStore) Put(_ context.Context, c service.Caller, name, key string, r io.Reader, size int64, force bool) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("put %s %s:%s force=%v size=%d", c.ID, name, key, force, size))
	if _, ok := f.objects[name][key]; ok && !force {
		return 0, &service.Error{Code: "exists", Msg: "exists (use --force to replace it)"}
	}
	f.objects[name][key] = string(b)
	return int64(len(b)), nil
}

func (f *fakeStore) Delete(_ context.Context, _ service.Caller, name, key string, recursive bool) (*service.DeleteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("delete %s:%s r=%v", name, key, recursive))
	res := &service.DeleteResult{}
	for k := range f.objects[name] {
		if k == key || (recursive && strings.HasPrefix(k, key)) {
			delete(f.objects[name], k)
			res.DeletedCount++
		}
	}
	return res, nil
}

func (f *fakeStore) Copy(_ context.Context, _ service.Caller, req service.CopyRequest) (*service.CopyResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.copies = append(f.copies, req)
	res := &service.CopyResult{}
	for k, v := range f.objects[req.From.Name] {
		if k == req.From.Key || (req.Recursive && strings.HasPrefix(k, req.From.Key)) {
			to := req.To.Key + strings.TrimPrefix(k, req.From.Key)
			f.objects[req.To.Name][to] = v
			res.Copied = append(res.Copied, service.Copied{From: k, To: to})
		}
	}
	sort.Slice(res.Copied, func(i, j int) bool { return res.Copied[i].From < res.Copied[j].From })
	return res, nil
}

func (f *fakeStore) Push(_ context.Context, _ service.Caller, name string, req service.PushRequest) (*service.PushResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.running[name] {
		return nil, &service.Error{Code: "not_running", Msg: name + " is not running"}
	}
	f.pushes = append(f.pushes, req)
	res := &service.PushResult{}
	for _, k := range req.Keys {
		res.Pushed = append(res.Pushed, strings.TrimPrefix(k, req.Root))
	}
	return res, nil
}

func (f *fakeStore) Collect(ctx context.Context, _ service.Caller, name string, keep bool) (*service.CollectResult, error) {
	if f.collectTakes > 0 {
		select {
		case <-time.After(f.collectTakes):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fmt.Sprintf("collect %s keep=%v", name, keep))
	return &service.CollectResult{Stored: []string{"collected/x/r.pdf"}, Skipped: []service.Skipped{{Name: "evil\x1b[31m", Reason: "symlink"}}, SkippedCount: 1}, nil
}

func (f *fakeStore) Purge(_ context.Context, _ service.Caller, name, confirm string) (*service.PurgeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if confirm != name {
		return nil, &service.Error{Code: "invalid_name", Msg: "confirmation does not match"}
	}
	f.calls = append(f.calls, "purge "+name)
	n := len(f.objects[name])
	f.objects[name] = map[string]string{}
	return &service.PurgeResult{DeletedObjects: int64(n)}, nil
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t     *testing.T
	srv   *Server
	store *fakeStore
	logs  *syncBuf
	clock time.Time
}

func newHarness(t *testing.T) *harness {
	h := &harness{t: t, store: newStore(), logs: &syncBuf{}, clock: time.Unix(1_800_000_000, 0)}
	log := slog.New(slog.NewTextHandler(h.logs, nil))
	auth := NewAuth(port)
	auth.now = func() time.Time { return h.clock }
	h.srv = &Server{S: h.store, Auth: auth, Audit: service.NewAudit(log), Log: log, Port: port, MaxEntries: 10,
		HostUID: testHostUID, peerUID: testPeerUID}
	return h
}

func (h *harness) do(req *http.Request) *httptest.ResponseRecorder {
	if req.Host == "example.com" {
		req.Host = "127.0.0.1:" + strconv.Itoa(port)
	}
	req.RemoteAddr = "127.0.0.1:40000"
	w := httptest.NewRecorder()
	h.srv.ServeHTTP(w, req)
	return w
}

// login runs the whole code flow and returns the session cookie and the CSRF token.
func (h *harness) login() (*http.Cookie, string) {
	h.t.Helper()
	_, u, _ := h.srv.Auth.Issue("/")
	w := h.do(httptest.NewRequest("GET", u, nil))
	if w.Code != 200 {
		h.t.Fatalf("login: %d %s", w.Code, w.Body)
	}
	c := w.Result().Cookies()[0]
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	body := h.do(r).Body.String()
	m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(body)
	if m == nil {
		h.t.Fatalf("no csrf token on the overview: %s", body)
	}
	return c, m[1]
}

// post sends a form like a browser on the UI's own pages does.
func (h *harness) post(c *http.Cookie, path string, form url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://127.0.0.1:"+strconv.Itoa(port))
	if c != nil {
		r.AddCookie(c)
	}
	return h.do(r)
}

func TestHostChecked(t *testing.T) {
	h := newHarness(t)
	for _, host := range []string{"evil.example:9480", "127.0.0.1", "127.0.0.1:9481", "localhost.evil:9480", "[::1]:9480", "LOCALHOST:9480"} {
		r := httptest.NewRequest("GET", "/static/style.css", nil)
		r.Host = host
		if w := h.do(r); w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q: %d, want 421", host, w.Code)
		}
	}
	if !strings.Contains(h.logs.String(), `reason="host not allowed"`) || !strings.Contains(h.logs.String(), "addr=127.0.0.1:40000") {
		t.Errorf("denial log: %s", h.logs)
	}
	for _, host := range []string{"127.0.0.1:9480", "localhost:9480"} {
		r := httptest.NewRequest("GET", "/static/style.css", nil)
		r.Host = host
		if w := h.do(r); w.Code != 200 {
			t.Errorf("Host %q: %d", host, w.Code)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	h := newHarness(t)
	c, _ := h.login()
	auth := func(r *http.Request) *http.Request { r.AddCookie(c); return r }
	for _, r := range []*http.Request{
		httptest.NewRequest("GET", "/", nil),
		httptest.NewRequest("GET", "/static/style.css", nil),
		httptest.NewRequest("GET", "/login?code=nope", nil),
		auth(httptest.NewRequest("GET", "/", nil)),
		auth(httptest.NewRequest("GET", "/m/dev/download?key=docs/a.txt", nil)),
		auth(httptest.NewRequest("GET", "/m/dev/?prefix=docs/", nil)),
	} {
		w := h.do(r)
		want := map[string]string{
			"Content-Security-Policy": "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
			"X-Content-Type-Options":  "nosniff",
			"X-Frame-Options":         "DENY",
			"Referrer-Policy":         "same-origin",
			"Cache-Control":           "no-store",
		}
		for k, v := range want {
			if got := w.Header().Get(k); got != v {
				t.Errorf("%s: %s = %q, want %q", r.URL, k, got, v)
			}
		}
	}
}

func TestNotLoggedIn(t *testing.T) {
	h := newHarness(t)
	for _, p := range []string{"/", "/m/dev/", "/m/dev/download?key=docs/a.txt", "/anything"} {
		w := h.do(httptest.NewRequest("GET", p, nil))
		body := w.Body.String()
		if w.Code != 401 || !strings.Contains(body, "sacabox files") || strings.Contains(body, "docs") || strings.Contains(body, "agent") {
			t.Errorf("%s: %d %s", p, w.Code, body)
		}
	}
	// a cookie that is not a session
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: strings.Repeat("0", 64)})
	if w := h.do(r); w.Code != 401 {
		t.Errorf("forged cookie: %d", w.Code)
	}
}

func TestLoginFlow(t *testing.T) {
	h := newHarness(t)
	id, u, err := h.srv.Auth.Issue("/m/dev/")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^http://127\.0\.0\.1:9480/login\?code=[0-9a-f]{64}$`).MatchString(u) || len(id) != 32 {
		t.Fatalf("grant %q %q", id, u)
	}
	code := strings.TrimPrefix(u, "http://127.0.0.1:9480/login?code=")
	if s := h.srv.Auth.State(id); s != "pending" {
		t.Errorf("state %s", s)
	}
	// the id never logs in
	if w := h.do(httptest.NewRequest("GET", "/login?code="+id, nil)); w.Code != 403 || !strings.Contains(w.Body.String(), "Login link expired") {
		t.Errorf("id as code: %d", w.Code)
	}
	w := h.do(httptest.NewRequest("GET", u, nil))
	if w.Code != 200 {
		t.Fatalf("login: %d", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `<meta http-equiv="refresh" content="0; url=/m/dev/">`) || strings.Contains(body, code) {
		t.Errorf("login page: %s", body)
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("cookies %v", cookies)
	}
	sc := w.Header().Get("Set-Cookie")
	for _, attr := range []string{"Path=/", "HttpOnly", "SameSite=Strict", "Max-Age=43200"} {
		if !strings.Contains(sc, attr) {
			t.Errorf("cookie %q lacks %s", sc, attr)
		}
	}
	if len(cookies[0].Value) != 64 || cookies[0].Value == code {
		t.Errorf("session token %q", cookies[0].Value)
	}
	if s := h.srv.Auth.State(id); s != "used" {
		t.Errorf("state after login %s", s)
	}
	// single use
	if w := h.do(httptest.NewRequest("GET", u, nil)); w.Code != 403 || !strings.Contains(w.Body.String(), "Login link expired") {
		t.Errorf("reuse: %d", w.Code)
	}
	// the session works, and the next page carries no code
	r := httptest.NewRequest("GET", "/m/dev/", nil)
	r.AddCookie(cookies[0])
	if w := h.do(r); w.Code != 200 || strings.Contains(w.Body.String(), code) {
		t.Errorf("browse after login: %d", w.Code)
	}
	logs := h.logs.String()
	if !strings.Contains(logs, "action=login") || strings.Contains(logs, code) || strings.Contains(logs, cookies[0].Value) {
		t.Errorf("logs: %s", logs)
	}
	if !strings.Contains(logs, `reason="invalid login code"`) {
		t.Errorf("failed login not logged: %s", logs)
	}
}

func TestLoginExpiry(t *testing.T) {
	h := newHarness(t)
	id, u, _ := h.srv.Auth.Issue("/")
	h.clock = h.clock.Add(CodeTTL)
	if s := h.srv.Auth.State(id); s != "expired" {
		t.Errorf("state after 60 s: %s", s)
	}
	if w := h.do(httptest.NewRequest("GET", u, nil)); w.Code != 403 {
		t.Errorf("expired code: %d", w.Code)
	}
	h.clock = h.clock.Add(idKeep)
	if s := h.srv.Auth.State(id); s != "expired" {
		t.Errorf("forgotten id: %s", s)
	}
	if s := h.srv.Auth.State("unknown"); s != "expired" {
		t.Errorf("unknown id: %s", s)
	}
	// sessions end after 12 h
	c, _ := h.login()
	h.clock = h.clock.Add(SessionTTL - time.Second)
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if w := h.do(r); w.Code != 200 {
		t.Errorf("session before 12 h: %d", w.Code)
	}
	h.clock = h.clock.Add(time.Second)
	r = httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if w := h.do(r); w.Code != 401 {
		t.Errorf("session after 12 h: %d", w.Code)
	}
}

func TestLoginNotRateLimited(t *testing.T) {
	h := newHarness(t)
	h.srv.Audit.Window = time.Hour
	_, u, _ := h.srv.Auth.Issue("/")
	for i := 0; i < 1000; i++ {
		h.do(httptest.NewRequest("GET", "/login?code="+strings.Repeat("ab", 32), nil))
	}
	if w := h.do(httptest.NewRequest("GET", u, nil)); w.Code != 200 {
		t.Errorf("valid code after 1 000 failures: %d", w.Code)
	}
	// aggregated: one line for the first failure, the rest only counted
	if n := strings.Count(h.logs.String(), "invalid login code"); n != 1 {
		t.Errorf("%d log lines for 1 000 failures", n)
	}
}

func TestTablesBounded(t *testing.T) {
	h := newHarness(t)
	first, _, _ := h.srv.Auth.Issue("/")
	var last string
	for i := 0; i < maxCodes; i++ {
		_, last, _ = h.srv.Auth.Issue("/")
	}
	if s := h.srv.Auth.State(first); s != "expired" {
		t.Errorf("evicted code: %s", s)
	}
	if len(h.srv.Auth.codes) != maxCodes {
		t.Errorf("%d codes kept", len(h.srv.Auth.codes))
	}
	if w := h.do(httptest.NewRequest("GET", last, nil)); w.Code != 200 {
		t.Errorf("newest code: %d", w.Code)
	}
	for i := 0; i < maxSessions+5; i++ {
		_, u, _ := h.srv.Auth.Issue("/")
		h.do(httptest.NewRequest("GET", u, nil))
	}
	if len(h.srv.Auth.sessions) != maxSessions {
		t.Errorf("%d sessions kept", len(h.srv.Auth.sessions))
	}
}

func TestValidPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/": true, "/m/dev/": true, "/m/dev/?prefix=a%2F": true,
		"": false, "m/dev/": false, "//evil.example/": false, "/\\evil.example": false, "/a b": false,
		"/a\"><script>": false, "/%zz": false, "/a\n": false, "/" + strings.Repeat("a", 1024): false,
		"javascript:alert(1)": false,
	} {
		if got := ValidPath(p); got != want {
			t.Errorf("ValidPath(%q) = %v", p, got)
		}
	}
	h := newHarness(t)
	_, u, _ := h.srv.Auth.Issue("//evil.example/")
	w := h.do(httptest.NewRequest("GET", u, nil))
	if !strings.Contains(w.Body.String(), `url=/">`) {
		t.Errorf("invalid path not replaced by /: %s", w.Body)
	}
}

func TestPostOriginAndCSRF(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	form := url.Values{"csrf": {csrf}, "confirm": {"agent"}}
	send := func(origin, referer string, f url.Values) int {
		r := httptest.NewRequest("POST", "/m/agent/purge", strings.NewReader(f.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		r.AddCookie(c)
		return h.do(r).Code
	}
	for _, tc := range []struct {
		origin, referer string
		want            int
	}{
		{"http://evil.example", "", 403},
		{"null", "", 403},
		{"http://127.0.0.1:9481", "", 403},
		{"https://127.0.0.1:9480", "", 403},
		{"http://localhost:9480", "", 403}, // a different origin from the Host used
		{"", "", 403},
		{"", "http://evil.example/m/agent/", 403},
		{"", "http://127.0.0.1:9480/m/agent/", 200},
		{"http://127.0.0.1:9480", "", 200},
	} {
		if got := send(tc.origin, tc.referer, form); got != tc.want {
			t.Errorf("Origin %q Referer %q: %d, want %d", tc.origin, tc.referer, got, tc.want)
		}
	}
	// token missing, wrong, or only in the URL
	for _, f := range []url.Values{{"confirm": {"agent"}}, {"csrf": {strings.Repeat("0", 64)}, "confirm": {"agent"}}} {
		if got := send("http://127.0.0.1:9480", "", f); got != 403 {
			t.Errorf("form %v: %d", f, got)
		}
	}
	r := httptest.NewRequest("POST", "/m/agent/purge?csrf="+csrf, strings.NewReader("confirm=agent"))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "http://127.0.0.1:9480")
	r.AddCookie(c)
	if w := h.do(r); w.Code != 403 {
		t.Errorf("token in the query: %d", w.Code)
	}
	// without a session, even with a valid-looking token
	if w := h.post(nil, "/m/agent/purge", form); w.Code != 401 {
		t.Errorf("no session: %d", w.Code)
	}
	logs := h.logs.String()
	for _, reason := range []string{"origin not allowed", "csrf token invalid", "no session"} {
		if !strings.Contains(logs, `reason="`+reason+`"`) {
			t.Errorf("no %q line: %s", reason, logs)
		}
	}
	if strings.Contains(logs, csrf) || strings.Contains(logs, c.Value) || strings.Contains(logs, "confirm") {
		t.Errorf("secret or body in the log: %s", logs)
	}
	// GET never changes anything
	if len(h.store.calls) != 2 {
		t.Errorf("calls %v", h.store.calls)
	}
}

func TestFormTooLarge(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	big := url.Values{"csrf": {csrf}, "key": {strings.Repeat("a", maxForm)}}
	if w := h.post(c, "/m/dev/delete", big); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("2 MiB form: %d", w.Code)
	}
}

func TestEscaping(t *testing.T) {
	h := newHarness(t)
	h.store.objects["dev"]["<script>alert(1)<\\script>"] = "x"
	c, _ := h.login()
	r := httptest.NewRequest("GET", "/m/dev/", nil)
	r.AddCookie(c)
	body := h.do(r).Body.String()
	if strings.Contains(body, "<script>") || !strings.Contains(body, `>&lt;script&gt;alert(1)&lt;\script&gt;</a>`) {
		t.Errorf("key not escaped: %s", body)
	}
	// no JavaScript served and no unescaped HTML in the templates or the code
	err := fs.WalkDir(assets, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, _ := assets.ReadFile(p)
		if bytes.Contains(bytes.ToLower(b), []byte("<script")) || bytes.Contains(b, []byte("javascript:")) {
			t.Errorf("%s contains script", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"server.go", "actions.go", "pages.go", "auth.go"} {
		b, _ := os.ReadFile(f)
		if bytes.Contains(b, []byte("template."+"HTML")) {
			t.Errorf("%s uses template.HTML", f)
		}
	}
}

func TestDownload(t *testing.T) {
	h := newHarness(t)
	key := `in/a "q"é\x.txt`
	h.store.objects["dev"][key] = "data"
	c, _ := h.login()
	r := httptest.NewRequest("GET", "/m/dev/download?key="+url.QueryEscape(key), nil)
	r.AddCookie(c)
	w := h.do(r)
	if w.Code != 200 || w.Body.String() != "data" {
		t.Fatalf("download: %d %s", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type %s", ct)
	}
	want := `attachment; filename="a__q___x.txt"; filename*=UTF-8''a%20%22q%22%C3%A9%5Cx.txt`
	if cd := w.Header().Get("Content-Disposition"); cd != want {
		t.Errorf("Content-Disposition %s, want %s", cd, want)
	}
	if cd := ContentDisposition("a/<b>.html"); cd != `attachment; filename="_b_.html"; filename*=UTF-8''%3Cb%3E.html` {
		t.Errorf("html name: %s", cd)
	}
	r = httptest.NewRequest("GET", "/m/dev/download?key=nope", nil)
	r.AddCookie(c)
	if w := h.do(r); w.Code != 404 || w.Header().Get("Content-Disposition") != "" {
		t.Errorf("missing key: %d", w.Code)
	}
}

func multipartBody(t *testing.T, parts [][3]string) (*bytes.Buffer, string) {
	t.Helper()
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	for _, p := range parts {
		if p[0] == "file" {
			w, err := mw.CreatePart(map[string][]string{"Content-Disposition": {
				fmt.Sprintf(`form-data; name="file"; filename=%q`, p[1])}})
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.WriteString(w, p[2])
			continue
		}
		_ = mw.WriteField(p[0], p[1])
	}
	_ = mw.Close()
	return &b, mw.FormDataContentType()
}

func (h *harness) upload(c *http.Cookie, parts [][3]string) *httptest.ResponseRecorder {
	body, ct := multipartBody(h.t, parts)
	r := httptest.NewRequest("POST", "/m/dev/upload", body)
	r.Header.Set("Content-Type", ct)
	r.Header.Set("Origin", "http://127.0.0.1:9480")
	r.AddCookie(c)
	return h.do(r)
}

func TestUpload(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	w := h.upload(c, [][3]string{{"csrf", csrf, ""}, {"destPrefix", "in/", ""},
		{"file", "one.txt", "1"}, {"file", `C:\Users\you\two.txt`, "2"}, {"file", "dir/three.txt", "3"}})
	if w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	for k, v := range map[string]string{"in/one.txt": "1", "in/two.txt": "2", "in/three.txt": "3"} {
		if h.store.objects["dev"][k] != v {
			t.Errorf("%s = %q", k, h.store.objects["dev"][k])
		}
	}
	// streamed: size unknown to the store; the session's log id is the caller
	if !strings.Contains(h.store.calls[0], "size=-1") || !strings.HasPrefix(h.store.calls[0], "put session=") {
		t.Errorf("put call %s", h.store.calls[0])
	}
	// existing key without and with "Replace existing"; invalid names fail alone
	w = h.upload(c, [][3]string{{"csrf", csrf, ""}, {"destPrefix", "in/", ""}, {"file", "one.txt", "new"}, {"file", "..", "x"}, {"file", "ok\u202etxt", "x"}})
	body := w.Body.String()
	if h.store.objects["dev"]["in/one.txt"] != "1" || !strings.Contains(body, "exists (check “Replace existing” to replace it)") ||
		!strings.Contains(body, "invalid name") {
		t.Errorf("no replace: %s", body)
	}
	h.upload(c, [][3]string{{"csrf", csrf, ""}, {"destPrefix", "in/", ""}, {"replace", "yes", ""}, {"file", "one.txt", "new"}})
	if h.store.objects["dev"]["in/one.txt"] != "new" {
		t.Error("replace did not replace")
	}
}

func TestUploadCSRFFirst(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	for _, parts := range [][][3]string{
		{{"file", "a.txt", "data"}, {"csrf", csrf, ""}},
		{{"destPrefix", "", ""}, {"csrf", csrf, ""}, {"file", "a.txt", "data"}},
		{{"csrf", "wrong", ""}, {"file", "a.txt", "data"}},
		{{"file", "a.txt", "data"}},
	} {
		if w := h.upload(c, parts); w.Code != 403 {
			t.Errorf("%v: %d", parts, w.Code)
		}
	}
	if len(h.store.calls) != 0 {
		t.Errorf("file data reached the store: %v", h.store.calls)
	}
	// a foreign origin is refused before the body is looked at
	body, ct := multipartBody(t, [][3]string{{"csrf", csrf, ""}, {"file", "a.txt", "x"}})
	r := httptest.NewRequest("POST", "/m/dev/upload", body)
	r.Header.Set("Content-Type", ct)
	r.Header.Set("Origin", "http://evil.example")
	r.AddCookie(c)
	if w := h.do(r); w.Code != 403 || len(h.store.calls) != 0 {
		t.Errorf("foreign origin upload: %d", w.Code)
	}
}

func TestSelection(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	// push from docs/: key docs/a.txt and folder docs/x/
	w := h.post(c, "/m/dev/push", url.Values{"csrf": {csrf}, "root": {"docs/"}, "key": {"docs/a.txt"}, "prefix": {"docs/x/"}})
	if w.Code != 200 || len(h.store.pushes) != 1 {
		t.Fatalf("push: %d %s", w.Code, w.Body)
	}
	p := h.store.pushes[0]
	if p.Root != "docs/" || strings.Join(p.Keys, ",") != "docs/a.txt,docs/x/w,docs/x/y/z.txt" {
		t.Errorf("push request %+v", p)
	}
	if !strings.Contains(w.Body.String(), "pushed inbox/x/y/z.txt") {
		t.Errorf("push page: %s", w.Body)
	}
	// copy to agent under in/
	w = h.post(c, "/m/dev/copy", url.Values{"csrf": {csrf}, "root": {"docs/"}, "key": {"docs/a.txt"}, "prefix": {"docs/x/"},
		"dest": {"agent"}, "destPrefix": {"in/"}})
	if w.Code != 200 {
		t.Fatalf("copy: %d %s", w.Code, w.Body)
	}
	for _, k := range []string{"in/a.txt", "in/x/w", "in/x/y/z.txt"} {
		if _, ok := h.store.objects["agent"][k]; !ok {
			t.Errorf("agent lacks %s: %v", k, h.store.objects["agent"])
		}
	}
	if len(h.store.objects["agent"]) != 3 {
		t.Errorf("agent holds %v", h.store.objects["agent"])
	}
	// refusals before anything is done
	n := len(h.store.copies) + len(h.store.pushes)
	for _, tc := range []struct {
		path string
		form url.Values
		code int
	}{
		{"/m/dev/copy", url.Values{"key": {"docs/a"}, "prefix": {"docs/a/"}, "dest": {"agent"}}, 409},
		{"/m/dev/push", url.Values{"key": {"docs/a"}, "prefix": {"docs/a/"}}, 409},
		{"/m/dev/push", url.Values{"key": {"other/b.txt"}}, 400},
		{"/m/dev/push", url.Values{"key": {"docs/x/w"}}, 400},
		{"/m/dev/push", url.Values{"prefix": {"docs/x/y/"}}, 400},
		{"/m/dev/push", url.Values{"prefix": {"other/"}}, 400},
		{"/m/dev/push", url.Values{"key": {"docs/../etc"}}, 400},
		{"/m/dev/push", url.Values{}, 400},
		{"/m/dev/copy", url.Values{"key": {"docs/a.txt"}, "dest": {"Evil"}}, 400},
		{"/m/dev/copy", url.Values{"key": {"docs/a.txt"}, "dest": {"agent"}, "destPrefix": {"no-slash"}}, 400},
		{"/m/dev/delete", url.Values{"prefix": {"docs/x/"}}, 400},
	} {
		f := tc.form
		f.Set("csrf", csrf)
		if _, ok := f["root"]; !ok {
			f.Set("root", "docs/")
		}
		w := h.post(c, tc.path, f)
		if w.Code != tc.code {
			t.Errorf("%s %v: %d, want %d: %s", tc.path, f, w.Code, tc.code, w.Body)
		}
	}
	if len(h.store.copies)+len(h.store.pushes) != n || len(h.store.calls) != 0 {
		t.Errorf("a refused action did something: %v %v %v", h.store.copies, h.store.pushes, h.store.calls)
	}
	// more objects than MaxEntries (10)
	for i := 0; i < 11; i++ {
		h.store.objects["dev"][fmt.Sprintf("big/f%d", i)] = "x"
	}
	if w := h.post(c, "/m/dev/push", url.Values{"csrf": {csrf}, "root": {""}, "prefix": {"big/"}}); w.Code != 413 {
		t.Errorf("too many: %d", w.Code)
	}
}

func TestSendAndActions(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	// send to a running machine: copy, then push exactly what was written
	w := h.post(c, "/m/dev/send", url.Values{"csrf": {csrf}, "root": {"docs/"}, "prefix": {"docs/x/"}, "dest": {"dev"}, "destPrefix": {"in/"}, "move": {"yes"}})
	if w.Code != 200 || len(h.store.pushes) != 1 {
		t.Fatalf("send: %d %s", w.Code, w.Body)
	}
	if p := h.store.pushes[0]; p.Root != "in/" || strings.Join(p.Keys, ",") != "in/x/w,in/x/y/z.txt" {
		t.Errorf("send push %+v", p)
	}
	if h.store.copies[0].Move {
		t.Error("send moved")
	}
	// to a stopped machine: copied, not pushed
	w = h.post(c, "/m/dev/send", url.Values{"csrf": {csrf}, "root": {"docs/"}, "key": {"docs/a.txt"}, "dest": {"agent"}, "destPrefix": {""}})
	if !strings.Contains(w.Body.String(), "copied, agent not running: not pushed") {
		t.Errorf("send to stopped: %s", w.Body)
	}
	// push on a stopped machine
	w = h.post(c, "/m/agent/push", url.Values{"csrf": {csrf}, "root": {""}, "key": {"a.txt"}})
	h.store.objects["agent"]["a.txt"] = "x"
	w = h.post(c, "/m/agent/push", url.Values{"csrf": {csrf}, "root": {""}, "key": {"a.txt"}})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "Machine not running") {
		t.Errorf("push to stopped: %d %s", w.Code, w.Body)
	}
	// delete a key and, confirmed, a folder
	w = h.post(c, "/m/dev/delete", url.Values{"csrf": {csrf}, "root": {"docs/"}, "key": {"docs/a.txt"}, "prefix": {"docs/x/"}, "confirm": {"yes"}})
	if w.Code != 200 || strings.Join(h.store.calls, ";") != "delete dev:docs/a.txt r=false;delete dev:docs/x/ r=true" {
		t.Errorf("delete: %d %v", w.Code, h.store.calls)
	}
	// collect with keep; guest names are shown sanitized
	w = h.post(c, "/m/dev/collect", url.Values{"csrf": {csrf}, "keep": {"yes"}})
	if !strings.Contains(h.store.calls[len(h.store.calls)-1], "keep=true") || strings.Contains(w.Body.String(), "\x1b") ||
		!strings.Contains(w.Body.String(), "skipped symlink: evil?[31m") {
		t.Errorf("collect: %v %s", h.store.calls, w.Body)
	}
	// purge needs the name
	if w := h.post(c, "/m/old/purge", url.Values{"csrf": {csrf}, "confirm": {"dev"}}); w.Code != 400 || len(h.store.objects["old"]) != 1 {
		t.Errorf("purge with the wrong name: %d", w.Code)
	}
	if w := h.post(c, "/m/old/purge", url.Values{"csrf": {csrf}, "confirm": {"old"}}); w.Code != 200 || len(h.store.objects["old"]) != 0 {
		t.Errorf("purge: %d", w.Code)
	}
	// logout ends the session
	if w := h.post(c, "/logout", url.Values{"csrf": {csrf}}); w.Code != 200 {
		t.Errorf("logout: %d", w.Code)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	if w := h.do(r); w.Code != 401 {
		t.Errorf("after logout: %d", w.Code)
	}
}

func TestBrowsePage(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	r := httptest.NewRequest("GET", "/m/dev/?prefix=docs/", nil)
	r.AddCookie(c)
	body := h.do(r).Body.String()
	for _, want := range []string{
		`value="docs/x/"`, `value="docs/a.txt"`, `name="root" value="docs/"`,
		`href="/m/dev/download?key=docs%2Fa.txt"`, `href="/m/dev/?prefix=docs%2Fx%2F"`,
		`formaction="/m/dev/push"`, `formaction="/m/dev/send"`, `action="/m/dev/collect"`,
		`enctype="multipart/form-data"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("browse page lacks %s", want)
		}
	}
	// the upload form puts the token before every other field
	up := body[strings.Index(body, `action="/m/dev/upload"`):]
	if strings.Index(up, `name="csrf" value="`+csrf+`"`) > strings.Index(up, `name="destPrefix"`) {
		t.Error("csrf is not the first upload field")
	}
	// orphans: no upload, push or collect
	r = httptest.NewRequest("GET", "/m/old/", nil)
	r.AddCookie(c)
	body = h.do(r).Body.String()
	if strings.Contains(body, "/m/old/upload") || strings.Contains(body, "/m/old/push") || strings.Contains(body, "/m/old/collect") {
		t.Error("orphan offers writes")
	}
	if !strings.Contains(body, "orphaned") {
		t.Error("orphan not marked")
	}
	// overview
	r = httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	body = h.do(r).Body.String()
	if !strings.Contains(body, `<a href="/m/old/">old</a>`) || !strings.Contains(body, "10.0 MiB") {
		t.Errorf("overview: %s", body)
	}
}

// TestEnterDoesNotDelete: Enter in a text field of the selection form clicks the form's default
// button, its first submit button; that one must be disabled (no submission at all), hidden and
// out of the tab order, and its action and the form's must not delete (F-215).
func TestEnterDoesNotDelete(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	r := httptest.NewRequest("GET", "/m/dev/?prefix=docs/", nil)
	r.AddCookie(c)
	body := h.do(r).Body.String()
	start := strings.Index(body, `id="selection"`)
	end := strings.Index(body[start:], "</form>")
	if start < 0 || end < 0 {
		t.Fatalf("no selection form: %s", body)
	}
	form := body[strings.LastIndex(body[:start], "<form") : start+end]
	open := form[:strings.Index(form, ">")]
	if strings.Contains(open, "delete") || !strings.Contains(open, `action="/m/dev/select"`) {
		t.Errorf("selection form: %s", open)
	}
	buttons := regexp.MustCompile(`<button[^>]*>`).FindAllString(form, -1)
	if len(buttons) < 2 {
		t.Fatalf("buttons %v", buttons)
	}
	first := buttons[0]
	for _, want := range []string{`type="submit"`, " disabled", " hidden", `tabindex="-1"`, `formaction="/m/dev/select"`} {
		if !strings.Contains(first, want) {
			t.Errorf("default button %s lacks %s", first, want)
		}
	}
	if !strings.Contains(buttons[1], `formaction="/m/dev/delete"`) {
		t.Errorf("Delete is not right after the default button: %v", buttons)
	}
	// the text fields of the form come after the default button
	if strings.Index(form, first) > strings.Index(form, `name="destPrefix"`) {
		t.Error("destPrefix precedes the default button")
	}
	// were it sent anyway, its action does nothing
	w := h.post(c, "/m/dev/select", url.Values{"csrf": {csrf}, "root": {"docs/"}, "key": {"docs/a.txt"}, "prefix": {"docs/x/"},
		"confirm": {"yes"}, "dest": {"agent"}, "destPrefix": {"in/"}})
	if w.Code != http.StatusNotFound || len(h.store.calls)+len(h.store.copies)+len(h.store.pushes) != 0 {
		t.Errorf("default action: %d, calls %v %v %v", w.Code, h.store.calls, h.store.copies, h.store.pushes)
	}
}

// TestSendCollectedFolder pins FR-15 AC 2: sending folder 20261217T120000Z/ while browsing
// collected/ of agent to dev with destination prefix in/ writes in/20261217T120000Z/<path> and
// pushes exactly those objects, with inbox paths relative to in/ (architecture 4.3).
func TestSendCollectedFolder(t *testing.T) {
	h := newHarness(t)
	c, csrf := h.login()
	h.store.objects["agent"] = map[string]string{
		"collected/20261217T120000Z/report.pdf":   "R",
		"collected/20261217T120000Z/logs/run.txt": "L",
		"collected/20261217T120000Z/a/b/c/d.txt":  "D",
		"collected/20261218T080000Z/later.txt":    "N",
		"collected/20261217T120000Z.txt":          "S",
		"outbox-notes.txt":                        "O",
	}
	before := len(h.store.objects["dev"])
	w := h.post(c, "/m/agent/send", url.Values{"csrf": {csrf}, "root": {"collected/"}, "prefix": {"collected/20261217T120000Z/"},
		"dest": {"dev"}, "destPrefix": {"in/"}})
	if w.Code != 200 || len(h.store.pushes) != 1 {
		t.Fatalf("send: %d %s", w.Code, w.Body)
	}
	want := []string{"in/20261217T120000Z/a/b/c/d.txt", "in/20261217T120000Z/logs/run.txt", "in/20261217T120000Z/report.pdf"}
	for _, k := range want {
		if _, ok := h.store.objects["dev"][k]; !ok {
			t.Errorf("dev lacks %s: %v", k, h.store.objects["dev"])
		}
	}
	if n := len(h.store.objects["dev"]); n != before+len(want) {
		t.Errorf("dev holds %d objects, want %d: %v", n, before+len(want), h.store.objects["dev"])
	}
	p := h.store.pushes[0]
	keys := append([]string(nil), p.Keys...)
	sort.Strings(keys)
	if p.Root != "in/" || strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("push request %+v, want root in/ and keys %v", p, want)
	}
	for _, name := range []string{"20261217T120000Z/report.pdf", "20261217T120000Z/logs/run.txt", "20261217T120000Z/a/b/c/d.txt"} {
		if !strings.Contains(w.Body.String(), "pushed inbox/"+name) {
			t.Errorf("result page lacks inbox/%s: %s", name, w.Body)
		}
	}
	if len(h.store.objects["agent"]) != 6 {
		t.Errorf("send changed the source: %v", h.store.objects["agent"])
	}
}

func TestCheckAddr(t *testing.T) {
	ok := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	if err := CheckAddr(ok, port); err != nil {
		t.Error(err)
	}
	for _, a := range []net.Addr{
		&net.TCPAddr{IP: net.IPv4zero, Port: port},
		&net.TCPAddr{IP: net.IPv6loopback, Port: port},
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 2), Port: port},
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port + 1},
		&net.UnixAddr{Name: "/run/x", Net: "unix"},
	} {
		if CheckAddr(a, port) == nil {
			t.Errorf("%v accepted", a)
		}
	}
	t.Setenv("LISTEN_FDS", "")
	if l, err := SystemdListener(port); l != nil || err != nil {
		t.Errorf("without LISTEN_FDS: %v %v", l, err)
	}
	t.Setenv("LISTEN_FDS", "1")
	t.Setenv("LISTEN_PID", "1")
	if _, err := SystemdListener(port); err == nil {
		t.Error("foreign LISTEN_PID accepted")
	}
}

// TestContrast checks every foreground/background pair of the stylesheet against WCAG 2.1 AA
// (NFR-4), in the light and the dark scheme.
func TestContrast(t *testing.T) {
	css, _ := assets.ReadFile("static/style.css")
	s := string(css)
	dark := strings.Index(s, "@media (prefers-color-scheme: dark)")
	vars := func(part string) map[string]string {
		m := map[string]string{}
		for _, v := range regexp.MustCompile(`--([a-z-]+): (#[0-9a-f]{6});`).FindAllStringSubmatch(part, -1) {
			m[v[1]] = v[2]
		}
		return m
	}
	text := [][2]string{{"fg", "bg"}, {"muted", "bg"}, {"link", "bg"}, {"fg", "stripe"}, {"muted", "stripe"}, {"link", "stripe"},
		{"button-fg", "button"}, {"danger-fg", "danger"}, {"error-fg", "error-bg"}, {"error-fg", "bg"}}
	ui := [][2]string{{"line", "bg"}, {"button", "bg"}, {"danger", "bg"}, {"focus", "bg"}, {"focus", "stripe"}, {"error-fg", "error-bg"}}
	for name, m := range map[string]map[string]string{"light": vars(s[:dark]), "dark": vars(s[dark:])} {
		for _, p := range text {
			if r := contrast(m[p[0]], m[p[1]]); r < 4.5 {
				t.Errorf("%s: %s on %s is %.2f:1", name, p[0], p[1], r)
			}
		}
		for _, p := range ui {
			if r := contrast(m[p[0]], m[p[1]]); r < 3 {
				t.Errorf("%s: %s against %s is %.2f:1", name, p[0], p[1], r)
			}
		}
	}
}

func contrast(a, b string) float64 {
	l1, l2 := luminance(a), luminance(b)
	if l1 < l2 {
		l1, l2 = l2, l1
	}
	return (l1 + 0.05) / (l2 + 0.05)
}

func luminance(hex string) float64 {
	if len(hex) != 7 {
		panic(errors.New("bad colour " + hex))
	}
	var c [3]float64
	for i := range c {
		v, _ := strconv.ParseUint(hex[1+2*i:3+2*i], 16, 8)
		x := float64(v) / 255
		if x <= 0.03928 {
			c[i] = x / 12.92
		} else {
			c[i] = math.Pow((x+0.055)/1.055, 2.4)
		}
	}
	return 0.2126*c[0] + 0.7152*c[1] + 0.0722*c[2]
}

func TestOnlyUploadSkipsFormToken(t *testing.T) {
	for p, want := range map[string]bool{"/m/dev/upload": true, "/m/dev/x/upload": false, "/logout/upload": false, "/m/Dev/upload": false, "/upload": false} {
		if isUpload(p) != want {
			t.Errorf("isUpload(%q) = %v", p, !want)
		}
	}
}
