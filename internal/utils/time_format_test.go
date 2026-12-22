package utils

import "testing"

func TestTimeFormat(t *testing.T) {
	for seconds, want := range map[uint64]string{
		0:     "0 seconds",
		1:     "1 second",
		60:    "1 minute",
		7200:  "2 hours",
		90061: "1 day, 1 hour, 1 minute, 1 second",
	} {
		if got := TimeFormat(seconds); got != want {
			t.Errorf("TimeFormat(%d) = %q, want %q", seconds, got, want)
		}
	}
}
