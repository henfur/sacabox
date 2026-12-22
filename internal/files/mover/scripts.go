package mover

import (
	"path"
	"strconv"
	"strings"

	"sacabox/internal/incus"
)

// The guest user; every command the mover runs in a guest runs as this uid/gid, never as root.
const guestUID = 1000

// The only shell code the mover runs: three fixed scripts. Names reach them as positional
// arguments or as lines on stdin, never inside the script text, and every command gets them
// after `--`. Key rules exclude newlines and tabs, so line-based reading is exact.

// extractScript unpacks the push tar under umask 077: files 0600, directories 0700.
const extractScript = `umask 077; exec tar -x -f - -C "$1"`

// moveScript moves every file of the staging dir ($1) to the same path below the inbox ($2),
// unless the inbox, a parent below it or the target is a symlink or has the wrong type. One
// line per file: `ok PATH` or `fail PATH`. Then it removes the staging dir.
const moveScript = `umask 077
staging=$1
inbox=$2
blocked() {
	d=$inbox
	rest=$1
	if [ -L "$d" ] || [ ! -d "$d" ]; then return 0; fi
	while :; do
		case $rest in
		*/*) c=${rest%%/*}; rest=${rest#*/} ;;
		*) break ;;
		esac
		d=$d/$c
		if [ -L "$d" ]; then return 0; fi
		if [ -e "$d" ] && [ ! -d "$d" ]; then return 0; fi
	done
	if [ -L "$d/$rest" ]; then return 0; fi
	if [ -e "$d/$rest" ] && [ ! -f "$d/$rest" ]; then return 0; fi
	return 1
}
cd -- "$staging" || exit 1
find . -type f | while IFS= read -r f; do
	p=${f#./}
	if blocked "$p"; then
		printf 'fail %s\n' "$p"
	elif mkdir -p -- "$inbox/$(dirname -- "$p")" && mv -f -- "$f" "$inbox/$p"; then
		printf 'ok %s\n' "$p"
	else
		printf 'fail %s\n' "$p"
	fi
done
cd / && rm -rf -- "$staging"
`

// clearScript runs in the outbox and reads `SIZE<tab>MTIME<tab>PATH` lines: a file is removed
// only if its size and whole-second mtime are still those of the collected tar header.
const clearScript = `tab=$(printf '\t')
while IFS="$tab" read -r size mtime path; do
	cur=$(stat -c '%s %Y' -- "$path" 2>/dev/null) || cur=
	if [ "$cur" != "$size $mtime" ]; then
		printf 'changed %s\n' "$path"
	elif rm -f -- "$path"; then
		printf 'removed %s\n' "$path"
	fi
done
`

// dirs are the fixed guest paths of a machine, below the manifest's home.
type dirs struct{ base, inbox, outbox, staging string }

func guestDirs(home string) dirs {
	base := path.Join(home, "sacabox")
	return dirs{base: base, inbox: base + "/inbox", outbox: base + "/outbox", staging: base + "/.staging"}
}

// Command builders: fixed argv, untrusted names never part of a shell string.
func asGuest(cmd ...string) incus.ExecOpts {
	return incus.ExecOpts{Cmd: cmd, User: guestUID, Group: guestUID, Cwd: "/"}
}

func testDirCmd(dir string) incus.ExecOpts { return asGuest("test", "-d", dir) }

func rmStagingCmd(d dirs) incus.ExecOpts { return asGuest("rm", "-rf", "--", d.staging) }

func mkStagingCmd(d dirs, id string) incus.ExecOpts {
	return asGuest("mkdir", "-p", "--", d.staging+"/"+id)
}

func chmodStagingCmd(d dirs, id string) incus.ExecOpts {
	return asGuest("chmod", "0700", "--", d.staging, d.staging+"/"+id)
}

func extractCmd(d dirs, id string) incus.ExecOpts {
	return asGuest("sh", "-c", extractScript, "sh", d.staging+"/"+id)
}

func moveCmd(d dirs, id string) incus.ExecOpts {
	return asGuest("sh", "-c", moveScript, "sh", d.staging+"/"+id, d.inbox)
}

func collectCmd(d dirs) incus.ExecOpts {
	return asGuest("tar", "-c", "-f", "-", "-C", d.outbox, ".")
}

func clearCmd(d dirs) incus.ExecOpts {
	o := asGuest("sh", "-c", clearScript, "sh")
	o.Cwd = d.outbox
	return o
}

// clearInput is the clear script's stdin.
func clearInput(files []ClearFile) string {
	var b strings.Builder
	for _, f := range files {
		b.WriteString(strconv.FormatInt(f.Size, 10))
		b.WriteByte('\t')
		b.WriteString(strconv.FormatInt(f.Mtime, 10))
		b.WriteByte('\t')
		b.WriteString(f.Name)
		b.WriteByte('\n')
	}
	return b.String()
}
