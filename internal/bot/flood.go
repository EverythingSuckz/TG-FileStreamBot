package bot

import (
	"sync"
	"time"
)

// floodTracker remembers how long telegram told a bot to wait
type floodTracker struct {
	mut   sync.Mutex
	until time.Time
}

func (f *floodTracker) limit(d time.Duration) {
	f.mut.Lock()
	defer f.mut.Unlock()
	if until := time.Now().Add(d); until.After(f.until) {
		f.until = until
	}
}

func (f *floodTracker) remaining() time.Duration {
	f.mut.Lock()
	defer f.mut.Unlock()
	return max(0, time.Until(f.until))
}
