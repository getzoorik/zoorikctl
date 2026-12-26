package upgrade

import (
	"context"
	"strings"
)

// krewUpgrade has Krew upgrade the zoorik plugin in the Krew root it runs from. Krew fails when its index offers no
// newer zoorik; that is no failure of the upgrade, and the release zoorikctl then reports says so.
func krewUpgrade(ctx context.Context, root string, log func(string)) error {
	_, printed, err := run(ctx, log, []string{"KREW_ROOT=" + root}, "kubectl", "krew", "upgrade", "zoorik")
	if strings.Contains(printed, "the newest version is already installed") {
		return nil
	}
	return err
}
