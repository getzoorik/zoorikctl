package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/getzoorik/zoorikctl/internal/refusal"
)

func TestExtractTakesOnlyTheBinary(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		binary := binaryName(goos)
		archive := packed(t, goos, map[string]string{"LICENSE": "Apache-2.0", binary: "new zoorikctl"})
		var taken bytes.Buffer
		if err := extract(archive, goos, &taken); err != nil || taken.String() != "new zoorikctl" {
			t.Errorf("%s: took %q, %v", goos, taken.String(), err)
		}
		missing := packed(t, goos, map[string]string{"LICENSE": "Apache-2.0", "other": "not zoorikctl"})
		if err := extract(missing, goos, &taken); err == nil || !strings.Contains(err.Error(), "holds no "+binary) {
			t.Errorf("%s: an archive without %s: %v", goos, binary, err)
		}
	}
	if err := extract([]byte("not an archive"), "linux", &bytes.Buffer{}); err == nil {
		t.Error("took a binary out of something that is not an archive")
	}
}

func TestMoveAsideKeepsTheRunningBinaryBeside(t *testing.T) {
	dir := t.TempDir()
	binary, next := filepath.Join(dir, "zoorikctl.exe"), filepath.Join(dir, "next")
	write(t, binary, "old")
	write(t, next, "new")
	if err := moveAside(next, binary); err != nil {
		t.Fatal(err)
	}
	if read(t, binary) != "new" || read(t, binary+".old") != "old" {
		t.Fatalf("binary %q, aside %q", read(t, binary), read(t, binary+".old"))
	}

	if err := os.Remove(binary + ".old"); err != nil {
		t.Fatal(err)
	}
	if err := moveAside(filepath.Join(dir, "gone"), binary); err == nil || read(t, binary) != "new" {
		t.Fatalf("a missing new binary: %v, binary %q", err, read(t, binary))
	}
}

func TestStageAsksForSudoOnlyWhenThatHelps(t *testing.T) {
	notAFolder := filepath.Join(t.TempDir(), "zoorikctl")
	write(t, notAFolder, "old")
	_, err := Stage(filepath.Join(notAFolder, "zoorikctl"))
	var refused *refusal.Refusal
	if !errors.As(err, &refused) || refused.Code != refusal.CodeApply || strings.Contains(refused.Next, "sudo") ||
		!strings.Contains(refused.What, "could not write to") ||
		!strings.Contains(refused.Next, "Nothing has been changed.") {
		t.Fatalf("Stage in a folder that is a file: %+v", err)
	}
}

func TestTidyRemovesOnlyWhatAnUpgradeOnWindowsLeft(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "zoorikctl.exe")
	write(t, binary+".old", "old")
	tidy(binary, "linux")
	if _, err := os.Stat(binary + ".old"); err != nil {
		t.Fatalf("removed a file named like a leftover on linux: %v", err)
	}
	tidy(binary, "windows")
	if _, err := os.Stat(binary + ".old"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("left %s.old on windows: %v", binary, err)
	}
}

func packed(t *testing.T, goos string, files map[string]string) []byte {
	t.Helper()
	var archive bytes.Buffer
	if goos == "windows" {
		packer := zip.NewWriter(&archive)
		for name, content := range files {
			entry, err := packer.Create(name)
			if err == nil {
				_, err = entry.Write([]byte(content))
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := packer.Close(); err != nil {
			t.Fatal(err)
		}
		return archive.Bytes()
	}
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

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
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
