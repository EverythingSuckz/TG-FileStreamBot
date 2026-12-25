package config

import (
	"slices"
	"testing"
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
