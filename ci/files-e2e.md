# File store: end-to-end checklist

Manual checks of the host file store (`services.sacabox.files`) on a real host, for what CI can't
cover: real guests, the host's systemd, a reboot, browsers and other local users. CI
(`./ci/check.sh all`) runs everything else, including the Garage integration tests and the
100 000-object startup test (NFR-6).

Run it before a release that touches the file store, or after a nixpkgs bump that changes Garage,
Incus or Go. It takes about two hours, most of it waiting for machines. Record the results in the
table at the end (the phase review or the release notes).

Conventions:

- `you` is the host user (`services.sacabox.user`), with home `/home/you`; the guest home is the
  same path. Replace them with your own.
- Run the commands in bash (`bash` first if your login shell is another one). `$` lines run on the
  host as `you`; `sudo` is written out where root is needed.
- `sacabox sh NAME CMD...` runs `CMD` in the guest as the guest user (uid 1000) in its home; the
  guest commands below are wrapped in `sh -c '...'`.
- "Exit 1" etc. is the status printed by `echo $?` right after the command.
- Addresses: the bridge addresses below (`10.20.0.1` for `services.sacabox.network.name`, default
  `incusbr0`, and `10.20.1.1` for `network.restricted.name`, default `incusbr1`) are examples; use
  what `incus network get <bridge> ipv4.address` prints.
- Everything the run changes on the host is listed in section 10, which undoes it. Note the values
  it asks you to note as you go.

## 0. Setup

### 0.1 Test machines

Add a temporary machine directory, for example `machines/e2e/default.nix` in your private machines
repo (its name must not clash with a real machine):

```nix
# Temporary machines for ci/files-e2e.md in the sacabox repo; remove after the run.
{ lib, ... }:

let
  mk = type: os: policy: {
    inherit type os;
    resources = { cpu = 2; memory = "2GiB"; };
    network = { inherit policy; } // lib.optionalAttrs (policy == "internet") { nameservers = [ "9.9.9.9" ]; };
    files = { enable = true; quota = "2GiB"; };
  };
in
{
  services.sacabox.machines = {
    e2e-nixos-inet = mk "vm" "nixos" "internet";
    e2e-nixos-none = mk "vm" "nixos" "none";
    e2e-vm-inet = mk "vm" "generic" "internet";          # defaultImage (Debian, GNU tools)
    e2e-vm-none = mk "vm" "generic" "none";
    # an Alpine cloud image (BusyBox tools); pick a current one from `incus image list images: alpine`
    e2e-ct-inet = mk "container" "generic" "internet" // { image = "images:alpine/3.22/cloud"; };
    e2e-ct-none = mk "container" "generic" "none" // { image = "images:alpine/3.22/cloud"; };
    # readonly compartment
    e2e-ro = mk "container" "generic" "internet" // { files = { enable = true; access = "readonly"; quota = "1GiB"; }; };
    # SR-6: an open guest, without files
    e2e-open = { type = "container"; os = "generic"; network.policy = "open"; };
    # NFR-2: the reference machine (built-in agent template: 4 vCPUs, 8 GiB)
    e2e-perf = { template = "agent"; os = "nixos"; network.nameservers = [ "9.9.9.9" ]; files = { enable = true; quota = "4GiB"; }; };
  };
}
```

The quotas add up to 17 GiB on top of your own machines'; if the switch fails with "the quotas of
files-enabled machines add up to ... more than files.capacity", raise
`services.sacabox.files.capacity` for the run. Note its previous value (or that it was unset):
section 10 sets it back, since a raised capacity loosens the bound on the store's disk use.

Under `none` a NixOS guest has no network at all, so its in-guest rebuild may not complete. If
`sacabox provision e2e-nixos-none` fails for that reason, note it and check that `~/sacabox` exists
anyway (step 2.1): the files steps use only the Incus agent. If it never gets that far, record the
NixOS/`none` cell as "not provisionable" rather than as a files failure.

### 0.2 First switch

Enable the store on the host (`services.sacabox.files.enable = true;`) if it isn't yet, import the
machines above, and switch (`sudo nixos-rebuild switch` or your usual command). If you enabled the
store only for this run, note it: section 10 turns it off again.

| # | Command | Expected |
| --- | --- | --- |
| 0.2.1 | `systemctl is-active sacabox-files-secrets sacabox-garage sacabox-files.socket sacabox-files sacabox-files-mover` | five lines `active` |
| 0.2.2 | `sudo ls -l /var/lib/sacabox-files-secrets` | `admin-token`, `metrics-token`, `rpc-secret`, each `-r-------- root root`, 65 bytes |
| 0.2.3 | **Only on the first switch that enables the store, in a session started before it:** `sacabox files ls; echo $?` | `permission denied on /run/sacabox-files/control.sock: is you in group sacabox-files-users? (log in again ...)`, exit 1 |
| 0.2.4 | Same session: `sacabox ls; echo $?` | the machine list, then `files service unavailable`, exit 0 (FR-18) |
| 0.2.5 | Log out and in again. `id -nG \| tr ' ' '\n' \| grep -x sacabox-files-users` | `sacabox-files-users` |
| 0.2.6 | `sacabox files ls` | one line per e2e files machine, `active`, `0 B / 2.0 GiB` (`4.0 GiB` for e2e-perf, `1.0 GiB` for e2e-ro), access `readwrite` (`readonly` for e2e-ro), RUNNING `no` |

### 0.3 Test data

```sh
mkdir -p /home/you/e2e && cd /home/you/e2e
printf 'hello\n' > a.txt
mkdir -p tree/sub && printf one > tree/one.txt && printf two > tree/sub/two.txt
head -c 1G /dev/urandom > big.bin && sha256sum big.bin > big.sha256
```

## 1. Host side: sockets, directories, units

### 1.1 SR-24: state directories are private

```sh
sudo ls -ld /var/lib/sacabox-garage /var/lib/sacabox-garage/meta /var/lib/sacabox-garage/data \
  /var/lib/sacabox-files /var/lib/sacabox-files-secrets
sudo ls -l /var/lib/sacabox-files
ls /var/lib/sacabox-garage /var/lib/sacabox-files /var/lib/sacabox-files-secrets
```

Expected (use your `files.dataDir` if you changed it):

- `drwx------ sacabox-garage sacabox-garage` for `dataDir`, `meta` and `data`;
- `drwx------ sacabox-files sacabox-files` for `/var/lib/sacabox-files`;
- `drwx------ root root` for `/var/lib/sacabox-files-secrets`;
- `host-key.json` is `-rw------- sacabox-files sacabox-files`;
- the last command, as `you`, prints `Permission denied` for all three directories.

After the reboot in section 5, run the first command again: the modes are the same.

### 1.2 SR-7: Garage sockets refuse every other user

```sh
getent group sacabox-garage
sudo ls -ld /run/sacabox-garage && sudo ls -l /run/sacabox-garage
for u in you nobody; do
  for s in s3 admin; do
    sudo -u "$u" curl -sS -m 5 --unix-socket "/run/sacabox-garage/$s.sock" http://localhost/; echo " exit $?"
  done
done
# the one allowed client: works, but metrics and admin calls still need their tokens
sudo -u sacabox-files curl -sS -m 5 -o /dev/null -w '%{http_code}\n' --unix-socket /run/sacabox-garage/admin.sock http://localhost/metrics
sudo -u sacabox-files curl -sS -m 5 -o /dev/null -w '%{http_code}\n' --unix-socket /run/sacabox-garage/admin.sock http://localhost/v2/ListBuckets
```

Expected:

- `sacabox-garage:x:<gid>:sacabox-files` (no other member, `you` not listed);
- `/run/sacabox-garage` is `drwxr-x--- sacabox-garage sacabox-garage`, holding `admin.sock` and `s3.sock`;
- the four `curl` calls as `you` and `nobody` fail with `Couldn't connect to server` /
  `Permission denied`, `exit 7`;
- as `sacabox-files`, both calls answer `401` or `403` (connection allowed, token required).

RPC is on TCP and protected by the secret:

```sh
sudo ss -ltnp | grep -E ':(3911|9480)\b'
```

Expected: exactly two listeners, `127.0.0.1:3911` (garage) and `127.0.0.1:9480` (systemd), nothing
on `0.0.0.0`, `[::]` or another address.

### 1.3 SR-8: control and mover sockets

```sh
sudo -u nobody curl -sS -m 5 --unix-socket /run/sacabox-files/control.sock http://x/v1/compartments; echo " exit $?"
curl -sS -m 5 --unix-socket /run/sacabox-files-mover/mover.sock http://x/; echo " exit $?"
journalctl -u sacabox-files -u sacabox-files-mover --since -5min | grep denied
```

Expected: both fail with `Permission denied`, `exit 7` (the directories gate them; nothing reaches
the daemons, so no `denied` line is required).

### 1.4 SR-17: sandbox scores

SR-17 covers the three long-running units; `sacabox-files-secrets` (a root oneshot that only
generates the secrets) is not scored.

```sh
for u in sacabox-files sacabox-files-mover sacabox-garage; do
  echo "== $u"; systemd-analyze security "$u.service" --no-pager | grep -E '✗|Overall exposure'
done
```

Pass rule, for each unit: the overall line rates it `OK`, `SAFE` or `PERFECT` (systemd's bands:
exposure below 1.0 is `SAFE`, 1.0 to 4.9 `OK`, 5.0 and up `MEDIUM` or worse), **and** every `✗`
line is one of the expected ones below. A `✗` line not listed is a finding, whatever the score: a
single dropped directive barely moves the number. An expected line that is missing is fine
(stricter). Record the three numbers.

Expected `✗` lines (systemd 262; other versions may word or split checks differently, so compare
by directive and note any difference):

| Unit | Expected `✗` lines | Why they are acceptable |
| --- | --- | --- |
| all three | `SystemCallFilter=~@resources`, `SystemCallFilter=~@privileged` | both are inside `@system-service`, the filter SR-17 sets |
| all three | `RemoveIPC=`, `RootDirectory=/RootImage=`, `ProtectProc=`, `ProcSubset=`, `PrivateUsers=`, `DeviceAllow=` (`char-rtc:r`, from `PrivateDevices`) | not required by SR-17 |
| all three | `RestrictAddressFamilies=~AF_UNIX` | every unit talks over Unix sockets |
| all three | `IPAddressDeny=` ("allow list with only localhost entries") | `IPAddressDeny=any` with `IPAddressAllow=localhost`, as SR-17 sets |
| `sacabox-files` | `PrivateNetwork=` | it serves the UI socket inherited from `sacabox-files.socket`; IP is limited by `IPAddressDeny` and it cannot create TCP sockets (`AF_UNIX` only) |
| `sacabox-files-mover` | `SupplementaryGroups=` | `incus-admin`, inside its unit only |
| `sacabox-files-mover` | `UMask=` | `0007`, so the per-machine lock files it creates in `/run/sacabox` stay usable by your `sacabox` |
| `sacabox-garage` | `PrivateNetwork=`, `RestrictAddressFamilies=~AF_(INET\|INET6)` | RPC on `127.0.0.1:<rpcPort>`, limited to localhost by `IPAddressDeny` |

In particular these must **not** show `✗`: for every unit `User=/DynamicUser=`, `NoNewPrivileges=`,
every `CapabilityBoundingSet=~...` and `AmbientCapabilities=`, `ProtectSystem=`, `ProtectHome=`,
`PrivateTmp=`, `PrivateDevices=`, `ProtectKernelTunables=`, `ProtectKernelModules=`,
`ProtectKernelLogs=`, `ProtectControlGroups=`, every `RestrictNamespaces=~...`, `LockPersonality=`,
`MemoryDenyWriteExecute=`, the other `SystemCallFilter=~...` lines; for `sacabox-files`
`RestrictAddressFamilies=~AF_(INET|INET6)`; for the mover `PrivateNetwork=` and
`RestrictAddressFamilies=~AF_(INET|INET6)`. Reference scores (systemd 262, offline analysis of the
units generated for `ci/files-test-host.nix`): files 1.3 `OK`, mover 0.8 `SAFE`, garage 1.5 `OK`.

Two expected lines look the same whether the setting is right or has regressed, so check their
values directly (the expected output is shown after each command):

```sh
for u in sacabox-files sacabox-files-mover sacabox-garage; do
  echo "== $u"; systemctl show -p IPAddressDeny -p IPAddressAllow -p RestrictAddressFamilies "$u.service"
done
```

- every unit: `IPAddressDeny=0.0.0.0/0 ::/0` and `IPAddressAllow=` listing only loopback
  (`127.0.0.0/8 ::1/128`); an empty `IPAddressDeny` or any other allowed range is a finding;
- `sacabox-files` and `sacabox-files-mover`: `RestrictAddressFamilies=AF_UNIX`;
- `sacabox-garage`: `RestrictAddressFamilies=AF_UNIX AF_INET` (no `AF_INET6`).

## 2. Guest matrix: provisioning, push and collect

Run 2.1 to 2.8 for each of the six machines `e2e-nixos-inet`, `e2e-nixos-none`, `e2e-vm-inet`,
`e2e-vm-none`, `e2e-ct-inet`, `e2e-ct-none` (NixOS VM, generic VM and BusyBox container, each under
`internet` and `none`). Set `M` first:

```sh
M=e2e-vm-inet
```

### 2.1 FR-5: inbox and outbox are created

```sh
sacabox sh $M true            # creates and provisions it on first use
sacabox sh $M sh -c 'stat -c "%a %u %n" ~/sacabox ~/sacabox/inbox ~/sacabox/outbox ~/sacabox/.staging'
sacabox provision $M --no-rebuild && sacabox sh $M sh -c 'stat -c "%a %u %n" ~/sacabox ~/sacabox/inbox'
```

Expected: four lines `700 1000 /home/you/sacabox...`; the second provision succeeds and changes
nothing (same output).

### 2.2 FR-6: push a key and a prefix

```sh
sacabox cp /home/you/e2e/a.txt $M:in/
sacabox cp -r /home/you/e2e/tree $M:docs/
sacabox files push $M in/a.txt; echo "exit $?"
sacabox files push $M docs/; echo "exit $?"
sacabox sh $M sh -c 'cd ~/sacabox/inbox && find . -type f | sort && cat a.txt && stat -c "%a %u %n" a.txt sub sub/two.txt && ls -A ~/sacabox/.staging'
```

Expected: `pushed inbox/a.txt`, then `pushed inbox/one.txt` and `pushed inbox/sub/two.txt`, exit 0
each; in the guest `./a.txt`, `./one.txt`, `./sub/two.txt`, `hello`, then `600 1000 a.txt`,
`700 1000 sub`, `600 1000 sub/two.txt`; `.staging` is empty.

### 2.3 FR-6: a directory in the way, and a symlinked inbox (D-42)

```sh
sacabox sh $M sh -c 'rm ~/sacabox/inbox/a.txt && mkdir ~/sacabox/inbox/a.txt && touch ~/sacabox/inbox/a.txt/keep'
sacabox files push $M in/a.txt; echo "exit $?"
sacabox sh $M sh -c 'ls -A ~/sacabox/inbox/a.txt'
# the whole inbox replaced by a symlink to a directory the guest user can't write
sacabox sh $M sh -c 'rm -rf ~/sacabox/inbox && ln -s /etc ~/sacabox/inbox'
sacabox files push $M in/a.txt; echo "exit $?"
sacabox sh $M ls -l /etc/a.txt
# restore
sacabox sh $M sh -c 'rm ~/sacabox/inbox' && sacabox provision $M --no-rebuild
```

Expected: the first push prints `sacabox: inbox/a.txt: a symlink or an entry of another type is in
the way in the inbox`, exit 1, and `keep` is still the only entry of the directory; the second push
also reports `inbox/a.txt` as failed, exit 1, and `/etc/a.txt` does not exist (`No such file or
directory`).

### 2.4 FR-7: collect, with a symlink in the outbox (D-42)

```sh
sacabox sh $M sh -c 'mkdir -p ~/sacabox/outbox/report && printf result > ~/w.tmp && mv ~/w.tmp ~/sacabox/outbox/report/x.txt && ln -s /etc/shadow ~/sacabox/outbox/evil'
sacabox files collect $M; echo "exit $?"
sacabox files ls -r $M:collected/
sacabox sh $M sh -c 'cd ~/sacabox/outbox && find . | sort'
```

Expected: `stored collected/<UTC stamp>/report/x.txt` and, on stderr, `skipped symlink: evil`;
exit 1 (something was skipped); the listing holds only `.../report/x.txt` (6 bytes); the outbox
still holds `.`, `./evil` and `./report` (the stored file is gone, the directory and the symlink stay).

```sh
sacabox sh $M sh -c 'rm ~/sacabox/outbox/evil && printf again > ~/sacabox/outbox/y.txt'
sacabox files collect $M --keep; echo "exit $?"
sacabox files collect $M; echo "exit $?"
sacabox files collect $M; echo "exit $?"
```

Expected: the first two each print `stored collected/<new stamp>/y.txt`, exit 0, with two different
stamps; after `--keep` the file was still in the outbox; the third prints `<M>: the outbox is
empty`, exit 0.

### 2.5 Round trip of the content

```sh
s=$(sacabox files ls -r $M:collected/ | awk '/report\/x.txt$/ {print $3; exit}')
sacabox cp $M:$s /home/you/e2e/back-$M.txt && cat /home/you/e2e/back-$M.txt; echo
```

Expected: `result`.

### 2.6 Machine stopped

```sh
sacabox stop $M
sacabox files push $M in/a.txt; echo "exit $?"
sacabox files collect $M; echo "exit $?"
sacabox ls
```

Expected: both print `<M> is not running; start it with \`sacabox sh <M>\``, exit 1; `sacabox ls`
ends with the `files (used / quota):` block listing `<M>` with its usage.

### 2.7 Audit log (FR-16)

```sh
journalctl -u sacabox-files --since -15min | grep -F "$M:" | grep -E 'action=(push|collect)'
```

Expected: one `msg=audit` line per push and collect above, with `interface=cli`,
`caller="uid=<your uid>"`, `source`/`destination` naming `<M>`, the keys, bytes and `result`, and for the first collect the skipped `evil`; no file content, token or
key.

### 2.8 Record

Mark the machine's cell in the results table: pass, or what failed (verbatim output).

### 2.9 Readonly machine (FR-3)

```sh
sacabox sh e2e-ro sh -c 'ls -A ~/sacabox'
sacabox cp /home/you/e2e/a.txt e2e-ro:in/ && sacabox files push e2e-ro in/a.txt; echo "exit $?"
sacabox files collect e2e-ro; echo "exit $?"
```

Expected: only `.staging` and `inbox`; the push prints `pushed inbox/a.txt`, exit 0; collect prints
`collect not allowed: e2e-ro is readonly`, exit 1.

## 3. SR-6: nothing reachable from a guest

The UI port (9480) and `rpcPort` (3911) are probed on the host's address on each bridge: from the
`open` guest on the default bridge, and from an `internet` guest on the restricted bridge. Each
probe also connects to a port that must be open (a positive control), so a probe that cannot run
is never mistaken for a closed port. The probe runs in the guest with bash and coreutils'
`timeout` (`e2e-open` is a Debian container, `e2e-vm-inet` a Debian VM):

```sh
probe='h=$1; shift
for p in "$@"; do
  err=$(timeout 3 bash -c "exec 3<>/dev/tcp/$h/$p" 2>&1); rc=$?
  case "$rc:$err" in
    0:*) echo "$h:$p OPEN" ;;
    124:*) echo "$h:$p closed-or-filtered (no answer within 3 s)" ;;
    1:*"Connection refused"*|1:*"No route to host"*) echo "$h:$p closed-or-filtered (${err##*: })" ;;
    *) echo "$h:$p PROBE FAILED (exit $rc): $err" ;;
  esac
done'
H=$(incus network get incusbr0 ipv4.address | cut -d/ -f1); echo "$H"     # e.g. 10.20.0.1
R=$(incus network get incusbr1 ipv4.address | cut -d/ -f1); echo "$R"     # e.g. 10.20.1.1
sacabox sh e2e-open bash -c "$probe" probe "$H" 53 9480 3911
sacabox sh e2e-vm-inet bash -c "$probe" probe 9.9.9.9 53
sacabox sh e2e-vm-inet bash -c "$probe" probe "$R" 53 9480 3911
incus config show e2e-open --expanded | grep -c 'type: proxy'
incus config show e2e-vm-inet --expanded | grep -c 'type: proxy'
```

(Use your bridge names if you changed `services.sacabox.network.name` or `network.restricted.name`.)

Expected, one line per port:

- from `e2e-open`: `<H>:53 OPEN` (positive control: the bridge's DNS server, which `open` machines
  may use), then `<H>:9480` and `<H>:3911` `closed-or-filtered` (normally `Connection refused`:
  both listen on 127.0.0.1 only);
- from `e2e-vm-inet`: `9.9.9.9:53 OPEN` (positive control: its `nameservers` entry, which its ACL
  allows on port 53), then `<R>:53`, `<R>:9480` and `<R>:3911` `closed-or-filtered` (normally no
  answer within 3 s: the host drops everything from the restricted bridge except DHCP);
- `0` proxy devices for both machines.

The check fails if any of 9480 or 3911 prints `OPEN`. It is **not valid** (fix the probe and run it
again, don't record a pass) if a positive control is not `OPEN`, a line says `PROBE FAILED`, or a
port prints no line at all (the guest lacks bash or `timeout`, the address is wrong, ...).

Whether the store changes the host's nftables at all is compared when it is turned off, in section
10 (step 3).

## 4. NFR-2: 1 GiB push and collect

Record the host (CPU model and cores, `lsblk -d -o NAME,MODEL,ROTA` of the disk holding
`dataDir`, RAM) and the machine (`e2e-perf`: agent template, 4 vCPUs, 8 GiB). Reference: an x86_64
host with an NVMe SSD and at least 4 idle cores.

```sh
sudo systemctl restart sacabox-files sacabox-files-mover   # so the peak RSS below covers this test only (ends UI sessions)
sacabox sh e2e-perf true
sacabox cp /home/you/e2e/big.bin e2e-perf:in/
# in a second terminal, during each transfer:
#   watch -n1 'systemctl status sacabox-files sacabox-files-mover --no-pager | grep -E "●|Memory"'
time sacabox files push e2e-perf in/big.bin
sacabox sh e2e-perf sh -c 'sha256sum ~/sacabox/inbox/big.bin'
sacabox sh e2e-perf sh -c 'mv ~/sacabox/inbox/big.bin ~/sacabox/outbox/big.bin'
time sacabox files collect e2e-perf
for u in sacabox-files sacabox-files-mover; do
  printf '%s ' "$u"; sudo grep VmHWM "/proc/$(systemctl show -p MainPID --value $u)/status"
done
```

Expected:

- each `time` shows `real` under 2 minutes;
- the guest's sha256 equals `/home/you/e2e/big.sha256`;
- `VmHWM` (peak resident memory since the restart) below 262144 kB for both units;
- the `Memory:` figure of `systemctl status` stays below 256M; it also counts page cache, so if it
  goes over while `VmHWM` stays below, record both and note it.

Download it back and compare: `sacabox cp e2e-perf:collected/<stamp>/big.bin /home/you/e2e/big2.bin && sha256sum /home/you/e2e/big2.bin`
matches `big.sha256`. Then `sacabox files rm -r e2e-perf:collected/` and `sacabox files rm e2e-perf:in/big.bin`.

## 5. NFR-6: host reboot

Before: `sacabox files ls e2e-vm-inet 2>&1 | head -3` and note the usage line. Reboot the host
(`sudo systemctl reboot`), log in, and touch nothing else before:

```sh
systemctl is-active sacabox-files-secrets sacabox-garage sacabox-files.socket sacabox-files sacabox-files-mover
journalctl -b -u sacabox-garage -u sacabox-files -o short-precise | grep -E 'Started|sacabox-files ready'
sacabox files ls e2e-vm-inet 2>&1 | head -3
sacabox ls
```

Expected: five `active`; the `sacabox-files ready` line (with its `startup=` duration) comes less
than 30 s after `Started sacabox file store (Garage...)`; the same usage line as before; `sacabox ls`
ends with the `files (used / quota):` block. Repeat the `ls -ld` of 1.1 (unchanged modes).

## 6. Full disk: upload and collect (FR-4)

Put `dataDir` on a small filesystem for this step. As root:

```sh
sudo truncate -s 600M /var/lib/sacabox-e2e-small.img
sudo mkfs.ext4 -q /var/lib/sacabox-e2e-small.img
sudo mkdir -p /srv/sacabox-e2e && sudo mount -o loop /var/lib/sacabox-e2e-small.img /srv/sacabox-e2e
```

Set `services.sacabox.files.dataDir = "/srv/sacabox-e2e/garage";` and switch. This starts an empty
store on the small filesystem (your real data stays in the old `dataDir`).

```sh
journalctl -u sacabox-files -b | grep 'files.capacity exceeds'
head -c 700M /dev/urandom > /home/you/e2e/700m.bin
sacabox cp /home/you/e2e/a.txt e2e-vm-inet:in/ ; echo "exit $?"
sacabox cp /home/you/e2e/700m.bin e2e-vm-inet:in/ ; echo "exit $?"
sacabox files ls e2e-vm-inet:in/
sacabox files ls 2>&1 | grep e2e-vm-inet
```

Expected: the capacity warning is logged; the small upload succeeds; the 700 MiB one fails with
`file store error: <code>` (or `quota_exceeded ... (store limit)`), exit 1; only `in/a.txt` is
listed and the usage is the same as before the failed upload (a few bytes).

Collect against the full disk:

```sh
df -h /srv/sacabox-e2e
sacabox sh e2e-vm-inet sh -c 'head -c 300M /dev/urandom > ~/sacabox/outbox/a1 && head -c 300M /dev/urandom > ~/sacabox/outbox/a2'
sacabox files collect e2e-vm-inet; echo "exit $?"
sacabox sh e2e-vm-inet sh -c 'ls ~/sacabox/outbox'
sacabox files ls -r e2e-vm-inet:collected/
systemctl is-active sacabox-garage sacabox-files
```

Expected (adjust the sizes to the free space `df` shows, so that one file fits and two don't): the
collect stores one of the two files, prints `truncated: store_error (the rest stays in the
outbox)`, exit 1; the other file is still in the outbox, the stored one is gone from it, and the
listing holds only the stored one, complete (300 MiB); both services stay `active` (if Garage
itself stops or its metadata breaks, record it verbatim). Restore:

```sh
sacabox files purge e2e-vm-inet --yes
sacabox sh e2e-vm-inet sh -c 'rm -f ~/sacabox/outbox/a1 ~/sacabox/outbox/a2'
```

Remove the `dataDir` line, switch, then `sudo umount /srv/sacabox-e2e && sudo rm /var/lib/sacabox-e2e-small.img && sudo rmdir /srv/sacabox-e2e`.
`sacabox files ls` shows the compartments of before (usage as in section 5).

## 7. Beside a host Garage

Run your own Garage with the NixOS module on its default ports next to sacabox's. Add to the host
configuration (generate the secret with `openssl rand -hex 32` into a root-only file):

```nix
services.garage = {
  enable = true;
  package = pkgs.garage_2;
  environmentFile = "/root/garage-e2e.env";   # GARAGE_RPC_SECRET=<64 hex chars>
  settings = {
    replication_factor = 1;
    rpc_bind_addr = "127.0.0.1:3901";
    s3_api = { s3_region = "garage"; api_bind_addr = "127.0.0.1:3900"; };
  };
};
```

Switch, then:

```sh
systemctl is-active garage sacabox-garage sacabox-files
sudo ss -ltnp | grep -E ':(3900|3901|3911|9480)\b'
sudo sh -c 'set -a; . /root/garage-e2e.env; garage status; garage bucket list' 2>&1 | head -12
sacabox files ls && sacabox cp /home/you/e2e/a.txt e2e-vm-inet:beside.txt && sacabox files ls e2e-vm-inet:
sudo systemctl restart garage && sacabox files ls e2e-vm-inet:
sudo systemctl restart sacabox-garage && sleep 5 && sacabox files ls e2e-vm-inet:
```

Expected: all `active`; the host Garage on `127.0.0.1:3900` and `:3901`, sacabox's on `:3911` (and
its S3/admin on Unix sockets only); `garage status` (the host Garage's CLI with its
`/etc/garage.toml`) shows its own single node and `garage bucket list` no `ws-*` bucket; the sacabox
commands work and list `beside.txt`; restarting either Garage leaves the other's service working.
Remove `services.garage` and `/root/garage-e2e.env`, switch, `sacabox files rm e2e-vm-inet:beside.txt`.

## 8. Web UI

### 8.1 D-42 browser smoke check (Firefox and Chromium)

Note your current default browser first (`xdg-settings get default-web-browser`): section 10 sets
it back. Do this once with each browser as the default (`xdg-settings set default-web-browser
firefox.desktop`, then `chromium-browser.desktop` or your Chromium's desktop file):

| # | Action | Expected |
| --- | --- | --- |
| 8.1.1 | `sacabox files` | the browser opens on `http://127.0.0.1:9480/`, heading **Compartments**, every compartment with state, usage / quota, access and running state; the command returns within a second of the page loading |
| 8.1.2 | `ls $XDG_RUNTIME_DIR/sacabox-files-login-*` | `No such file or directory` (the launcher page was deleted) |
| 8.1.3 | Reload the address bar's `/login?code=...` URL from the history | **Login link expired** |
| 8.1.4 | Open `e2e-vm-inet`, Upload: choose `/home/you/e2e/a.txt` and `tree/one.txt`, folder `ui/`, **Upload** | both listed as uploaded; `sacabox files ls e2e-vm-inet:ui/` shows `a.txt` and `one.txt` |
| 8.1.5 | Upload `a.txt` into `ui/` again without **Replace existing** | `a.txt` fails with "exists" |
| 8.1.6 | Click `ui/` then `a.txt` | the browser downloads `a.txt` (never displays it); `sha256sum` equals the original |
| 8.1.7 | Select `a.txt`, destination `e2e-ct-inet`, folder `in/`, **Send** (machine running) | result page lists the copy and the push; `sacabox sh e2e-ct-inet cat sacabox/inbox/a.txt` prints `hello` |
| 8.1.8 | Collect on `e2e-vm-inet` (put a file in its outbox first) | result page lists the stored key; same as the CLI |
| 8.1.9 | **Log out**, then open `http://127.0.0.1:9480/` | the "not logged in" page telling you to run `sacabox files`, no data |

Clean up: `sacabox files rm -r e2e-vm-inet:ui/`.

### 8.2 SR-22: the login code never shows in argv or environment

In a second terminal, start this watcher (it waits for the launcher page, reads the code from it
into a root-only file, then scans every process for 20 s):

```sh
sudo bash -c '
  dir=/run/user/$(id -u you)
  until f=$(ls "$dir"/sacabox-files-login-*.html 2>/dev/null | head -1) && [ -n "$f" ]; do sleep 0.02; done
  pat=$(mktemp); grep -o "code=[0-9a-f]*" "$f" | head -1 | cut -d= -f2 > "$pat"
  echo "code length: $(tr -d "\n" < "$pat" | wc -c)"
  end=$((SECONDS + 20))
  while [ $SECONDS -lt $end ]; do
    grep -l -a -F -f "$pat" /proc/[0-9]*/cmdline /proc/[0-9]*/environ 2>/dev/null
    sleep 0.05
  done
  rm -f "$pat"; echo done'
```

Then, in the first terminal: `sacabox files`.

Expected: `code length: 64`, then `done` with no `/proc/...` path printed in between (the code is
passed in a file, never in a command line or environment). Repeat with the other browser. Also
check `stat -c '%a %U' $XDG_RUNTIME_DIR` prints `700 you`.

### 8.3 NFR-4: keyboard walk-through, without JavaScript

In Firefox set `javascript.enabled` to `false` in `about:config` (restore it afterwards), log in
with `sacabox files`, and use only the keyboard (Tab, Shift+Tab, Enter, Space, arrow keys):

| # | Page | Expected |
| --- | --- | --- |
| 8.3.1 | Overview | every compartment link is reachable with Tab, the focused element has a clearly visible outline, Enter opens it |
| 8.3.2 | Browse (`e2e-vm-inet`, a folder with a few objects) | checkboxes toggle with Space, folder links and the "next" link open with Enter, the focus order follows the page |
| 8.3.3 | Upload | the file chooser opens with Enter/Space on **Files**, the folder field and **Replace existing** are reachable, **Upload** submits |
| 8.3.4 | Transfer: **Copy**, **Send**, **Push to ...'s inbox**, **Delete** with a selection | each button is reachable and works; **Destination machine** is operable with the arrow keys; **Move** and **Replace existing** toggle with Space |
| 8.3.5 | Collect: **Collect** and **Collect and keep** | both reachable and working |
| 8.3.6 | Purge (on an empty test compartment, e.g. `e2e-ct-none`) | the name field and **Purge** are reachable; a wrong name is refused, the right one purges |
| 8.3.7 | Switch the desktop or browser to dark mode and back | text and focus outlines stay readable in both (the contrast ratios themselves are checked by `TestContrast` in CI) |

### 8.4 SR-25: port held by another user (optional)

```sh
sudo systemctl stop sacabox-files.socket sacabox-files
py=$(nix-shell -p python3 --run 'command -v python3')
sudo -b -u nobody "$py" -m http.server 9480 --bind 127.0.0.1 --directory /var/empty
sleep 2; sacabox files; echo "exit $?"; ls $XDG_RUNTIME_DIR/sacabox-files-login-* 2>&1
sudo pkill -u nobody -f 'http.server 9480'; sudo systemctl start sacabox-files.socket sacabox-files
```

Expected: `port 9480 is held by another user (uid <nobody's uid>): not opening the login page`,
exit 1, no launcher page and no code printed.

## 9. Services down (NFR-3, FR-18)

```sh
sudo systemctl stop sacabox-files.socket sacabox-files
sacabox ls; echo "exit $?"
sacabox sh e2e-vm-inet true; echo "exit $?"
sacabox files ls; echo "exit $?"
sudo systemctl start sacabox-files.socket sacabox-files
sudo systemctl stop sacabox-garage
sacabox files ls e2e-vm-inet:; echo "exit $?"
sudo systemctl start sacabox-garage
```

Expected: `sacabox ls` prints the machines and `files service unavailable`, exit 0; `sacabox sh`
works, exit 0; `sacabox files ls` prints `sacabox-files is not running (systemctl status
sacabox-files)`, exit 1; with Garage stopped, `file store unavailable (systemctl status
sacabox-garage)`, exit 1.

## 10. Cleanup

Undo everything the run changed (sections 6 and 7 already restored their own changes):

1. Remove the machines:

   ```sh
   for m in e2e-nixos-inet e2e-nixos-none e2e-vm-inet e2e-vm-none e2e-ct-inet e2e-ct-none e2e-ro e2e-open e2e-perf; do sacabox rm $m; done
   ```

2. In the host configuration, remove the import of `machines/e2e` (and the directory), set
   `services.sacabox.files.capacity` back to the value noted in 0.1 if you raised it (or remove the
   line if it was unset), and switch. Then purge the orphaned compartments (`sacabox files ls` lists
   them as `orphaned`): `sacabox files purge e2e-vm-inet` (type the name) and so on; afterwards
   `sacabox files ls` no longer lists them.

3. If you enabled the store only for this run (0.2), turn it off and check that this leaves the
   host's nftables as they were (SR-6: the store adds no network rule). The dumps go to a private
   directory, since they describe the host's firewall:

   ```sh
   d=$(mktemp -d)                                  # mode 0700, owned by you
   sudo nft -s list ruleset > "$d/nft-on.txt"      # -s: no counters, which change on their own
   # now set services.sacabox.files.enable = false (or remove the line) and switch
   sudo nft -s list ruleset > "$d/nft-off.txt"
   diff "$d/nft-on.txt" "$d/nft-off.txt"; echo "exit $?"
   rm -r "$d"
   ```

   Expected: no diff output, exit 0. If you keep the store enabled, record the comparison as not
   run (or disable the store for one switch to run it, then enable it again).

4. Set the default browser back to the one noted in 8.1
   (`xdg-settings set default-web-browser <noted .desktop file>`), and make sure Firefox's
   `javascript.enabled` is `true` again (8.3).

5. `rm -r /home/you/e2e`.

## Results

| Check | Result | Notes (host, versions, numbers, verbatim failures) |
| --- | --- | --- |
| 0.2 first switch, FR-18 before re-login | | |
| 1.1 SR-24 `ls -ld` | | |
| 1.2 SR-7 Garage sockets, RPC on loopback | | |
| 1.3 SR-8 control and mover sockets | | |
| 1.4 SR-17 `systemd-analyze security` (files / mover / garage) | | |
| 2 NixOS VM, internet | | |
| 2 NixOS VM, none | | |
| 2 generic VM, internet | | |
| 2 generic VM, none | | |
| 2 container (BusyBox), internet | | |
| 2 container (BusyBox), none | | |
| 2.9 readonly | | |
| 3 SR-6 open guest (default bridge), internet guest (restricted bridge) | | |
| 10 nftables with the store on and off | | |
| 4 NFR-2 push time / collect time / VmHWM files / VmHWM mover | | |
| 5 NFR-6 reboot, startup time | | |
| 6 full disk, upload and collect | | |
| 7 beside a host Garage | | |
| 8.1 browser smoke, Firefox | | |
| 8.1 browser smoke, Chromium | | |
| 8.2 SR-22 `/proc` scan | | |
| 8.3 NFR-4 keyboard walk-through, no JavaScript | | |
| 8.4 SR-25 port held (optional) | | |
| 9 services down | | |
