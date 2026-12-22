package stats

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

var StartTime = time.Now()

var requests, failures, bytesServed atomic.Int64

type Bot struct {
	Username  string
	DC        int
	Active    int
	Total     int
	FloodWait time.Duration
}

// Bots is set by the bot package, importing it here would be a cycle
var Bots func() []Bot

// Writer counts the bytes sent to viewers
type Writer struct{ io.Writer }

func (w Writer) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	AddBytes(n)
	return n, err
}

func AddBytes(n int) {
	bytesServed.Add(int64(n))
}

func AddRequest(failed bool) {
	requests.Add(1)
	if failed {
		failures.Add(1)
	}
}

func Requests() (total, failed int64) {
	return requests.Load(), failures.Load()
}

func BytesServed() int64 {
	return bytesServed.Load()
}

func FormatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	size, unit := float64(n)/1024, 0
	for size >= 1024 && unit < 3 {
		size /= 1024
		unit++
	}
	return fmt.Sprintf("%.2f %cB", size, "KMGT"[unit])
}
