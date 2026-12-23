package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

// workspace is a temporary folder with copies of the session files, every start begins from the same state
func workspace(envFile string, port int) (dir string, vars []string, err error) {
	env, err := godotenv.Read(envFile)
	if err != nil {
		return "", nil, err
	}
	for _, v := range os.Environ() {
		if key, _, _ := strings.Cut(v, "="); key != "PORT" && key != "HOST" {
			vars = append(vars, v)
		}
	}
	for key, value := range env {
		if key != "PORT" && key != "HOST" {
			vars = append(vars, key+"="+value)
		}
	}
	vars = append(vars, fmt.Sprintf("PORT=%d", port))

	if dir, err = os.MkdirTemp("", "fsb-bench-"); err != nil {
		return "", nil, err
	}
	source := filepath.Dir(envFile)
	for _, pattern := range []string{"*.session*", filepath.Join("sessions", "*.session*")} {
		files, _ := filepath.Glob(filepath.Join(source, pattern))
		for _, file := range files {
			name, _ := filepath.Rel(source, file)
			data, err := os.ReadFile(file)
			if err == nil {
				err = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700)
			}
			if err == nil {
				err = os.WriteFile(filepath.Join(dir, name), data, 0o600)
			}
			if err != nil {
				removeDir(dir)
				return "", nil, err
			}
		}
	}
	return dir, vars, nil
}

// removeDir retries because Windows keeps files locked for a moment after a program ends
func removeDir(dir string) {
	var err error
	for range 20 {
		if err = os.RemoveAll(dir); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	fmt.Fprintf(os.Stderr, "delete %s yourself, it has copies of your session files: %v\n", dir, err)
}

// install retries because Windows keeps the last version locked for a moment after it ends
func install(binary, path string) error {
	data, err := os.ReadFile(binary)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	for range 20 {
		if err = os.WriteFile(path, data, 0o700); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

// bot runs every version from the same path, Windows Firewall asks again for each new one
func bot(name, binary, envFile, link, logDir string) target {
	installed := filepath.Join(filepath.Dir(logDir), "bin", "fsb.exe")
	return target{name: name, start: func(ctx context.Context, round int) (string, func() logCounts, error) {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return "", nil, err
		}
		port := listener.Addr().(*net.TCPAddr).Port
		listener.Close()
		dir, vars, err := workspace(envFile, port)
		if err != nil {
			return "", nil, err
		}
		logPath := filepath.Join(logDir, fmt.Sprintf("%s-round%d.log", fileName(name), round+1))
		logFile, err := os.Create(logPath)
		if err != nil {
			removeDir(dir)
			return "", nil, err
		}
		if err := install(binary, installed); err != nil {
			logFile.Close()
			removeDir(dir)
			return "", nil, err
		}
		cmd := exec.CommandContext(ctx, installed, "run")
		cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, vars, logFile, logFile
		if err := cmd.Start(); err != nil {
			logFile.Close()
			removeDir(dir)
			return "", nil, err
		}
		exited := make(chan struct{})
		go func() {
			cmd.Wait()
			close(exited)
		}()
		stop := func() logCounts {
			cmd.Process.Kill()
			<-exited
			logFile.Close()
			removeDir(dir)
			return countLog(logPath)
		}

		url := fmt.Sprintf("http://127.0.0.1:%d", port)
		if err := waitReady(ctx, url, exited); err != nil {
			stop()
			return "", nil, fmt.Errorf("%w, see %s", err, logPath)
		}
		return url + "/stream/" + link, stop, nil
	}}
}

func waitReady(ctx context.Context, url string, exited <-chan struct{}) error {
	client := http.Client{Timeout: time.Second}
	for deadline := time.Now().Add(90 * time.Second); time.Now().Before(deadline); {
		if res, err := client.Get(url); err == nil {
			res.Body.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return errors.New("the bot stopped while starting")
		case <-time.After(100 * time.Millisecond):
		}
	}
	return errors.New("the bot didn't start within 90s")
}

func countLog(path string) (c logCounts) {
	data, _ := os.ReadFile(path)
	for line := range bytes.Lines(data) {
		switch {
		case bytes.Contains(line, []byte("asked to wait")), bytes.Contains(line, []byte("FLOOD_WAIT")):
			c.floods++
		case bytes.Contains(line, []byte("ERROR")) && !bytes.Contains(line, []byte("ENV file not found")):
			c.errors++
		}
	}
	return c
}

func fileName(name string) string {
	return strings.NewReplacer("/", "-", "\\", "-", ":", "-", " ", "-").Replace(name)
}

// build compiles a tag, branch or commit, "." is the current code and name=path an existing binary
func build(ctx context.Context, version, dir string) (name, binary string, err error) {
	if name, path, ok := strings.Cut(version, "="); ok {
		path, err := filepath.Abs(path)
		return name, path, err
	}
	command := func(dir string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, args[0], args[1:]...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("%s: %w\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out)), err
	}

	name, source := version, "."
	if version == "." {
		name = "current code"
	} else {
		commit, err := command(".", "git", "rev-parse", "--verify", version+"^{commit}")
		if err != nil {
			return "", "", err
		}
		source = filepath.Join(dir, "src-"+fileName(version))
		if _, err := command(".", "git", "clone", "-q", "--shared", "--no-checkout", ".", source); err != nil {
			return "", "", err
		}
		if _, err := command(source, "git", "checkout", "-q", commit); err != nil {
			return "", "", err
		}
	}
	binary = filepath.Join(dir, "fsb-"+fileName(name))
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	_, err = command(source, "go", "build", "-o", binary, "./cmd/fsb")
	return name, binary, err
}
