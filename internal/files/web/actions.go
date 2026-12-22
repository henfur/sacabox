package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"

	"sacabox/internal/files/keys"
	"sacabox/internal/files/service"
	"sacabox/internal/files/tarsafe"
)

func uiErr(code, format string, args ...any) *service.Error {
	return &service.Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// selection is what a browse page form selected: keys and folders directly below root.
type selection struct {
	root    string
	keys    []string
	folders []string
}

// parseSelection checks every selected item: a key or folder outside root, or not directly
// under it, refuses the whole action (a forged form cannot reach elsewhere).
func (srv *Server) parseSelection(f url.Values) (*selection, error) {
	s := &selection{root: f.Get("root")}
	if err := keys.CheckPrefix(s.root); err != nil {
		return nil, uiErr("invalid_key", "invalid folder %q: %s", keys.Display(s.root), err)
	}
	seen := map[string]bool{}
	for _, k := range f["key"] {
		rest, ok := strings.CutPrefix(k, s.root)
		if keys.Check(k) != nil || !ok || rest == "" || strings.Contains(rest, "/") {
			return nil, uiErr("invalid_key", "%q is not a file in this folder", keys.Display(k))
		}
		if !seen[k] {
			seen[k] = true
			s.keys = append(s.keys, k)
		}
	}
	for _, p := range f["prefix"] {
		rest, ok := strings.CutPrefix(p, s.root)
		if p == "" || keys.CheckPrefix(p) != nil || !ok || strings.Count(rest, "/") != 1 || !strings.HasSuffix(rest, "/") {
			return nil, uiErr("invalid_key", "%q is not a folder in this folder", keys.Display(p))
		}
		if !seen[p] {
			seen[p] = true
			s.folders = append(s.folders, p)
		}
	}
	if len(s.keys)+len(s.folders) == 0 {
		return nil, uiErr("invalid_key", "nothing selected: select at least one file or folder")
	}
	if len(s.keys)+len(s.folders) > srv.MaxEntries {
		return nil, uiErr("too_many_entries", "more than %d items selected", srv.MaxEntries)
	}
	return s, nil
}

// item is one object of a selection and its target path: its key without the root.
type item struct{ key, path string }

// expand lists every object of a selection (folders recursively), at most MaxEntries, and
// refuses it when one target path is both a file and a folder of another.
func (srv *Server) expand(ctx context.Context, name string, s *selection) ([]item, error) {
	var items []item
	tooMany := uiErr("too_many_entries", "more than %d objects selected: nothing done", srv.MaxEntries)
	for _, k := range s.keys {
		items = append(items, item{key: k, path: k[len(s.root):]})
	}
	for _, p := range s.folders {
		after := ""
		for {
			l, err := srv.S.List(ctx, name, p, after, service.MaxListLimit, true)
			if err != nil {
				return nil, err
			}
			for _, o := range l.Objects {
				if len(items) == srv.MaxEntries {
					return nil, tooMany
				}
				items = append(items, item{key: o.Key, path: o.Key[len(s.root):]})
			}
			if l.Next == "" {
				break
			}
			after = l.Next
		}
	}
	paths := make([]string, len(items))
	for i, it := range items {
		paths[i] = it.path
	}
	if c := tarsafe.Conflicts(paths); c != "" {
		return nil, uiErr("conflict", "%s is both a file and a folder in the selection: nothing done", keys.Display(c))
	}
	return items, nil
}

func (srv *Server) action(w http.ResponseWriter, r *http.Request, sess *Session, caller service.Caller, name, action string) {
	ctx := r.Context()
	f := r.PostForm
	back := browseURL(name, f.Get("root"))
	res := result{base: base{Title: action, CSRF: sess.CSRF}, Back: back, BackLabel: "Back to " + name}
	var err error
	switch action {
	case "delete":
		err = srv.delete(ctx, caller, name, f, &res)
	case "copy", "send":
		err = srv.copy(ctx, caller, name, f, action == "send", &res)
	case "push":
		err = srv.push(ctx, caller, name, f, &res)
	case "collect":
		res.Title = "Collect"
		var cr *service.CollectResult
		cr, err = srv.S.Collect(ctx, caller, name, f.Get("keep") != "")
		if err == nil {
			collectLines(cr, &res)
		}
	case "purge":
		res.Title = "Purge"
		var pr *service.PurgeResult
		pr, err = srv.S.Purge(ctx, caller, name, f.Get("confirm"))
		if err == nil {
			res.Done = append(res.Done, fmt.Sprintf("deleted %d objects", pr.DeletedObjects))
			if pr.BucketDeleted {
				res.Done = append(res.Done, "the orphaned compartment is gone")
				res.Back, res.BackLabel = "/", "Overview"
			}
		}
	default:
		srv.notFound(w, sess)
		return
	}
	res.Title = strings.ToUpper(res.Title[:1]) + res.Title[1:]
	status := http.StatusOK
	if err != nil {
		e := asError(err)
		res.Error = view(e)
		status = errStatus(e.Code)
	}
	srv.render(w, status, "result", res)
}

func (srv *Server) delete(ctx context.Context, caller service.Caller, name string, f url.Values, res *result) error {
	s, err := srv.parseSelection(f)
	if err != nil {
		return err
	}
	if len(s.folders) > 0 && f.Get("confirm") != "yes" {
		return uiErr("not_confirmed", "deleting folders needs the confirmation checkbox: nothing deleted")
	}
	for _, k := range s.keys {
		if _, err := srv.S.Delete(ctx, caller, name, k, false); err != nil {
			res.Problems = append(res.Problems, keys.Display(k)+": "+view(asError(err)).Message)
			continue
		}
		res.Done = append(res.Done, "deleted "+keys.Display(k))
	}
	for _, p := range s.folders {
		d, err := srv.S.Delete(ctx, caller, name, p, true)
		if err != nil {
			res.Problems = append(res.Problems, keys.Display(p)+": "+view(asError(err)).Message)
			continue
		}
		res.Done = append(res.Done, fmt.Sprintf("deleted %s (%d objects)", keys.Display(p), d.DeletedCount))
	}
	return nil
}

// copy copies (or moves) the selection to dest at destPrefix + target path; send then pushes
// exactly the objects it wrote into dest's inbox, at their paths relative to destPrefix.
func (srv *Server) copy(ctx context.Context, caller service.Caller, name string, f url.Values, send bool, res *result) error {
	s, err := srv.parseSelection(f)
	if err != nil {
		return err
	}
	dest, destPrefix := f.Get("dest"), f.Get("destPrefix")
	if !keys.ValidName(dest) {
		return uiErr("invalid_name", "invalid destination machine %q", keys.Display(dest))
	}
	if err := keys.CheckPrefix(destPrefix); err != nil {
		return uiErr("invalid_key", "invalid destination folder %q (empty or ending in /): %s", keys.Display(destPrefix), err)
	}
	items, err := srv.expand(ctx, name, s)
	if err != nil {
		return err
	}
	for _, it := range items {
		if err := keys.Check(destPrefix + it.path); err != nil {
			return uiErr("invalid_key", "invalid destination %q: %s: nothing done", keys.Display(destPrefix+it.path), err)
		}
	}
	move := f.Get("move") != "" && !send
	verb := "copied"
	if move {
		verb = "moved"
	}
	force := f.Get("replace") != ""
	var written []string
	reqs := make([]service.CopyRequest, 0, len(s.keys)+len(s.folders))
	for _, k := range s.keys {
		reqs = append(reqs, service.CopyRequest{From: service.Ref{Name: name, Key: k},
			To: service.Ref{Name: dest, Key: destPrefix + k[len(s.root):]}, Move: move, Force: force})
	}
	for _, p := range s.folders {
		reqs = append(reqs, service.CopyRequest{From: service.Ref{Name: name, Key: p},
			To: service.Ref{Name: dest, Key: destPrefix + p[len(s.root):]}, Recursive: true, Move: move, Force: force})
	}
	for _, req := range reqs {
		cr, err := srv.S.Copy(ctx, caller, req)
		if err != nil {
			// a refusal of the whole request (destination orphaned, target inside the source...)
			return err
		}
		for _, c := range cr.Copied {
			res.Done = append(res.Done, fmt.Sprintf("%s %s:%s to %s:%s", verb, name, keys.Display(c.From), dest, keys.Display(c.To)))
			written = append(written, c.To)
		}
		for _, e := range cr.Errors {
			res.Problems = append(res.Problems, keys.Display(e.Key)+": "+view(&service.Error{Code: e.Error, Msg: e.Message}).Message)
		}
	}
	if !send || len(written) == 0 {
		return nil
	}
	pr, err := srv.S.Push(ctx, caller, dest, service.PushRequest{Keys: written, Root: destPrefix})
	if err != nil {
		e := asError(err)
		if e.Code == "not_running" {
			res.Problems = append(res.Problems, fmt.Sprintf("copied, %s not running: not pushed", dest))
			return nil
		}
		res.Problems = append(res.Problems, "copied, but not pushed: "+view(e).Message)
		return nil
	}
	pushLines(pr, res)
	return nil
}

func (srv *Server) push(ctx context.Context, caller service.Caller, name string, f url.Values, res *result) error {
	s, err := srv.parseSelection(f)
	if err != nil {
		return err
	}
	items, err := srv.expand(ctx, name, s)
	if err != nil {
		return err
	}
	ks := make([]string, len(items))
	for i, it := range items {
		ks[i] = it.key
	}
	pr, err := srv.S.Push(ctx, caller, name, service.PushRequest{Keys: ks, Root: s.root})
	if err != nil {
		return err
	}
	pushLines(pr, res)
	return nil
}

func pushLines(pr *service.PushResult, res *result) {
	for _, p := range pr.Pushed {
		res.Done = append(res.Done, "pushed inbox/"+keys.Display(p))
	}
	for _, e := range pr.Failed {
		res.Problems = append(res.Problems, "inbox/"+keys.Display(e.Name)+": "+keys.Display(e.Reason))
	}
}

func collectLines(cr *service.CollectResult, res *result) {
	for _, k := range cr.Stored {
		res.Done = append(res.Done, "stored "+keys.Display(k))
	}
	if len(cr.Stored) == 0 && cr.SkippedCount == 0 && cr.Truncated == "" {
		res.Done = append(res.Done, "the outbox is empty")
	}
	if len(cr.Cleared) > 0 {
		res.Done = append(res.Done, fmt.Sprintf("removed %d files from the outbox", len(cr.Cleared)))
	}
	for _, s := range cr.Skipped {
		res.Problems = append(res.Problems, "skipped "+keys.Display(s.Reason)+": "+keys.Display(s.Name))
	}
	if more := cr.SkippedCount - len(cr.Skipped); more > 0 {
		res.Problems = append(res.Problems, fmt.Sprintf("skipped %d more entries", more))
	}
	for _, p := range cr.Changed {
		res.Problems = append(res.Problems, "changed during collect, kept in the outbox: "+keys.Display(p))
	}
	if cr.Truncated != "" {
		res.Problems = append(res.Problems, "truncated: "+keys.Display(cr.Truncated)+" (the rest stays in the outbox)")
	}
	if cr.TarStatus != nil && *cr.TarStatus != 0 {
		res.Problems = append(res.Problems, fmt.Sprintf("tar in the guest exited with status %d", *cr.TarStatus))
	}
	if cr.ClearError != "" {
		res.Problems = append(res.Problems, fmt.Sprintf("stored %d files; outbox not (fully) cleared: %s", len(cr.Stored), keys.Display(cr.ClearError)))
	}
}

// formFieldMax bounds one non-file field of an upload (a CSRF token or a prefix).
const formFieldMax = 4 << 10

// upload streams the file parts of a multipart form into the compartment. The CSRF token must
// be the first part and is checked before any file data is read (SR-11).
func (srv *Server) upload(w http.ResponseWriter, r *http.Request, sess *Session, caller service.Caller, name string) {
	// until the token is checked the server's ReadTimeout applies, then an idle bound instead
	body := &idleBody{r: r.Body, rc: http.NewResponseController(w)}
	r.Body = struct {
		io.Reader
		io.Closer
	}{body, r.Body}
	mr, err := r.MultipartReader()
	if err != nil {
		srv.deny(r, "malformed upload")
		http.Error(w, "malformed upload", http.StatusBadRequest)
		return
	}
	field := func(p *multipart.Part) (string, error) {
		b, err := io.ReadAll(io.LimitReader(p, formFieldMax+1))
		if err != nil {
			return "", err
		}
		if len(b) > formFieldMax {
			return "", errors.New("form field too large")
		}
		return string(b), nil
	}
	part, err := mr.NextPart()
	if err != nil || part.FormName() != "csrf" {
		srv.deny(r, "csrf token missing")
		http.Error(w, "forbidden: invalid form token", http.StatusForbidden)
		return
	}
	token, err := field(part)
	if err != nil || !equal(token, sess.CSRF) {
		srv.deny(r, "csrf token invalid")
		http.Error(w, "forbidden: invalid form token", http.StatusForbidden)
		return
	}
	body.armed = true
	res := result{base: base{Title: "Upload", CSRF: sess.CSRF}, BackLabel: "Back to " + name}
	destPrefix, replace := "", false
	read := 0
	files := 0
	fail := func(err error) {
		e := asError(err)
		res.Error = view(e)
		if res.Back == "" {
			res.Back = browseURL(name, "")
		}
		srv.render(w, errStatus(e.Code), "result", res)
	}
	for {
		part, err = mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			fail(uiErr("invalid_key", "malformed upload"))
			return
		}
		if part.FormName() != "file" {
			v, err := field(part)
			read += len(v)
			if err != nil || read > maxForm {
				fail(uiErr("too_large", "form fields too large"))
				return
			}
			switch part.FormName() {
			case "destPrefix":
				if err := keys.CheckPrefix(v); err != nil {
					fail(uiErr("invalid_key", "invalid folder %q (empty or ending in /): %s", keys.Display(v), err))
					return
				}
				destPrefix = v
				res.Back = browseURL(name, v)
			case "replace":
				replace = v != ""
			default:
				fail(uiErr("invalid_key", "unexpected form field"))
				return
			}
			continue
		}
		base, ok := uploadName(part)
		if !ok {
			// an empty file input sends a part without a name
			continue
		}
		files++
		key := destPrefix + base
		if err := keys.Check(key); err != nil {
			res.Problems = append(res.Problems, keys.Display(key)+": invalid name: "+err.Error())
			continue
		}
		n, err := srv.S.Put(r.Context(), caller, name, key, part, -1, replace)
		if err != nil {
			res.Problems = append(res.Problems, keys.Display(key)+": "+view(asError(err)).Message)
			if asError(err).Code == "unavailable" {
				break
			}
			continue
		}
		res.Done = append(res.Done, fmt.Sprintf("uploaded %s (%s)", keys.Display(key), service.Human(n)))
	}
	if res.Back == "" {
		res.Back = browseURL(name, destPrefix)
	}
	if files == 0 {
		fail(uiErr("invalid_key", "no file selected"))
		return
	}
	srv.render(w, http.StatusOK, "result", res)
}

// uploadName is the browser-supplied file name after its last / or \ (some browsers send a
// path); the key rules are applied to the full key afterwards.
func uploadName(p *multipart.Part) (string, bool) {
	_, params, err := mime.ParseMediaType(p.Header.Get("Content-Disposition"))
	if err != nil {
		return "", false
	}
	name := params["filename"]
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	return name, name != ""
}
