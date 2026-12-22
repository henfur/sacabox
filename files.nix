# Host file store (services.sacabox.files): Garage, sacabox-files and its mover, their users,
# sockets, secrets and sandboxing. Guests never reach any of it: transfers go through the Incus agent.
# Returns the manifest's `files` block, assertions and the NixOS config for default.nix.
{ config, lib, pkgs, cli, manifestFile, shareHosts }:

let
  cfg = config.services.sacabox;
  fcfg = cfg.files;

  # Sizes are converted here so the Go side never parses them.
  units = { B = 1; KiB = 1024; MiB = 1048576; GiB = 1073741824; TiB = 1099511627776; };
  toBytes = s:
    let m = builtins.match "([0-9]+)(B|KiB|MiB|GiB|TiB)" s;
    in lib.toIntBase10 (lib.head m) * units.${lib.elemAt m 1};
  showBytes = n:
    if lib.mod n units.GiB == 0 then "${toString (n / units.GiB)} GiB"
    else if lib.mod n units.MiB == 0 then "${toString (n / units.MiB)} MiB"
    else "${toString n} B";

  enabled = lib.filterAttrs (_: m: m.files.enable) cfg.machines;
  quotaOf = m: if m.files.quota == null then fcfg.defaultQuota else m.files.quota;
  quotaBytes = lib.mapAttrs (_: m: toBytes (quotaOf m)) enabled;
  totalQuota = lib.foldl' (a: b: a + b) 0 (lib.attrValues quotaBytes);
  capacityBytes = toBytes fcfg.capacity;

  run = "/run/sacabox-garage";
  secretsDir = "/var/lib/sacabox-files-secrets";
  stateDir = "/var/lib/sacabox-files";
  secretNames = [ "rpc-secret" "admin-token" "metrics-token" ];
  garageCreds = "/run/credentials/sacabox-garage.service";

  paths = import ./lib/path.nix { inherit lib; };
  # both sides cleaned as at runtime (filepath.Clean)
  underRoot = paths.under;
  inherit (paths) canonical;
  inherit (fcfg) dataDir;
  # dataDir must lie strictly below a directory, never be one of these or a parent of one
  systemDirs = [ "/" "/nix" "/etc" "/var" "/var/lib" "/usr" "/home" "/root" "/boot" "/run" "/tmp" "/srv" "/opt" "/proc" "/sys" "/dev" ];
  # nothing of the store may live inside these
  # nothing of the store may live inside these: system trees, sacabox's own state and secrets,
  # Incus's storage
  forbiddenRoots = [ "/tmp" "/run" "/home" "/nix" "/etc" "/usr" "/boot" "/root" "/proc" "/sys" "/dev"
    "/var/tmp" "/var/run" "/var/lib/incus" stateDir secretsDir ];

  # Only file paths of systemd credentials; the secrets themselves never enter the store.
  garageConfig = (pkgs.formats.toml { }).generate "sacabox-garage.toml" {
    metadata_dir = "${dataDir}/meta";
    data_dir = "${dataDir}/data";
    db_engine = "lmdb";
    replication_factor = 1;
    rpc_bind_addr = "127.0.0.1:${toString fcfg.garage.rpcPort}";
    rpc_public_addr = "127.0.0.1:${toString fcfg.garage.rpcPort}";
    rpc_secret_file = "${garageCreds}/rpc-secret";
    # S3 and admin on Unix sockets only; no s3_web or k2v_api section
    s3_api = { s3_region = "garage"; api_bind_addr = "${run}/s3.sock"; };
    admin = {
      api_bind_addr = "${run}/admin.sock";
      admin_token_file = "${garageCreds}/admin-token";
      metrics_token_file = "${garageCreds}/metrics-token";
      metrics_require_token = true;
    };
  };

  generateSecrets = pkgs.writeShellScript "sacabox-files-secrets" ''
    set -eu
    umask 077
    for name in ${toString secretNames}; do
      f=${secretsDir}/$name
      if [ ! -s "$f" ]; then
        ${pkgs.openssl}/bin/openssl rand -hex 32 > "$f.tmp"
        mv "$f.tmp" "$f"
      fi
      chmod 0400 "$f"
    done
  '';

  hardening = {
    NoNewPrivileges = true;
    CapabilityBoundingSet = "";
    AmbientCapabilities = "";
    ProtectSystem = "strict";
    ProtectHome = true;
    PrivateTmp = true;
    PrivateDevices = true;
    ProtectKernelTunables = true;
    ProtectKernelModules = true;
    ProtectKernelLogs = true;
    ProtectControlGroups = true;
    ProtectClock = true;
    ProtectHostname = true;
    RestrictNamespaces = true;
    RestrictRealtime = true;
    RestrictSUIDSGID = true;
    LockPersonality = true;
    MemoryDenyWriteExecute = true;
    SystemCallArchitectures = "native";
    SystemCallFilter = [ "@system-service" ];
    IPAddressDeny = "any";
    IPAddressAllow = "localhost";
    UMask = "0077";
  };

  machineAssertions = lib.flatten (lib.mapAttrsToList
    (n: m: lib.optionals m.files.enable [
      {
        assertion = fcfg.enable;
        message = "services.sacabox.machines.${n}.files.enable needs services.sacabox.files.enable = true on the host.";
      }
      {
        # ws-<name> must be a valid bucket name
        assertion = builtins.match "[a-z]([a-z0-9-]{0,58}[a-z0-9])?" n != null;
        message = "services.sacabox.machines.${n}: with files.enable the name must match [a-z]([a-z0-9-]{0,58}[a-z0-9])? (at most 60 characters, not ending in -).";
      }
      {
        assertion = toBytes (quotaOf m) >= units.MiB;
        message = "services.sacabox.machines.${n}.files.quota: ${quotaOf m} is below the minimum of 1MiB.";
      }
    ])
    cfg.machines);

  hostAssertions = lib.optionals fcfg.enable ([
    {
      assertion = toBytes fcfg.defaultQuota >= units.MiB;
      message = "services.sacabox.files.defaultQuota: ${fcfg.defaultQuota} is below the minimum of 1MiB.";
    }
    {
      assertion = totalQuota <= capacityBytes;
      message = "services.sacabox.files: the quotas of files-enabled machines add up to ${showBytes totalQuota} (${
        lib.concatStringsSep ", " (lib.mapAttrsToList (n: m: "${n} ${quotaOf m}") enabled)
      }), more than files.capacity (${fcfg.capacity}). Lower quotas or raise files.capacity.";
    }
    {
      assertion = fcfg.ui.port != fcfg.garage.rpcPort;
      message = "services.sacabox.files: ui.port and garage.rpcPort must differ.";
    }
    {
      # also keeps tmpfiles lines and unit settings that embed it unambiguous
      assertion = builtins.match "[A-Za-z0-9._/-]+" dataDir != null;
      message = "services.sacabox.files.dataDir: ${builtins.toJSON dataDir} may only contain letters, digits, ., _, - and /.";
    }
    {
      assertion = canonical dataDir;
      message = "services.sacabox.files.dataDir: ${dataDir} must be a canonical absolute path (no ., .., // or trailing /).";
    }
    {
      assertion = !lib.any (underRoot dataDir) systemDirs;
      message = "services.sacabox.files.dataDir: ${dataDir} must lie strictly below a directory such as /var/lib or /srv, not be / or a system directory (${toString systemDirs}) or one of their parents.";
    }
    {
      assertion = !lib.any (r: underRoot r dataDir) forbiddenRoots;
      message = "services.sacabox.files.dataDir: ${dataDir} must not lie under ${toString forbiddenRoots}.";
    }
    {
      # never reachable through a share
      assertion = !lib.any (r: underRoot r dataDir || underRoot dataDir r) cfg.allowedShareRoots;
      message = "services.sacabox.files.dataDir: ${fcfg.dataDir} must not be under or above an allowedShareRoots entry (${toString cfg.allowedShareRoots}).";
    }
  ] ++ shareAssertions [ dataDir ]);

  # whatever allowedShareRoots says, no share may reach the store's data, its key or its secrets
  shareAssertions = dirs: lib.concatMap
    (sh: map
      (dir: {
        assertion = !(underRoot sh.host dir || underRoot dir sh.host);
        message = "services.sacabox.${sh.where}: ${sh.host} is ${dir}, lies under it or contains it; a guest must never see the file store's data, state or secrets.";
      })
      dirs)
    shareHosts;
in
{
  manifest =
    if !fcfg.enable then { enable = false; }
    else {
      enable = true;
      filesUser = "sacabox-files";
      moverUser = "sacabox-files-mover";
      controlSocket = "/run/sacabox-files/control.sock";
      moverSocket = "/run/sacabox-files-mover/mover.sock";
      # CheckShare compares shares with it by directory identity at provisioning time
      inherit dataDir;
      garage = { s3Socket = "${run}/s3.sock"; adminSocket = "${run}/admin.sock"; };
      ui = { address = "127.0.0.1"; inherit (fcfg.ui) port; };
      maxEntries = 10000;
      maxObjects = 100000;
      inherit capacityBytes;
      # exactly the active machines
      compartments = lib.mapAttrs (n: m: { inherit (m.files) access; quotaBytes = quotaBytes.${n}; }) enabled;
    };

  # the host key and secrets outlive a disabled store, so these hold with the store off too (Q-21)
  assertions = machineAssertions ++ hostAssertions ++ shareAssertions [ stateDir secretsDir ];

  config = lib.mkIf fcfg.enable {
    users.groups.sacabox-garage = { };
    users.groups.sacabox-files = { };
    # the control socket's directory is only enterable by this group
    users.groups.sacabox-files-users.members = [ cfg.user ];
    users.users.sacabox-garage = { isSystemUser = true; group = "sacabox-garage"; description = "sacabox file store (Garage)"; };
    users.users.sacabox-files = {
      isSystemUser = true;
      group = "sacabox-files";
      # its only extra group: connect to Garage's sockets
      extraGroups = [ "sacabox-garage" ];
      description = "sacabox file store broker";
    };
    # incus-admin only inside its unit (SupplementaryGroups), never as a group membership
    users.groups.sacabox-files-mover = { };
    users.users.sacabox-files-mover = { isSystemUser = true; group = "sacabox-files-mover"; description = "sacabox file store mover (push / collect)"; };

    systemd.tmpfiles.rules = [
      "d /run/sacabox-files 0750 sacabox-files sacabox-files-users -"
      # only sacabox-files (its primary group) may enter: the mover's socket accepts nobody else
      "d /run/sacabox-files-mover 0750 sacabox-files-mover sacabox-files -"
      "d ${dataDir} 0700 sacabox-garage sacabox-garage -"
      "d ${dataDir}/meta 0700 sacabox-garage sacabox-garage -"
      "d ${dataDir}/data 0700 sacabox-garage sacabox-garage -"
      "d ${stateDir} 0700 sacabox-files sacabox-files -"
      "d ${secretsDir} 0700 root root -"
    ];

    systemd.services.sacabox-files-secrets = {
      description = "Generate the sacabox file store secrets on first start";
      wantedBy = [ "multi-user.target" ];
      before = [ "sacabox-garage.service" "sacabox-files.service" ];
      serviceConfig = hardening // {
        Type = "oneshot";
        RemainAfterExit = true;
        ExecStart = generateSecrets;
        StateDirectory = "sacabox-files-secrets";
        StateDirectoryMode = "0700";
        PrivateNetwork = true;
        RestrictAddressFamilies = [ "AF_UNIX" ];
      };
    };

    systemd.services.sacabox-garage = {
      description = "sacabox file store (Garage, Unix sockets only)";
      wantedBy = [ "multi-user.target" ];
      requires = [ "sacabox-files-secrets.service" ];
      after = [ "sacabox-files-secrets.service" "network.target" ];
      serviceConfig = hardening // {
        ExecStart = "${fcfg.package}/bin/garage -c ${garageConfig} server";
        User = "sacabox-garage";
        Group = "sacabox-garage";
        # Garage gives its sockets group write itself (0220 admin, 0222 S3); this 0750 directory is the gate
        RuntimeDirectory = "sacabox-garage";
        RuntimeDirectoryMode = "0750";
        LoadCredential = map (n: "${n}:${secretsDir}/${n}") secretNames;
        ReadWritePaths = [ dataDir ];
        RestrictAddressFamilies = [ "AF_UNIX" "AF_INET" ];
        Restart = "on-failure";
        RestartSec = "2s";
      };
    };

    systemd.services.sacabox-files = {
      description = "sacabox file store broker (control API and web UI)";
      wantedBy = [ "multi-user.target" ];
      # keeps running while Garage or the mover is down and answers `unavailable`
      wants = [ "sacabox-garage.service" "sacabox-files-mover.service" "sacabox-files.socket" ];
      after = [ "sacabox-garage.service" "sacabox-files-secrets.service" "sacabox-files-mover.service" "sacabox-files.socket" ];
      restartTriggers = [ manifestFile ];
      # never give up restarting: a start limit would fail the socket unit and free the port (SR-25)
      startLimitIntervalSec = 0;
      serviceConfig = hardening // {
        ExecStart = "${cli}/bin/sacabox files-daemon";
        User = "sacabox-files";
        Group = "sacabox-files";
        StateDirectory = "sacabox-files";
        StateDirectoryMode = "0700";
        LoadCredential = [ "admin-token:${secretsDir}/admin-token" ];
        ReadWritePaths = [ "/run/sacabox-files" ];
        # no socket of its own beyond Unix ones: the UI's TCP socket is inherited from sacabox-files.socket
        RestrictAddressFamilies = [ "AF_UNIX" ];
        # the UI holds at most 64 connections; the rest is the control API and the Garage and
        # mover clients, far below this
        LimitNOFILE = 4096;
        Restart = "on-failure";
        # without a start limit, this is what keeps a crashing daemon from spinning
        RestartSec = "5s";
      };
    };

    # The UI listener belongs to systemd, so the port stays taken while sacabox-files restarts
    # and no other user can grab it (SR-25). Loopback only (SR-6).
    systemd.sockets.sacabox-files = {
      description = "sacabox file store web UI (127.0.0.1 only)";
      wantedBy = [ "sockets.target" ];
      socketConfig = {
        ListenStream = "127.0.0.1:${toString fcfg.ui.port}";
        FreeBind = false;
        Service = "sacabox-files.service";
        # a trigger limit, like a start limit, would fail the socket and free the port (SR-25)
        TriggerLimitIntervalSec = 0;
      };
    };

    # The only part of the store with Incus access: fixed commands as uid 1000 in the inbox and
    # outbox of files-enabled machines, on request of sacabox-files alone.
    systemd.services.sacabox-files-mover = {
      description = "sacabox file store mover (guest side of push and collect)";
      wantedBy = [ "multi-user.target" ];
      wants = [ "incus.service" ];
      after = [ "incus.service" "incus.socket" ];
      restartTriggers = [ manifestFile ];
      serviceConfig = hardening // {
        ExecStart = "${cli}/bin/sacabox files-mover";
        User = "sacabox-files-mover";
        Group = "sacabox-files-mover";
        SupplementaryGroups = [ "incus-admin" ];
        # the per-machine lock files it creates must stay usable by the host user's sacabox
        UMask = "0007";
        ReadWritePaths = [ "/run/sacabox-files-mover" "/var/lib/incus/unix.socket" "/run/sacabox" ];
        PrivateNetwork = true;
        RestrictAddressFamilies = [ "AF_UNIX" ];
        Restart = "on-failure";
        RestartSec = "2s";
      };
    };
  };
}
