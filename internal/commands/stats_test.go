package commands

import (
	"strings"
	"testing"
	"time"

	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/stats"
)

func TestIsOwner(t *testing.T) {
	defer func() { config.ValueOf.OwnerID, config.ValueOf.AllowedUsers = 0, nil }()
	tests := []struct {
		name    string
		owner   int64
		allowed []int64
		user    int64
		want    bool
	}{
		{"nothing set", 0, nil, 1, false},
		{"nothing set, no user", 0, nil, 0, false},
		{"owner", 1, nil, 1, true},
		{"not the owner", 1, nil, 2, false},
		{"first allowed user", 0, []int64{1, 2}, 1, true},
		{"second allowed user", 0, []int64{1, 2}, 2, false},
		{"OWNER_ID wins over allowed users", 3, []int64{1, 2}, 1, false},
	}
	for _, tt := range tests {
		config.ValueOf.OwnerID, config.ValueOf.AllowedUsers = tt.owner, tt.allowed
		if got := isOwner(tt.user); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestStatsText(t *testing.T) {
	stats.Bots = func() []stats.Bot {
		return []stats.Bot{
			{Username: "one_bot", DC: 2, Active: 2, Total: 40},
			{Username: "two_bot", DC: 5, Active: 1, Total: 38, FloodWait: 23400 * time.Millisecond},
		}
	}
	got := statsText()
	for _, want := range []string{
		"Uptime: ",
		"Requests: 0 (0 failed)",
		"Data served: 0 B",
		"Active streams: 3",
		"@one_bot (DC 2): 2 active, 40 total\n",
		"@two_bot (DC 5): 1 active, 38 total, waiting 24s",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing from:\n%s", want, got)
		}
	}
}
