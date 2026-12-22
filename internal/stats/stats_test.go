package stats

import "testing"

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0:                "0 B",
		1023:             "1023 B",
		1024:             "1.00 KB",
		5 << 20:          "5.00 MB",
		3 << 29:          "1.50 GB",
		2 << 40:          "2.00 TB",
		5000 * (1 << 40): "5000.00 TB",
	} {
		if got := FormatBytes(n); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
