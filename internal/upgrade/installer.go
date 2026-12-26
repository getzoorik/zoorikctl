package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
)

const (
	checksumFile = "checksums.txt"

	// buildIdentity and buildIssuer are the signer install.sh and install.ps1 accept: Zoorik's release workflow.
	buildIdentity = `^https://github.com/getzoorik/(coral/\.github/workflows/zoorikctl-release|zoorikctl/\.github/workflows/release)\.yaml@refs/heads/main$`
	buildIssuer   = "https://token.actions.githubusercontent.com"

	// maxSize caps a download and the binary taken out of it; a release's archive is about 20 MiB.
	maxSize = 256 << 20

	downloadTimeout = 10 * time.Minute

	reportIssue = "report it at https://github.com/getzoorik/zoorikctl/issues"
)

// Archive is a release's archive for this machine whose checksum matched the release's checksums.txt.
type Archive struct {
	// Signed says that cosign found the checksums signed by Zoorik's release workflow.
	Signed bool
	tag    string
	name   string
	data   []byte
}

// Fetch downloads tag's archive for this machine and checks it against the release's checksums and, when cosign is
// installed, Zoorik's signature on them. What cosign prints goes to log.
func Fetch(ctx context.Context, tag string, log func(string)) (*Archive, error) {
	archive := &Archive{tag: tag, name: archiveName(tag, runtime.GOOS, runtime.GOARCH)}
	_, missing := exec.LookPath("cosign")
	signed := missing == nil
	names := []string{checksumFile, archive.name}
	if signed {
		names = append(names, checksumFile+".sig", checksumFile+".pem")
	}
	files := map[string][]byte{}
	for _, name := range names {
		data, err := download(ctx, tag, name)
		if err != nil {
			return nil, unreachable("zoorikctl "+tag+" could not be downloaded from GitHub.", err)
		}
		files[name] = data
	}
	archive.data = files[archive.name]
	if err := matchChecksum(archive.data, archive.name, files[checksumFile]); err != nil {
		return nil, err
	}
	if signed {
		if err := verifySignature(ctx, files, log); err != nil {
			return nil, err
		}
	}
	archive.Signed = signed
	return archive, nil
}

func archiveName(tag, goos, goarch string) string {
	if goos == "windows" {
		return "zoorikctl_" + tag + "_" + goos + "_" + goarch + ".zip"
	}
	return "zoorikctl_" + tag + "_" + goos + "_" + goarch + ".tar.gz"
}

func binaryName(goos string) string {
	return "zoorikctl" + programSuffix(goos)
}

// programSuffix is what the name of a program ends with on goos.
func programSuffix(goos string) string {
	if goos == "windows" {
		return ".exe"
	}
	return ""
}

func download(ctx context.Context, tag, name string) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/download/"+tag+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", api.UserAgent())
	response, err := (&http.Client{Timeout: downloadTimeout}).Do(request)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: GitHub answered HTTP %d", name, response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, maxSize+1))
	if err != nil {
		return nil, err
	}
	return data, capped(name, int64(len(data)))
}

func matchChecksum(data []byte, name string, sums []byte) error {
	lines := bufio.NewScanner(bytes.NewReader(sums))
	for lines.Scan() {
		sum, file, found := strings.Cut(lines.Text(), " ")
		if !found || strings.TrimLeft(strings.TrimSpace(file), "*") != name {
			continue
		}
		actual := sha256.Sum256(data)
		if strings.EqualFold(sum, hex.EncodeToString(actual[:])) {
			return nil
		}
		return refusal.New(refusal.CodeApply, "The downloaded "+name+" is not the file the release published: its "+
			"checksum does not match.", "Nothing has been changed. Run this command again: a cut-off download "+
			"looks like this. If it repeats, something between you and GitHub is changing the file; do not install it.")
	}
	return refusal.New(refusal.CodeApply, "The release's "+checksumFile+" does not list "+name+".",
		"Nothing has been changed. The release is incomplete; "+reportIssue+".")
}

// verifySignature has cosign check that Zoorik's release workflow signed the checksums, as install.sh does.
func verifySignature(ctx context.Context, files map[string][]byte, log func(string)) error {
	dir, err := os.MkdirTemp("", "zoorikctl-upgrade-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	sums := filepath.Join(dir, checksumFile)
	for _, name := range []string{checksumFile, checksumFile + ".sig", checksumFile + ".pem"} {
		if err := os.WriteFile(filepath.Join(dir, name), files[name], 0o600); err != nil {
			return err
		}
	}
	if _, _, err := run(ctx, log, nil, "cosign", "verify-blob", "--certificate", sums+".pem", "--signature",
		sums+".sig", "--certificate-identity-regexp", buildIdentity, "--certificate-oidc-issuer", buildIssuer,
		sums); err != nil {
		return refusal.New(refusal.CodeApply, "The release's "+checksumFile+" is not signed by Zoorik's release "+
			"workflow.", "Nothing has been changed. Do not install this download.")
	}
	return nil
}

// Staging is the file the new zoorikctl is written to, in the folder of the binary it replaces.
type Staging struct {
	binary string
	file   *os.File
}

// Stage makes the file the new zoorikctl is written to next to binary. It refuses, changing nothing, when that folder
// cannot be written to.
func Stage(binary string) (*Staging, error) {
	dir := filepath.Dir(binary)
	file, err := os.CreateTemp(dir, ".zoorikctl-upgrade-*"+programSuffix(runtime.GOOS))
	if err != nil {
		reason := err
		var refused *fs.PathError
		if errors.As(err, &refused) {
			reason = refused.Err
		}
		detail := "Reason: " + text.OneLine(reason.Error())
		if !errors.Is(err, fs.ErrPermission) {
			return nil, refusal.New(refusal.CodeApply, "zoorikctl could not write to "+dir+", the folder it is "+
				"installed in.", "Fix what the reason names, then run this command again. Nothing has been changed.").
				WithDetail(detail)
		}
		next := "Run it again with sudo: sudo zoorikctl upgrade. Nothing has been changed."
		if runtime.GOOS == "windows" {
			next = "Run it again from an administrator terminal. Nothing has been changed."
		}
		return nil, refusal.New(refusal.CodePermission, "zoorikctl may not write to "+dir+", the folder it is "+
			"installed in.", next).WithDetail(detail)
	}
	return &Staging{binary: binary, file: file}, nil
}

// Discard removes the staged file, unless it replaced the binary.
func (s *Staging) Discard() {
	_ = s.file.Close()
	_ = os.Remove(s.file.Name())
}

// Replace writes the archive's zoorikctl to the staged file, checks that it runs as the archive's release, and only
// then moves it in place of the binary, in one step on macOS and Linux. Windows does not replace a running program,
// so there the binary is first moved aside to <binary>.old, which the next upgrade removes. What the new zoorikctl
// prints goes to log.
func (s *Staging) Replace(ctx context.Context, archive *Archive, log func(string)) error {
	binary := binaryName(runtime.GOOS)
	err := extract(archive.data, runtime.GOOS, s.file)
	if err != nil {
		return refusal.New(refusal.CodeApply, "zoorikctl could not take "+binary+" out of "+archive.name+".",
			"Nothing has been changed. The release's archive is broken; "+reportIssue+".").
			WithDetail("Reason: " + text.OneLine(err.Error()))
	}
	move := os.Rename
	if runtime.GOOS == "windows" {
		move = moveAside
	}
	if err = s.file.Chmod(0o755); err == nil {
		err = s.file.Sync()
	}
	if err == nil {
		err = s.file.Close()
	}
	if err == nil {
		if release, detail := reported(ctx, s.file.Name(), log); release != archive.tag {
			return refusal.New(refusal.CodeApply, "The downloaded zoorikctl "+archive.tag+" does not run on this "+
				"machine.", "Nothing has been changed. This release does not work here; "+reportIssue+".").
				WithDetail(detail)
		}
		err = move(s.file.Name(), s.binary)
	}
	if err != nil {
		return refusal.New(refusal.CodeApply, "The new zoorikctl could not be put in place of "+s.binary+".",
			"Run this command again. Nothing has been changed.").WithDetail("Reason: " + text.OneLine(err.Error()))
	}
	return nil
}

// moveAside moves the running binary to <binary>.old, then next in its place; it puts the binary back when next
// cannot take its place.
func moveAside(next, binary string) error {
	old := binary + ".old"
	if err := os.Rename(binary, old); err != nil {
		return err
	}
	if err := os.Rename(next, binary); err != nil {
		return errors.Join(err, os.Rename(old, binary))
	}
	return nil
}

// Tidy removes the zoorikctl that moveAside left beside binary: Windows does not remove a program while it runs.
func Tidy(binary string) {
	tidy(binary, runtime.GOOS)
}

func tidy(binary, goos string) {
	if goos == "windows" {
		_ = os.Remove(binary + ".old")
	}
}

// extract writes the archive's zoorikctl, and nothing else in it, to into.
func extract(archive []byte, goos string, into io.Writer) error {
	binary := binaryName(goos)
	if goos == "windows" {
		files, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return err
		}
		for _, file := range files.File {
			if path.Clean(file.Name) != binary {
				continue
			}
			content, err := file.Open()
			if err != nil {
				return err
			}
			defer func() { _ = content.Close() }()
			return copyCapped(into, content, binary)
		}
		return fmt.Errorf("the archive holds no %s", binary)
	}
	unzipped, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	entries := tar.NewReader(unzipped)
	for {
		header, err := entries.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("the archive holds no %s", binary)
		}
		if err != nil {
			return err
		}
		if header.Typeflag == tar.TypeReg && path.Clean(header.Name) == binary {
			return copyCapped(into, entries, binary)
		}
	}
}

func copyCapped(into io.Writer, from io.Reader, name string) error {
	written, err := io.Copy(into, io.LimitReader(from, maxSize+1))
	if err != nil {
		return err
	}
	return capped(name, written)
}

func capped(name string, size int64) error {
	if size > maxSize {
		return fmt.Errorf("%s is larger than %d MiB", name, maxSize>>20)
	}
	return nil
}
