package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getzoorik/zoorikctl/internal/ui"
	"github.com/getzoorik/zoorikctl/internal/upgrade"
)

func TestUpgradeSaysInOneLineThatTheLatestReleaseRuns(t *testing.T) {
	for _, installed := range []string{"v0.13.1", "v0.14.0"} {
		release := serveRelease(t, "v0.13.1", nil)
		binary := filepath.Join(realDir(t), "zoorikctl")
		writeScript(t, binary, versionScript(installed))
		pretend(t, installed, binary)
		code, stdout, stderr := runZoorikctl(t, "upgrade")
		if code != 0 || stdout != "  ✓ zoorikctl v0.13.1 is the latest release. Nothing to do.\n" || stderr != "" {
			t.Fatalf("%s: exit %d\nstdout %q\nstderr %q", installed, code, stdout, stderr)
		}
		if asked := release.paths(); !reflect.DeepEqual(asked, []string{"/latest"}) {
			t.Fatalf("%s: asked %v", installed, asked)
		}
	}
}

func TestUpgradeRefusesADevelopmentBuild(t *testing.T) {
	for _, installed := range []string{"dev", "v0.13.1-4-gabcdef"} {
		release := serveRelease(t, "v0.13.1", nil)
		pretend(t, installed, filepath.Join(realDir(t), "zoorikctl"))
		code, stdout, stderr := runZoorikctl(t, "upgrade")
		said := oneLine(stderr)
		if code != 11 || stdout != "" || !strings.Contains(said, "✕ This zoorikctl is a development build, with no "+
			"release to upgrade from.") || !strings.Contains(said, "https://github.com/getzoorik/zoorikctl/releases") ||
			len(release.paths()) > 0 {
			t.Fatalf("%s: exit %d, asked %v\nstdout %q\nstderr %q", installed, code, release.paths(), stdout, stderr)
		}
	}
}

func TestUpgradeTakesNoArguments(t *testing.T) {
	for _, args := range [][]string{{"upgrade", "now"}, {"upgrade", "--yes"}} {
		release := serveRelease(t, "v0.13.1", nil)
		pretend(t, "v0.13.0", filepath.Join(realDir(t), "zoorikctl"))
		if code, _, stderr := runZoorikctl(t, args...); code != 2 || len(release.paths()) > 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, stderr)
		}
	}
}

func TestUpgradeReplacesABinaryTheInstallerPutInPlace(t *testing.T) {
	asset := "zoorikctl_v0.13.1_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	identity := regexp.MustCompile(`(?m)^BUILD_IDENTITY='(.+)'$`).FindStringSubmatch(read(t, "../../install/install.sh"))
	if identity == nil {
		t.Fatal("install.sh names no BUILD_IDENTITY")
	}
	for _, check := range []struct {
		name     string
		archived string
		altered  bool
		cosign   string
		readOnly bool
		code     int
		said     []string
	}{
		{name: "checksum checked", code: 0, said: []string{"✓ Downloaded v0.13.1 and checked its checksum"}},
		{name: "signature checked", cosign: "echo Verified OK; exit 0", code: 0,
			said: []string{"✓ Downloaded v0.13.1 and checked its checksum and Zoorik's signature"}},
		{name: "checksum mismatch", altered: true, code: 8,
			said: []string{"its checksum does not match", "Nothing has been changed."}},
		{name: "checksum mismatch with a good signature", altered: true, cosign: "echo Verified OK; exit 0", code: 8,
			said: []string{"its checksum does not match", "Nothing has been changed."}},
		{name: "signature refused", cosign: "echo Verified OK; exit 1", code: 8,
			said: []string{"is not signed by Zoorik's release workflow", "Nothing has been changed."}},
		{name: "new binary does not run", archived: "#!/bin/sh\nexit 134\n", code: 8,
			said: []string{"✕ The downloaded zoorikctl v0.13.1 does not run on this machine.", "exit status 134",
				"Nothing has been changed."}},
		{name: "new binary reports another release", archived: versionScript("dev"), code: 8,
			said: []string{"✕ The downloaded zoorikctl v0.13.1 does not run on this machine.",
				"It printed: zoorikctl dev", "Nothing has been changed."}},
		{name: "folder not writable", readOnly: true, code: 6,
			said: []string{"may not write to", "sudo zoorikctl upgrade", "Nothing has been changed."}},
	} {
		t.Run(check.name, func(t *testing.T) {
			if check.readOnly && os.Geteuid() == 0 {
				t.Skip("root may write to any folder")
			}
			if check.archived == "" {
				check.archived = versionScript("v0.13.1")
			}
			archive := tarball(t, map[string]string{"zoorikctl": check.archived, "LICENSE": "Apache-2.0"})
			sums := fmt.Sprintf("%x  %s\n", sha256.Sum256(archive), asset)
			if check.altered {
				sums = fmt.Sprintf("%064x  %s\n", 0, asset)
			}
			release := serveRelease(t, "v0.13.1", map[string][]byte{asset: archive,
				"checksums.txt": []byte(sums), "checksums.txt.sig": []byte("sig"),
				"checksums.txt.pem": []byte("pem")})
			dir := realDir(t)
			binary := filepath.Join(dir, "zoorikctl")
			writeScript(t, binary, versionScript("v0.13.0"))
			pretend(t, "v0.13.0", binary)
			programs := map[string]string{}
			if check.cosign != "" {
				programs["cosign"] = `printf '%s\n' "$@" > "$(dirname "$0")/cosign-args"; ` + check.cosign
			}
			fakes := fakePrograms(t, programs)
			if check.readOnly {
				if err := os.Chmod(dir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			}

			code, stdout, stderr := runZoorikctl(t, "upgrade")
			said := oneLine(stdout + stderr)
			for _, line := range check.said {
				if !strings.Contains(said, line) {
					t.Errorf("missing %q", line)
				}
			}
			if code != check.code || strings.Contains(said, "Verified OK") {
				t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", code, check.code, stdout, stderr)
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != 1 {
				t.Errorf("left in the folder: %v", entries)
			}
			if check.code != 0 {
				if read(t, binary) != versionScript("v0.13.0") {
					t.Fatal("the binary was changed")
				}
				if strings.Contains(said, "✓ Replaced") || strings.Contains(said, "is installed and runs") {
					t.Fatalf("said it replaced the binary:\n%s", stdout)
				}
				if check.readOnly && !reflect.DeepEqual(release.paths(), []string{"/latest"}) {
					t.Fatalf("downloaded into a folder it may not write to: %v", release.paths())
				}
				return
			}
			want := "\nVersion\n  ✓ Installed: v0.13.0, with the Zoorik installer\n  ✓ Latest release: v0.13.1\n" +
				"\nUpgrade\n  " + check.said[0] + "\n  ✓ Replaced " + binary +
				"\n  ✓ zoorikctl v0.13.1 is installed and runs\n"
			if !strings.Contains(strings.SplitN(stdout, "\n", 3)[1], "Zoorik Upgrade") ||
				!strings.HasSuffix(stdout, want) || stderr != "" {
				t.Fatalf("stdout:\n%s\nwant it to end with:\n%s\nstderr:\n%s", stdout, want, stderr)
			}
			if read(t, binary) != versionScript("v0.13.1") {
				t.Fatal("the binary was not replaced")
			}
			if check.cosign != "" {
				args := strings.Split(read(t, filepath.Join(fakes, "cosign-args")), "\n")
				if args[0] != "verify-blob" || !containsAfter(args, "--certificate-identity-regexp", identity[1]) ||
					!containsAfter(args, "--certificate-oidc-issuer", "https://token.actions.githubusercontent.com") {
					t.Fatalf("cosign ran with %q", args)
				}
			}
		})
	}
}

func TestUpgradeHasHomebrewUpgradeIt(t *testing.T) {
	upgraded := "brew --repository getzoorik/tap auto=1 hints=1 ask=1\ngit -C <tap> pull --ff-only --quiet\n" +
		"brew upgrade getzoorik/tap/zoorikctl auto=1 hints=1 ask=1\n"
	for _, check := range []struct {
		name    string
		upgrade string
		noTap   bool
		code    int
		said    []string
		ran     string
	}{
		{name: "upgraded", upgrade: `ln -sf "$prefix/Cellar/zoorikctl/0.13.1/bin/zoorikctl" "$prefix/bin/zoorikctl"`,
			ran: upgraded},
		{name: "refused", upgrade: "echo 'Error: brew-failed-this' >&2; exit 1", code: 8, ran: upgraded,
			said: []string{"✕ Homebrew could not upgrade zoorikctl."}},
		{name: "not offered yet", upgrade: "echo 'Warning: getzoorik/tap/zoorikctl 0.13.0 already installed' >&2",
			code: 4, ran: upgraded, said: []string{"✕ Homebrew does not offer v0.13.1 yet.",
				"Nothing has been changed. Run this command again later."}},
		{name: "upgraded to another build", code: 8, ran: upgraded,
			upgrade: `ln -sf "$prefix/Cellar/zoorikctl/dev/bin/zoorikctl" "$prefix/bin/zoorikctl"`,
			said: []string{"does not run as v0.13.1.", "It printed: zoorikctl dev",
				"share the log below with Zoorik support"}},
		{name: "tap not added", noTap: true, code: 8, ran: "brew --repository getzoorik/tap auto=1 hints=1 ask=1\n",
			said: []string{"✕ This Homebrew does not have zoorikctl's tap, getzoorik/tap.",
				"brew tap getzoorik/tap && brew trust getzoorik/tap", "Nothing has been changed."}},
	} {
		t.Run(check.name, func(t *testing.T) {
			serveRelease(t, "v0.13.1", nil)
			prefix, tap := realDir(t), realDir(t)
			if check.noTap {
				tap = filepath.Join(tap, "Library", "Taps", "getzoorik", "homebrew-tap")
			}
			calls := filepath.Join(prefix, "calls")
			for _, version := range []string{"0.13.0", "0.13.1", "dev"} {
				release := "v" + version
				if version == "dev" {
					release = version
				}
				writeScript(t, filepath.Join(prefix, "Cellar", "zoorikctl", version, "bin", "zoorikctl"),
					versionScript(release))
			}
			writeScript(t, filepath.Join(prefix, "bin", "brew"), "#!/bin/sh\nprefix='"+prefix+"'\n"+
				`echo "brew $* auto=$HOMEBREW_NO_AUTO_UPDATE hints=$HOMEBREW_NO_ENV_HINTS ask=$HOMEBREW_NO_ASK" >> `+
				calls+"\ncase \"$1\" in\n--repository) echo '"+tap+"' ;;\nupgrade) echo brew-printed-this; "+
				check.upgrade+" ;;\nesac\n")
			binary := filepath.Join(prefix, "bin", "zoorikctl")
			if err := os.Symlink(filepath.Join(prefix, "Cellar", "zoorikctl", "0.13.0", "bin", "zoorikctl"),
				binary); err != nil {
				t.Fatal(err)
			}
			fakePrograms(t, map[string]string{"git": `echo "git $*" >> ` + calls + "; echo git-printed-this >&2"})
			pretend(t, "v0.13.0", binary)

			code, stdout, stderr := runZoorikctl(t, "upgrade")
			if strings.Contains(stdout+stderr, "printed-this") || strings.Contains(stdout+stderr, "failed-this") ||
				strings.Contains(stdout+stderr, "already installed") {
				t.Fatalf("Homebrew's output reached the terminal:\n%s\n%s", stdout, stderr)
			}
			if ran := strings.ReplaceAll(check.ran, "<tap>", tap); code != check.code || read(t, calls) != ran {
				t.Fatalf("exit %d, want %d; ran:\n%s\nwant:\n%s\nstdout:\n%s\nstderr:\n%s", code, check.code,
					read(t, calls), ran, stdout, stderr)
			}
			if check.code == 0 {
				want := "\nVersion\n  ✓ Installed: v0.13.0, with Homebrew\n  ✓ Latest release: v0.13.1\n" +
					"\nUpgrade\n  ✓ Upgraded with Homebrew\n  ✓ zoorikctl v0.13.1 is installed and runs\n"
				if !strings.HasSuffix(stdout, want) || stderr != "" {
					t.Fatalf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
				}
				return
			}
			if strings.Contains(stdout, "Upgraded with Homebrew") || strings.Contains(stdout, "is installed and runs") {
				t.Fatalf("said it upgraded:\n%s", stdout)
			}
			said := oneLine(stderr)
			for _, line := range check.said {
				if !strings.Contains(said, line) {
					t.Errorf("missing %q in:\n%s", line, stderr)
				}
			}
			_, logged, found := strings.Cut(said, "You can find logs to share with Zoorik support at ")
			if !found {
				t.Fatalf("no run log named:\n%s", stderr)
			}
			log := read(t, strings.Fields(logged)[0])
			printed := []string{"git-printed-this", "brew-printed-this"}
			if check.noTap {
				printed = []string{"--repository getzoorik/tap", tap}
			}
			for _, line := range printed {
				if !strings.Contains(log, line) {
					t.Errorf("the run log lacks %q:\n%s", line, log)
				}
			}
		})
	}
}

func TestUpgradeHasKrewUpgradeIt(t *testing.T) {
	install := `next="$KREW_ROOT/store/zoorik/v0.13.1/zoorikctl"; mkdir -p "$(dirname "$next")" && ` +
		`cp "$KREW_ROOT/next" "$next" && ln -sf "$next" "$KREW_ROOT/bin/kubectl-zoorik"`
	for _, check := range []struct {
		name  string
		krew  string
		code  int
		said  []string
		upped bool
	}{
		{name: "upgraded", krew: install, upped: true},
		{name: "upgraded, then could not remove the running copy", upped: true, krew: install +
			`; echo 'failed to upgrade plugin "zoorik": remove store/zoorik/v0.13.0: Access is denied.' >&2; exit 1`},
		{name: "not offered yet", code: 4, krew: `echo 'failed to upgrade plugin "zoorik": can'"'"'t upgrade, ` +
			`the newest version is already installed' >&2; exit 1`,
			said: []string{"✕ Krew does not offer v0.13.1 yet.",
				"Nothing has been changed. Run this command again later."}},
		{name: "installed from a manifest", code: 4,
			krew: `echo 'W1226 Skipping upgrade for "zoorik" because it was installed via manifest' >&2`,
			said: []string{"✕ Krew does not offer v0.13.1 yet."}},
		{name: "refused", code: 8, krew: `echo 'failed to update the local index' >&2; exit 1`,
			said: []string{"✕ Krew could not upgrade zoorikctl.", "Fix what it names, then run this command again."}},
	} {
		t.Run(check.name, func(t *testing.T) {
			serveRelease(t, "v0.13.1", nil)
			root := realDir(t)
			t.Setenv("KREW_ROOT", root)
			calls := filepath.Join(root, "calls")
			writeScript(t, filepath.Join(root, "next"), versionScript("v0.13.1"))
			store := filepath.Join(root, "store", "zoorik", "v0.13.0", "zoorikctl")
			writeScript(t, store, versionScript("v0.13.0"))
			link := filepath.Join(root, "bin", "kubectl-zoorik")
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(store, link); err != nil {
				t.Fatal(err)
			}
			fakePrograms(t, map[string]string{"kubectl": `echo "kubectl $* root=$KREW_ROOT" >> ` + calls +
				`; echo krew-printed-this; ` + check.krew})
			pretend(t, "v0.13.0", link)

			code, stdout, stderr := runZoorikctl(t, "upgrade")
			if code != check.code || strings.Contains(stdout+stderr, "printed-this") ||
				strings.Contains(stdout+stderr, "failed to") || strings.Contains(stdout+stderr, "zoorikctl upgrade") ||
				read(t, calls) != "kubectl krew upgrade zoorik root="+root+"\n" {
				t.Fatalf("exit %d, want %d\nstdout:\n%s\nstderr:\n%s", code, check.code, stdout, stderr)
			}
			if check.upped {
				want := "\nVersion\n  ✓ Installed: v0.13.0, with Krew\n  ✓ Latest release: v0.13.1\n" +
					"\nUpgrade\n  ✓ Upgraded with Krew\n  ✓ zoorikctl v0.13.1 is installed and runs\n"
				if !strings.HasSuffix(stdout, want) || stderr != "" {
					t.Fatalf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
				}
				return
			}
			if strings.Contains(stdout, "Upgraded with Krew") || strings.Contains(stdout, "is installed and runs") {
				t.Fatalf("said it upgraded:\n%s", stdout)
			}
			said := oneLine(stderr)
			for _, line := range check.said {
				if !strings.Contains(said, line) {
					t.Errorf("missing %q in:\n%s", line, stderr)
				}
			}
			if _, logged, found := strings.Cut(said, "You can find logs to share with Zoorik support at "); !found ||
				!strings.Contains(read(t, strings.Fields(logged)[0]), "krew-printed-this") {
				t.Fatalf("Krew's output is not in a run log:\n%s", stderr)
			}
		})
	}
}

func TestUpgradeLeavesScoopToThePerson(t *testing.T) {
	serveRelease(t, "v0.13.1", nil)
	binary := filepath.Join(realDir(t), "scoop", "apps", "zoorikctl", "0.13.0", "zoorikctl.exe")
	writeScript(t, binary, versionScript("v0.13.0"))
	fakes := fakePrograms(t, map[string]string{"scoop": `touch "$(dirname "$0")/scoop-ran"`})
	pretend(t, "v0.13.0", binary)

	code, stdout, stderr := runZoorikctl(t, "upgrade")
	want := "\nVersion\n  ✓ Installed: v0.13.0, with Scoop\n  ✓ Latest release: v0.13.1\n\nUpgrade\n" +
		"  ! Scoop does not replace a program while it runs. To upgrade zoorikctl, run:\n    scoop update zoorikctl\n"
	if code != 10 || !strings.HasSuffix(stdout, want) || stderr != "" {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(fakes, "scoop-ran")); err == nil {
		t.Fatal("zoorikctl ran scoop")
	}
}

func TestNewerNoticeSaysOnlyWhenANewerReleaseIsOut(t *testing.T) {
	for _, check := range []struct {
		name, installed, latest string
		hang                    bool
		said                    string
	}{
		{name: "newer", installed: "v0.13.0", latest: "v0.13.1",
			said: "  ! zoorikctl v0.13.1 is out. Run zoorikctl upgrade first.\n"},
		{name: "same", installed: "v0.13.1", latest: "v0.13.1"},
		{name: "lookup failed", installed: "v0.13.0"},
		{name: "hanging", installed: "v0.13.0", hang: true},
		{name: "development build", installed: "dev", latest: "v0.13.1"},
	} {
		t.Run(check.name, func(t *testing.T) {
			release := serveRelease(t, check.latest, nil)
			if check.hang {
				release.hold()
			}
			pretend(t, check.installed, "")
			var printed bytes.Buffer
			started := time.Now()
			done := make(chan struct{})
			go func() {
				newerNotice(context.Background())(ui.New(&printed))
				close(done)
			}()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("the notice waited more than 3 seconds")
			}
			if took := time.Since(started); took > noticeWait+500*time.Millisecond {
				t.Fatalf("the notice took %s", took)
			}
			if printed.String() != check.said {
				t.Fatalf("printed %q, want %q", printed.String(), check.said)
			}
			if check.installed == "dev" && len(release.paths()) > 0 {
				t.Fatalf("a development build looked up %v", release.paths())
			}
		})
	}
}

func TestConnectAndDisconnectWarnOfANewerReleaseRightAfterTheBanner(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "kubeconfig")
	t.Setenv("KUBECONFIG", missing)
	for args, code := range map[string]int{
		"cluster connect --connect-token=zoorik_v1_test --api-region=nowhere": 2,
		"cluster disconnect --kubeconfig=" + missing:                          5,
	} {
		serveRelease(t, "v0.13.1", nil)
		pretend(t, "v0.13.0", "")
		exit, stdout, stderr := runZoorikctl(t, strings.Fields(args)...)
		lines := strings.Split(stdout, "\n")
		if exit != code || len(lines) < 4 || lines[3] != "  ! zoorikctl v0.13.1 is out. Run zoorikctl upgrade first." {
			t.Fatalf("%s: exit %d\n%s\n%s", args, exit, stdout, stderr)
		}
	}
}

// fakeRelease answers as GitHub does: /latest redirects to /tag/<tag>, and /download/<tag>/ serves the release's
// files. With no tag it fails.
type fakeRelease struct {
	mu    sync.Mutex
	asked []string
	held  chan struct{}
}

func serveRelease(t *testing.T, tag string, files map[string][]byte) *fakeRelease {
	t.Helper()
	release := &fakeRelease{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		release.mu.Lock()
		release.asked = append(release.asked, r.URL.Path)
		held := release.held
		release.mu.Unlock()
		if held != nil {
			select {
			case <-held:
			case <-r.Context().Done():
			}
			return
		}
		content, found := files[path.Base(r.URL.Path)]
		switch {
		case r.URL.Path == "/latest" && tag != "":
			http.Redirect(w, r, "http://"+r.Host+"/tag/"+tag, http.StatusFound)
		case r.URL.Path == "/download/"+tag+"/"+path.Base(r.URL.Path) && found:
			_, _ = w.Write(content)
		default:
			http.Error(w, "no such file", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		if release.held != nil {
			close(release.held)
		}
	})
	original := upgrade.BaseURL
	upgrade.BaseURL = server.URL
	t.Cleanup(func() { upgrade.BaseURL = original })
	return release
}

// hold keeps every request waiting until the test ends.
func (r *fakeRelease) hold() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.held = make(chan struct{})
}

func (r *fakeRelease) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.asked...)
}

// pretend makes the running zoorikctl the binary at path, at version.
func pretend(t *testing.T, version, binary string) {
	t.Helper()
	originalBinary, originalVersion := runningBinary, runningVersion
	runningBinary = func() (string, error) { return binary, nil }
	runningVersion = func() string { return version }
	t.Cleanup(func() { runningBinary, runningVersion = originalBinary, originalVersion })
}

// fakePrograms puts each script on a PATH that holds only them and the few system tools they use, so no real
// package manager or cosign runs, even one installed in /usr/bin.
func fakePrograms(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := realDir(t)
	for _, tool := range []string{"cp", "dirname", "ln", "mkdir", "touch"} {
		found, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(found, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range scripts {
		writeScript(t, filepath.Join(dir, name), "#!/bin/sh\n"+script+"\n")
	}
	t.Setenv("PATH", dir)
	return dir
}

func runZoorikctl(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	var stdout, stderr bytes.Buffer
	code := Main(context.Background(), args, Streams{Out: &stdout, Err: &stderr})
	return code, stdout.String(), stderr.String()
}

func versionScript(version string) string {
	return "#!/bin/sh\necho 'zoorikctl " + version + " (test/build, built with go)'\n"
}

func tarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	zipped := gzip.NewWriter(&archive)
	packer := tar.NewWriter(zipped)
	for name, content := range files {
		if err := packer.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content)),
			Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := packer.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := packer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := zipped.Close(); err != nil {
		t.Fatal(err)
	}
	return archive.Bytes()
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeScript(t *testing.T, path, script string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func containsAfter(args []string, flag, value string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag && args[index+1] == value {
			return true
		}
	}
	return false
}
