package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Marks a directory as a worktree this tool made, so discard never deletes
// anything else. Holds the source the worktree was copied from.
const marker = ".upstream-source"

var (
	packagePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+-]*$`)
	patchPattern   = regexp.MustCompile(`^([0-9]{4})-[a-zA-Z0-9][a-zA-Z0-9._+-]*\.patch$`)
)

// Builds the tree a stack applies to: the package's source, unpacked the way
// the package unpacks it, with the patches nixpkgs itself carries applied.
// The overlay appends ours after those, so a stack refreshed against the bare
// source would not apply in the real build.
const sourceExpression = `
{ flakeRef, package, packages, attribute, kernel }:
let
  # A Git reference leaves out ignored files, the worktrees among them.
  flake = builtins.getFlake flakeRef;
  inherit (flake.inputs.nixpkgs) lib;
  pkgs = import flake.inputs.nixpkgs {
    config.allowUnfree = true;
    overlays = [ (lib.getAttrFromPath (lib.splitString "." attribute) flake) ];
  };
  directory = "${packages}/${package}";
  recipe = "${flake}/${directory}/default.nix";
  selected =
    if pkgs ? ${package} then
      pkgs.${package}
    # A recipe the overlay does not name is a kernel module, called from the
    # kernel package set the hosts run.
    else if builtins.pathExists recipe then
      pkgs.${kernel}.callPackage recipe { }
    else
      throw "nix-patch-stack: ${package} is neither in the overlay nor a recipe in ${directory}";
  ours = patch: builtins.match ".*/${lib.escapeRegex directory}/patches/[^/]+" (toString patch) != null;
in
pkgs.stdenvNoCC.mkDerivation (
  {
    name = "${package}-patch-base";
    inherit (selected) src;
    patches = builtins.filter (patch: !ours patch) (selected.patches or [ ]);
    phases = [
      "unpackPhase"
      "patchPhase"
      "installPhase"
    ];
    installPhase = "cp -R . $out";
    preferLocalBuild = true;
    allowSubstitutes = false;
  }
  // lib.filterAttrs (_: value: value != null) {
    unpackPhase = selected.unpackPhase or null;
    sourceRoot = selected.sourceRoot or null;
    patchFlags = selected.patchFlags or null;
  }
)
`

type overlay struct {
	root, packages, worktrees string
	// The flake output holding the overlay, and the kernel package set that
	// builds recipes the overlay does not name.
	attribute, kernel string
}

// setting reads a configuration variable, falling back to its default.
func setting(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// local reads a configuration variable naming a directory inside the checkout.
func local(name, fallback string) (string, error) {
	value := filepath.Clean(setting(name, fallback))
	if !filepath.IsLocal(value) {
		return "", fmt.Errorf("%s must be a path inside the checkout: %q", name, value)
	}
	return value, nil
}

// findOverlay locates the checkout from the working directory.
func findOverlay() (*overlay, error) {
	directory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, "flake.nix")); err == nil {
			// Nix rejects flake paths with symlink components, such as macOS's /tmp.
			root, err := filepath.EvalSymlinks(directory)
			if err != nil {
				return nil, err
			}
			packages, err := local("OVERLAY_PACKAGES", "pkgs")
			if err != nil {
				return nil, err
			}
			worktrees, err := local("OVERLAY_WORKTREES", filepath.Join(".patch-worktrees", packages))
			if err != nil {
				return nil, err
			}
			return &overlay{
				root:      root,
				packages:  filepath.Join(root, packages),
				worktrees: filepath.Join(root, worktrees),
				attribute: setting("OVERLAY_ATTRIBUTE", "overlays.default"),
				kernel:    setting("OVERLAY_KERNEL", "linuxPackages_latest"),
			}, nil
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			return nil, errors.New("no flake.nix here or above; run inside the checkout")
		}
		directory = parent
	}
}

func (o *overlay) patches(pkg string) string  { return filepath.Join(o.packages, pkg, "patches") }
func (o *overlay) worktree(pkg string) string { return filepath.Join(o.worktrees, pkg) }

// relative shortens a path under the checkout for display.
func (o *overlay) relative(path string) string {
	if rel, err := filepath.Rel(o.root, path); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return path
}

// stacks lists the packages that carry a patches directory.
func (o *overlay) stacks() ([]string, error) {
	entries, err := os.ReadDir(o.packages)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if info, err := os.Stat(o.patches(entry.Name())); err == nil && info.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func validPackage(pkg string) error {
	if !packagePattern.MatchString(pkg) {
		return fmt.Errorf("not a package name: %q", pkg)
	}
	return nil
}

// known rejects a package without a stack, for the commands that must not
// conjure one up from a typo.
func (o *overlay) known(pkg string) error {
	if err := validPackage(pkg); err != nil {
		return err
	}
	if info, err := os.Stat(o.patches(pkg)); err != nil || !info.IsDir() {
		return fmt.Errorf("no patch stack at %s", o.relative(o.patches(pkg)))
	}
	return nil
}

// patchNames returns a stack in the order Nix applies it: by file name.
func patchNames(directory string) ([]string, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		// The overlay applies every file here, so a stray one is an error
		// rather than something to skip.
		if !patchPattern.MatchString(entry.Name()) {
			return nil, fmt.Errorf("%s: patches must be named NNNN-description.patch", filepath.Join(directory, entry.Name()))
		}
		names = append(names, entry.Name())
	}
	return names, nil
}

func hasWorktree(worktree string) bool {
	_, err := os.Stat(filepath.Join(worktree, marker))
	return err == nil
}

// stack returns the patches and how many of them the worktree has applied.
func stack(worktree, patches string) (names []string, applied int, err error) {
	names, err = patchNames(patches)
	if err != nil {
		return nil, 0, err
	}
	content, err := os.ReadFile(filepath.Join(worktree, ".pc", "applied-patches"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, 0, err
	}
	pushed := strings.Fields(string(content))
	if len(pushed) > len(names) || !slices.Equal(pushed, names[:len(pushed)]) {
		return nil, 0, fmt.Errorf("%s has patches applied that the stack no longer has in that order; discard it", worktree)
	}
	return names, len(pushed), nil
}

// quilt prepares a Quilt command in a worktree. Quilt wants a series file; the
// stack's order is its file names, so the series is generated, never kept.
func quilt(worktree, patches string, args ...string) (*exec.Cmd, error) {
	names, err := patchNames(patches)
	if err != nil {
		return nil, err
	}
	series := filepath.Join(worktree, ".quilt-series")
	if err := os.WriteFile(series, []byte(strings.Join(append(names, ""), "\n")), 0o644); err != nil {
		return nil, err
	}
	command := exec.Command("quilt", args...)
	command.Dir = worktree
	command.Env = quiltEnvironment(worktree, patches)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command, nil
}

func quiltEnvironment(worktree, patches string) []string {
	return append(os.Environ(),
		"LC_ALL=C",
		// The operator's own quiltrc must not change what a refresh writes.
		"QUILTRC=/dev/null",
		"QUILT_PC=.pc",
		"QUILT_PATCH_OPTS=",
		"QUILT_PATCHES="+patches,
		"QUILT_SERIES="+filepath.Join(worktree, ".quilt-series"),
		// Timestamps and index lines would change on every refresh.
		"QUILT_NO_DIFF_INDEX=1",
		"QUILT_NO_DIFF_TIMESTAMPS=1",
	)
}

// run runs Quilt in a package's worktree, echoing the command.
func (o *overlay) run(pkg string, args ...string) error {
	command, err := quilt(o.worktree(pkg), o.patches(pkg), args...)
	if err != nil {
		return err
	}
	echo(command.Args)
	return command.Run()
}

// source builds the tree a package's stack applies to and returns its store path.
func (o *overlay) source(pkg string) (string, error) {
	step("Fetching the %s source the flake locks", pkg)
	reference := url.URL{Scheme: "git+file", Path: o.root}
	command := exec.Command("nix", "build", "--impure", "--no-link", "--print-out-paths",
		"--expr", sourceExpression,
		"--argstr", "flakeRef", reference.String(),
		"--argstr", "package", pkg,
		"--argstr", "packages", filepath.ToSlash(o.relative(o.packages)),
		"--argstr", "attribute", o.attribute,
		"--argstr", "kernel", o.kernel)
	command.Dir = o.root
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("nix build: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

// copyTree makes a writable copy of a source tree; the store's is read-only.
func copyTree(source, destination string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a source directory: %s", source)
	}
	return os.CopyFS(destination, os.DirFS(source))
}

// setup returns a package's worktree, creating it with the whole stack applied
// if it is missing. supplied overrides the locked source.
func (o *overlay) setup(pkg, supplied string) (string, error) {
	if err := validPackage(pkg); err != nil {
		return "", err
	}
	worktree := o.worktree(pkg)
	if hasWorktree(worktree) {
		if supplied != "" {
			return "", fmt.Errorf("%s already has a worktree; discard it to start from another source", pkg)
		}
		return worktree, nil
	}
	if _, err := os.Stat(worktree); err == nil {
		return "", fmt.Errorf("%s exists but is not a worktree of this tool", worktree)
	}

	source := supplied
	if source == "" {
		var err error
		if source, err = o.source(pkg); err != nil {
			return "", err
		}
	}
	source, err := filepath.Abs(source)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(o.worktrees, 0o755); err != nil {
		return "", err
	}
	// Copy beside the destination and rename, so an interrupted copy never
	// passes for a worktree.
	temporary, err := os.MkdirTemp(o.worktrees, ".setup-"+pkg+".")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temporary)
	staged := filepath.Join(temporary, pkg)
	if err := copyTree(source, staged); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(staged, marker), []byte(source+"\n"), 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(staged, worktree); err != nil {
		return "", err
	}

	names, err := patchNames(o.patches(pkg))
	if err != nil {
		return "", err
	}
	if len(names) > 0 {
		// Applied in place: a stack that stops applying after an update is
		// repaired in this worktree, so it has to survive the failure.
		if err := o.run(pkg, "push", "-a"); err != nil {
			return "", fmt.Errorf("the stack stopped applying; the worktree is kept at the last good patch.\n"+
				"Force the next one with `nix-patch-stack quilt %[1]s push -f`, fix the rejects, then `nix-patch-stack refresh %[1]s`", pkg)
		}
	}
	done("Prepared %s", o.relative(worktree))
	return worktree, nil
}

// refreshAll regenerates stacks against the locked source, in scratch copies:
// the checkout is only written once every patch of every package has applied.
func (o *overlay) refreshAll(packages []string) error {
	temporary, err := os.MkdirTemp("", "overlay-refresh.")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temporary)

	type result struct{ label, target, refreshed string }
	var results []result
	for _, pkg := range packages {
		names, err := patchNames(o.patches(pkg))
		if err != nil {
			return err
		}
		if len(names) == 0 {
			continue
		}
		source, err := o.source(pkg)
		if err != nil {
			return err
		}
		// Quilt names the directory in the patch headers, so it is the package's.
		worktree := filepath.Join(temporary, "worktrees", pkg)
		patches := filepath.Join(temporary, "patches", pkg)
		if err := errors.Join(copyTree(source, worktree), copyTree(o.patches(pkg), patches)); err != nil {
			return err
		}
		for _, name := range names {
			for _, args := range [][]string{{"push", name}, {"refresh"}} {
				command, err := quilt(worktree, patches, args...)
				if err != nil {
					return err
				}
				var log bytes.Buffer
				command.Stdout, command.Stderr = &log, &log
				if err := command.Run(); err != nil {
					os.Stderr.Write(log.Bytes())
					return fmt.Errorf("%s/%s no longer applies; nothing was written.\n"+
						"Repair it with `nix-patch-stack discard %[1]s` and `nix-patch-stack setup %[1]s`", pkg, name)
				}
			}
			results = append(results, result{pkg + "/" + name, filepath.Join(o.patches(pkg), name), filepath.Join(patches, name)})
		}
	}

	changed := 0
	for _, r := range results {
		before, err := os.ReadFile(r.target)
		if err != nil {
			return err
		}
		after, err := os.ReadFile(r.refreshed)
		if err != nil {
			return err
		}
		if bytes.Equal(before, after) {
			fmt.Printf("  %s %s\n", stdout.paint(dim, "="), stdout.paint(dim, r.label))
			continue
		}
		if err := os.WriteFile(r.target, after, 0o644); err != nil {
			return err
		}
		changed++
		fmt.Printf("  %s %s\n", stdout.paint(yellow, "~"), r.label)
	}
	done("%d of %d patches rewritten", changed, len(results))
	return nil
}
