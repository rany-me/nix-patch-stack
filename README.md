# nix-patch-stack

Edit the patch stacks of a flake's Nixpkgs overlay with Quilt.

A patch stack is the `.patch` files in `pkgs/<name>/patches`, applied in file
name order after the package's own patches. They are plain unified diffs against
the locked source, named `NNNN-description.patch`. The overlay applies them, for
example:

```nix
ppp = prev.ppp.overrideAttrs (old: {
  patches = (old.patches or [ ]) ++ map (name: ./ppp/patches + "/${name}")
    (builtins.attrNames (builtins.readDir ./ppp/patches));
});
```

`nix-patch-stack` edits a stack in a throwaway worktree under `.patch-worktrees/`. The
worktree is the locked source with the package's own patches already applied,
which is what the stack applies to in the build. Add `.patch-worktrees` to
`.gitignore`.

```sh
nix-patch-stack list                              # every stack and its worktree
nix-patch-stack new ppp fix-timeout pppd/main.c   # start pkgs/ppp/patches/NNNN-fix-timeout.patch
nix-patch-stack edit ppp pppd/main.c              # track more files and open EDITOR
nix-patch-stack refresh ppp                       # write the patch
nix-patch-stack select ppp 0001-some.patch        # change an older patch instead
nix-patch-stack discard ppp                       # delete the worktree
```

After a flake update, `nix-patch-stack refresh-all` regenerates every stack against the
new sources and writes nothing unless all of them still apply. When one does
not, `nix-patch-stack discard NAME` and `nix-patch-stack setup NAME` leave a worktree stopped at
the failing patch to repair it in. `nix-patch-stack help` lists the rest, including
`nix-patch-stack quilt NAME ...` for any Quilt command.

## The flake it works on

`nix-patch-stack` runs from anywhere inside a Git checkout of a flake. That flake needs a
`nixpkgs` input and an overlay output. Sources are built with the `nix` on
`PATH`, so a dev shell that pins Nix pins the sources too.

A package is taken from the overlay by its attribute name. A package directory
with no attribute of the same name but a `default.nix` is taken to be a kernel
module recipe and is called from `linuxPackages_latest`.

| Variable            | Default                      | Meaning                                    |
| ------------------- | ---------------------------- | ------------------------------------------ |
| `OVERLAY_PACKAGES`  | `pkgs`                       | package directories, from the flake root   |
| `OVERLAY_WORKTREES` | `.patch-worktrees/pkgs`      | where worktrees go, from the flake root    |
| `OVERLAY_ATTRIBUTE` | `overlays.default`           | the flake output holding the overlay       |
| `OVERLAY_KERNEL`    | `linuxPackages_latest`       | package set for kernel module recipes      |

## Installing

The flake has `packages.<system>.nix-patch-stack` and `overlays.default`, which adds
`nix-patch-stack`. In a dev shell:

```nix
inputs.nix-patch-stack = {
  url = "github:rany-me/nix-patch-stack";
  inputs.nixpkgs.follows = "nixpkgs";
};
# ...
packages = [ inputs.nix-patch-stack.packages.${system}.nix-patch-stack ];
```

## Working here

`nix develop` brings Go, `gopls`, `nil` and Quilt. `nix fmt` formats Nix and Go;
`nix flake check` checks the formatting and builds the tool. After changing Go
dependencies, run `go mod tidy`, set `vendorHash` in [package.nix](package.nix)
to `lib.fakeHash`, and copy the hash from the build's mismatch error.
