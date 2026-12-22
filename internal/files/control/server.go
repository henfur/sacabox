// Package control is the control API of sacabox-files: HTTP/1.1 over a Unix socket that only
// the host user (and root) may use, checked by SO_PEERCRED on every connection.
package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"sacabox/internal/files/peercred"
	"sacabox/internal/files/service"
)

const (
	maxHeaderBytes = 64 << 10
	// maxEntries keys of 400 bytes take at most about 8 MB, even when every character needs a
	// JSON escape, since clients do not HTML-escape (D-70)
	maxJSONBody = 16 << 20
)

// Server serves the control API for one Service.
type Server struct {
	S   *service.Service
	Log *slog.Logger
	// Allowed reports whether a peer uid may use the API (the host user and root).
	Allowed func(uid uint32) bool
	// Login issues the web UI's login codes; nil when the UI has no listener.
	Login Login
}

// Login hands out single-use UI login codes (web.Auth).
type Login interface {
	// Issue creates a code for path; url carries the code, id is a separate non-secret handle.
	Issue(path string) (id, url string, err error)
	// State is "pending", "used" or "expired" (also for unknown ids).
	State(id string) string
}

// LoginGrant answers POST /v1/login.
type LoginGrant struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// Serve runs the API on l until ctx ends.
func (srv *Server) Serve(ctx context.Context, l net.Listener) error {
	hs := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    maxHeaderBytes,
		ConnContext:       peercred.ConnContext,
		ErrorLog:          slog.NewLogLogger(srv.Log.Handler(), slog.LevelWarn),
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	err := hs.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (srv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if p := recover(); p != nil {
			srv.Log.Error("panic in control request", "panic", fmt.Sprint(p), "path", r.URL.Path)
			writeErr(w, &service.Error{Code: "internal", Msg: "internal error"})
		}
	}()
	uid, ok := peercred.FromContext(r.Context())
	if !ok || !srv.Allowed(uid) {
		peer := "unknown"
		if ok {
			peer = "uid=" + strconv.FormatUint(uint64(uid), 10)
		}
		srv.S.Audit.Deny("cli", "peer uid not allowed", peer)
		writeErr(w, &service.Error{Code: "forbidden", Msg: "forbidden"})
		return
	}
	caller := service.Caller{Interface: "cli", ID: "uid=" + strconv.FormatUint(uint64(uid), 10)}
	srv.route(w, r, caller)
}

func (srv *Server) route(w http.ResponseWriter, r *http.Request, caller service.Caller) {
	ctx := r.Context()
	segs, err := segments(r.URL)
	if err != nil {
		writeErr(w, &service.Error{Code: "invalid_key", Msg: err.Error()})
		return
	}
	notFound := &service.Error{Code: "not_found", Msg: "no such endpoint"}
	if len(segs) < 2 || segs[0] != "v1" {
		writeErr(w, notFound)
		return
	}
	q := r.URL.Query()
	switch {
	case len(segs) == 2 && segs[1] == "copy" && r.Method == http.MethodPost:
		var req service.CopyRequest
		if !readJSON(w, r, &req) {
			return
		}
		res, err := srv.S.Copy(ctx, caller, req)
		reply(w, res, err)
	case len(segs) == 2 && segs[1] == "login" && r.Method == http.MethodPost:
		var req struct {
			Path string `json:"path"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		srv.login(w, caller, req.Path)
	case len(segs) == 3 && segs[1] == "login" && r.Method == http.MethodGet:
		state := "expired"
		if srv.Login != nil {
			state = srv.Login.State(segs[2])
		}
		reply(w, map[string]string{"state": state}, nil)
	case len(segs) == 2 && segs[1] == "compartments" && r.Method == http.MethodGet:
		res, err := srv.S.Compartments(ctx)
		reply(w, res, err)
	case len(segs) == 4 && segs[1] == "compartments" && segs[3] == "purge" && r.Method == http.MethodPost:
		var req struct {
			Confirm string `json:"confirm"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		res, err := srv.S.Purge(ctx, caller, segs[2], req.Confirm)
		reply(w, res, err)
	case len(segs) == 4 && segs[1] == "compartments" && segs[3] == "push" && r.Method == http.MethodPost:
		var req service.PushRequest
		if !readJSON(w, r, &req) {
			return
		}
		res, err := srv.S.Push(ctx, caller, segs[2], req)
		reply(w, res, err)
	case len(segs) == 4 && segs[1] == "compartments" && segs[3] == "collect" && r.Method == http.MethodPost:
		var req struct {
			Keep bool `json:"keep"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		res, err := srv.S.Collect(ctx, caller, segs[2], req.Keep)
		reply(w, res, err)
	case len(segs) == 4 && segs[1] == "compartments" && segs[3] == "objects" && r.Method == http.MethodGet:
		limit, _ := strconv.Atoi(q.Get("limit"))
		res, err := srv.S.List(ctx, segs[2], q.Get("prefix"), q.Get("after"), limit, flag(q, "recursive"))
		reply(w, res, err)
	case len(segs) >= 4 && segs[1] == "compartments" && segs[3] == "objects":
		srv.object(w, r, caller, segs[2], strings.Join(segs[4:], "/"), q)
	default:
		writeErr(w, notFound)
	}
}

func (srv *Server) login(w http.ResponseWriter, caller service.Caller, path string) {
	if srv.Login == nil {
		err := &service.Error{Code: "unavailable", Msg: "the web UI has no listener (systemctl status sacabox-files.socket)"}
		srv.S.Audit.Op(caller, "login-code", "", "", nil, 0, err)
		writeErr(w, err)
		return
	}
	id, u, err := srv.Login.Issue(path)
	// the id is not a secret; the code (in u) is never logged
	srv.S.Audit.Op(caller, "login-code", "", "", nil, 0, err, "login", id)
	if err != nil {
		writeErr(w, &service.Error{Code: "internal", Msg: "internal error"})
		return
	}
	reply(w, LoginGrant{ID: id, URL: u}, nil)
}

func (srv *Server) object(w http.ResponseWriter, r *http.Request, caller service.Caller, name, key string, q url.Values) {
	ctx := r.Context()
	switch r.Method {
	case http.MethodGet:
		rc, o, err := srv.S.Get(ctx, name, key)
		if err != nil {
			writeErr(w, err)
			return
		}
		defer rc.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(o.Size, 10))
		w.Header().Set("Last-Modified", o.Modified.UTC().Format(http.TimeFormat))
		if _, err := io.Copy(w, rc); err != nil {
			srv.Log.Warn("download interrupted", "machine", name, "err", err)
		}
	case http.MethodPut:
		size := r.ContentLength
		n, err := srv.S.Put(ctx, caller, name, key, r.Body, size, flag(q, "force"))
		reply(w, map[string]any{"key": key, "size": n}, err)
	case http.MethodDelete:
		res, err := srv.S.Delete(ctx, caller, name, key, flag(q, "recursive"))
		reply(w, res, err)
	default:
		writeErr(w, &service.Error{Code: "not_found", Msg: "no such endpoint"})
	}
}

// segments splits the escaped path and unescapes each segment on its own, so a key's "/"
// stay separators and an encoded %2F inside a segment is refused rather than reinterpreted.
func segments(u *url.URL) ([]string, error) {
	p := strings.TrimPrefix(u.EscapedPath(), "/")
	raw := strings.Split(p, "/")
	out := make([]string, len(raw))
	for i, s := range raw {
		v, err := url.PathUnescape(s)
		if err != nil {
			return nil, fmt.Errorf("invalid path encoding")
		}
		if strings.Contains(v, "/") {
			return nil, fmt.Errorf("encoded / inside a key component")
		}
		out[i] = v
	}
	return out, nil
}

func flag(q url.Values, name string) bool {
	v, _ := strconv.ParseBool(q.Get(name))
	return v
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	body := http.MaxBytesReader(w, r.Body, maxJSONBody)
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, &service.Error{Code: "too_large", Msg: "request body too large"})
		} else {
			writeErr(w, &service.Error{Code: "invalid_key", Msg: "malformed request body"})
		}
		return false
	}
	return true
}

func reply(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeErr(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	var e *service.Error
	if !errors.As(err, &e) {
		e = &service.Error{Code: "internal", Msg: "internal error"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(service.Status(e.Code))
	_ = json.NewEncoder(w).Encode(e)
}
