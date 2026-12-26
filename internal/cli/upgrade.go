package cli

import (
	"context"
	"flag"
	"os"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/ui"
	"github.com/getzoorik/zoorikctl/internal/upgrade"
)

// noticeWait is the most connect and disconnect wait to learn whether a newer release is out.
const noticeWait = 2 * time.Second

// The running binary and its version; tests replace them.
var (
	runningBinary  = os.Executable
	runningVersion = api.Version
)

func runUpgrade(ctx context.Context, args []string, s *session) error {
	set := flag.NewFlagSet("zoorikctl upgrade", flag.ContinueOnError)
	if parsed, err := parseCommon(set, args, s.streams.Out, s.streams.Err, &commonOptions{}); !parsed {
		return err
	}
	installed := runningVersion()
	if !upgrade.Released(installed) {
		return refusal.New(refusal.CodeNotSupported,
			"This zoorikctl is a development build, with no release to upgrade from.",
			"Install a release from "+upgrade.ReleasesPage+".")
	}
	channel, err := upgrade.Find(runningBinary)
	if err != nil {
		return err
	}
	upgrade.Tidy(channel.Binary)
	latest, err := upgrade.Latest(ctx)
	if err != nil {
		return err
	}
	out := s.out
	if !upgrade.Newer(latest, installed) {
		out.Success("zoorikctl " + latest + " is the latest release. Nothing to do.")
		return nil
	}

	out.Banner("Zoorik Upgrade")
	out.Section("Version")
	out.Success("Installed: " + installed + ", with " + string(channel.Kind))
	out.Success("Latest release: " + latest)
	out.Section("Upgrade")
	switch channel.Kind {
	case upgrade.Scoop:
		out.Warn("Scoop does not replace a program while it runs. To upgrade zoorikctl, run:")
		out.Dim(upgrade.ScoopUpdate)
		return &unfinished{code: refusal.CodeNotConfirmed}
	case upgrade.Installer:
		if err := replaceBinary(ctx, out, channel.Binary, latest); err != nil {
			return err
		}
	case upgrade.Homebrew, upgrade.Krew:
		spinner := out.Spin("Upgrading with " + string(channel.Kind))
		if err := channel.Upgrade(ctx, installed, latest, out.Log); err != nil {
			spinner.Stop()
			return err
		}
		spinner.Success("Upgraded with " + string(channel.Kind))
	}
	out.Success("zoorikctl " + latest + " is installed and runs")
	return nil
}

// replaceBinary downloads the release, checks it and puts it in place of binary.
func replaceBinary(ctx context.Context, out *ui.Printer, binary, tag string) error {
	staged, err := upgrade.Stage(binary)
	if err != nil {
		return err
	}
	defer staged.Discard()
	spinner := out.Spin("Downloading " + tag)
	archive, err := upgrade.Fetch(ctx, tag, out.Log)
	if err != nil {
		spinner.Stop()
		return err
	}
	checked := "Downloaded " + tag + " and checked its checksum"
	if archive.Signed {
		checked += " and Zoorik's signature"
	}
	spinner.Success(checked)
	if err := staged.Replace(ctx, archive, out.Log); err != nil {
		return err
	}
	out.Success("Replaced " + binary)
	return nil
}

// newerNotice starts looking up the latest release. The function it returns waits for the answer, until noticeWait
// after the start at most, and warns when a newer release is out; it prints nothing when the lookup fails or takes
// longer, and nothing for a development build.
func newerNotice(ctx context.Context) func(*ui.Printer) {
	installed := runningVersion()
	if !upgrade.Released(installed) {
		return func(*ui.Printer) {}
	}
	ctx, cancel := context.WithTimeout(ctx, noticeWait)
	found := make(chan string, 1)
	go func() {
		latest, _ := upgrade.Latest(ctx)
		found <- latest
	}()
	return func(out *ui.Printer) {
		defer cancel()
		select {
		case latest := <-found:
			if upgrade.Newer(latest, installed) {
				out.Warn("zoorikctl " + latest + " is out. Run zoorikctl upgrade first.")
			}
		case <-ctx.Done():
		}
	}
}
