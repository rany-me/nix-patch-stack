// nix-patch-stack edits the patch stacks of a flake's Nixpkgs overlay with Quilt. Each
// stack gets a throwaway worktree of the package's locked source, where patches
// are pushed, edited and refreshed back into pkgs/<package>/patches.
package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/google/shlex"
)

const (
	bold   = "1"
	dim    = "2"
	red    = "31"
	green  = "32"
	yellow = "33"
	cyan   = "36"
)

// palette colours text for one stream, and only when that stream is a terminal.
type palette bool

func paletteFor(file *os.File) palette {
	info, err := file.Stat()
	return palette(err == nil && info.Mode()&os.ModeCharDevice != 0 &&
		os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb")
}

func (p palette) paint(style, text string) string {
	if !p || text == "" {
		return text
	}
	return "\x1b[" + style + "m" + text + "\x1b[0m"
}

var stdout, stderr = paletteFor(os.Stdout), paletteFor(os.Stderr)

// Progress goes to stderr so that stdout stays what a command was asked for.
func step(format string, args ...any) {
	fmt.Fprintln(os.Stderr, stderr.paint(cyan, "::"), fmt.Sprintf(format, args...))
}

func done(format string, args ...any) {
	fmt.Fprintln(os.Stderr, stderr.paint(green, "ok"), fmt.Sprintf(format, args...))
}

func echo(args []string) {
	fmt.Fprintln(os.Stderr, stderr.paint(dim, "$ "+strings.Join(args, " ")))
}

type usageError struct{ error }

type command struct {
	name, arguments, summary string
	// detail is shown by `nix-patch-stack help NAME` only.
	detail   string
	min, max int // max < 0: any number
	run      func(o *overlay, args []string) error
}

type group struct {
	title    string
	commands []command
}

var groups = []group{
	{"Look", []command{
		{"list", "", "Show every stack and its worktree", "", 0, 0, list},
		{"status", "PACKAGE", "Show a stack patch by patch", "", 1, 1, status},
	}},
	{"Edit", []command{
		{"setup", "PACKAGE [SOURCE]", "Make a worktree with the stack applied",
			"SOURCE is an unpacked source directory to use instead of the one the flake locks.\n" +
				"Every other command makes the worktree on demand.", 1, 2, setup},
		{"new", "PACKAGE NAME [FILE...]", "Start a patch on top of the stack",
			"NAME is a description such as fix-build, numbered for you, or a full\n" +
				"NNNN-description.patch. FILEs are tracked in the new patch.", 2, -1, newPatch},
		{"select", "PACKAGE PATCH", "Make an existing patch the current one",
			"Pops or pushes until PATCH is on top, so that edit and refresh change it.", 2, 2, selectPatch},
		{"edit", "PACKAGE FILE...", "Track files in the current patch and open them",
			"FILEs are relative to the worktree. EDITOR defaults to vi.", 2, -1, edit},
		{"refresh", "PACKAGE", "Write the worktree's changes into the current patch", "", 1, 1, refresh},
		{"discard", "PACKAGE", "Delete a worktree, unrefreshed edits included", "", 1, 1, discard},
	}},
	{"Maintain", []command{
		{"refresh-all", "[PACKAGE...]", "Regenerate stacks against the locked source",
			"Run after a flake update. Works in scratch copies and leaves the worktrees alone;\n" +
				"nothing is written unless every patch still applies.", 0, -1, refreshAll},
	}},
	{"Escape hatches", []command{
		{"quilt", "PACKAGE ARGS...", "Run any Quilt command in a worktree", "", 2, -1, rawQuilt},
		{"shell", "PACKAGE", "Open a shell in a worktree with Quilt configured",
			"SHELL defaults to /bin/sh. Plain `quilt` works inside it.", 1, 1, shell},
	}},
}

func find(name string) *command {
	for _, g := range groups {
		for i := range g.commands {
			if g.commands[i].name == name {
				return &g.commands[i]
			}
		}
	}
	return nil
}

func help(name string) error {
	heading := func(text string) string { return stdout.paint(bold, text) }
	if name != "" {
		c := find(name)
		if c == nil {
			return usageError{fmt.Errorf("unknown command %q", name)}
		}
		fmt.Printf("%s\n\n%s\n  %s\n", c.summary, heading("Usage"),
			stdout.paint(cyan, strings.TrimSpace("nix-patch-stack "+c.name+" "+c.arguments)))
		if c.detail != "" {
			fmt.Printf("\n%s\n", c.detail)
		}
		return nil
	}

	width := 0
	for _, g := range groups {
		for _, c := range g.commands {
			width = max(width, len(c.name)+1+len(c.arguments))
		}
	}
	fmt.Printf("Edit the patch stacks under %s/ with Quilt.\n\n%s\n  %s\n", packagesDirectory(), heading("Usage"),
		stdout.paint(cyan, "nix-patch-stack COMMAND [ARGS...]"))
	for _, g := range groups {
		fmt.Printf("\n%s\n", heading(g.title))
		for _, c := range g.commands {
			pad := strings.Repeat(" ", width-len(c.name)-1-len(c.arguments))
			fmt.Printf("  %s %s%s  %s\n", stdout.paint(cyan, c.name), stdout.paint(dim, c.arguments), pad, c.summary)
		}
	}
	fmt.Printf("\n%s\n  %s\n", heading("A new patch"), stdout.paint(dim,
		"nix-patch-stack new ppp fix-timeout pppd/main.c   # start it and track a file\n"+
			"  nix-patch-stack edit ppp pppd/main.c              # change the file\n"+
			"  nix-patch-stack refresh ppp                       # write pkgs/ppp/patches/NNNN-fix-timeout.patch"))
	fmt.Printf("\n%s\n  %s\n", heading("Environment"), stdout.paint(dim,
		"OVERLAY_PACKAGES   package directories, from the flake root (pkgs)\n"+
			"  OVERLAY_WORKTREES  where worktrees go (.patch-worktrees/$OVERLAY_PACKAGES)\n"+
			"  OVERLAY_ATTRIBUTE  flake output holding the overlay (overlays.default)\n"+
			"  OVERLAY_KERNEL     package set for kernel module recipes (linuxPackages_latest)"))
	fmt.Printf("\n%s for the details of one command.\n", stdout.paint(cyan, "nix-patch-stack help COMMAND"))
	return nil
}

// packagesDirectory is the configured package directory, for help text only.
func packagesDirectory() string { return setting("OVERLAY_PACKAGES", "pkgs") }

func main() {
	err := dispatch(os.Args[1:])
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, stderr.paint(bold+";"+red, "error:"), err)
	var usage usageError
	if errors.As(err, &usage) {
		os.Exit(2)
	}
	os.Exit(1)
}

func dispatch(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		return help("")
	}
	if args[0] == "help" {
		if len(args) > 2 {
			return usageError{errors.New("usage: nix-patch-stack help [COMMAND]")}
		}
		return help(strings.Join(args[1:], ""))
	}
	c := find(args[0])
	if c == nil {
		return usageError{fmt.Errorf("unknown command %q; see nix-patch-stack help", args[0])}
	}
	args = args[1:]
	// Quilt's own flags, -h included, pass through untouched.
	if c.name != "quilt" && (slices.Contains(args, "-h") || slices.Contains(args, "--help")) {
		return help(c.name)
	}
	if len(args) < c.min || (c.max >= 0 && len(args) > c.max) {
		return usageError{fmt.Errorf("usage: %s", strings.TrimSpace("nix-patch-stack "+c.name+" "+c.arguments))}
	}
	o, err := findOverlay()
	if err != nil {
		return err
	}
	err = c.run(o, args)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		// The child already said what went wrong.
		os.Exit(exit.ExitCode())
	}
	return err
}

func list(o *overlay, _ []string) error {
	packages, err := o.stacks()
	if err != nil {
		return err
	}
	width := len("PACKAGE")
	for _, pkg := range packages {
		width = max(width, len(pkg))
	}
	fmt.Println(stdout.paint(dim, fmt.Sprintf("%-*s  %7s  %s", width, "PACKAGE", "PATCHES", "WORKTREE")))
	for _, pkg := range packages {
		state := stdout.paint(dim, "-")
		names, applied, err := stack(o.worktree(pkg), o.patches(pkg))
		switch {
		case err != nil:
			state = stdout.paint(red, "broken: "+err.Error())
		case hasWorktree(o.worktree(pkg)) && applied == len(names):
			state = stdout.paint(green, "all applied")
		case hasWorktree(o.worktree(pkg)):
			state = stdout.paint(yellow, fmt.Sprintf("%d of %d applied", applied, len(names)))
		}
		fmt.Printf("%s  %7d  %s\n", stdout.paint(bold, fmt.Sprintf("%-*s", width, pkg)), len(names), state)
	}
	return nil
}

func status(o *overlay, args []string) error {
	pkg := args[0]
	if err := o.known(pkg); err != nil {
		return err
	}
	worktree := o.worktree(pkg)
	names, applied, err := stack(worktree, o.patches(pkg))
	if err != nil {
		return err
	}
	present := hasWorktree(worktree)
	fmt.Println(stdout.paint(bold+";"+cyan, pkg))
	if present {
		fmt.Printf("  worktree  %s\n", o.relative(worktree))
		if source, err := os.ReadFile(filepath.Join(worktree, marker)); err == nil {
			fmt.Printf("  source    %s\n", stdout.paint(dim, strings.TrimSpace(string(source))))
		}
	} else {
		fmt.Printf("  worktree  %s\n", stdout.paint(dim, "none; nix-patch-stack setup "+pkg))
	}
	if len(names) > 0 {
		fmt.Println()
	}
	for i, name := range names {
		switch {
		case !present:
			fmt.Printf("  %s %s\n", stdout.paint(dim, "-"), name)
		case i == applied-1:
			fmt.Printf("  %s %s  %s\n", stdout.paint(bold+";"+cyan, ">"), stdout.paint(bold, name), stdout.paint(cyan, "current"))
		case i < applied:
			fmt.Printf("  %s %s\n", stdout.paint(green, "+"), name)
		default:
			fmt.Printf("  %s %s  %s\n", stdout.paint(yellow, "-"), stdout.paint(dim, name), stdout.paint(yellow, "not applied"))
		}
	}
	return nil
}

func setup(o *overlay, args []string) error {
	_, err := o.setup(args[0], strings.Join(args[1:], ""))
	return err
}

func newPatch(o *overlay, args []string) error {
	pkg, name := args[0], args[1]
	if _, err := o.setup(pkg, ""); err != nil {
		return err
	}
	patches := o.patches(pkg)
	names, applied, err := stack(o.worktree(pkg), patches)
	if err != nil {
		return err
	}
	// Nix applies the stack by file name, so a new patch takes the next number.
	next := 1
	if len(names) > 0 {
		last, _ := strconv.Atoi(patchPattern.FindStringSubmatch(names[len(names)-1])[1])
		next = last + 1
	}
	if !patchPattern.MatchString(name) {
		name = fmt.Sprintf("%04d-%s.patch", next, strings.TrimSuffix(name, ".patch"))
	}
	if !patchPattern.MatchString(name) {
		return usageError{fmt.Errorf("NAME must be a description or NNNN-description.patch: %q", args[1])}
	}
	if len(names) > 0 && name <= names[len(names)-1] {
		return fmt.Errorf("%s would not sort after %s", name, names[len(names)-1])
	}

	if applied < len(names) {
		if err := o.run(pkg, "push", "-a"); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(patches, 0o755); err != nil {
		return err
	}
	if err := o.run(pkg, "new", name); err != nil {
		return err
	}
	// The series is rebuilt from the directory, so the patch needs its file now.
	if err := os.WriteFile(filepath.Join(patches, name), nil, 0o644); err != nil {
		return err
	}
	if len(args) > 2 {
		if err := o.run(pkg, append([]string{"add"}, args[2:]...)...); err != nil {
			return err
		}
	}
	done("Started %s; edit, then `nix-patch-stack refresh %s`", o.relative(filepath.Join(patches, name)), pkg)
	return nil
}

func selectPatch(o *overlay, args []string) error {
	pkg, patch := args[0], args[1]
	if err := o.known(pkg); err != nil {
		return err
	}
	if _, err := o.setup(pkg, ""); err != nil {
		return err
	}
	names, applied, err := stack(o.worktree(pkg), o.patches(pkg))
	if err != nil {
		return err
	}
	index := slices.Index(names, patch)
	switch {
	case index < 0:
		return fmt.Errorf("%s has no patch %s", pkg, patch)
	case index == applied-1:
		done("%s is already current", patch)
		return nil
	case index < applied:
		return o.run(pkg, "pop", patch)
	}
	return o.run(pkg, "push", patch)
}

func edit(o *overlay, args []string) error {
	pkg, files := args[0], args[1:]
	editor := os.Getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	words, err := shlex.Split(editor)
	if err != nil || len(words) == 0 {
		return fmt.Errorf("cannot run EDITOR %q", editor)
	}
	worktree, err := o.setup(pkg, "")
	if err != nil {
		return err
	}
	_, applied, err := stack(worktree, o.patches(pkg))
	if err != nil {
		return err
	}
	if applied == 0 {
		return fmt.Errorf("no current patch; start one with `nix-patch-stack new %s NAME`", pkg)
	}

	// A file has to be tracked before it changes, or the patch misses the edit.
	tracked, err := quilt(worktree, o.patches(pkg), "files")
	if err != nil {
		return err
	}
	tracked.Stdout = nil
	output, err := tracked.Output()
	if err != nil {
		return err
	}
	var untracked []string
	for _, file := range files {
		if !slices.Contains(strings.Split(string(output), "\n"), file) {
			untracked = append(untracked, file)
		}
	}
	if len(untracked) > 0 {
		if err := o.run(pkg, append([]string{"add"}, untracked...)...); err != nil {
			return err
		}
	}

	command := exec.Command(words[0], append(words[1:], files...)...)
	command.Dir = worktree
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command.Run()
}

func refresh(o *overlay, args []string) error {
	if _, err := o.setup(args[0], ""); err != nil {
		return err
	}
	return o.run(args[0], "refresh")
}

func refreshAll(o *overlay, args []string) error {
	packages := slices.Compact(slices.Sorted(slices.Values(args)))
	for _, pkg := range packages {
		if err := o.known(pkg); err != nil {
			return err
		}
	}
	if len(packages) == 0 {
		var err error
		if packages, err = o.stacks(); err != nil {
			return err
		}
	}
	return o.refreshAll(packages)
}

func rawQuilt(o *overlay, args []string) error {
	if _, err := o.setup(args[0], ""); err != nil {
		return err
	}
	return o.run(args[0], args[1:]...)
}

func shell(o *overlay, args []string) error {
	pkg := args[0]
	worktree, err := o.setup(pkg, "")
	if err != nil {
		return err
	}
	// Leave a series behind for the Quilt commands typed in the shell.
	if _, err := quilt(worktree, o.patches(pkg)); err != nil {
		return err
	}
	program := os.Getenv("SHELL")
	if program == "" {
		program = "/bin/sh"
	}
	step("Quilt shell for %s in %s; exit to leave", pkg, o.relative(worktree))
	command := exec.Command(program)
	command.Dir = worktree
	command.Env = quiltEnvironment(worktree, o.patches(pkg))
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	return command.Run()
}

func discard(o *overlay, args []string) error {
	if err := validPackage(args[0]); err != nil {
		return err
	}
	worktree := o.worktree(args[0])
	if !hasWorktree(worktree) {
		return fmt.Errorf("%s has no worktree", args[0])
	}
	if err := os.RemoveAll(worktree); err != nil {
		return err
	}
	done("Removed %s", o.relative(worktree))
	return nil
}
