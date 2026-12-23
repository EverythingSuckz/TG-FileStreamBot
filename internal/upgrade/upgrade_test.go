package upgrade

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGitHub serves files as the release v3.4.0
func fakeGitHub(t *testing.T, files map[string][]byte) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/releases/tag/v3.4.0", http.StatusFound)
	})
	mux.HandleFunc("/releases/tag/", func(http.ResponseWriter, *http.Request) {
		t.Error("the release page isn't needed")
	})
	mux.HandleFunc("/releases/download/v3.4.0/{file}", func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.PathValue("file")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server.URL
}

func tarGz(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	for _, f := range [][2]string{{"README.md", "read me"}, {name, content}} {
		if err := w.WriteHeader(&tar.Header{Name: f[0], Mode: 0o755, Size: int64(len(f[1]))}); err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(f[1]))
	}
	w.Close()
	gz.Close()
	return buf.Bytes()
}

func zipped(t *testing.T, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range [][2]string{{"README.md", "read me"}, {name, content}} {
		out, err := w.Create(f[0])
		if err != nil {
			t.Fatal(err)
		}
		out.Write([]byte(f[1]))
	}
	w.Close()
	return buf.Bytes()
}

const (
	linuxFile   = "TG-FileStreamBot-v3.4.0-linux-amd64.tar.gz"
	windowsFile = "TG-FileStreamBot-v3.4.0-windows-amd64.zip"
	sumsFile    = "TG-FileStreamBot-v3.4.0-checksums.txt"
)

func release(files map[string][]byte) map[string][]byte {
	var sums strings.Builder
	for name, data := range files {
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(data), name)
	}
	files[sumsFile] = []byte(sums.String())
	return files
}

func oldBinary(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fsb")
	if err := os.WriteFile(path, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkFolder fails if path has other content or anything was left next to it
func checkFolder(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Errorf("the binary is %q (%v), want %q", got, err, want)
	}
	files, _ := os.ReadDir(filepath.Dir(path))
	if len(files) != 1 {
		t.Errorf("files left behind: %v", files)
	}
}

func TestLatest(t *testing.T) {
	r := Releases{URL: fakeGitHub(t, nil)}
	if tag, err := r.Latest(context.Background()); err != nil || tag != "v3.4.0" {
		t.Errorf("latest = %q, %v", tag, err)
	}
}

func TestLatestWithoutReleases(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"not found":     http.NotFound,
		"no tag":        func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/releases", http.StatusFound) },
		"not a version": func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/releases/tag/x", http.StatusFound) },
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()
			if tag, err := (Releases{URL: server.URL}).Latest(context.Background()); err == nil {
				t.Errorf("latest = %q, want an error", tag)
			}
		})
	}
}

func TestIsNewer(t *testing.T) {
	tests := []struct {
		tag, current string
		want         bool
	}{
		{"v3.4.0", "3.3.0", true},
		{"v3.10.0", "3.9.0", true},
		{"v3.4.0", "3.4.0-beta1", true},
		{"v3.3.0", "3.3.0", false},
		{"v3.3.0", "3.4.0", false},
	}
	for _, tt := range tests {
		if got := IsNewer(tt.tag, tt.current); got != tt.want {
			t.Errorf("IsNewer(%s, %s) = %v", tt.tag, tt.current, got)
		}
	}
}

func TestInstall(t *testing.T) {
	files := release(map[string][]byte{
		linuxFile:   tarGz(t, "fsb", "new for linux"),
		windowsFile: zipped(t, "fsb.exe", "new for windows"),
	})
	for _, system := range []string{"linux", "windows"} {
		t.Run(system, func(t *testing.T) {
			path := oldBinary(t)
			r := Releases{URL: fakeGitHub(t, files), OS: system, Arch: "amd64"}
			if err := r.Install(context.Background(), "v3.4.0", path); err != nil {
				t.Fatal(err)
			}
			checkFolder(t, path, "new for "+system)
			before, _ := os.Stat(oldBinary(t))
			if after, _ := os.Stat(path); after.Mode() != before.Mode() {
				t.Errorf("mode = %v, want %v", after.Mode(), before.Mode())
			}
		})
	}
}

func TestFailedInstallKeepsTheOldBinary(t *testing.T) {
	good := tarGz(t, "fsb", "new")
	wrongSum := release(map[string][]byte{linuxFile: good})
	wrongSum[linuxFile] = tarGz(t, "fsb", "changed")
	missing := release(map[string][]byte{linuxFile: good})
	delete(missing, linuxFile)
	tests := []struct {
		name  string
		arch  string
		files map[string][]byte
		want  string
	}{
		{"wrong checksum", "amd64", wrongSum, "checksum"},
		{"no file for this system", "riscv64", release(map[string][]byte{linuxFile: good}), "linux-riscv64"},
		{"no checksums", "amd64", map[string][]byte{linuxFile: good}, "404"},
		{"download fails", "amd64", missing, "404"},
		{"no binary inside", "amd64", release(map[string][]byte{linuxFile: tarGz(t, "other", "new")}), "no fsb"},
		{"broken archive", "amd64", release(map[string][]byte{linuxFile: good[:len(good)/2]}), "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := oldBinary(t)
			r := Releases{URL: fakeGitHub(t, tt.files), OS: "linux", Arch: tt.arch}
			err := r.Install(context.Background(), "v3.4.0", path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want %q in it", err, tt.want)
			}
			checkFolder(t, path, "old")
		})
	}
}

func TestReplacePutsTheOldBinaryBack(t *testing.T) {
	path := oldBinary(t)
	if err := replace(filepath.Join(t.TempDir(), "missing"), path); err == nil {
		t.Error("want an error")
	}
	checkFolder(t, path, "old")
}

func TestReplaceWhileTheLastOneStillRuns(t *testing.T) {
	path := oldBinary(t)
	// like a running program on windows, this can't be deleted
	if err := os.MkdirAll(filepath.Join(path+".old", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := replace(filepath.Join(t.TempDir(), "missing"), path)
	if !errors.Is(err, ErrStillRunning) {
		t.Errorf("error = %v, want %v", err, ErrStillRunning)
	}
	if got, _ := os.ReadFile(path); string(got) != "old" {
		t.Errorf("the binary is %q", got)
	}
}
