package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/keys"
	"sacabox/internal/files/proctcp"
	"sacabox/internal/files/service"
)

// Store is what the UI asks of sacabox-files: the same operations as the control API.
type Store interface {
	Compartments(ctx context.Context) ([]service.Info, error)
	List(ctx context.Context, name, prefix, after string, limit int, recursive bool) (*service.Listing, error)
	Get(ctx context.Context, name, key string) (io.ReadCloser, *garage.Object, error)
	Put(ctx context.Context, caller service.Caller, name, key string, r io.Reader, size int64, force bool) (int64, error)
	Delete(ctx context.Context, caller service.Caller, name, key string, recursive bool) (*service.DeleteResult, error)
	Copy(ctx context.Context, caller service.Caller, req service.CopyRequest) (*service.CopyResult, error)
	Push(ctx context.Context, caller service.Caller, name string, req service.PushRequest) (*service.PushResult, error)
	Collect(ctx context.Context, caller service.Caller, name string, keep bool) (*service.CollectResult, error)
	Purge(ctx context.Context, caller service.Caller, name, confirm string) (*service.PurgeResult, error)
}

const (
	cookieName = "sacabox_session"
	// maxHeaderBytes and maxForm are the request limits of SR-3; file parts of an upload are
	// streamed and bounded by the quota instead.
	maxHeaderBytes = 64 << 10
	maxForm        = 1 << 20
	pageSize       = 200
)

//go:embed templates/*.html static/style.css
var assets embed.FS

var pages = template.Must(template.New("").Funcs(template.FuncMap{
	"show": keys.Display,
}).ParseFS(assets, "templates/*.html"))

// Server serves the UI on the listener systemd passes in (sacabox-files.socket).
type Server struct {
	S     Store
	Auth  *Auth
	Audit *service.Audit
	Log   *slog.Logger
	// Port is the UI port: the only one accepted in Host and Origin.
	Port int
	// MaxEntries bounds the objects one action handles (the manifest's maxEntries).
	MaxEntries int
	// HostUID is the host user's uid: its connections and root's are never refused for being
	// over the other users' allowance (maxOtherConns).
	HostUID uint32
	// peerUID finds a connection's peer uid; tests replace it, nil reads procNetTCP.
	peerUID func(local, remote net.Addr) (uint32, error)
}

// procNetTCP is the kernel's IPv4 TCP table: the UI listens on 127.0.0.1 only (SR-6), and
// sacabox-files shares the host's network namespace, so its clients' sockets are listed there.
var procNetTCP = "/proc/net/tcp"

// Serve runs the UI on l until ctx ends.
func (srv *Server) Serve(ctx context.Context, l net.Listener) error {
	hs := srv.httpServer()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	peerUID := srv.peerUID
	if peerUID == nil {
		peerUID = func(local, remote net.Addr) (uint32, error) { return proctcp.PeerUID(procNetTCP, local, remote) }
	}
	privileged := func(uid uint32) bool { return uid == srv.HostUID || uid == 0 }
	refused := func(peer string) { srv.Audit.Deny("ui", "too many connections from other users", peer) }
	err := hs.Serve(limitListen(l, maxConns, maxOtherConns, peerUID, privileged, refused))
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (srv *Server) httpServer() *http.Server {
	return &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       bodyTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		ErrorLog:          slog.NewLogLogger(srv.Log.Handler(), slog.LevelWarn),
	}
}

// securityHeaders go on every response (SR-12). same-origin, not no-referrer: under
// no-referrer browsers send `Origin: null` on form posts, which the Origin check refuses (Q-26).
func securityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
}

func (srv *Server) deny(r *http.Request, reason string) {
	srv.Audit.Deny("ui", reason, "addr="+r.RemoteAddr)
}

// allowedHost: only the loopback names of our own port (SR-10), so a rebound DNS name never works.
func (srv *Server) allowedHost(host string) bool {
	p := strconv.Itoa(srv.Port)
	return host == "127.0.0.1:"+p || host == "localhost:"+p
}

// sameOrigin requires Origin (or, without it, Referer) to be this UI's own origin (SR-11).
func sameOrigin(r *http.Request) bool {
	want := "http://" + r.Host
	if o := r.Header.Values("Origin"); len(o) > 0 {
		return len(o) == 1 && o[0] == want
	}
	ref := r.Header.Values("Referer")
	if len(ref) != 1 {
		return false
	}
	u, err := url.Parse(ref[0])
	return err == nil && u.Scheme == "http" && u.Host == r.Host && u.User == nil
}

func (srv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	securityHeaders(w.Header())
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			srv.Log.Error("panic in UI request", "panic", fmt.Sprint(p), "path", keys.Display(r.URL.Path))
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}()
	if !srv.allowedHost(r.Host) {
		srv.deny(r, "host not allowed")
		http.Error(w, "misdirected request", http.StatusMisdirectedRequest)
		return
	}
	get := r.Method == http.MethodGet || r.Method == http.MethodHead
	if !get && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch {
	case r.URL.Path == "/static/style.css" && get:
		css, _ := assets.ReadFile("static/style.css")
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(css)
		return
	case r.URL.Path == "/login" && get:
		srv.login(w, r)
		return
	}
	if !get && !sameOrigin(r) {
		srv.deny(r, "origin not allowed")
		http.Error(w, "forbidden: cross-origin request", http.StatusForbidden)
		return
	}
	var sess *Session
	if c, err := r.Cookie(cookieName); err == nil {
		sess = srv.Auth.Session(c.Value)
	}
	if sess == nil {
		if !get {
			srv.deny(r, "no session")
		}
		srv.render(w, http.StatusUnauthorized, "notloggedin", base{Title: "Not logged in"})
		return
	}
	caller := service.Caller{Interface: "ui", ID: "session=" + sess.LogID}
	// an upload checks its token itself, as its first form part, before reading any file data
	if !get && !isUpload(r.URL.Path) {
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		if err := r.ParseForm(); err != nil {
			srv.deny(r, "malformed form")
			http.Error(w, "malformed or too large form", http.StatusRequestEntityTooLarge)
			return
		}
		// only the body counts: a token in the URL would end up in logs and history
		if !equal(r.PostForm.Get("csrf"), sess.CSRF) {
			srv.deny(r, "csrf token invalid")
			http.Error(w, "forbidden: invalid form token", http.StatusForbidden)
			return
		}
	}
	srv.route(w, r, sess, caller, get)
}

func isUpload(p string) bool {
	rest, ok := strings.CutPrefix(p, "/m/")
	name, action, _ := strings.Cut(rest, "/")
	return ok && keys.ValidName(name) && action == "upload"
}

func (srv *Server) route(w http.ResponseWriter, r *http.Request, sess *Session, caller service.Caller, get bool) {
	p := r.URL.Path
	switch {
	case p == "/" && get:
		srv.overview(w, r, sess)
		return
	case p == "/logout" && !get:
		srv.Auth.Drop(sess)
		srv.Audit.Op(caller, "logout", "", "", nil, 0, nil)
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		srv.render(w, http.StatusOK, "notloggedin", base{Title: "Logged out"})
		return
	}
	rest, ok := strings.CutPrefix(p, "/m/")
	name, action, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 || !keys.ValidName(name) {
		srv.notFound(w, sess)
		return
	}
	switch {
	case action == "" && get:
		srv.browse(w, r, sess, name)
	case action == "download" && get:
		srv.download(w, r, sess, name)
	case action == "upload" && !get:
		srv.upload(w, r, sess, caller, name)
	case !get:
		srv.action(w, r, sess, caller, name, action)
	default:
		srv.notFound(w, sess)
	}
}

func (srv *Server) notFound(w http.ResponseWriter, sess *Session) {
	srv.render(w, http.StatusNotFound, "result", result{base: base{Title: "Not found", CSRF: sess.CSRF},
		Error: &errView{Heading: "Not found", Message: "no such page"}, Back: "/", BackLabel: "Overview"})
}

// login exchanges a single-use code for a session. It answers 200 with a page that refreshes
// to the stored path: the request comes from a file:// launcher, so a redirect would not carry
// the SameSite=Strict cookie, while the refresh is a same-origin navigation that does.
func (srv *Server) login(w http.ResponseWriter, r *http.Request) {
	sess, path, id, ok := srv.Auth.Redeem(r.URL.Query().Get("code"))
	if !ok {
		srv.deny(r, "invalid login code")
		srv.render(w, http.StatusForbidden, "expired", base{Title: "Login link expired"})
		return
	}
	srv.Audit.Op(service.Caller{Interface: "ui", ID: "session=" + sess.LogID}, "login", "", "", nil, 0, nil, "login", id)
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: sess.token, Path: "/", MaxAge: int(SessionTTL / time.Second),
		HttpOnly: true, SameSite: http.SameSiteStrictMode})
	srv.render(w, http.StatusOK, "login", loginPage{base: base{Title: "Logging in"}, Path: path})
}

func (srv *Server) render(w http.ResponseWriter, status int, name string, data any) {
	var b strings.Builder
	if err := pages.ExecuteTemplate(&b, name, data); err != nil {
		srv.Log.Error("render", "page", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, b.String())
}

// errPage shows an error of the service with its HTTP status.
func (srv *Server) errPage(w http.ResponseWriter, sess *Session, err error, back, backLabel string) {
	e := asError(err)
	srv.render(w, errStatus(e.Code), "result", result{base: base{Title: heading(e.Code), CSRF: sess.CSRF},
		Error: view(e), Back: back, BackLabel: backLabel})
}

func asError(err error) *service.Error {
	var e *service.Error
	if errors.As(err, &e) {
		return e
	}
	return &service.Error{Code: "internal", Msg: "internal error"}
}

// errStatus is the HTTP status of an error code; not_confirmed is the UI's own.
func errStatus(code string) int {
	if code == "not_confirmed" {
		return http.StatusBadRequest
	}
	return service.Status(code)
}

func heading(code string) string {
	switch code {
	case "not_running":
		return "Machine not running"
	case "exists":
		return "Already exists"
	case "not_confirmed":
		return "Not confirmed"
	}
	s := strings.ReplaceAll(code, "_", " ")
	return strings.ToUpper(s[:1]) + s[1:]
}

func view(e *service.Error) *errView {
	msg := e.Msg
	if e.Code == "exists" {
		msg = "exists (check “Replace existing” to replace it)"
	}
	return &errView{Heading: heading(e.Code), Code: e.Code, Message: keys.Display(msg)}
}

// browseURL is the browse page of a compartment at prefix.
func browseURL(name, prefix string) string {
	u := "/m/" + name + "/"
	if prefix != "" {
		u += "?prefix=" + url.QueryEscape(prefix)
	}
	return u
}

func (srv *Server) overview(w http.ResponseWriter, r *http.Request, sess *Session) {
	infos, err := srv.S.Compartments(r.Context())
	if err != nil {
		srv.errPage(w, sess, err, "/", "Overview")
		return
	}
	rows := make([]compRow, len(infos))
	for i, info := range infos {
		rows[i] = row(info)
	}
	srv.render(w, http.StatusOK, "overview", overview{base: base{Title: "Compartments", CSRF: sess.CSRF}, Rows: rows})
}

func row(i service.Info) compRow {
	c := compRow{Name: i.Name, URL: browseURL(i.Name, ""), State: i.State, Access: "-", Objects: i.Objects,
		Running: "unknown", Usage: service.Human(i.UsedBytes)}
	if i.Access != nil {
		c.Access = *i.Access
	}
	if i.QuotaBytes != nil {
		c.Usage += " / " + service.Human(*i.QuotaBytes)
		c.OverQuota = i.UsedBytes > *i.QuotaBytes
	}
	if i.Running != nil {
		c.Running = "no"
		if *i.Running {
			c.Running = "yes"
		}
	}
	return c
}

func (srv *Server) browse(w http.ResponseWriter, r *http.Request, sess *Session, name string) {
	ctx := r.Context()
	q := r.URL.Query()
	prefix, after := q.Get("prefix"), q.Get("after")
	l, err := srv.S.List(ctx, name, prefix, after, pageSize, false)
	if err != nil {
		srv.errPage(w, sess, err, "/", "Overview")
		return
	}
	infos, err := srv.S.Compartments(ctx)
	if err != nil {
		srv.errPage(w, sess, err, "/", "Overview")
		return
	}
	b := browsePage{base: base{Title: name, CSRF: sess.CSRF}, Name: name, Prefix: prefix,
		Action: "/m/" + name + "/", Up: browseURL(name, "")}
	for _, i := range infos {
		if i.Name == name {
			b.Comp = row(i)
			b.Active = i.State == "active"
			b.ReadWrite = b.Active && i.Access != nil && *i.Access == "readwrite"
		}
		if i.State == "active" {
			b.Dests = append(b.Dests, dest{Name: i.Name, Selected: i.Name == name})
		}
	}
	b.Crumbs = []crumb{{Label: name + ":", URL: browseURL(name, "")}}
	acc := ""
	for _, part := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
		if part == "" {
			continue
		}
		acc += part + "/"
		b.Crumbs = append(b.Crumbs, crumb{Label: part + "/", URL: browseURL(name, acc)})
	}
	if len(b.Crumbs) > 1 {
		b.Up = b.Crumbs[len(b.Crumbs)-2].URL
	}
	for _, p := range l.Prefixes {
		b.Folders = append(b.Folders, entry{Name: strings.TrimPrefix(p, prefix), Value: p, URL: browseURL(name, p)})
	}
	for _, o := range l.Objects {
		b.Files = append(b.Files, entry{Name: strings.TrimPrefix(o.Key, prefix), Value: o.Key,
			URL: "/m/" + name + "/download?key=" + url.QueryEscape(o.Key), Size: service.Human(o.Size),
			Modified: o.Modified.UTC().Format("2006-01-02 15:04:05Z")})
	}
	if l.Next != "" {
		b.Next = browseURL(name, prefix)
		sep := "?"
		if prefix != "" {
			sep = "&"
		}
		b.Next += sep + "after=" + url.QueryEscape(l.Next)
	}
	srv.render(w, http.StatusOK, "browse", b)
}

// download always sends the object as an attachment, never for display (SR-12, SR-13).
func (srv *Server) download(w http.ResponseWriter, r *http.Request, sess *Session, name string) {
	key := r.URL.Query().Get("key")
	rc, o, err := srv.S.Get(r.Context(), name, key)
	if err != nil {
		srv.errPage(w, sess, err, browseURL(name, ""), name)
		return
	}
	defer rc.Close()
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", ContentDisposition(key))
	h.Set("Content-Length", strconv.FormatInt(o.Size, 10))
	if _, err := io.Copy(w, rc); err != nil {
		srv.Log.Warn("download interrupted", "machine", name, "err", err)
	}
}

// ContentDisposition names a download after the key's base name: an ASCII fallback with every
// other byte replaced, and the exact UTF-8 name percent-encoded (RFC 6266, RFC 8187).
func ContentDisposition(key string) string {
	base := keys.Base(key)
	var ascii, enc strings.Builder
	for _, r := range base {
		if r < 0x80 && (isAlnum(byte(r)) || strings.ContainsRune("._-+", r)) {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	for i := 0; i < len(base); i++ {
		c := base[i]
		if isAlnum(c) || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
			enc.WriteByte(c)
		} else {
			fmt.Fprintf(&enc, "%%%02X", c)
		}
	}
	return `attachment; filename="` + ascii.String() + `"; filename*=UTF-8''` + enc.String()
}

func isAlnum(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}
