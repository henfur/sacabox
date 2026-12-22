#!/usr/bin/env bash
# Checks, runnable locally and in CI: ./ci/check.sh [syntax|lint|eval|files-eval|go|files|shell|secrets]
set -euo pipefail
cd "$(dirname "$0")/.."

rev=23bf3288d87fd6d46b0f2ef6e7050b770839f5d6
nixpkgs="https://github.com/NixOS/nixpkgs/archive/$rev.tar.gz"
nix_shell() { nix shell --extra-experimental-features 'nix-command flakes' "github:NixOS/nixpkgs/$rev#$1" --command "${@:2}"; }
# Go 1.26 matches the go directive; the default go in the pin is already 1.27
go=go_1_26
nix_out() { nix build --no-link --print-out-paths --extra-experimental-features 'nix-command flakes' "github:NixOS/nixpkgs/$rev#$1"; }

nix_files() { git ls-files '*.nix'; }

syntax() {
  nix_files | xargs -r -n1 nix-instantiate --parse >/dev/null
}

lint() {
  nix_shell statix statix check .
  nix_shell deadnix deadnix --fail --no-lambda-pattern-names .
}

eval_examples() {
  nix-instantiate --eval --strict -I "nixpkgs=$nixpkgs" -E '
    let
      pkgs = import <nixpkgs> {};
      m = pkgs.lib.evalModules { modules = [ ./options.nix ./templates.nix ./examples
        { _module.args = { inherit pkgs; inputs.dotfiles.homeModules.terminal = []; }; } ]; };
    in builtins.attrNames m.config.services.sacabox.machines' >/dev/null
}

go_checks() {
  local unformatted
  unformatted=$(nix_shell "$go" gofmt -l cmd internal)
  [ -z "$unformatted" ] || { echo "gofmt needed: $unformatted" >&2; return 1; }
  nix_shell "$go" go vet ./...
  nix_shell "$go" go test ./...
  # the guest commands of push, collect and prepare once more with BusyBox instead of GNU tools
  SACABOX_TEST_BUSYBOX=$(nix_out busybox)/bin/busybox nix_shell "$go" go test -count=1 ./internal/files/mover/ ./internal/guest/
  # parsers of untrusted guest data (and the mover's push re-check), 30 s each
  local target
  for target in tarsafe:FuzzCollect tarsafe:FuzzCopyPush mover:FuzzOutput; do
    nix_shell "$go" go test -run '^$' -fuzz "^${target#*:}\$" -fuzztime 30s "./internal/files/${target%%:*}/"
  done
  # any reachable vulnerability fails: move the pin or bump the module (Q-31)
  nix shell --extra-experimental-features 'nix-command flakes' "github:NixOS/nixpkgs/$rev#govulncheck" "github:NixOS/nixpkgs/$rev#$go" --command govulncheck ./...
  # the package build also catches a stale vendorHash after go.mod changes
  nix-build --no-out-link -I "nixpkgs=$nixpkgs" -E '
    let pkgs = import <nixpkgs> {}; in
    import ./cli.nix { inherit (pkgs) lib; pkgs = pkgs // { buildGoModule = pkgs.buildGo126Module; }; incus = pkgs.incus; }' >/dev/null
}

# NixOS config of the file store: units, sandboxing, tmpfiles, users, Garage config, manifest
# and the assertions that must fail. Reads generated files, hence --read-write-mode.
files_eval() {
  local out
  out=$(nix-instantiate --read-write-mode --eval --strict --json -I "nixpkgs=$nixpkgs" -E 'import ./ci/files-eval.nix { }')
  [ "$out" = "[]" ] || { echo "files-eval failed: $out" >&2; return 1; }
}

# The file store against a real, unprivileged Garage in a temporary directory (pinned garage_2;
# GARAGE=/path/to/garage tests another one, e.g. the host's).
files() {
  local garage=${GARAGE:-}
  if [ -z "$garage" ]; then
    garage=$(nix_out garage_2)/bin/garage
  fi
  GARAGE=$garage nix_shell "$go" go test -count=1 ./internal/files/...
}

shell() {
  nix_shell shellcheck shellcheck ci/check.sh
  # the mover's guest scripts, written out by a test and checked as POSIX sh (it must run, not skip)
  local out
  out=$(SHELLCHECK=$(nix_out shellcheck.bin)/bin/shellcheck nix_shell "$go" go test -count=1 -run TestScriptsShellcheck -v ./internal/files/mover/)
  grep -q -- '--- PASS: TestScriptsShellcheck' <<<"$out" || { echo "$out" >&2; return 1; }
}

secrets() {
  nix_shell gitleaks gitleaks git --redact --verbose .
  nix_shell gitleaks gitleaks dir --redact --verbose .
}

run() { echo "==> $1"; "${2:-$1}"; }

case ${1:-all} in
  syntax)  run syntax ;;
  lint)    run lint ;;
  eval)    run eval eval_examples ;;
  files-eval) run files-eval files_eval ;;
  go)      run go go_checks ;;
  files)   run files ;;
  shell)   run shell ;;
  secrets) run secrets ;;
  all)     run syntax; run lint; run eval eval_examples; run files-eval files_eval; run go go_checks; run files
           run shell; run secrets ;;
  *)       echo "usage: $0 [syntax|lint|eval|files-eval|go|files|shell|secrets]" >&2; exit 2 ;;
esac
