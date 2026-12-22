# Checks of the file store's NixOS config, run by ./ci/check.sh files-eval. Evaluates to a list
# of failure descriptions: empty means every check passed.
{ nixpkgs ? <nixpkgs> }:

let
  lib = import (nixpkgs + "/lib");
  evalHost = extra: import (nixpkgs + "/nixos/lib/eval-config.nix") {
    system = "x86_64-linux";
    modules = [ ../default.nix ./files-test-host.nix extra ];
  };
  host = evalHost { };
  cfg = host.config;
  svc = n: cfg.systemd.services.${n}.serviceConfig;
  failed = c: map (a: a.message) (lib.filter (a: !a.assertion) c.config.assertions);
  # import from derivation (--read-write-mode); store paths in it are irrelevant to the checks
  readJSON = f: builtins.fromJSON (builtins.unsafeDiscardStringContext (builtins.readFile f));
  manifest = readJSON cfg.environment.etc."sacabox/machines.json".source;
  garageToml = builtins.fromTOML (builtins.unsafeDiscardStringContext (builtins.readFile (lib.head (lib.filter (lib.hasSuffix "sacabox-garage.toml")
    (lib.splitString " " (svc "sacabox-garage").ExecStart)))));

  # the same machines without the feature: spec hashes must not move
  without = evalHost { services.sacabox.files.enable = lib.mkForce false;
    services.sacabox.machines.dev.files.enable = lib.mkForce false;
    services.sacabox.machines.agent.files.enable = lib.mkForce false; };
  manifestWithout = readJSON without.config.environment.etc."sacabox/machines.json".source;

  check = name: ok: lib.optional (!ok) name;
  mustFail = name: extra: pattern:
    let msgs = failed (evalHost extra); in
    check "${name}: expected an assertion matching '${pattern}', got ${builtins.toJSON msgs}"
      (lib.any (m: builtins.match ".*${pattern}.*" m != null) msgs);

  sandbox = [ "NoNewPrivileges" "ProtectSystem" "ProtectHome" "PrivateTmp" "PrivateDevices" "ProtectKernelTunables"
    "ProtectKernelModules" "ProtectKernelLogs" "ProtectControlGroups" "RestrictNamespaces" "LockPersonality"
    "MemoryDenyWriteExecute" "SystemCallFilter" "IPAddressDeny" "IPAddressAllow" "RestrictAddressFamilies" ];
  hardened = n: let c = svc n; in
    lib.all (k: c ? ${k}) sandbox && c.CapabilityBoundingSet == "" && c.ProtectSystem == "strict"
    && c.IPAddressDeny == "any" && c.IPAddressAllow == "localhost" && c.SystemCallFilter == [ "@system-service" ];
  secretRe = "[0-9a-f]{64}";
in
lib.concatLists [
  (check "no failed assertions on the test host: ${builtins.toJSON (failed host)}" (failed host == [ ]))
  # F-233: the pinned Go raises no warning, an older one does
  (check "no Go warning with the CI Go: ${builtins.toJSON cfg.warnings}" (!lib.any (lib.hasInfix "update nixpkgs") cfg.warnings))
  (check "Go older than the CI one warns" (lib.any (lib.hasInfix "built with Go 1.26.0")
    (evalHost { nixpkgs.overlays = [ (_: prev: { go = prev.go // { version = "1.26.0"; }; }) ]; }).config.warnings))

  # FR-1 / SR-21: off by default, no units then
  (check "files disabled: manifest files.enable is false" (manifestWithout.files == { enable = false; }))
  (check "files disabled: no units" (!(without.config.systemd.services ? sacabox-garage)
    && !(without.config.systemd.services ? sacabox-files) && !(without.config.systemd.services ? sacabox-files-secrets)
    && !(without.config.systemd.services ? sacabox-files-mover) && !(without.config.users.users ? sacabox-files-mover)))
  (check "templates default to files off" (lib.all (t: !(manifest.templates.${t} ? files)) [ "dev" "agent" "ops" ]))

  # spec hash: a machine without files keeps a byte-identical spec
  (check "ops spec unchanged by the feature" (manifest.machines.ops == manifestWithout.machines.ops))
  (check "spec.files only when enabled" (!(manifest.machines.ops ? files)
    && manifest.machines.dev.files == { access = "readwrite"; } && manifest.machines.agent.files == { access = "readonly"; }))

  # manifest block
  (check "manifest files block" (manifest.files.enable && manifest.files.filesUser == "sacabox-files"
    && manifest.files.moverUser == "sacabox-files-mover"
    && manifest.files.controlSocket == "/run/sacabox-files/control.sock"
    && manifest.files.moverSocket == "/run/sacabox-files-mover/mover.sock"
    && manifest.files.dataDir == "/var/lib/sacabox-garage"
    && manifest.files.garage.s3Socket == "/run/sacabox-garage/s3.sock"
    && manifest.files.ui == { address = "127.0.0.1"; port = 9480; }
    && manifest.files.maxEntries == 10000 && manifest.files.maxObjects == 100000
    && manifest.files.capacityBytes == 107374182400
    && manifest.files.compartments == {
      dev = { access = "readwrite"; quotaBytes = 10737418240; };
      agent = { access = "readonly"; quotaBytes = 2147483648; };
    }))
  (check "no secret in the manifest" (builtins.match ".*${secretRe}.*" (builtins.toJSON manifest) == null))

  # SR-6 / SR-7: Garage config
  (check "garage APIs on unix sockets, RPC on loopback" (garageToml.s3_api.api_bind_addr == "/run/sacabox-garage/s3.sock"
    && garageToml.admin.api_bind_addr == "/run/sacabox-garage/admin.sock"
    && garageToml.rpc_bind_addr == "127.0.0.1:3911"))
  (check "garage secrets from credentials, metrics need a token" (garageToml.admin.metrics_require_token
    && garageToml.rpc_secret_file == "/run/credentials/sacabox-garage.service/rpc-secret"
    && garageToml.admin.admin_token_file == "/run/credentials/sacabox-garage.service/admin-token"
    && !(garageToml ? rpc_secret) && !(garageToml.admin ? admin_token)))
  (check "no s3_web or k2v_api" (!(garageToml ? s3_web) && !(garageToml ? k2v_api)))
  (check "garage single node, lmdb" (garageToml.replication_factor == 1 && garageToml.db_engine == "lmdb"
    && garageToml.data_dir == "/var/lib/sacabox-garage/data" && garageToml.metadata_dir == "/var/lib/sacabox-garage/meta"))

  # SR-7 / SR-8 / SR-24: users, groups, directories
  (check "sacabox-files-users has only the host user" (cfg.users.groups.sacabox-files-users.members == [ "you" ]))
  (check "sacabox-files is in sacabox-garage, not incus-admin" (cfg.users.users.sacabox-files.extraGroups == [ "sacabox-garage" ]
    && !(lib.elem "sacabox-files" (cfg.users.groups.incus-admin.members or [ ]))))
  (check "only sacabox-files joins sacabox-garage" (lib.filter (u: lib.elem "sacabox-garage" cfg.users.users.${u}.extraGroups)
    (lib.attrNames cfg.users.users) == [ "sacabox-files" ]))
  # SR-8: the mover's socket directory admits only sacabox-files (its group, no other member)
  (check "sacabox-files group has no extra member" ((cfg.users.groups.sacabox-files.members or [ ]) == [ ]
    && lib.filter (u: lib.elem "sacabox-files" cfg.users.users.${u}.extraGroups) (lib.attrNames cfg.users.users) == [ ]))
  (check "mover user: own group, no group membership" (cfg.users.users.sacabox-files-mover.group == "sacabox-files-mover"
    && cfg.users.users.sacabox-files-mover.extraGroups == [ ] && cfg.users.users.sacabox-files-mover.isSystemUser
    && !(lib.elem "sacabox-files-mover" (cfg.users.groups.incus-admin.members or [ ]))
    && !(lib.elem "sacabox-files-mover" cfg.users.groups.sacabox-files-users.members)))
  (check "tmpfiles rules" (lib.all (r: lib.elem r cfg.systemd.tmpfiles.rules) [
    "d /run/sacabox-files 0750 sacabox-files sacabox-files-users -"
    "d /run/sacabox-files-mover 0750 sacabox-files-mover sacabox-files -"
    "d /var/lib/sacabox-garage 0700 sacabox-garage sacabox-garage -"
    "d /var/lib/sacabox-garage/meta 0700 sacabox-garage sacabox-garage -"
    "d /var/lib/sacabox-garage/data 0700 sacabox-garage sacabox-garage -"
    "d /var/lib/sacabox-files 0700 sacabox-files sacabox-files -"
    "d /var/lib/sacabox-files-secrets 0700 root root -"
  ]))
  (check "garage runtime dir 0750" ((svc "sacabox-garage").RuntimeDirectoryMode == "0750"
    && (svc "sacabox-garage").User == "sacabox-garage"))
  (check "state directories 0700" ((svc "sacabox-files").StateDirectoryMode == "0700"
    && (svc "sacabox-files-secrets").StateDirectoryMode == "0700"))

  # SR-14: secrets only through LoadCredential, never in the unit
  (check "credentials" ((svc "sacabox-files").LoadCredential == [ "admin-token:/var/lib/sacabox-files-secrets/admin-token" ]
    && lib.length (svc "sacabox-garage").LoadCredential == 3))
  (check "no secret in unit files" (builtins.match ".*${secretRe}.*"
    (builtins.toJSON (map svc [ "sacabox-files" "sacabox-garage" "sacabox-files-secrets" "sacabox-files-mover" ])) == null))
  (check "the mover gets no credential" (!((svc "sacabox-files-mover") ? LoadCredential)))

  # SR-17: sandboxing
  (check "sacabox-files sandbox" (hardened "sacabox-files" && (svc "sacabox-files").RestrictAddressFamilies == [ "AF_UNIX" ]
    && (svc "sacabox-files").ReadWritePaths == [ "/run/sacabox-files" ] && (svc "sacabox-files").User == "sacabox-files"
    && !((svc "sacabox-files") ? SupplementaryGroups)))
  # SR-17: the mover, the only piece with Incus access
  (check "sacabox-files-mover sandbox" (let c = svc "sacabox-files-mover"; in hardened "sacabox-files-mover"
    && c.User == "sacabox-files-mover" && c.Group == "sacabox-files-mover"
    && c.SupplementaryGroups == [ "incus-admin" ] && c.PrivateNetwork && c.RestrictAddressFamilies == [ "AF_UNIX" ]
    && c.ReadWritePaths == [ "/run/sacabox-files-mover" "/var/lib/incus/unix.socket" "/run/sacabox" ]
    && c.UMask == "0007" && c.NoNewPrivileges && c.ProtectHome && c.PrivateTmp && c.PrivateDevices
    && lib.hasSuffix "/bin/sacabox files-mover" c.ExecStart))
  (check "sacabox-garage sandbox" (hardened "sacabox-garage"
    && (svc "sacabox-garage").RestrictAddressFamilies == [ "AF_UNIX" "AF_INET" ]
    && (svc "sacabox-garage").ReadWritePaths == [ "/var/lib/sacabox-garage" ]))

  # boot and ordering
  (check "units start at boot" (lib.all (n: lib.elem "multi-user.target" cfg.systemd.services.${n}.wantedBy)
    [ "sacabox-files-secrets" "sacabox-garage" "sacabox-files" "sacabox-files-mover" ]))
  (check "ordering" (lib.elem "sacabox-files-secrets.service" cfg.systemd.services.sacabox-garage.requires
    && lib.elem "sacabox-garage.service" cfg.systemd.services.sacabox-files.wants
    && lib.elem "sacabox-garage.service" cfg.systemd.services.sacabox-files.after
    && !(lib.elem "sacabox-garage.service" (cfg.systemd.services.sacabox-files.requires or [ ]))
    && lib.elem "sacabox-files-mover.service" cfg.systemd.services.sacabox-files.wants
    && lib.elem "sacabox-files-mover.service" cfg.systemd.services.sacabox-files.after
    && lib.elem "incus.service" cfg.systemd.services.sacabox-files-mover.wants
    && lib.elem "incus.service" cfg.systemd.services.sacabox-files-mover.after))
  (check "restart on manifest change" (cfg.systemd.services.sacabox-files.restartTriggers != [ ]
    && cfg.systemd.services.sacabox-files-mover.restartTriggers == cfg.systemd.services.sacabox-files.restartTriggers))
  # SR-6 / SR-25: the UI listens on loopback only, through a socket unit started at boot
  (check "UI socket unit" (let s = cfg.systemd.sockets.sacabox-files; in
    s.socketConfig.ListenStream == "127.0.0.1:9480" && s.socketConfig.FreeBind == false
    && s.socketConfig.Service == "sacabox-files.service" && s.wantedBy == [ "sockets.target" ]
    && s.listenStreams or [ ] == [ ] && s.listenDatagrams or [ ] == [ ]))
  (check "the UI port follows ui.port" ((evalHost { services.sacabox.files.ui.port = 9481; }).config.systemd.sockets.sacabox-files.socketConfig.ListenStream
    == "127.0.0.1:9481"))
  (check "files disabled: no UI socket" (!(without.config.systemd.sockets ? sacabox-files)))
  # SR-25, F-218: no start or trigger limit can fail the socket and free the port; restarts are spaced
  (check "sacabox-files never stops restarting" (let u = cfg.systemd.services.sacabox-files; in
    u.startLimitIntervalSec == 0 && u.unitConfig.StartLimitIntervalSec == "0"
    && u.serviceConfig.Restart == "on-failure" && u.serviceConfig.RestartSec == "5s"
    && cfg.systemd.sockets.sacabox-files.socketConfig.TriggerLimitIntervalSec == 0))
  # F-216: the daemon's file descriptors are bounded (the UI itself caps its connections at 64)
  (check "sacabox-files LimitNOFILE" ((svc "sacabox-files").LimitNOFILE == 4096))
  (check "sacabox-files after its socket" (lib.elem "sacabox-files.socket" cfg.systemd.services.sacabox-files.after
    && lib.elem "sacabox-files.socket" cfg.systemd.services.sacabox-files.wants))

  # assertions that must fail
  (mustFail "machine files without host files" { services.sacabox.files.enable = lib.mkForce false; }
    "machines.dev.files.enable needs services.sacabox.files.enable")
  (mustFail "name ending in -" { services.sacabox.machines."dev-" = { files.enable = true; }; } "machines.dev-: with files.enable the name")
  (mustFail "61-character name" { services.sacabox.machines.${lib.concatStrings (lib.replicate 61 "a")} = { files.enable = true; }; }
    "at most 60 characters")
  (mustFail "dataDir under /tmp" { services.sacabox.files.dataDir = "/tmp/garage"; } "must not lie under /tmp")
  (mustFail "dataDir /" { services.sacabox.files.dataDir = "/"; } "strictly below")
  (mustFail "dataDir //" { services.sacabox.files.dataDir = "//"; } "canonical absolute path")
  (mustFail "dataDir /var/lib" { services.sacabox.files.dataDir = "/var/lib"; } "strictly below")
  (mustFail "dataDir /var" { services.sacabox.files.dataDir = "/var"; } "strictly below")
  (mustFail "dataDir /nix/x" { services.sacabox.files.dataDir = "/nix/store/x"; } "must not lie under")
  (mustFail "dataDir with .. into a share root" { services.sacabox.files.dataDir = "/var/../home/you/projects/store"; } "canonical absolute path")
  (mustFail "dataDir with .. into /tmp" { services.sacabox.files.dataDir = "/var/../tmp/x"; } "canonical absolute path")
  (mustFail "dataDir with ." { services.sacabox.files.dataDir = "/var/lib/./x"; } "canonical absolute path")
  (mustFail "dataDir with //" { services.sacabox.files.dataDir = "/var/lib//x"; } "canonical absolute path")
  (mustFail "dataDir with a trailing /" { services.sacabox.files.dataDir = "/var/lib/x/"; } "canonical absolute path")
  # F-201: no share may reach the store, whatever allowedShareRoots says; paths compared cleaned
  (mustFail "share of /srv without share roots, dataDir below it" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.files.dataDir = "/srv/sacabox";
    services.sacabox.machines.dev.shares.all.host = "/srv";
  } "machines.dev.shares.all: /srv is /srv/sacabox.*a guest must never see the file store")
  (mustFail "share of /var/lib with the default dataDir" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.machines.dev.shares.lib.host = "/var/lib";
  } "machines.dev.shares.lib: /var/lib is /var/lib/sacabox-garage")
  (mustFail "share inside dataDir, written non-canonically" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.machines.dev.shares.data.host = "/var/lib/./sacabox-garage//data/";
  } "machines.dev.shares.data: .*a guest must never see the file store")
  (mustFail "dataDir under a non-canonical share root" {
    services.sacabox.allowedShareRoots = lib.mkForce [ "/srv/x/../data" ];
    services.sacabox.files.dataDir = "/srv/data/store";
  } "under or above an allowedShareRoots entry")

  # F-205: shares never reach the broker's state or the secrets either
  (mustFail "share of /var/lib with dataDir elsewhere" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.files.dataDir = "/srv/sacabox";
    services.sacabox.machines.dev.shares.lib.host = "/var/lib";
  } "machines.dev.shares.lib: /var/lib is /var/lib/sacabox-files, lies under it or contains it")
  (mustFail "share of the secrets dir" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.machines.dev.shares.s.host = "/var/lib/sacabox-files-secrets";
  } "/var/lib/sacabox-files-secrets is /var/lib/sacabox-files-secrets")
  (mustFail "share inside the state dir" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.machines.dev.shares.k.host = "/var/lib/sacabox-files/sub";
  } "is /var/lib/sacabox-files, lies under it")
  (mustFail "template share of /var" {
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.templates.wide = { shares.v.host = "/var"; };
  } "templates.wide.shares.v: /var is")

  # Q-21 / F-206: share roots must be written canonically; anything else is refused and admits nothing
  (mustFail "share root with a trailing /" { services.sacabox.allowedShareRoots = lib.mkForce [ "/srv/shared/" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a"; } "allowedShareRoots: \"/srv/shared/\" must be a canonical.*write /srv/shared, not /srv/shared/")
  (mustFail "share root with //" { services.sacabox.allowedShareRoots = lib.mkForce [ "/srv//shared" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a"; } "write /srv/shared, not /srv//shared")
  (mustFail "share root with //, share refused too" { services.sacabox.allowedShareRoots = lib.mkForce [ "/srv//shared" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a"; } "shares.a: /srv/shared/a is outside allowedShareRoots")
  (mustFail "share root with .." { services.sacabox.allowedShareRoots = lib.mkForce [ "/srv/x/../shared" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a"; } "write /srv/shared, not /srv/x/../shared")
  (mustFail "share root with ." { services.sacabox.allowedShareRoots = lib.mkForce [ "/srv/./shared" ]; } "write /srv/shared, not /srv/./shared")
  (mustFail "share root /" { services.sacabox.allowedShareRoots = lib.mkForce [ "/" ];
    services.sacabox.files.dataDir = "/srv/sacabox"; } "allowedShareRoots: \"/\" must be a canonical.*would allow sharing the whole host")
  (mustFail "share root //" { services.sacabox.allowedShareRoots = lib.mkForce [ "//" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/a"; } "allowedShareRoots: \"//\" must be a canonical")
  (mustFail "relative share root" { services.sacabox.allowedShareRoots = lib.mkForce [ "srv/shared" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a"; } "allowedShareRoots: \"srv/shared\" must be a canonical.*e.g. /srv/shared")
  (mustFail "relative share root admits nothing" { services.sacabox.allowedShareRoots = lib.mkForce [ "srv/shared" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a"; } "shares.a: /srv/shared/a is outside allowedShareRoots")
  (let ok = failed (evalHost {
    services.sacabox.allowedShareRoots = lib.mkForce [ "/srv/shared" ];
    services.sacabox.machines.dev.shares.a.host = "/srv/shared/a";
  }); in
    check "a share below a canonical root is fine: ${builtins.toJSON ok}" (ok == [ ]))

  # Q-21: the broker's state and the secrets are never shared, also with the store disabled
  (mustFail "store off: share of /var/lib" {
    services.sacabox.files.enable = lib.mkForce false;
    services.sacabox.machines.dev.files.enable = lib.mkForce false;
    services.sacabox.machines.agent.files.enable = lib.mkForce false;
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.machines.dev.shares.lib.host = "/var/lib";
  } "machines.dev.shares.lib: /var/lib is /var/lib/sacabox-files, lies under it")
  (mustFail "store off: template share of the secrets" {
    services.sacabox.files.enable = lib.mkForce false;
    services.sacabox.machines.dev.files.enable = lib.mkForce false;
    services.sacabox.machines.agent.files.enable = lib.mkForce false;
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.templates.wide = { shares.s.host = "/var/lib/sacabox-files-secrets/x"; };
  } "templates.wide.shares.s: .* is /var/lib/sacabox-files-secrets")
  (let ok = failed (evalHost {
    services.sacabox.files.enable = lib.mkForce false;
    services.sacabox.machines.dev.files.enable = lib.mkForce false;
    services.sacabox.machines.agent.files.enable = lib.mkForce false;
    services.sacabox.allowedShareRoots = lib.mkForce [ ];
    services.sacabox.machines.dev.shares.a.host = "/srv/a";
    # dataDir is store-only: its default is no reason to refuse with the store off
    services.sacabox.machines.ops.shares.g.host = "/var/lib/sacabox-garage";
  }); in
    check "store off: shares of /srv/a and of the unused dataDir are fine: ${builtins.toJSON ok}" (ok == [ ]))

  # F-202: sacabox's own and Incus's state, /var/tmp, /var/run; a safe character set
  (mustFail "dataDir in incus storage" { services.sacabox.files.dataDir = "/var/lib/incus/garage"; } "must not lie under")
  (mustFail "dataDir in /var/tmp" { services.sacabox.files.dataDir = "/var/tmp/garage"; } "must not lie under")
  (mustFail "dataDir in /var/run" { services.sacabox.files.dataDir = "/var/run/garage"; } "must not lie under")
  (mustFail "dataDir is the broker state" { services.sacabox.files.dataDir = "/var/lib/sacabox-files"; } "must not lie under")
  (mustFail "dataDir in the secrets dir" { services.sacabox.files.dataDir = "/var/lib/sacabox-files-secrets/x"; } "must not lie under")
  (mustFail "dataDir with a space" { services.sacabox.files.dataDir = "/srv/my store"; } "may only contain letters")
  (mustFail "dataDir with a newline" { services.sacabox.files.dataDir = "/srv/a\nd /etc 0777 root root -"; } "may only contain letters")
  (let ok = failed (evalHost { services.sacabox.files.dataDir = "/srv/sacabox"; }); in
    check "dataDir /srv/sacabox is fine: ${builtins.toJSON ok}" (ok == [ ]))
  (mustFail "dataDir under a share root" { services.sacabox.files.dataDir = "/home/you/projects/store"; } "dataDir")
  (mustFail "dataDir above a share root" { services.sacabox.allowedShareRoots = lib.mkForce [ "/srv/shared/x" ];
    services.sacabox.files.dataDir = "/srv/shared"; } "above an allowedShareRoots entry")
  (mustFail "ui.port = rpcPort" { services.sacabox.files.ui.port = 3911; } "ui.port and garage.rpcPort must differ")
  (mustFail "quota below 1MiB" { services.sacabox.machines.dev.files.quota = "1000KiB"; } "below the minimum of 1MiB")
  (mustFail "quota sum over capacity" {
    services.sacabox.files.capacity = "20GiB";
    services.sacabox.machines.agent.files.quota = lib.mkForce null;
    services.sacabox.machines.ops.files.enable = true;
  } "add up to 30 GiB.*agent 10GiB.*dev 10GiB.*ops 10GiB.*files.capacity .20GiB")
  (let ok = failed (evalHost { services.sacabox.files.capacity = "20GiB";
    services.sacabox.machines.agent.files.quota = lib.mkForce null; }); in
    check "two 10GiB machines fit 20GiB: ${builtins.toJSON ok}" (ok == [ ]))
]
