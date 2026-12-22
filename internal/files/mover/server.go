package mover

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lxc/incus/v7/shared/api"

	"sacabox/internal/files/garage"
	"sacabox/internal/files/keys"
	"sacabox/internal/files/peercred"
	"sacabox/internal/files/tarsafe"
	"sacabox/internal/incus"
	"sacabox/internal/lock"
	"sacabox/internal/manifest"
	"sacabox/internal/reconcile"
)

// Deadlines of guest operations; variables so tests can shorten them.
var (
	// OpDeadline bounds a whole push or collect.
	OpDeadline = time.Hour
	// ClearDeadline bounds the clear script.
	ClearDeadline = 60 * time.Second
	// PushIdle stops a push whose guest accepts no data for this long while data is waiting.
	PushIdle = 60 * time.Second
	// AgentWait is how long the first command of an operation may take: the Incus agent of a
	// running machine answers well within it.
	AgentWait = 30 * time.Second
	// IncusTimeout bounds Incus API calls (instance lookup).
	IncusTimeout = 10 * time.Second
)

const (
	maxHeaderBytes = 64 << 10
	maxJSONBody    = 16 << 20
	maxStderr      = 4 << 10
)

// Incus is what the mover needs from Incus: instance state and exec.
type Incus interface {
	GetInstance(name string) (*api.Instance, string, error)
	Exec(name string, o incus.ExecOpts) (int, error)
}

// Server serves the mover RPC.
type Server struct {
	Incus Incus
	// Manifest gives the files-enabled machines (files.compartments), their access and the home.
	Manifest *manifest.Manifest
	Log      *slog.Logger
	// Allowed reports whether a peer uid may call the mover (sacabox-files only).
	Allowed func(uid uint32) bool
	// Deny logs a refusal (aggregated, see service.Audit).
	Deny func(iface, reason, peer string)

	mu   sync.Mutex
	busy map[string]bool
}

// Serve runs the RPC on l until ctx ends.
func (s *Server) Serve(ctx context.Context, l net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status/{name}", s.status)
	mux.HandleFunc("POST /v1/push/{name}", s.push)
	mux.HandleFunc("POST /v1/collect/{name}", s.collect)
	mux.HandleFunc("POST /v1/clear/{name}", s.clear)
	hs := &http.Server{
		Handler:           s.guard(mux),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
		ConnContext:       peercred.ConnContext,
		ErrorLog:          slog.NewLogLogger(s.Log.Handler(), slog.LevelWarn),
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	if err := hs.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func peer(r *http.Request) string {
	if uid, ok := peercred.FromContext(r.Context()); ok {
		return "uid=" + strconv.FormatUint(uint64(uid), 10)
	}
	return "unknown"
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if p := recover(); p != nil {
				s.Log.Error("panic in mover request", "panic", fmt.Sprint(p), "path", r.URL.Path)
				writeErr(w, errorf("internal", "internal error"))
			}
		}()
		uid, ok := peercred.FromContext(r.Context())
		if !ok || !s.Allowed(uid) {
			s.deny("peer uid not allowed", r)
			writeErr(w, errorf("forbidden", "forbidden"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) deny(reason string, r *http.Request) {
	if s.Deny != nil {
		s.Deny("mover", reason, peer(r))
	}
}

// refuse logs a refusal and answers it.
// refuse answers a refusal. It is logged only through the aggregated Deny (at most one line
// per second and reason, SR-20), so a flood of requests cannot flood the journal.
func (s *Server) refuse(w http.ResponseWriter, r *http.Request, e *Error) {
	s.deny(e.Code, r)
	writeErr(w, e)
}

func writeErr(w http.ResponseWriter, e *Error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status(e.Code))
	_ = json.NewEncoder(w).Encode(e)
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// instance applies the checks every endpoint shares: valid name, files-enabled in the manifest,
// an instance of that exact name managed by sacabox.
func (s *Server) instance(name string) (*api.Instance, *Error) {
	if !keys.ValidName(name) {
		return nil, errorf("invalid_name", "invalid machine name %q", keys.Display(name))
	}
	if _, ok := s.Manifest.Files.Compartments[name]; !ok {
		return nil, errorf("not_enabled", "files not enabled for %s", name)
	}
	type res struct {
		inst *api.Instance
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		inst, _, err := s.Incus.GetInstance(name)
		ch <- res{inst, err}
	}()
	var got res
	select {
	case got = <-ch:
	case <-time.After(IncusTimeout):
		return nil, errorf("unavailable", "incus did not answer within %s", IncusTimeout)
	}
	switch {
	case incus.IsNotFound(got.err):
		return nil, errorf("not_found", "%s has no instance", name)
	case got.err != nil:
		s.Log.Error("incus", "machine", name, "err", got.err)
		return nil, errorf("unavailable", "%s: incus: %s", name, keys.Display(got.err.Error()))
	case got.inst.Config[reconcile.KeyManaged] != "true":
		return nil, errorf("forbidden", "%s: the instance was not created by sacabox", name)
	}
	return got.inst, nil
}

// op holds a machine for one push, collect or clear: checks, then the per-machine mutex and
// the provisioning flock, so provisioning waits for it and it never runs during provisioning.
func (s *Server) op(name string, readwrite bool) (dirs, func(), *Error) {
	inst, e := s.instance(name)
	if e != nil {
		return dirs{}, nil, e
	}
	if readwrite && s.Manifest.Files.Compartments[name].Access != "readwrite" {
		return dirs{}, nil, errorf("readonly", "collect not allowed: %s is readonly", name)
	}
	if inst.StatusCode != api.Running {
		return dirs{}, nil, errorf("not_running", "%s is not running; start it with `sacabox sh %s`", name, name)
	}
	s.mu.Lock()
	if s.busy == nil {
		s.busy = map[string]bool{}
	}
	if s.busy[name] {
		s.mu.Unlock()
		return dirs{}, nil, errorf("busy", "%s: another push or collect is running", name)
	}
	s.busy[name] = true
	s.mu.Unlock()
	unbusy := func() {
		s.mu.Lock()
		delete(s.busy, name)
		s.mu.Unlock()
	}
	release, err := lock.TryAcquire(name)
	if err != nil {
		unbusy()
		if errors.Is(err, lock.ErrBusy) {
			return dirs{}, nil, errorf("busy", "%s: sacabox is provisioning it, try again", name)
		}
		s.Log.Error("lock", "machine", name, "err", err)
		return dirs{}, nil, errorf("internal", "%s: lock: %s", name, err)
	}
	return guestDirs(s.Manifest.Home), func() { release(); unbusy() }, nil
}

// capture keeps the first maxStderr bytes of a command's stderr.
type capture struct {
	mu  sync.Mutex
	buf []byte
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if room := maxStderr - len(c.buf); room > 0 {
		c.buf = append(c.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// String is the stderr sanitized for logs and users: no control characters reach a terminal.
func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return keys.Display(strings.TrimSpace(string(c.buf)))
}

// run runs one command as uid 1000 under ctx, bounded by timeout.
func (s *Server) run(ctx context.Context, name string, timeout time.Duration, o incus.ExecOpts) (int, *capture, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stderr := &capture{}
	o.Ctx, o.Stderr = ctx, stderr
	o.User, o.Group = guestUID, guestUID
	code, err := s.Incus.Exec(name, o)
	return code, stderr, err
}

// guestErr turns a failed command into guest_error with its (sanitized) stderr.
func guestErr(name, what string, code int, stderr *capture, err error) *Error {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errorf("guest_error", "%s: %s did not finish in time", name, what)
	case err != nil:
		return errorf("guest_error", "%s: %s: %s", name, what, keys.Display(err.Error()))
	}
	return errorf("guest_error", "%s: %s exited with status %d: %s", name, what, code, stderr)
}

// checkDir answers not_prepared when dir is missing; as the first command of an operation it
// also finds an agent that does not answer.
func (s *Server) checkDir(ctx context.Context, name, dir, shown string) *Error {
	code, stderr, err := s.run(ctx, name, AgentWait, testDirCmd(dir))
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errorf("guest_error", "%s: the incus agent did not answer within %s", name, AgentWait)
	case err != nil:
		return guestErr(name, "test", code, stderr, err)
	case code == 1:
		return errorf("not_prepared", "%s: %s does not exist: run `sacabox provision %s`", name, shown, name)
	case code != 0:
		return guestErr(name, "test", code, stderr, nil)
	}
	return nil
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	inst, e := s.instance(r.PathValue("name"))
	switch {
	case e != nil && e.Code == "not_found":
		// a declared machine without an instance yet: a state, not a refusal
		writeErr(w, e)
	case e != nil:
		s.refuse(w, r, e)
	default:
		reply(w, StatusResult{Running: inst.StatusCode == api.Running})
	}
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	d, release, e := s.op(name, false)
	if e != nil {
		s.refuse(w, r, e)
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), OpDeadline)
	defer cancel()
	res, e := s.doPush(ctx, name, d, r.Body)
	if e != nil {
		s.refuse(w, r, e)
		return
	}
	s.Log.Info("pushed", "machine", name, "written", len(res.Written), "failed", len(res.Failed))
	reply(w, res)
}

func (s *Server) doPush(ctx context.Context, name string, d dirs, body io.Reader) (*PushResult, *Error) {
	if e := s.checkDir(ctx, name, d.inbox, "~/sacabox/inbox"); e != nil {
		return nil, e
	}
	id := randomID()
	// leftovers of interrupted pushes go first; rm removes a symlink, never follows it
	for _, o := range []incus.ExecOpts{rmStagingCmd(d), mkStagingCmd(d, id), chmodStagingCmd(d, id)} {
		if code, stderr, err := s.run(ctx, name, ClearDeadline, o); err != nil || code != 0 {
			return nil, guestErr(name, o.Cmd[0], code, stderr, err)
		}
	}
	cleanup := func() {
		// fresh context: the operation's may be over, the staging dir must still go
		cctx, cancel := context.WithTimeout(context.Background(), ClearDeadline)
		defer cancel()
		_, _, _ = s.run(cctx, name, ClearDeadline, asGuest("rm", "-rf", "--", d.staging+"/"+id))
	}

	// the request is checked entry by entry while it streams into the guest's tar
	pr, pw := io.Pipe()
	type checked struct {
		paths []string
		err   error
	}
	done := make(chan checked, 1)
	go func() {
		paths, err := tarsafe.CopyPush(pw, body, s.Manifest.Files.MaxEntries, garage.MaxObjectSize)
		pw.Close()
		done <- checked{paths, err}
	}()
	ectx, kill := context.WithCancel(ctx)
	watch := newStallWatch(pr, PushIdle, kill)
	o := extractCmd(d, id)
	o.Stdin = watch
	code, stderr, err := s.run(ectx, name, OpDeadline, o)
	stalled := watch.stop()
	kill()
	// a guest tar that stopped early must not block the check of the rest
	pr.CloseWithError(io.ErrClosedPipe)
	var c checked
	select {
	case c = <-done:
	case <-ctx.Done():
		cleanup()
		return nil, errorf("guest_error", "%s: push did not finish in time", name)
	}
	if stalled {
		cleanup()
		return nil, errorf("guest_error", "%s: push stopped: the guest accepted no data for %s", name, PushIdle)
	}
	if c.err != nil {
		cleanup()
		var te *tarsafe.Error
		if errors.As(c.err, &te) {
			return nil, &Error{Code: te.Code, Msg: name + ": " + te.Msg}
		}
		return nil, errorf("internal", "%s: push stream: %s", name, c.err)
	}
	if err != nil {
		cleanup()
		return nil, guestErr(name, "tar -x", code, stderr, err)
	}
	if code != 0 {
		// a file the guest refused fails alone: the move script's ok lines are authoritative
		s.Log.Warn("guest tar -x failed", "machine", name, "status", code, "stderr", stderr.String())
	}

	mctx, stop := context.WithCancel(ctx)
	defer stop()
	out := newOutput(s.Manifest.Files.MaxEntries, c.paths, stop, "ok", "fail")
	o = moveCmd(d, id)
	o.Stdout = out
	code, stderr, err = s.run(mctx, name, OpDeadline, o)
	written, oe := out.result("ok")
	if oe != nil {
		cleanup()
		return nil, oe
	}
	if err != nil {
		cleanup()
		return nil, guestErr(name, "move", code, stderr, err)
	}
	res := &PushResult{Written: written, Failed: []Failure{}}
	ok := map[string]bool{}
	for _, p := range written {
		ok[p] = true
	}
	failed, _ := out.result("fail")
	refused := map[string]bool{}
	for _, p := range failed {
		refused[p] = true
	}
	for _, p := range c.paths {
		switch {
		case ok[p]:
		case refused[p]:
			res.Failed = append(res.Failed, Failure{Name: p, Reason: "a symlink or an entry of another type is in the way in the inbox"})
		default:
			res.Failed = append(res.Failed, Failure{Name: p, Reason: "not delivered"})
		}
	}
	if code != 0 {
		s.Log.Warn("guest move script failed", "machine", name, "status", code, "stderr", stderr.String())
	}
	return res, nil
}

// stallWatch is the guest tar's stdin: it notices when the guest stops reading although data
// is waiting for it, and then kills the extraction.
type stallWatch struct {
	r       *io.PipeReader
	idle    time.Duration
	kill    func()
	mu      sync.Mutex
	last    time.Time
	reading bool
	// ended: all input was handed over; what the guest does next is bounded by OpDeadline
	ended   bool
	stalled bool
	done    chan struct{}
}

func newStallWatch(r *io.PipeReader, idle time.Duration, kill func()) *stallWatch {
	w := &stallWatch{r: r, idle: idle, kill: kill, last: time.Now(), done: make(chan struct{})}
	go w.loop()
	return w
}

// Read is called by the guest side: every call is progress; a call that waits for data means
// the guest is not the one stalling.
func (w *stallWatch) Read(p []byte) (int, error) {
	w.mu.Lock()
	w.last, w.reading = time.Now(), true
	w.mu.Unlock()
	n, err := w.r.Read(p)
	w.mu.Lock()
	w.last, w.reading = time.Now(), false
	w.ended = w.ended || err != nil
	w.mu.Unlock()
	return n, err
}

func (w *stallWatch) loop() {
	tick := time.NewTicker(min(w.idle/4, time.Second))
	defer tick.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-tick.C:
			w.mu.Lock()
			stalled := !w.reading && !w.ended && time.Since(w.last) > w.idle
			if stalled {
				w.stalled = true
			}
			w.mu.Unlock()
			if stalled {
				w.kill()
				return
			}
		}
	}
}

// stop ends the watch and reports whether the guest stalled.
func (w *stallWatch) stop() bool {
	close(w.done)
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stalled
}

// relay passes guest bytes to sacabox-files, flushing as they come, and stops taking writes
// once the handler is done with the response.
type relay struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	closed bool
}

func (rl *relay) Write(p []byte) (int, error) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if rl.closed {
		return 0, io.ErrClosedPipe
	}
	n, err := rl.w.Write(p)
	if f, ok := rl.w.(http.Flusher); ok && err == nil {
		f.Flush()
	}
	return n, err
}

func (rl *relay) close() {
	rl.mu.Lock()
	rl.closed = true
	rl.mu.Unlock()
}

func (s *Server) collect(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	d, release, e := s.op(name, true)
	if e != nil {
		s.refuse(w, r, e)
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(r.Context(), OpDeadline)
	defer cancel()
	if e := s.checkDir(ctx, name, d.outbox, "~/sacabox/outbox"); e != nil {
		s.refuse(w, r, e)
		return
	}
	w.Header().Set("Trailer", ReportTrailer)
	w.Header().Set("Content-Type", "application/x-tar")
	w.WriteHeader(http.StatusOK)
	// the guest's tar output, relayed unparsed: sacabox-files parses it. Headers go out now, so
	// sacabox-files' idle timer runs even if the guest never sends a byte.
	out := &relay{w: w}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	o := collectCmd(d)
	o.Stdout = out
	code, stderr, err := s.run(ctx, name, OpDeadline, o)
	out.close()
	rep := Report{Ended: "eof"}
	switch {
	case err == nil:
		rep.TarStatus = &code
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		rep.Ended = "deadline"
	default:
		rep.Ended = "cancelled"
	}
	if msg := stderr.String(); msg != "" || code != 0 {
		s.Log.Warn("guest tar -c", "machine", name, "status", code, "stderr", msg)
	}
	data, _ := json.Marshal(rep)
	w.Header().Set(ReportTrailer, base64.StdEncoding.EncodeToString(data))
	s.Log.Info("collected", "machine", name, "ended", rep.Ended)
}

type clearRequest struct {
	Files []struct {
		Name  string      `json:"name"`
		Size  json.Number `json:"size"`
		Mtime json.Number `json:"mtime"`
	} `json:"files"`
}

// parseClear validates a clear request before any guest command: at most maxEntries files,
// valid names, non-negative integer sizes and mtimes.
func parseClear(body io.Reader, maxEntries int) ([]ClearFile, *Error) {
	var req clearRequest
	dec := json.NewDecoder(io.LimitReader(body, maxJSONBody))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(&req); err != nil {
		return nil, errorf("invalid_key", "malformed clear request")
	}
	if len(req.Files) > maxEntries {
		return nil, errorf("invalid_key", "clear request names more than %d files", maxEntries)
	}
	files := make([]ClearFile, len(req.Files))
	for i, f := range req.Files {
		if err := keys.Check(f.Name); err != nil {
			return nil, errorf("invalid_key", "invalid outbox path %q: %s", keys.Display(f.Name), err)
		}
		size, err1 := strconv.ParseInt(f.Size.String(), 10, 64)
		mtime, err2 := strconv.ParseInt(f.Mtime.String(), 10, 64)
		if err1 != nil || err2 != nil || size < 0 || mtime < 0 {
			return nil, errorf("invalid_key", "%q: size and mtime must be non-negative integers", keys.Display(f.Name))
		}
		files[i] = ClearFile{Name: f.Name, Size: size, Mtime: mtime}
	}
	return files, nil
}

func (s *Server) clear(w http.ResponseWriter, r *http.Request) {
	files, e := parseClear(r.Body, s.Manifest.Files.MaxEntries)
	if e != nil {
		s.refuse(w, r, e)
		return
	}
	name := r.PathValue("name")
	d, release, e := s.op(name, true)
	if e != nil {
		s.refuse(w, r, e)
		return
	}
	defer release()
	res, e := s.doClear(r.Context(), name, d, files)
	if e != nil {
		s.refuse(w, r, e)
		return
	}
	s.Log.Info("cleared", "machine", name, "removed", len(res.Removed), "changed", len(res.Changed))
	reply(w, res)
}

func (s *Server) doClear(ctx context.Context, name string, d dirs, files []ClearFile) (*ClearResult, *Error) {
	res := &ClearResult{Removed: []string{}, Changed: []string{}}
	if len(files) == 0 {
		return res, nil
	}
	if e := s.checkDir(ctx, name, d.outbox, "~/sacabox/outbox"); e != nil {
		return nil, e
	}
	want := make([]string, len(files))
	for i, f := range files {
		want[i] = f.Name
	}
	cctx, stop := context.WithCancel(ctx)
	defer stop()
	out := newOutput(s.Manifest.Files.MaxEntries, want, stop, "removed", "changed")
	o := clearCmd(d)
	o.Stdin, o.Stdout = strings.NewReader(clearInput(files)), out
	code, stderr, err := s.run(cctx, name, ClearDeadline, o)
	if _, oe := out.result("removed"); oe != nil {
		return nil, oe
	}
	if err != nil || code != 0 {
		return nil, guestErr(name, "clear", code, stderr, err)
	}
	res.Removed, _ = out.result("removed")
	res.Changed, _ = out.result("changed")
	return res, nil
}
