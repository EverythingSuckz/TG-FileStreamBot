package config

import (
	"os"
	"strings"
	"testing"
)

func TestComposeFile(t *testing.T) {
	data, err := os.ReadFile("../docker-compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	compose := string(data)
	if !strings.Contains(compose, "env_file: fsb.env") {
		t.Error("fsb.env isn't loaded the way the docs show")
	}
	if !strings.Contains(compose, `- "8080:8080"`) {
		t.Error("the published port isn't the bot's default port")
	}
	// compose fills these from the shell or .env, never from fsb.env
	if strings.Contains(compose, "${") {
		t.Error("the file uses variables that fsb.env can't set")
	}
	// the image runs in /, so nothing reads or writes there
	if strings.Contains(compose, ":/app/") {
		t.Error("the file mounts something the bot doesn't use")
	}
}
