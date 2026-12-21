package utils

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestIsClientDisconnectError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("write: broken pipe"), true},
		{context.Canceled, true},
		{fmt.Errorf("read: %w", context.Canceled), true},
		{context.DeadlineExceeded, false},
		{errors.New("pipe drained"), false},
	}
	for _, tt := range tests {
		if got := IsClientDisconnectError(tt.err); got != tt.want {
			t.Errorf("IsClientDisconnectError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}
