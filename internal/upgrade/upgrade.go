// Package upgrade replaces the binary with the one of a newer release.
package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"golang.org/x/mod/semver"
)

const project = "TG-FileStreamBot"

// ErrStillRunning is only possible on windows
var ErrStillRunning = errors.New("the bot still runs the version from before the last upgrade, stop it and try again")

// Releases are the GitHub releases of the repository at URL, for one kind of system
type Releases struct {
	URL, OS, Arch string
}

// Latest returns the tag of the newest release, GitHub leaves out pre-releases
func (r Releases) Latest(ctx context.Context) (string, error) {
	// the redirect has the tag, the API would limit how often one address can ask
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, r.URL+"/releases/latest", nil)
	if err != nil {
		return "", err
	}
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	res.Body.Close()
	tag := path.Base(res.Header.Get("Location"))
	if !semver.IsValid(tag) {
		return "", fmt.Errorf("can't find the latest release, GitHub answered %s", res.Status)
	}
	return tag, nil
}

// IsNewer compares a tag like v3.4.0 with a version like 3.3.0
func IsNewer(tag, current string) bool {
	return semver.Compare(tag, "v"+current) > 0
}

// Install puts the binary of the release at target, which stays as it is if anything fails
func (r Releases) Install(ctx context.Context, tag, target string) error {
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	// it's in the same folder to be renamed later, and shows early if that isn't allowed
	file, err := os.CreateTemp(filepath.Dir(target), ".fsb-upgrade-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()

	name := fmt.Sprintf("%s-%s-%s-%s.tar.gz", project, tag, r.OS, r.Arch)
	unpack := unpackTarGz
	if r.OS == "windows" {
		name = strings.TrimSuffix(name, ".tar.gz") + ".zip"
		unpack = unpackZip
	}
	sums, err := r.download(ctx, tag, fmt.Sprintf("%s-%s-checksums.txt", project, tag))
	if err != nil {
		return err
	}
	want := checksum(sums, name)
	if want == "" {
		return fmt.Errorf("%s has no file for %s-%s", tag, r.OS, r.Arch)
	}
	archive, err := r.download(ctx, tag, name)
	if err != nil {
		return err
	}
	if sum := sha256.Sum256(archive); hex.EncodeToString(sum[:]) != want {
		return fmt.Errorf("the checksum of %s is wrong", name)
	}
	if err := unpack(archive, file); err != nil {
		return fmt.Errorf("can't unpack %s: %w", name, err)
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Chmod(file.Name(), info.Mode().Perm()); err != nil {
		return err
	}
	return replace(file.Name(), target)
}

func (r Releases) download(ctx context.Context, tag, name string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL+"/releases/download/"+tag+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("can't download %s: %s", name, res.Status)
	}
	return io.ReadAll(res.Body)
}

// checksum returns "" if the file isn't listed
func checksum(sums []byte, name string) string {
	for line := range strings.Lines(string(sums)) {
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == name {
			return fields[0]
		}
	}
	return ""
}

func unpackTarGz(archive []byte, out io.Writer) error {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return err
	}
	files := tar.NewReader(gz)
	for {
		file, err := files.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("there is no fsb in it")
		}
		if err != nil {
			return err
		}
		if path.Base(file.Name) == "fsb" {
			_, err := io.Copy(out, files)
			return err
		}
	}
}

func unpackZip(archive []byte, out io.Writer) error {
	files, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return err
	}
	for _, file := range files.File {
		if path.Base(file.Name) != "fsb.exe" {
			continue
		}
		in, err := file.Open()
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(out, in)
		return err
	}
	return errors.New("there is no fsb.exe in it")
}

// replace moves the file at from over target
func replace(from, target string) error {
	if os.Rename(from, target) == nil {
		return nil
	}
	// windows can't replace a running program, but can rename it
	old := target + ".old"
	if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return ErrStillRunning
	}
	if err := os.Rename(target, old); err != nil {
		return err
	}
	if err := os.Rename(from, target); err != nil {
		return errors.Join(err, os.Rename(old, target))
	}
	os.Remove(old) // fails while it's running, the next upgrade does it
	return nil
}
