# Lexical path cleaning, the same as Go's filepath.Clean on absolute paths (what CheckShare
# applies at runtime), so build-time path comparisons see the paths the CLI will use.
{ lib }:

rec {
  # "/srv//x/./y/../z/" -> "/srv/x/z"; ".." above the root stays at the root
  clean = p:
    let
      step = acc: c:
        if c == "" || c == "." then acc
        else if c == ".." then lib.take (lib.max 0 (lib.length acc - 1)) acc
        else acc ++ [ c ];
    in
    "/" + lib.concatStringsSep "/" (lib.foldl' step [ ] (lib.splitString "/" p));

  # already in clean form: absolute, no empty, . or .. component, no trailing slash, not /
  canonical = p: builtins.match "(/[^/]+)+" p != null
    && !lib.any (c: c == "." || c == "..") (lib.splitString "/" p);

  # a usable share root is written canonically (Q-21: `/srv/shared/` and `/srv/x/../shared` are
  # refused, not silently cleaned)
  validRoot = canonical;

  # p is root itself or lies below it, both compared cleaned
  under = root: p:
    let r = clean root; q = clean p; in
    q == r || r == "/" || lib.hasPrefix (r + "/") q;
}
