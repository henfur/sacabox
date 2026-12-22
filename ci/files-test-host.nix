# Minimal host for ./ci/check.sh files-eval: the file store enabled, one machine with files
# and one without. Only evaluated, never built or booted.
{ lib, ... }:

{
  system.stateVersion = "25.11";
  boot.loader.grub.enable = false;
  fileSystems."/" = { device = "none"; fsType = "tmpfs"; };
  networking.nftables.enable = true;

  services.sacabox = {
    enable = true;
    user = "you";
    allowedShareRoots = [ "/home/you/projects" ];
    files.enable = true;
    machines.dev = { template = "dev"; files.enable = true; };
    machines.agent = { template = "agent"; files = { enable = true; access = "readonly"; quota = "2GiB"; }; };
    machines.ops.template = "ops";
  };
  users.users.you = { isNormalUser = true; uid = 1000; };
  _module.args.inputs = lib.mkDefault { };
}
