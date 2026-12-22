# Host-level options. Per-machine options live in machine.nix.
{ config, lib, pkgs, ... }:

let
  cfg = config.services.sacabox;
  inherit (lib) mkOption mkEnableOption types;
  sizeType = types.strMatching "[0-9]+(B|KiB|MiB|GiB|TiB)";
in
{
  options.services.sacabox = {
    enable = mkEnableOption "declarative Incus dev/agent/ops machines";

    user = mkOption {
      type = types.str;
      description = "Host user: gets incus-admin, and is created (uid 1000) inside every guest.";
    };

    sshKeys = mkOption {
      type = types.listOf types.str; default = [ ];
      description = "Public keys authorised for the guest user.";
    };

    defaultImage = mkOption {
      type = types.str; default = "images:debian/13/cloud";
      description = "Image for `generic` machines. Use a */cloud variant so cloud-init creates your user.";
    };

    nixosImage = mkOption {
      type = types.str; default = "images:nixos/unstable";
      description = "Image for `nixos` machines.";
    };

    nixosStateVersion = mkOption {
      type = types.str; default = config.system.stateVersion;
      description = "system.stateVersion default inside NixOS guests.";
    };

    storage = {
      driver = mkOption {
        type = types.enum [ "dir" "btrfs" "zfs" "lvm" ]; default = "dir";
        description = ''"dir" works anywhere but is slow; "btrfs"/"zfs" give instant clones and snapshots.'';
      };
      source = mkOption {
        type = types.nullOr types.str; default = null;
        description = "Pool source (path/dataset/device); null = managed by Incus.";
      };
    };

    network = {
      name = mkOption { type = types.str; default = "incusbr0"; description = "Bridge machines attach to."; };
      subnet = mkOption { type = types.str; default = "10.88.0.1/24"; description = "Bridge address (host side / gateway)."; };
      restricted = {
        name = mkOption {
          type = types.str; default = "incusbr1";
          description = "Bridge for `internet` and `allowlist` machines. The host answers no DNS on it and accepts only DHCP from it.";
        };
        subnet = mkOption { type = types.str; default = "10.89.0.1/24"; description = "Restricted bridge address (host side / gateway)."; };
      };
    };

    allowedShareRoots = mkOption {
      type = types.listOf types.str; default = [ ];
      example = [ "/home/you/projects" ];
      description = ''
        If non-empty, a machine may only share host directories at or below one of these. Checked at
        build time and again at provisioning (symlinks only then). Each entry must be canonical:
        absolute, not `/`, no trailing `/`, `//`, `.` or `..` (write `/srv/shared`, not `/srv/shared/`).
      '';
    };

    home = {
      lib = mkOption {
        type = types.nullOr types.attrs; default = null;
        example = lib.literalExpression "inputs.home-manager.lib";
        description = "home-manager's `lib` (needs `homeManagerConfiguration`). Required when any machine sets `home.modules`.";
      };
      pkgs = mkOption {
        type = types.attrs; default = pkgs;
        description = "pkgs used to evaluate guest Home Manager configs (must match the host architecture).";
      };
      extraSpecialArgs = mkOption {
        type = types.attrs; default = { };
        example = lib.literalExpression "{ inherit pkgs-unstable; }";
        description = "specialArgs for every guest Home Manager config (your modules' extra arguments).";
      };
      stateVersion = mkOption {
        type = types.str; default = config.system.stateVersion;
        description = "home.stateVersion for guests.";
      };
    };

    templates = mkOption {
      type = types.attrsOf types.raw;
      default = { };
      description = ''
        Reusable partial machines (any machine option). A machine picks one with
        `template = "name"` and overrides what it likes. Also usable ad hoc: `sacabox tmp <template>`.
        Built-ins (dev, agent, ops) live in templates.nix; redefine a name to replace it.
      '';
    };

    machines = mkOption {
      type = types.attrsOf (types.submodule (import ./machine.nix { inherit lib pkgs; hostCfg = cfg; }));
      default = { };
      description = "Declared machines. One directory per machine (see examples/). Created lazily by `sacabox provision <name>` / `sacabox sh <name>`.";
    };

    terminal = {
      enable = mkOption {
        type = types.bool; default = false;
        description = ''
          Terminal windows: `sacabox term NAME` opens a dedicated terminal window for a machine, and
          every declared machine gets a launcher entry ("VM: NAME", visible in rofi drun and
          other desktop launchers) that runs it.
        '';
      };
      package = mkOption {
        type = types.package; default = pkgs.alacritty;
        defaultText = lib.literalExpression "pkgs.alacritty";
        description = "Terminal used by `sacabox term`. Must be alacritty or accept its `--class`, `--title`, `-o` and `-e` flags (the binary is expected at bin/alacritty).";
      };
    };

    flake = {
      path = mkOption {
        type = types.nullOr types.str; default = null;
        example = "/etc/nixos";
        description = ''
          The flake that builds this host. When set, `sacabox provision NAME` first refreshes
          `flake.inputs`, rebuilds the host from it (`sudo nixos-rebuild switch`) and then applies
          the machine, so editing a config file and running one command is enough. null = provision
          only applies what the last host build already contains.
        '';
      };
      host = mkOption {
        type = types.str; default = config.networking.hostName;
        defaultText = lib.literalExpression "config.networking.hostName";
        description = "nixosConfigurations name to rebuild.";
      };
      inputs = mkOption {
        type = types.listOf types.str; default = [ ];
        example = [ "sacabox" "machines" "dotfiles" ];
        description = "Flake inputs to refresh before rebuilding: this module, your machines directory, dotfiles, ...";
      };
    };

    nftables = {
      exclusive = mkOption {
        type = types.bool; default = true;
        description = ''
          Make the kernel's nftables ruleset match the configuration on every switch: delete every
          table that isn't declared in `networking.nftables.tables`, owned by Incus (tables named
          `incus`) or listed in `nftables.keep`, and reload the declared ones (dropping rules added
          to them by hand). Incus's own tables are left alone, since guests' network policies live
          there. Incompatible with a raw `networking.nftables.ruleset`; declare tables instead.
        '';
      };
      keep = mkOption {
        type = types.listOf types.str; default = [ ];
        example = [ "inet tailscale" ];
        description = ''"family name" of other tables to keep, for tools that manage their own (Tailscale, Docker, ...).'';
      };
    };

    files = {
      enable = mkOption {
        type = types.bool; default = false;
        description = ''
          Host file store: a Garage object store with one compartment per machine that sets
          `files.enable`, managed by the sandboxed `sacabox-files` daemon and the `sacabox files` /
          `sacabox cp` commands. Guests never reach the store. Your user joins the group
          `sacabox-files-users`: log in again once after the first switch that enables it.
        '';
      };
      defaultQuota = mkOption {
        type = sizeType; default = "10GiB";
        description = "Compartment size of machines that don't set `files.quota` (at least 1MiB).";
      };
      capacity = mkOption {
        type = sizeType; default = "100GiB";
        description = ''
          Space dedicated to the store: Garage's layout capacity, and the limit the quotas of all
          files-enabled machines must add up to at most (evaluation fails otherwise).
        '';
      };
      dataDir = mkOption {
        type = types.strMatching "/.*"; default = "/var/lib/sacabox-garage";
        description = ''
          Where Garage keeps objects and metadata (owned by sacabox-garage, mode 0700). A canonical
          absolute path of letters, digits, `.`, `_`, `-` and `/`, strictly below a directory such as
          /var/lib or /srv. Never a system directory, under /tmp, /run, /home, /var/tmp, /var/lib/incus
          or sacabox's own state, and never under, equal to or above a machine's share or an
          `allowedShareRoots` entry, so no guest can ever see it.
        '';
      };
      ui.port = mkOption {
        type = types.port; default = 9480;
        description = "Port of the web UI, always bound to 127.0.0.1.";
      };
      garage.rpcPort = mkOption {
        type = types.port; default = 3911;
        description = "Garage RPC port on 127.0.0.1 (not Garage's usual 3901, so a Garage you already run is left alone).";
      };
      package = mkOption {
        type = types.package; default = pkgs.garage_2;
        defaultText = lib.literalExpression "pkgs.garage_2";
        description = "Garage package (2.x).";
      };
    };

    ui = mkOption { type = types.bool; default = true; description = "Incus web UI."; };
  };
}
