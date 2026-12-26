package upgrade

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

// Tap is the Homebrew tap zoorikctl's formula is in.
const Tap = "getzoorik/tap"

// brewEnv keeps Homebrew to the one upgrade: no refresh of every tap, no hints and no question. HOMEBREW_NO_ASK
// replaces --yes, which older Homebrew refuses.
var brewEnv = []string{"HOMEBREW_NO_AUTO_UPDATE=1", "HOMEBREW_NO_ENV_HINTS=1", "HOMEBREW_NO_ASK=1"}

// refreshTap brings Zoorik's tap, and only it, up to date in the Homebrew at prefix. brew --repository names a tap's
// folder whether or not the tap was added, so a missing folder is a tap this Homebrew does not have.
func refreshTap(ctx context.Context, prefix string, log func(string)) error {
	tap, _, err := run(ctx, log, brewEnv, brew(prefix), "--repository", Tap)
	dir := strings.TrimSpace(tap)
	if err == nil {
		if _, missing := os.Stat(dir); errors.Is(missing, fs.ErrNotExist) {
			return refusal.New(refusal.CodeApply, "This Homebrew does not have zoorikctl's tap, "+Tap+".",
				"Add it and trust it with brew tap "+Tap+" && brew trust "+Tap+", then run this command again. "+
					"Nothing has been changed.")
		}
		_, _, err = run(ctx, log, nil, "git", "-C", dir, "pull", "--ff-only", "--quiet")
	}
	if err != nil {
		return failed("Homebrew could not refresh the "+Tap+" tap.", true)
	}
	return nil
}

// brewUpgrade upgrades zoorikctl with the Homebrew at prefix.
func brewUpgrade(ctx context.Context, prefix string, log func(string)) error {
	_, _, err := run(ctx, log, brewEnv, brew(prefix), "upgrade", Tap+"/zoorikctl")
	return err
}

func brew(prefix string) string {
	return filepath.Join(prefix, "bin", "brew")
}
