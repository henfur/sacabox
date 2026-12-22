package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/signal"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"sacabox/internal/files/control"
	"sacabox/internal/files/keys"
	"sacabox/internal/files/mover"
	"sacabox/internal/files/service"
	"sacabox/internal/manifest"
)

const filesUsage = `sacabox files [open] [NAME] [--print-url]
                                        open the web UI in your browser (overview or NAME);
                                        open is needed when NAME is a files command
sacabox files ls [-r] [NAME[:PREFIX]]   compartments, or the objects of one
sacabox files rm [-r] NAME:KEY          delete an object, or with -r every object below a prefix
sacabox files push NAME KEY|PREFIX/     copy objects into the running machine's ~/sacabox/inbox
sacabox files collect NAME [--keep]     store ~/sacabox/outbox under collected/<time>/ and clear it
sacabox files purge NAME [--yes]        delete every object of a compartment
sacabox cp [-r] [--force] [--move] SRC DST
                                        SRC/DST: a local path or NAME:KEY (NAME: is the root)
`

func filesUsageErr(msg string) error {
	if msg != "" {
		fmt.Fprintf(os.Stderr, "sacabox: %s\n", msg)
	}
	fmt.Fprint(os.Stderr, filesUsage)
	return exitError(2)
}

func loadManifest() (*manifest.Manifest, error) {
	path := os.Getenv("SACABOX_MANIFEST")
	if path == "" {
		path = manifest.DefaultPath
	}
	return manifest.Load(path)
}

// filesDaemon is `sacabox files-daemon [MANIFEST]`, run by sacabox-files.service.
func filesDaemon(args []string) error {
	path := manifest.DefaultPath
	if len(args) > 0 {
		path = args[0]
	}
	m, err := manifest.Load(path)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return control.Run(ctx, m, slog.New(slog.NewTextHandler(os.Stderr, nil)))
}

// filesMover is `sacabox files-mover [MANIFEST]`, run by sacabox-files-mover.service.
func filesMover(args []string) error {
	path := manifest.DefaultPath
	if len(args) > 0 {
		path = args[0]
	}
	m, err := manifest.Load(path)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	return mover.Run(ctx, m, log, service.NewAudit(log).Deny)
}

type filesCLI struct {
	m   *manifest.Manifest
	c   *control.Client
	ctx context.Context
	out io.Writer
	// homes lists the invoking user's home directory; tests replace it.
	homes func() []string
}

// invokingHomes is the home directory from the passwd entry and from $HOME, when they differ.
func invokingHomes() []string {
	var dirs []string
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		dirs = append(dirs, u.HomeDir)
	}
	if h, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, h)
	}
	return dirs
}

// isHome reports whether root is the invoking user's home directory, by directory identity.
func (f *filesCLI) isHome(root *os.Root) bool {
	homes := f.homes
	if homes == nil {
		homes = invokingHomes
	}
	fi, err := root.Stat(".")
	if err != nil {
		return false
	}
	for _, h := range homes() {
		if hi, err := os.Stat(h); err == nil && os.SameFile(fi, hi) {
			return true
		}
	}
	return false
}

func newFilesCLI() (*filesCLI, error) {
	m, err := loadManifest()
	if err != nil {
		return nil, err
	}
	if !m.Files.Enable {
		return nil, errors.New("the file store is not enabled on this host (services.sacabox.files.enable)")
	}
	return &filesCLI{m: m, c: control.NewClient(m.Files.ControlSocket, m.User), ctx: context.Background(), out: os.Stdout}, nil
}

// interruptible makes Ctrl-C, SIGTERM and SIGHUP (terminal closed) cancel the command's requests instead of killing the
// process, so a download in progress still removes its temporary file on the way out.
func (f *filesCLI) interruptible() (stop func()) {
	ctx, stop := signal.NotifyContext(f.ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	f.ctx = ctx
	return stop
}

// flags splits args into the known boolean flags and positional arguments.
func flags(args []string, known ...string) (map[string]bool, []string, error) {
	set := map[string]bool{}
	var pos []string
	for i, a := range args {
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			ok := false
			for _, k := range known {
				if a == k {
					set[k], ok = true, true
				}
			}
			if !ok {
				return nil, nil, fmt.Errorf("unknown option %s", a)
			}
			continue
		}
		pos = append(pos, a)
	}
	return set, pos, nil
}

func filesCmd(args []string) error {
	sub := "open"
	switch {
	case len(args) == 0:
	case args[0] == "open":
		args = args[1:]
	case args[0] == "ls", args[0] == "rm", args[0] == "push", args[0] == "collect", args[0] == "purge":
		sub, args = args[0], args[1:]
	}
	var known []string
	switch sub {
	case "open":
		known = []string{"--print-url"}
	case "ls", "rm":
		known = []string{"-r"}
	case "purge":
		known = []string{"--yes"}
	case "push":
	case "collect":
		known = []string{"--keep"}
	default:
		return filesUsageErr("unknown files command " + sub)
	}
	set, pos, err := flags(args, known...)
	if err != nil {
		return filesUsageErr(err.Error())
	}
	f, err := newFilesCLI()
	if err != nil {
		return err
	}
	defer f.interruptible()()
	switch sub {
	case "open":
		if len(pos) > 1 {
			return filesUsageErr("files [open] takes at most one NAME")
		}
		name := ""
		if len(pos) == 1 {
			name = pos[0]
		}
		return f.openUI(name, set["--print-url"])
	case "ls":
		if len(pos) > 1 {
			return filesUsageErr("files ls takes at most one NAME[:PREFIX]")
		}
		if len(pos) == 0 {
			return f.lsCompartments()
		}
		return f.ls(pos[0], set["-r"])
	case "rm":
		if len(pos) != 1 {
			return filesUsageErr("files rm takes one NAME:KEY")
		}
		return f.rm(pos[0], set["-r"])
	case "push":
		if len(pos) != 2 {
			return filesUsageErr("files push takes NAME and one KEY or PREFIX/")
		}
		return f.push(pos[0], pos[1])
	case "collect":
		if len(pos) != 1 {
			return filesUsageErr("files collect takes one NAME")
		}
		return f.collect(pos[0], set["--keep"])
	default:
		if len(pos) != 1 {
			return filesUsageErr("files purge takes one NAME")
		}
		return f.purge(pos[0], set["--yes"], os.Stdin)
	}
}

func (f *filesCLI) push(name, key string) error {
	if !keys.ValidName(name) {
		return fmt.Errorf("invalid machine name %q", keys.Display(name))
	}
	if keys.IsPrefix(key) {
		if err := keys.CheckPrefix(key); err != nil {
			return fmt.Errorf("invalid prefix %q: %s", keys.Display(key), err)
		}
	} else if err := keys.Check(key); err != nil {
		return fmt.Errorf("invalid key %q: %s", keys.Display(key), err)
	}
	res, err := f.c.Push(f.ctx, name, service.PushRequest{Key: key, Recursive: keys.IsPrefix(key)})
	if err != nil {
		return err
	}
	for _, p := range res.Pushed {
		fmt.Fprintf(f.out, "pushed inbox/%s\n", keys.Display(p))
	}
	var fl failures
	for _, e := range res.Failed {
		fl.add("inbox/"+e.Name, errors.New(e.Reason))
	}
	return fl.result()
}

// collectReport prints what a collect did; it reports whether anything was not collected
// (skipped, changed, truncated, a failing guest tar or an outbox not cleared).
func collectReport(w io.Writer, name string, res *service.CollectResult) bool {
	for _, k := range res.Stored {
		fmt.Fprintf(w, "stored %s\n", keys.Display(k))
	}
	for _, s := range res.Skipped {
		fmt.Fprintf(os.Stderr, "skipped %s: %s\n", s.Reason, keys.Display(s.Name))
	}
	if more := res.SkippedCount - len(res.Skipped); more > 0 {
		fmt.Fprintf(os.Stderr, "skipped %d more entries\n", more)
	}
	for _, p := range res.Changed {
		fmt.Fprintf(os.Stderr, "changed during collect, kept in the outbox: %s\n", keys.Display(p))
	}
	if res.Truncated != "" {
		fmt.Fprintf(os.Stderr, "truncated: %s (the rest stays in the outbox)\n", res.Truncated)
	}
	if res.TarStatus != nil && *res.TarStatus != 0 {
		fmt.Fprintf(os.Stderr, "tar in %s exited with status %d\n", name, *res.TarStatus)
	}
	if res.ClearError != "" {
		if len(res.Cleared) == 0 {
			fmt.Fprintf(os.Stderr, "stored %d files; outbox not cleared: %s\n", len(res.Stored), res.ClearError)
		} else {
			fmt.Fprintf(os.Stderr, "stored %d files; outbox only partly cleared (%d files removed): %s\n",
				len(res.Stored), len(res.Cleared), res.ClearError)
		}
	}
	return res.SkippedCount > 0 || len(res.Changed) > 0 || res.Truncated != "" || res.ClearError != "" ||
		(res.TarStatus != nil && *res.TarStatus != 0)
}

func (f *filesCLI) collect(name string, keep bool) error {
	if !keys.ValidName(name) {
		return fmt.Errorf("invalid machine name %q", keys.Display(name))
	}
	res, err := f.c.Collect(f.ctx, name, keep)
	if err != nil {
		return err
	}
	if len(res.Stored) == 0 && res.SkippedCount == 0 && res.Truncated == "" {
		fmt.Fprintf(f.out, "%s: the outbox is empty\n", name)
	}
	if collectReport(f.out, name, res) {
		return exitError(1)
	}
	return nil
}

func (f *filesCLI) lsCompartments() error {
	infos, err := f.c.Compartments(f.ctx)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(f.out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSTATE\tACCESS\tUSED / QUOTA\tOBJECTS\tRUNNING")
	for _, i := range infos {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", i.Name, i.State, orDash(i.Access), usageLine(i), i.Objects, running(i.Running))
	}
	return tw.Flush()
}

func orDash(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

func running(r *bool) string {
	switch {
	case r == nil:
		return "-"
	case *r:
		return "yes"
	}
	return "no"
}

func usageLine(i service.Info) string {
	if i.QuotaBytes == nil {
		return service.Human(i.UsedBytes)
	}
	s := service.Human(i.UsedBytes) + " / " + service.Human(*i.QuotaBytes)
	if i.UsedBytes > *i.QuotaBytes {
		s += " (over quota)"
	}
	return s
}

// lsTimeout bounds the file store part of `sacabox ls`; the compartment list itself waits at most
// 10 s for the machines' running state.
const lsTimeout = 15 * time.Second

// filesStatus is the file store part of `sacabox ls` (FR-18): usage and quota of each files-enabled
// machine. It never fails ls: when sacabox-files can't be asked (not running, the socket refuses
// the user before they log in again after the first switch, a timeout), it says so and moves on.
func filesStatus(ctx context.Context, w io.Writer, m *manifest.Manifest, c *control.Client) {
	if !m.Files.Enable || len(m.Files.Compartments) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lsTimeout)
	defer cancel()
	infos, err := c.Compartments(ctx)
	if err != nil {
		fmt.Fprintln(w, "\nfiles service unavailable")
		return
	}
	byName := make(map[string]service.Info, len(infos))
	for _, i := range infos {
		byName[i.Name] = i
	}
	names := make([]string, 0, len(m.Files.Compartments))
	for n := range m.Files.Compartments {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Fprintln(w, "\nfiles (used / quota):")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, n := range names {
		line := "not reported by sacabox-files"
		if i, ok := byName[n]; ok && i.State == "active" {
			line = usageLine(i)
		}
		fmt.Fprintf(tw, "  %s\t%s\n", n, line)
	}
	_ = tw.Flush()
}

// remoteRef matches a compartment reference: a machine name followed by ":".
var remoteRef = regexp.MustCompile(`^[a-z][a-z0-9-]*:`)

// parseRef splits NAME:KEY; ok is false for a local path.
func parseRef(arg string) (name, key string, ok bool, err error) {
	if !remoteRef.MatchString(arg) {
		return "", "", false, nil
	}
	name, key, _ = strings.Cut(arg, ":")
	if !keys.ValidName(name) {
		return "", "", true, fmt.Errorf("invalid machine name %q", name)
	}
	if keys.IsPrefix(key) {
		err = keys.CheckPrefix(key)
	} else {
		err = keys.Check(key)
	}
	if err != nil {
		return "", "", true, fmt.Errorf("invalid key %q: %s", keys.Display(key), err)
	}
	return name, key, true, nil
}

func (f *filesCLI) ls(arg string, recursive bool) error {
	name, prefix, _ := strings.Cut(arg, ":")
	if !keys.ValidName(name) {
		return fmt.Errorf("invalid machine name %q", keys.Display(name))
	}
	if err := keys.CheckPrefix(prefix); err != nil {
		return filesUsageErr(fmt.Sprintf("invalid prefix %q (empty or ending in /): %s", keys.Display(prefix), err))
	}
	// usage and state on stderr, so stdout stays one entry per line
	if infos, err := f.c.Compartments(f.ctx); err == nil {
		for _, i := range infos {
			if i.Name == name {
				fmt.Fprintf(os.Stderr, "%s: %s, %s, %s\n", name, i.State, orDash(i.Access), usageLine(i))
			}
		}
	}
	after := ""
	for {
		l, err := f.c.List(f.ctx, name, prefix, after, recursive)
		if err != nil {
			return err
		}
		for _, p := range l.Prefixes {
			fmt.Fprintln(f.out, keys.Display(p))
		}
		for _, o := range l.Objects {
			fmt.Fprintf(f.out, "%d %s %s\n", o.Size, o.Modified.UTC().Format(time.RFC3339), keys.Display(o.Key))
		}
		if l.Next == "" {
			return nil
		}
		after = l.Next
	}
}

func (f *filesCLI) rm(arg string, recursive bool) error {
	name, key, ok, err := parseRef(arg)
	if !ok {
		return filesUsageErr("files rm takes NAME:KEY")
	}
	if err != nil {
		return err
	}
	if keys.IsPrefix(key) && !recursive {
		shown := key
		if shown == "" {
			shown = name + ":"
		}
		return filesUsageErr(keys.Display(shown) + " is a prefix: use -r")
	}
	res, err := f.c.Delete(f.ctx, name, key, recursive)
	if err != nil {
		return err
	}
	if recursive {
		fmt.Fprintf(f.out, "deleted %d objects\n", res.DeletedCount)
	}
	return nil
}

func (f *filesCLI) purge(name string, yes bool, in io.Reader) error {
	if !keys.ValidName(name) {
		return fmt.Errorf("invalid machine name %q", keys.Display(name))
	}
	confirm := name
	if !yes {
		fmt.Fprintf(os.Stderr, "This deletes every object in the compartment of %s. Type %s to confirm: ", name, name)
		line, _ := bufio.NewReader(in).ReadString('\n')
		if strings.TrimSpace(line) != name {
			return errors.New("aborted: nothing deleted")
		}
	}
	res, err := f.c.Purge(f.ctx, name, confirm)
	if err != nil {
		return err
	}
	fmt.Fprintf(f.out, "deleted %d objects", res.DeletedObjects)
	if res.BucketDeleted {
		fmt.Fprint(f.out, "; the orphaned compartment is gone")
	}
	fmt.Fprintln(f.out)
	return nil
}

// failures counts items that failed while the others went on; any makes the command exit 1.
type failures struct{ n int }

func (fl *failures) add(item string, err error) {
	fl.n++
	fmt.Fprintf(os.Stderr, "sacabox: %s: %s\n", keys.Display(item), err)
}

func (fl *failures) result() error {
	if fl.n > 0 {
		return exitError(1)
	}
	return nil
}

func cpCmd(args []string) error {
	set, pos, err := flags(args, "-r", "--force", "--move")
	if err != nil {
		return filesUsageErr(err.Error())
	}
	if len(pos) != 2 {
		return filesUsageErr("cp takes exactly one SRC and one DST")
	}
	srcName, srcKey, srcRemote, err := parseRef(pos[0])
	if err != nil {
		return err
	}
	dstName, dstKey, dstRemote, err := parseRef(pos[1])
	if err != nil {
		return err
	}
	recursive, force, move := set["-r"], set["--force"], set["--move"]
	switch {
	case !srcRemote && !dstRemote:
		return filesUsageErr("cp needs a NAME:KEY on at least one side")
	case move && (!srcRemote || !dstRemote):
		return filesUsageErr("--move only works between compartments")
	}
	f, err := newFilesCLI()
	if err != nil {
		return err
	}
	defer f.interruptible()()
	switch {
	case srcRemote && dstRemote:
		return f.copyRemote(srcName, srcKey, dstName, dstKey, recursive, force, move)
	case srcRemote:
		return f.download(srcName, srcKey, pos[1], recursive, force)
	default:
		return f.upload(pos[0], dstName, dstKey, recursive, force)
	}
}

func (f *filesCLI) copyRemote(srcName, srcKey, dstName, dstKey string, recursive, force, move bool) error {
	if keys.IsPrefix(srcKey) && !recursive {
		return filesUsageErr(keys.Display(srcName+":"+srcKey) + " is a prefix: use -r")
	}
	if recursive && keys.IsPrefix(srcKey) && !keys.IsPrefix(dstKey) {
		return filesUsageErr("with -r the destination must end in / (or be NAME:)")
	}
	res, err := f.c.Copy(f.ctx, service.CopyRequest{From: service.Ref{Name: srcName, Key: srcKey},
		To: service.Ref{Name: dstName, Key: dstKey}, Recursive: recursive, Move: move, Force: force})
	if err != nil {
		return err
	}
	var fl failures
	for _, e := range res.Errors {
		fl.add(srcName+":"+e.Key, errors.New(e.Message))
	}
	if recursive {
		verb := "copied"
		if move {
			verb = "moved"
		}
		// a move whose source stayed is listed as copied and as failed: count it once, as failed
		done := res.Total() - len(res.Errors)
		fmt.Fprintf(f.out, "%s %d objects", verb, done)
		if fl.n > 0 {
			fmt.Fprintf(f.out, ", %d of %d items failed", fl.n, res.Total())
		}
		fmt.Fprintln(f.out)
	}
	return fl.result()
}

// errExists and errConflict are CLI-local item errors.
var (
	errExists   = errors.New("exists (use --force to replace it)")
	errConflict = errors.New("conflict: a file and a directory of the same name")
	errNameLong = errors.New("name_too_long: a path component is longer than 255 bytes")
	errHidden   = errors.New("hidden_name: not created in your home directory, where it could be a startup file")
	errVCS      = errors.New("hidden_name: version control metadata is never created by a download (git and others run commands it configures)")
)

// vcsDirs are the metadata directories of version control tools, which read them (and run the
// commands they configure, such as git's core.fsmonitor) in any directory a user or a shell
// prompt looks at (F-243).
var vcsDirs = []string{".git", "git~1", ".hg", "hg~1", ".svn", "svn~1", ".bzr", "_darcs", ".jj", ".pijul", ".fossil"}

// viaSymlink reports whether the first component of rel already exists in root as a symlink with
// something below it in rel: os.Root follows such a link (e.g. ~/cfg -> .config), which would put
// the file under a hidden directory of the home directory (F-246).
func viaSymlink(root *os.Root, rel string) bool {
	first, _, nested := strings.Cut(rel, "/")
	if !nested {
		return false
	}
	fi, err := root.Lstat(first)
	return err == nil && fi.Mode()&fs.ModeSymlink != 0
}

// isVCS reports whether some component of rel names version control metadata, ignoring case and
// trailing dots and spaces, which some filesystems drop.
func isVCS(rel string) bool {
	for _, c := range strings.Split(rel, "/") {
		c = strings.ToLower(strings.TrimRight(c, ". "))
		if slices.Contains(vcsDirs, c) || strings.HasPrefix(c, ".fslckout") || c == "_fossil_" {
			return true
		}
	}
	return false
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func (f *filesCLI) download(name, key, dst string, recursive, force bool) error {
	dirTarget := strings.HasSuffix(dst, "/") || isDir(dst)
	if !keys.IsPrefix(key) {
		dir, file := dst, keys.Base(key)
		if !dirTarget {
			dir, file = filepath.Dir(dst), filepath.Base(dst)
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		return f.fetch(name, key, root, file, force)
	}
	if !recursive {
		return filesUsageErr(keys.Display(name+":"+key) + " is a prefix: use -r")
	}
	if !dirTarget {
		return filesUsageErr("with -r the destination must be a directory (end it in /)")
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return err
	}
	defer root.Close()
	// a guest-chosen name could add a new ~/.bash_profile or ~/.config/autostart entry (SR-16)
	home := f.isHome(root)
	var fl failures
	files, dirs := map[string]bool{}, map[string]bool{}
	after := ""
	for {
		l, err := f.c.List(f.ctx, name, key, after, true)
		if err != nil {
			return err
		}
		for _, o := range l.Objects {
			rel, ok := strings.CutPrefix(o.Key, key)
			if !ok {
				fl.add(o.Key, errors.New("outside the requested prefix"))
				continue
			}
			if err := keys.Check(rel); err != nil {
				if errors.Is(err, keys.ErrComponentTooLong) {
					err = errNameLong
				}
				fl.add(o.Key, err)
				continue
			}
			if isVCS(rel) {
				fl.add(o.Key, errVCS)
				continue
			}
			if home && (strings.HasPrefix(rel, ".") || viaSymlink(root, rel)) {
				fl.add(o.Key, errHidden)
				continue
			}
			if conflicts(rel, files, dirs) {
				fl.add(o.Key, errConflict)
				continue
			}
			if err := f.fetch(name, o.Key, root, rel, force); err != nil {
				fl.add(o.Key, err)
				continue
			}
			files[rel] = true
			for d := path.Dir(rel); d != "."; d = path.Dir(d) {
				dirs[d] = true
			}
		}
		if l.Next == "" {
			break
		}
		after = l.Next
	}
	return fl.result()
}

// conflicts reports whether rel is a directory already written, or lies below a written file.
func conflicts(rel string, files, dirs map[string]bool) bool {
	if dirs[rel] {
		return true
	}
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if files[d] {
			return true
		}
	}
	return false
}

// fetch downloads name:key to rel inside root. The bytes go to a temporary name first and are
// put in place only once complete, so a failure leaves no partial file and, with --force,
// the previous file intact. root confines every path: symlinks can't lead outside it.
func (f *filesCLI) fetch(name, key string, root *os.Root, rel string, force bool) (err error) {
	dir := path.Dir(rel)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o700); err != nil {
			if errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.EEXIST) {
				return errConflict
			}
			return err
		}
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tmp := path.Join(dir, ".sacabox-"+hex.EncodeToString(b)+".part")
	out, err := root.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	placed := false
	defer func() {
		if !placed {
			_ = root.Remove(tmp)
		}
	}()
	body, size, err := f.c.Get(f.ctx, name, key)
	if err != nil {
		out.Close()
		return err
	}
	n, err := io.Copy(out, body)
	body.Close()
	if err == nil && size >= 0 && n != size {
		err = fmt.Errorf("download ended after %d of %d bytes", n, size)
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if force {
		// replaces a symlink at rel instead of following it
		if err := root.Rename(tmp, rel); err != nil {
			return err
		}
		placed = true
		return nil
	}
	err = root.Link(tmp, rel)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrExist):
		return errExists
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.ENOTSUP), errors.Is(err, syscall.EXDEV):
		// no hard links on this filesystem: check, then rename
		if _, err := root.Lstat(rel); err == nil {
			return errExists
		}
		if err := root.Rename(tmp, rel); err != nil {
			return err
		}
		placed = true
		return nil
	}
	return err
}

// openRegular opens a local file without blocking on a FIFO and refuses anything but a
// regular file (devices, FIFOs, sockets, /proc entries with no size).
func openRegular(open func() (*os.File, error)) (*os.File, int64, error) {
	file, err := open()
	if err != nil {
		return nil, 0, err
	}
	fi, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		file.Close()
		return nil, 0, errors.New("not a regular file")
	}
	return file, fi.Size(), nil
}

func (f *filesCLI) upload(src, name, key string, recursive, force bool) error {
	fi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		target := key
		if keys.IsPrefix(key) {
			target = key + filepath.Base(src)
		}
		if err := keys.Check(target); err != nil {
			return fmt.Errorf("invalid key %q: %s", keys.Display(target), err)
		}
		// the user named this path, so a top-level symlink is followed
		file, size, err := openRegular(func() (*os.File, error) { return os.OpenFile(src, os.O_RDONLY|syscall.O_NONBLOCK, 0) })
		if err != nil {
			return fmt.Errorf("%s: %w", src, err)
		}
		defer file.Close()
		return f.c.Put(f.ctx, name, target, io.LimitReader(file, size), size, force)
	}
	if !recursive {
		return filesUsageErr(src + " is a directory: use -r")
	}
	if !keys.IsPrefix(key) {
		return filesUsageErr("with -r the destination must end in / (or be NAME:)")
	}
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	var rels []string
	var fl failures
	tooMany := fmt.Errorf("too_many_entries: more than %d files below %s: nothing uploaded", f.m.Files.MaxEntries, src)
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return nil
		case d.Type().IsRegular():
			if len(rels) == f.m.Files.MaxEntries {
				return tooMany
			}
			rels = append(rels, p)
		default:
			fmt.Fprintf(os.Stderr, "sacabox: skipped %s: %s\n", typeName(d.Type()), keys.Display(filepath.Join(src, p)))
		}
		return nil
	})
	if err != nil {
		return err
	}
	// every key is checked before anything is sent
	for _, rel := range rels {
		if err := keys.Check(key + rel); err != nil {
			return fmt.Errorf("invalid key %q: %s: nothing uploaded", keys.Display(key+rel), err)
		}
	}
	for _, rel := range rels {
		err := func() error {
			file, size, err := openRegular(func() (*os.File, error) {
				return root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			})
			if err != nil {
				return err
			}
			defer file.Close()
			return f.c.Put(f.ctx, name, key+rel, io.LimitReader(file, size), size, force)
		}()
		if err != nil {
			if control.Code(err) == "unavailable" {
				return err
			}
			fl.add(filepath.Join(src, rel), err)
		}
	}
	fmt.Fprintf(f.out, "uploaded %d files\n", len(rels)-fl.n)
	return fl.result()
}

func typeName(m fs.FileMode) string {
	switch {
	case m&fs.ModeSymlink != 0:
		return "symlink"
	case m&fs.ModeNamedPipe != 0:
		return "fifo"
	case m&fs.ModeDevice != 0:
		return "device"
	case m&fs.ModeSocket != 0:
		return "socket"
	}
	return "special file"
}
