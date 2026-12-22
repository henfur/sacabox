package control_test

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"sacabox/internal/files/control"
	"sacabox/internal/manifest"
)

// browser drives the web UI of a test daemon like the host user's browser would.
type browser struct {
	t      *testing.T
	base   string
	cookie *http.Cookie
	csrf   string
	c      *http.Client
}

// withUI hands the daemon a loopback listener, as sacabox-files.socket would.
func withUI(b *browser) func(*env) {
	return func(e *env) {
		t := e.t
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := l.Addr().(*net.TCPAddr).Port
		l.Close()
		e.files.UI.Port = port
		old := control.UIListener
		control.UIListener = func(p int) (net.Listener, error) {
			if p != port {
				return nil, fmt.Errorf("port %d, want %d", p, port)
			}
			return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		}
		t.Cleanup(func() { control.UIListener = old })
		*b = browser{t: t, base: fmt.Sprintf("http://127.0.0.1:%d", port),
			c: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	}
}

func (b *browser) login(e *env, path string) {
	b.t.Helper()
	g, err := e.c.Login(ctx, path)
	if err != nil {
		b.t.Fatal(err)
	}
	resp, err := b.c.Get(g.URL)
	if err != nil {
		b.t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || len(resp.Cookies()) != 1 {
		b.t.Fatalf("login: %s", resp.Status)
	}
	b.cookie = resp.Cookies()[0]
	if s, _ := e.c.LoginState(ctx, g.ID); s != "used" {
		b.t.Errorf("login state %s", s)
	}
	_, body := b.get("/")
	m := regexp.MustCompile(`name="csrf" value="([0-9a-f]+)"`).FindStringSubmatch(body)
	if m == nil {
		b.t.Fatalf("overview: %s", body)
	}
	b.csrf = m[1]
}

func (b *browser) send(req *http.Request) (int, string) {
	b.t.Helper()
	if b.cookie != nil {
		req.AddCookie(b.cookie)
	}
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (b *browser) get(path string) (int, string) {
	req, _ := http.NewRequest("GET", b.base+path, nil)
	return b.send(req)
}

func (b *browser) post(path string, f url.Values) (int, string) {
	f.Set("csrf", b.csrf)
	req, _ := http.NewRequest("POST", b.base+path, strings.NewReader(f.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", b.base)
	return b.send(req)
}

func (b *browser) upload(name, prefix string, files map[string][]byte) (int, string) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("csrf", b.csrf)
	_ = mw.WriteField("destPrefix", prefix)
	for n, d := range files {
		w, _ := mw.CreateFormFile("file", n)
		_, _ = w.Write(d)
	}
	_ = mw.Close()
	req, _ := http.NewRequest("POST", b.base+"/m/"+name+"/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", b.base)
	return b.send(req)
}

func TestUIAgainstGarage(t *testing.T) {
	var b browser
	e, g := newTransferEnv(t, defaultComps(), withUI(&b))
	// without a session: the explanation, no data
	if code, body := b.get("/"); code != 401 || strings.Contains(body, "/m/dev") {
		t.Errorf("no session: %d", code)
	}
	b.login(e, "/m/dev/")

	// upload, browse, download
	one := data(3 * MiB)
	if code, body := b.upload("dev", "in/", map[string][]byte{"one.bin": one, "two.txt": []byte("two")}); code != 200 {
		t.Fatalf("upload: %d %s", code, body)
	}
	if got := e.get("dev", "in/one.bin"); !bytes.Equal(got, one) {
		t.Error("uploaded bytes differ")
	}
	if code, body := b.get("/m/dev/?prefix=in/"); code != 200 || !strings.Contains(body, `value="in/one.bin"`) {
		t.Errorf("browse: %d", code)
	}
	req, _ := http.NewRequest("GET", b.base+"/m/dev/download?key=in/two.txt", nil)
	req.AddCookie(b.cookie)
	resp, err := b.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(got) != "two" || resp.Header.Get("Content-Disposition") != `attachment; filename="two.txt"; filename*=UTF-8''two.txt` {
		t.Errorf("download %q %v", got, resp.Header)
	}

	// send the folder to agent's inbox under in/
	code, body := b.post("/m/dev/send", url.Values{"root": {""}, "prefix": {"in/"}, "dest": {"agent"}, "destPrefix": {"from-dev/"}})
	if code != 200 || g.read("inbox/in/two.txt") != "two" {
		t.Errorf("send: %d %s", code, body)
	}
	if ks := e.keys("agent", ""); strings.Join(ks, ",") != "from-dev/in/one.bin,from-dev/in/two.txt" {
		t.Errorf("agent keys %v", ks)
	}
	// a stopped machine
	if err := e.put("stopped", "a", []byte("a"), false); err != nil {
		t.Fatal(err)
	}
	if code, body := b.post("/m/stopped/push", url.Values{"root": {""}, "key": {"a"}}); code != 409 || !strings.Contains(body, "Machine not running") {
		t.Errorf("push to stopped: %d", code)
	}
	// collect
	g.write("outbox/r.txt", []byte("result"))
	if code, body := b.post("/m/dev/collect", url.Values{}); code != 200 || !strings.Contains(body, "/r.txt") || g.exists("outbox/r.txt") {
		t.Errorf("collect: %d %s", code, body)
	}
	// purge with the name, then an upload works at once
	if code, _ := b.post("/m/dev/purge", url.Values{"confirm": {"dev"}}); code != 200 || len(e.keys("dev", "")) != 0 {
		t.Errorf("purge: %d", code)
	}
	if code, _ := b.upload("dev", "", map[string][]byte{"again": []byte("x")}); code != 200 {
		t.Errorf("upload after purge: %d", code)
	}
	if !strings.Contains(e.logs.String(), "interface=ui") || strings.Contains(e.logs.String(), b.cookie.Value) || strings.Contains(e.logs.String(), b.csrf) {
		t.Error("audit lines missing, or a secret in the log")
	}
}

// FR-4: a browser upload over the quota fails while streaming and leaves no object.
func TestUIUploadQuota(t *testing.T) {
	var b browser
	e, _ := newTransferEnv(t, map[string]manifest.Compartment{"dev": rw(10 * MiB)}, withUI(&b))
	if err := e.put("dev", "nine", data(9*MiB), false); err != nil {
		t.Fatal(err)
	}
	b.login(e, "/")
	code, body := b.upload("dev", "", map[string][]byte{"two": data(2 * MiB)})
	if !strings.Contains(body, "quota exceeded") {
		t.Errorf("over quota: %d %s", code, body)
	}
	if ks := e.keys("dev", ""); strings.Join(ks, ",") != "nine" {
		t.Errorf("keys %v", ks)
	}
	if i := e.info("dev"); i.UsedBytes != 9*MiB {
		t.Errorf("usage %d", i.UsedBytes)
	}
}
