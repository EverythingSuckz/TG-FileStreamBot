package bot

import (
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

func newTestWorkers(n int) *BotWorkers {
	w := &BotWorkers{log: zap.NewNop()}
	for i := 1; i <= n; i++ {
		w.Bots = append(w.Bots, &Worker{ID: i, flood: new(floodTracker)})
	}
	return w
}

func TestStreamsAreSpreadEvenly(t *testing.T) {
	w := newTestWorkers(4)
	w.next()
	w.next().Release()

	var wg sync.WaitGroup
	for range 11 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.next()
		}()
	}
	wg.Wait()
	for _, b := range w.Bots {
		if got := b.ActiveStreams(); got != 3 {
			t.Errorf("bot %d has %d streams, want 3", b.ID, got)
		}
	}
}

func TestLeastBusyBotIsPicked(t *testing.T) {
	w := newTestWorkers(3)
	for range 6 {
		w.next()
	}
	w.Bots[1].Release()
	for range 2 {
		got := w.next()
		if got.ID != 2 {
			t.Errorf("picked bot %d, want 2", got.ID)
		}
		got.Release()
	}
}

func TestIdleBotsTakeTurns(t *testing.T) {
	w := newTestWorkers(3)
	seen := map[int]int{}
	for range 6 {
		b := w.next()
		seen[b.ID]++
		b.Release()
	}
	for id := 1; id <= 3; id++ {
		if seen[id] != 2 {
			t.Errorf("bot %d was picked %d times, want 2", id, seen[id])
		}
	}
}

func TestLimitedBotIsSkippedUntilItsWaitIsOver(t *testing.T) {
	w := newTestWorkers(2)
	w.Bots[0].flood.limit(100 * time.Millisecond)
	for range 4 {
		if got := w.next(); got.ID != 2 {
			t.Errorf("picked limited bot %d", got.ID)
		}
	}
	time.Sleep(150 * time.Millisecond)
	if got := w.next(); got.ID != 1 {
		t.Errorf("picked bot %d, want 1 now that its wait is over", got.ID)
	}
}

func TestSoonestFreeBotIsPickedWhenAllAreLimited(t *testing.T) {
	w := newTestWorkers(3)
	w.Bots[0].flood.limit(time.Hour)
	w.Bots[1].flood.limit(time.Minute)
	w.Bots[1].flood.limit(time.Second) // a shorter wait doesn't replace a longer one
	w.Bots[2].flood.limit(30 * time.Second)
	if got := w.next(); got.ID != 3 {
		t.Errorf("picked bot %d, want 3", got.ID)
	}
}

func TestBotsCanBeAddedAtTheSameTime(t *testing.T) {
	w := &BotWorkers{log: zap.NewNop()}
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.AddDefaultClient(nil, &tg.User{})
		}()
	}
	wg.Wait()
	ids := map[int]bool{}
	for _, b := range w.Bots {
		ids[b.ID] = true
	}
	if len(w.Bots) != 200 || len(ids) != 200 {
		t.Errorf("got %d bots with %d different IDs, want 200", len(w.Bots), len(ids))
	}
}
