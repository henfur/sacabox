# sacabox

> **WIP:** This project is subject to major structural changes, it may break on any commit while I find a stable structure.

<p align="center">
  <img width=300 src="./assets/logo.png" />
</p>

A NixOS module that sets up [Incus](https://linuxcontainers.org/incus/) for fast, isolated
development and operations environments. VMs and containers are declared in Nix, created on first
use with `sacabox sh <name>`, and each one gets its own network and host-directory restrictions.

Typical uses: a dev box per project, a sandbox for AI coding agents, a locked-down machine that
holds the keys for production access.

## What you get

- **Declarative machines.** One directory per machine, built from templates (`dev`, `agent`, `ops`
  built in) with per-machine overrides for resources, shares, network and autostart.
- **NixOS guests** take ordinary NixOS modules (`nixos.modules`). Other distros take an init script
  or text, run through cloud-init and Incus.
- **Network policies** per machine as pure allow-lists: `open`, `internet` (public addresses only,
  no LAN or host), `allowlist`, or `none`, plus extra `allow` rules for CIDRs and ports.
- **Host access is opt-in.** The only host files a guest sees are its declared `shares`, limited to
  `allowedShareRoots`. The host ssh-agent is forwarded only when `sshAgent = true`.
- **Home Manager in the guest.** Modules from your own flake are built on the host and activated in
  the VM over the Incus agent, so they work even while the network is locked down.
- **Dedicated terminal windows** (optional). With `services.sacabox.terminal.enable`, `sacabox term NAME`
  opens an alacritty window with its own class and per-machine settings (`terminal.settings`,
  e.g. a distinct background colour) that drops you into the
  machine, and each machine gets a launcher entry ("VM: NAME") for rofi, the COSMIC launcher and
  other desktop launchers.
- **A small CLI**, `sacabox` (Go, talks to the Incus API): `sh`, `term`, `provision`, `reconcile`,
  `plan`, `root`, `ls`, `reset`, `stop`, `rm`, `tmp`, plus `files` and `cp` for the file store.
- **A host file store** (optional): one quota-limited compartment per machine, managed from the
  host only; guests have no path to it.

## Layout

```
default.nix          entry point (import this): manifest, Incus preseed
options.nix          host options
machine.nix          per-machine options
templates.nix        built-in templates
guest-nixos.nix      files generated for NixOS guests
files.nix            the host file store (Garage, sacabox-files, its mover)
cli.nix              builds the `sacabox` command
cmd/, internal/      its Go source
lib/                 helpers
examples/            sample machines directory (copy it to your own repo)
```

Keep your real machines in a separate directory or repo and import it next to the module.
`examples/` shows the layout: `<name>/default.nix` declares a machine, with `guest.nix`, `ssh.nix`
and so on beside it.

## Usage

Import the module and your machines in your host configuration (a flake in this example, with both
as `flake = false` inputs):

```nix
modules = [ "${inputs.sacabox}" "${inputs.machines}" ];
```

Enable it:

```nix
services.sacabox = {
  enable = true;
  user = "you";
  sshKeys = [ "ssh-ed25519 AAAA..." ];
  allowedShareRoots = [ "/home/you/projects" ];
};
```

Declare a machine in `machines/dev/default.nix`:

```nix
{
  services.sacabox.machines.dev = {
    template = "dev";
    shares.projects.host = "/home/you/projects";
  };
}
```

Then:

```
sacabox sh dev          # create, provision and enter
sacabox ls              # running and declared machines (and file store usage)
sacabox provision dev   # after editing the machine's config
```

`sacabox provision NAME` makes the machine match your config files. If `services.sacabox.flake`
is set, it first refreshes the listed flake inputs and rebuilds the host, so the new definitions
are in place. It then re-applies everything (resources, shares, network policy, guest system, init
script, dotfiles, Home Manager) and is safe to run repeatedly. `--no-rebuild` skips the host
rebuild.

`sacabox plan NAME` (or `--all`) shows what would change without touching anything, and
`sacabox reconcile NAME` (or `--all`) is `provision --no-rebuild` that skips machines already up
to date: each machine records the hash of the spec it was last provisioned with.

Provisioning runs under the machine's own network policy: it is attached from creation and never
lifted, so updating a running machine neither cuts off nor opens up its services. Anything
provisioning downloads must therefore be reachable under that policy. For now NixOS guests still
rebuild inside the guest from cache.nixos.org, which `internet` allows; under `allowlist` or
`none` add the cache to `network.allow` (this goes away once guests are built on the host).

`internet` and `allowlist` machines sit on their own bridge (`services.sacabox.network.restricted`,
`incusbr1` by default), separate from `open` ones. There the host only hands out addresses: it
answers no DNS and accepts nothing but DHCP. Such a machine resolves names through the resolvers
in its `network.nameservers`, which sacabox configures inside the guest and allows through its
policy on port 53:

```nix
services.sacabox.machines.agent.network = {
  policy = "internet";
  nameservers = [ "9.9.9.9" ];   # any resolver the guest may use
};
```

NixOS guests get them as `networking.nameservers`; other distros through cloud-init's network
config when the machine is created. Changing a machine's policy between `open` and a restricted
one moves its interface to the other bridge, which briefly re-plugs it and gives it a new address.

Every NIC also gets Incus's MAC and IP filtering: a guest can only use its own MAC and its
DHCP-assigned IPv4 address (no IPv6), so it can't impersonate another guest or the gateway on the
shared bridge.

The host's nftables ruleset is kept to the configuration (`services.sacabox.nftables.exclusive`,
on by default): on every switch, tables that aren't declared in `networking.nftables.tables`,
owned by Incus or listed in `services.sacabox.nftables.keep` are deleted, and the declared ones
are reloaded, so rules added by hand don't survive a rebuild. Declare your own rules as
`networking.nftables.tables`; a raw `networking.nftables.ruleset` (and `flushRuleset`, which would
also delete Incus's tables) is refused.

`sacabox reset` rolls back to the `clean` snapshot and re-applies the current config (policy,
shares, ssh-agent) before the machine boots. Machines with settings sacabox never sets
(`security.privileged`, `raw.lxc` and other `raw.*` keys, a foreign `raw.idmap`) are refused.
Share sources are re-checked when a machine is provisioned: they must still be real directories
under `allowedShareRoots`, with no symlink below the root. Each `allowedShareRoots` entry must be written canonically: absolute,
not `/`, without a trailing `/`, `//`, `.` or `..` (write `/srv/shared`, not `/srv/shared/`).
Share paths are compared to the roots after cleaning, and the cleaned path is what Incus mounts.
Evaluation compares paths only: symlinks can't be checked at evaluation time and are refused at
runtime. No share may equal, lie under or contain `/var/lib/sacabox-files` or
`/var/lib/sacabox-files-secrets` (the file store's key and secrets), even with the store
disabled, nor the store's `files.dataDir` while it is enabled. At provisioning `sacabox` checks this
again by directory identity, so a share root that is a symlink or bind mount into `/var/lib` is caught
too; it can't see a store directory bind-mounted *inside* a share, so never mount one there.

Some settings can't change on an existing machine: `type`, `os`, `image`, and the network policy
to or from `none`. `sacabox` refuses those and leaves the machine alone, unless the machine sets
`recreateOnChange = true`, in which case it is deleted and recreated (losing its root disk). Only
instances sacabox created are ever deleted this way.

```nix
services.sacabox.flake = {
  path = "/etc/nixos";
  inputs = [ "sacabox" "machines" "dotfiles" ];   # refreshed before each rebuild
};
```

## Host file store

`services.sacabox.files` adds a file store on the host with one **compartment** per machine, for
moving files between the host and machines, or from one machine to another. It is an object store
([Garage](https://garagehq.deuxfleurs.fr/)) run by sacabox on the host. Guests never reach it: no
socket, port, key or network path to the store exists in any guest, whatever its network policy.
Only you, on the host, can copy a file from one machine's compartment to another's.

```nix
services.sacabox.files.enable = true;   # host
```

```nix
services.sacabox.machines.agent.files.enable = true;   # a machine (off by default, also in every template)
```

`examples/agent` enables it for the agent sandbox. Your user joins the group `sacabox-files-users`; log in again once after the first switch that
enables the store.

| Option | Default | |
| --- | --- | --- |
| `services.sacabox.files.enable` | `false` | runs `sacabox-garage`, `sacabox-files` and `sacabox-files-mover` |
| `services.sacabox.files.defaultQuota` | `"10GiB"` | compartment size when a machine sets no `files.quota` |
| `services.sacabox.files.capacity` | `"100GiB"` | space dedicated to the store; the quotas of all machines must fit in it |
| `services.sacabox.files.dataDir` | `/var/lib/sacabox-garage` | a canonical path below e.g. `/var/lib` or `/srv` (letters, digits, `._-/`); never a system directory, under `/tmp`, `/run`, `/home`, `/var/tmp`, Incus's or sacabox's own state, or under, equal to or above any share or share root |
| `services.sacabox.files.ui.port` | `9480` | the web UI, on 127.0.0.1 only (`sacabox-files.socket`) |
| `services.sacabox.files.garage.rpcPort` | `3911` | Garage RPC on 127.0.0.1 (not Garage's usual 3901) |
| `services.sacabox.files.package` | `pkgs.garage_2` | the Garage package (2.x) |
| `machines.<name>.files.enable` | `false` | give the machine a compartment |
| `machines.<name>.files.access` | `"readwrite"` | `"readonly"`: the machine only receives files (no outbox, no collect) |
| `machines.<name>.files.quota` | `null` | e.g. `"2GiB"`; at least `1MiB` |

```
sacabox files [NAME]                open the web UI in your browser, logged in (--print-url: print the link)
sacabox files ls                    compartments: state, access, usage / quota
sacabox files ls [-r] dev:docs/     one level below a prefix (-r: every object below it)
sacabox cp ./spec.pdf agent:in/     upload (keeps the base name; -r for a directory)
sacabox cp -r agent:collected/ ./dl/   download (never writes outside ./dl/)
sacabox cp agent:out/x.pdf dev:in/  copy between compartments (--move to move)
sacabox files rm [-r] dev:tmp/      delete an object, or every object below a prefix
sacabox files purge old [--yes]     delete everything in a compartment (asks for the name)
sacabox files push dev in/spec.pdf  copy an object into dev's ~/sacabox/inbox (a prefix/ pushes all below it)
sacabox files collect agent [--keep]   store agent's ~/sacabox/outbox under collected/<time>/
```

`sacabox ls` also prints the usage and quota of each files-enabled machine, or `files service
unavailable` when `sacabox-files` is not running or doesn't accept you yet (before logging in
again); `ls` itself still succeeds.

`NAME:KEY` names an object; `NAME:` is the compartment root and a key ending in `/` is a prefix
(write `./a:b` for a local file called `a:b`). Existing files and objects are only replaced with
`--force`. Keys are UTF-8 paths of at most 400 bytes (including a `collected/<time>/` prefix)
and 32 components, without control, bidi or zero-width characters and without `.`, `..` or empty
components; names shown in the terminal are sanitized. A guest file whose name would make a
longer key is skipped by `collect` and stays in the outbox. Recursive operations handle at most 10 000 entries and refuse larger ones before
changing anything. Downloads are written to a temporary file and renamed into place, so an
interrupted download never leaves a partial file. A recursive download straight into your home
directory skips and reports (`hidden_name`) every object whose first path component starts with
`.`, so a guest can't plant a new `~/.bash_profile` or `~/.config/autostart` entry; download into a
subdirectory to get them. Wherever it goes, a recursive download never recreates version control
metadata (`.git`, `.hg`, `.svn` and the like, in any case): git runs commands that a `.git/config`
configures as soon as it, or a git-aware shell prompt, looks at the directory.

Quotas are exact: a write that would go over is refused (`quota_exceeded`) and a replaced object is
not counted twice. Lowering a quota below the current usage deletes nothing, it only refuses
writes until enough is deleted. A compartment also holds at most 100 000 objects. A compartment
survives `sacabox reset`, `rm` and recreation; `sacabox tmp` machines never get one. When a machine
is removed or its files disabled, its compartment is **orphaned**: still listed, readable, deletable
and copyable to other compartments, but nothing can be written into it until the machine is
declared again (with its old objects). `sacabox files purge NAME` deletes every object; an orphaned
compartment is then removed, an active one stays, empty, ready for new files. Disabling files on a
machine leaves its `~/sacabox` directories in the guest. Disabling the store on the host stops the
services and keeps the data in `dataDir`; enabling it again brings every compartment back.
`sacabox-files` logs a warning at start when `capacity` is more than the disk under `dataDir` can
actually hold; if the disk fills anyway, writes fail with `file store error` and nothing partial is
kept.

Garage follows your nixpkgs through `files.package`. A Garage release that needs a migration of
its metadata (a new major version) is not migrated automatically: keep `files.package` on the
current major version until you have stopped `sacabox-files` and `sacabox-garage` and followed
Garage's migration notes for `dataDir`. sacabox runs its own Garage (`sacabox-garage.service`,
its own user, `dataDir`, sockets and RPC port), so it doesn't touch a Garage you already run with
`services.garage`, as long as that one doesn't use the same RPC port or directory.

**Inbox and outbox.** `sacabox provision` gives a files-enabled machine `~/sacabox/inbox` and, unless
it is readonly, `~/sacabox/outbox` (plain directories, mode 0700, owned by the guest user; the
guest home must be the host user's home path). Nothing in the guest talks to the store: the host
moves files, over the Incus agent, as the guest user (uid 1000). `push` needs the machine running;
a pushed file lands under the inbox with its path relative to the pushed prefix (a single key
lands as its base name), mode 0600, and replaces a regular file of the same name; a file or
directory in the way, or a symlink anywhere on the way, makes that file fail and is left alone.
Each pushed file appears under its final name only once complete. `collect` stores every regular
file of the outbox under a fresh `collected/<UTC time>/` prefix (symlinks, devices, FIFOs, hard
links and invalid names are skipped and listed), then removes the stored files from the outbox
unless `--keep`; directories stay. A file whose size or modification time changed while it was
read stays in the outbox (and is not stored): have guests write to a temporary name and rename
the file into the outbox once complete, since a rewrite of the same size within the same second
is not noticed. `collect` exits 1 whenever anything was skipped, changed, cut short (quota,
10 000 entries, a stalled guest) or not cleared, so scripts notice files that were not collected.
One push or collect runs per machine at a time, never during `sacabox provision`, which waits for
it.

Garage's S3 and admin APIs listen on Unix sockets in a directory only `sacabox-files` can enter;
its RPC port is on 127.0.0.1 behind a secret. `sacabox-files` runs as its own unprivileged,
sandboxed user without Incus access and with no outbound network access (the only network socket
it serves is the loopback UI socket it inherits from systemd), and its control socket accepts only
your user (and root). The guest side of push and collect is `sacabox-files-mover`, the only
part with Incus access (its own sandboxed user, `incus-admin` only inside its unit, no network):
it accepts requests from `sacabox-files` alone and runs a fixed set of commands (`tar`, `mkdir`,
`chmod`, `rm`, `test` and three fixed shell scripts) as uid 1000 in the inbox and outbox of
declared, files-enabled machines that sacabox manages. It never parses what a guest sends: the
outbox's tar stream is checked by the unprivileged `sacabox-files`, and only regular files ever
become objects, never host files. Guests need `sh`, `tar`, `find`, `mv`, `mkdir`, `chmod`, `rm`,
`test`, `dirname` and `stat` (GNU or BusyBox). The secrets are generated on the host at first start, handed over with
systemd credentials, and never enter the Nix store, the manifest, logs or a guest. Every change
(upload, delete, copy, move, push, collect, purge) and every refused request is logged to the journal
(`journalctl -u sacabox-files`) without file contents.

**Web UI.** `sacabox files` (or `sacabox files NAME`; `sacabox files open NAME` when NAME is also
a files command) opens `http://127.0.0.1:9480/` in your browser, already logged in. It lists every
compartment with its usage, quota, access and running state, browses folders (200 entries per
page), uploads files from the browser, downloads objects (always as a download, never displayed),
and deletes, copies, moves, sends (copy, then push to the destination's inbox), pushes, collects
and purges, with the same rules and refusals as the CLI. It uses no JavaScript and works with the
keyboard alone.

The login link is single-use and valid for 60 seconds. `sacabox files` gets it from the control
socket and hands it to `xdg-open` inside a page in your private `$XDG_RUNTIME_DIR`, never on a
command line or in an environment; the page is deleted once the browser used it. If your browser
cannot read that directory (some sandboxed browsers), run `sacabox files --print-url` and open the
link yourself. A session lasts 12 hours and ends when `sacabox-files` restarts (on any switch that
changes the machines). The UI listens on 127.0.0.1 only, through the systemd socket
`sacabox-files.socket`, which keeps the port while the service restarts; `sacabox files` refuses to
open the browser if another user holds the port. Only `127.0.0.1:<port>` and `localhost:<port>`
are accepted as host names, every change is a form post that must come from the UI's own pages
and carry its token, and pages forbid scripts, framing and outside resources. The session cookie
is not tied to the port, so other services on 127.0.0.1 you open in the same browser also receive
it. Another local user cannot use up the UI connections reserved for you, but can slow the UI down
by flooding its port (an accepted limitation); the `sacabox` commands and the guests are not
affected.

The checks that need a real host (guests of each kind, a reboot, browsers, other local users) are
in [`ci/files-e2e.md`](ci/files-e2e.md), a manual checklist; `./ci/check.sh` covers the rest.

## Status

Work in progress personal project, used day to day on NixOS. Expect rough edges.

## License

MIT, see [LICENSE](LICENSE).

## AI usage disclosure

Large language model tools (Claude, via Claude Code) were used to help develop this project,
including writing and refactoring code and documentation. I direct the design and review and test
the result, but parts of the code were generated.
