package upgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

func TestDetectNamesHowZoorikctlWasInstalled(t *testing.T) {
	krewRoot, home := realDir(t), realDir(t)
	t.Setenv("KREW_ROOT", krewRoot)
	t.Setenv("HOME", home)
	defaultKrew := filepath.Join(home, ".krew")
	if err := os.Mkdir(defaultKrew, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		path string
		want Channel
	}{
		{"/opt/homebrew/Cellar/zoorikctl/0.13.0/bin/zoorikctl", Channel{Kind: Homebrew, Root: "/opt/homebrew"}},
		{"/usr/local/Cellar/zoorikctl/0.13.0/bin/zoorikctl", Channel{Kind: Homebrew, Root: "/usr/local"}},
		{"/home/linuxbrew/.linuxbrew/Cellar/zoorikctl/0.13.0/bin/zoorikctl",
			Channel{Kind: Homebrew, Root: "/home/linuxbrew/.linuxbrew"}},
		{`C:\Users\me\scoop\apps\zoorikctl\0.13.0\zoorikctl.exe`, Channel{Kind: Scoop}},
		{`D:\Tools\Scoop\apps\zoorikctl\0.13.0\zoorikctl.exe`, Channel{Kind: Scoop}},
		{"/c/Users/me/scoop/apps/zoorikctl/0.13.0/zoorikctl.exe", Channel{Kind: Scoop}},
		{filepath.Join(krewRoot, "store", "zoorik", "v0.13.0", "zoorikctl"), Channel{Kind: Krew, Root: krewRoot}},
		{filepath.Join(defaultKrew, "store", "zoorik", "v0.13.0", "zoorikctl"), Channel{Kind: Krew, Root: defaultKrew}},
		{filepath.Join(krewRoot, "store", "zoorikother", "v0.13.0", "zoorikctl"), Channel{Kind: Installer}},
		{"/usr/local/bin/zoorikctl", Channel{Kind: Installer}},
		{filepath.Join(home, ".local", "bin", "zoorikctl"), Channel{Kind: Installer}},
		{`C:\Users\me\AppData\Local\Programs\zoorikctl\zoorikctl.exe`, Channel{Kind: Installer}},
	} {
		check.want.Binary = check.path
		if got := detect(check.path); got != check.want {
			t.Errorf("detect(%s) = %+v, want %+v", check.path, got, check.want)
		}
	}
}

func TestFindFollowsLinksToTheInstalledBinary(t *testing.T) {
	dir := realDir(t)
	cellar := placeFile(t, filepath.Join(dir, "homebrew", "Cellar", "zoorikctl", "0.13.0", "bin", "zoorikctl"))
	brewLink := linkTo(t, cellar, filepath.Join(dir, "homebrew", "bin", "zoorikctl"))
	t.Setenv("KREW_ROOT", filepath.Join(dir, "krew"))
	store := placeFile(t, filepath.Join(dir, "krew", "store", "zoorik", "v0.13.0", "zoorikctl"))
	krewLink := linkTo(t, store, filepath.Join(dir, "krew", "bin", "kubectl-zoorik"))

	for link, want := range map[string]struct {
		channel  Channel
		upgraded string
	}{
		brewLink: {Channel{Kind: Homebrew, Binary: cellar, Root: filepath.Join(dir, "homebrew")}, brewLink},
		krewLink: {Channel{Kind: Krew, Binary: store, Root: filepath.Join(dir, "krew")}, krewLink},
		cellar:   {Channel{Kind: Homebrew, Binary: cellar, Root: filepath.Join(dir, "homebrew")}, brewLink},
	} {
		channel, err := Find(func() (string, error) { return link, nil })
		if err != nil || channel != want.channel || channel.upgraded() != want.upgraded {
			t.Errorf("Find(%s) = %+v (upgraded %s), %v; want %+v (upgraded %s)", link, channel,
				channel.upgraded(), err, want.channel, want.upgraded)
		}
	}

	var refused *refusal.Refusal
	if _, err := Find(func() (string, error) { return filepath.Join(dir, "gone"), nil }); !errors.As(err, &refused) {
		t.Fatalf("a missing binary: %v", err)
	}
}

func TestRunLetsAnInterruptedProgramFinishItsCleanUp(t *testing.T) {
	dir := t.TempDir()
	program, ready, cleaned := filepath.Join(dir, "program"), filepath.Join(dir, "ready"), filepath.Join(dir, "cleaned")
	write(t, program, "#!/bin/sh\ntrap 'sleep 0.3; echo done > "+cleaned+"; exit 130' INT\ntouch "+ready+
		"\nwhile :; do sleep 0.05; done\n")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(ready); err == nil {
				cancel()
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	if _, _, err := run(ctx, func(string) {}, nil, program); err == nil {
		t.Fatal("an interrupted program reported success")
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Fatalf("the program was stopped before its clean-up finished: %v", err)
	}
}

// realDir is a temporary folder named with every link resolved, as the paths the running binary resolves to are.
func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func placeFile(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func linkTo(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link
}
