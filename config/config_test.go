package config

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"go.uber.org/zap"
)

func TestAllowedUsers(t *testing.T) {
	tests := []struct {
		value string
		want  []int64
	}{
		{"", nil},
		{"123", []int64{123}},
		{"123,456", []int64{123, 456}},
		{"123, 456", []int64{123, 456}},
		{" 123 ,\t456 ", []int64{123, 456}},
		{"123,,456,", []int64{123, 456}},
		{"123, ,456", []int64{123, 456}},
	}
	for _, tt := range tests {
		var got allowedUsers
		if err := got.Decode(tt.value); err != nil {
			t.Errorf("%q: %v", tt.value, err)
		} else if !slices.Equal(got, tt.want) {
			t.Errorf("%q: got %v, want %v", tt.value, got, tt.want)
		}
	}
}

func TestAllowedUsersRefusesText(t *testing.T) {
	for _, value := range []string{"abc", "123, abc", "123 456", "@name", "12.5"} {
		var got allowedUsers
		if err := got.Decode(value); err == nil {
			t.Errorf("%q: got %v, want an error", value, got)
		}
	}
}

// a flag read as the wrong type is silently ignored
func TestEveryFlagIsUsed(t *testing.T) {
	cmd := &cobra.Command{}
	SetFlagsFromConfig(cmd)
	want := map[string]string{}
	for _, field := range reflect.VisibleFields(reflect.TypeFor[config]()) {
		env := field.Tag.Get("envconfig")
		flag := cmd.Flags().Lookup(strings.ToLower(strings.ReplaceAll(env, "_", "-")))
		if flag == nil {
			continue
		}
		value := "7"
		switch {
		case flag.Value.Type() == "bool":
			value = "true"
		case env == "LOG_CHANNEL":
			value = "-1001234567890"
		}
		t.Setenv(env, "")
		if err := flag.Value.Set(value); err != nil {
			t.Fatal(err)
		}
		flag.Changed = true
		want[env] = value
	}
	if len(want) == 0 {
		t.Fatal("no flags found")
	}

	new(config).loadConfigFromArgs(zap.NewNop(), cmd)
	for env, value := range want {
		if got := os.Getenv(env); got != value {
			t.Errorf("%s: got %q, want %q", env, got, value)
		}
	}
}
