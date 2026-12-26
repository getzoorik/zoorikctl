package upgrade

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
)

// Kind is how zoorikctl was installed, named as a person reads it.
type Kind string

const (
	Homebrew  Kind = "Homebrew"
	Scoop     Kind = "Scoop"
	Krew      Kind = "Krew"
	Installer Kind = "the Zoorik installer"
)

// interruptGrace is how long a program zoorikctl runs has to finish its clean-up once it is interrupted.
const interruptGrace = 5 * time.Second

// ScoopUpdate upgrades a zoorikctl Scoop installed. Scoop does not replace a program while it runs, so a person runs
// it.
const ScoopUpdate = "scoop update zoorikctl"

// Channel is how the running zoorikctl was installed, and so how it is upgraded.
type Channel struct {
	Kind Kind
	// Binary is the running zoorikctl, with every link resolved.
	Binary string
	// Root is Homebrew's prefix or Krew's root.
	Root string
}

// Find says how the zoorikctl that executable names was installed.
func Find(executable func() (string, error)) (Channel, error) {
	path, err := executable()
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		return Channel{}, refusal.New(refusal.CodeApply, "zoorikctl could not find the file it runs from.",
			"Install the latest release from "+ReleasesPage+". Nothing has been changed.").
			WithDetail("Reason: " + text.OneLine(err.Error()))
	}
	return detect(path), nil
}

func detect(path string) Channel {
	if prefix, _, found := strings.Cut(path, "/Cellar/zoorikctl/"); found {
		return Channel{Kind: Homebrew, Binary: path, Root: prefix}
	}
	if strings.Contains(strings.ToLower(strings.ReplaceAll(path, `\`, "/")), "scoop/apps/zoorikctl/") {
		return Channel{Kind: Scoop, Binary: path}
	}
	for _, root := range krewRoots() {
		if strings.HasPrefix(path, filepath.Join(root, "store", "zoorik")+string(filepath.Separator)) {
			return Channel{Kind: Krew, Binary: path, Root: root}
		}
	}
	return Channel{Kind: Installer, Binary: path}
}

// krewRoots are where Krew may keep its plugins: KREW_ROOT, and Krew's default, ~/.krew.
func krewRoots() []string {
	var candidates []string
	if root := os.Getenv("KREW_ROOT"); root != "" {
		candidates = append(candidates, root)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".krew"))
	}
	var roots []string
	for _, candidate := range candidates {
		if root, err := filepath.EvalSymlinks(candidate); err == nil {
			roots = append(roots, root)
		}
	}
	return roots
}

// Upgrade has the package manager that installed zoorikctl, Homebrew or Krew, upgrade it from installed to tag. The
// release the upgraded zoorikctl then reports decides, not how the package manager exits: Homebrew exits 0 and Krew
// fails when they do not offer tag yet, and Krew on Windows fails to remove the running copy once the new one is in
// place. What they print goes to log.
func (c Channel) Upgrade(ctx context.Context, installed, tag string, log func(string)) error {
	var err error
	if c.Kind == Homebrew {
		if err = refreshTap(ctx, c.Root, log); err != nil {
			return err
		}
		err = brewUpgrade(ctx, c.Root, log)
	} else {
		err = krewUpgrade(ctx, c.Root, log)
	}
	release, detail := reported(ctx, c.upgraded(), log)
	switch {
	case release == tag:
		return nil
	case release == installed && err == nil:
		return refusal.New(refusal.CodeControlPlane, string(c.Kind)+" does not offer "+tag+" yet.",
			"Nothing has been changed. Run this command again later.")
	case err != nil:
		return failed(string(c.Kind)+" could not upgrade zoorikctl.", false)
	}
	return refusal.New(refusal.CodeApply, "The upgraded zoorikctl at "+c.upgraded()+" does not run as "+tag+".",
		"Run this command again. If this repeats, share the log below with Zoorik support.").WithDetail(detail)
}

// upgraded is the binary that runs zoorikctl once it is upgraded: the link Homebrew or Krew keeps to their newest
// copy.
func (c Channel) upgraded() string {
	if c.Kind == Homebrew {
		return filepath.Join(c.Root, "bin", "zoorikctl")
	}
	return filepath.Join(c.Root, "bin", "kubectl-zoorik"+programSuffix(runtime.GOOS))
}

// reported runs binary's version command and returns the release it reports, with a line saying what it printed, or
// why it did not run.
func reported(ctx context.Context, binary string, log func(string)) (string, string) {
	printed, _, err := run(ctx, log, nil, binary, "version")
	if err != nil {
		return "", "Reason: " + text.OneLine(err.Error())
	}
	if words := strings.Fields(printed); len(words) > 1 && words[0] == "zoorikctl" {
		return words[1], "It printed: " + text.OneLine(printed)
	}
	return "", "It printed: " + text.OneLine(printed)
}

// run runs a program with env added to zoorikctl's own, writes the command and every line it prints to log, and
// returns what it printed on standard output and on standard error. When ctx ends, as on Ctrl-C, the program is
// interrupted and given interruptGrace to finish its own clean-up before it is stopped.
func run(ctx context.Context, log func(string), env []string, name string, args ...string) (string, string, error) {
	log("  $ " + strings.Join(slices.Concat(env, []string{name}, args), " "))
	command := exec.CommandContext(ctx, name, args...)
	command.Env = append(os.Environ(), env...)
	command.Cancel = func() error { return command.Process.Signal(os.Interrupt) }
	command.WaitDelay = interruptGrace
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	for _, printed := range []string{stdout.String(), stderr.String()} {
		for line := range strings.Lines(printed) {
			log("    " + strings.TrimRight(line, "\r\n"))
		}
	}
	if err != nil {
		log("    " + err.Error())
	}
	return stdout.String(), stderr.String(), err
}

// failed says that a package manager's step failed; what it printed is in the run log.
func failed(what string, unchanged bool) error {
	next := "What it printed is in the log below. Fix what it names, then run this command again."
	if unchanged {
		next += " Nothing has been changed."
	}
	return refusal.New(refusal.CodeApply, what, next)
}
