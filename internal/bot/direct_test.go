package bot

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
)

type fakeDC struct {
	telegram.InvokeFunc
	closed atomic.Bool
}

func (f *fakeDC) Close() error {
	f.closed.Store(true)
	return nil
}

// fakeRoutes counts the requests sent each way, the bot's own data centre is 2
type fakeRoutes struct {
	route   *directRoute
	usual   atomic.Int32
	direct  atomic.Int32
	opened  atomic.Int32
	reply   func(n int32) error // answer of the nth direct request
	openErr error
	mut     sync.Mutex
	dcs     []*fakeDC
}

func newFakeRoutes(openErr error) *fakeRoutes {
	f := &fakeRoutes{openErr: openErr}
	f.route = &directRoute{
		log:  zap.NewNop(),
		home: func() int { return 2 },
		open: func(ctx context.Context, dc int) (telegram.CloseInvoker, error) {
			f.opened.Add(1)
			time.Sleep(time.Second)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			f.mut.Lock()
			defer f.mut.Unlock()
			if f.openErr != nil {
				return nil, f.openErr
			}
			conn := &fakeDC{InvokeFunc: func(context.Context, bin.Encoder, bin.Decoder) error {
				n := f.direct.Add(1)
				if f.reply != nil {
					return f.reply(n)
				}
				return nil
			}}
			f.dcs = append(f.dcs, conn)
			return conn, nil
		},
	}
	return f
}

func (f *fakeRoutes) invoker() tg.Invoker {
	return f.route.Handle(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		f.usual.Add(1)
		return nil
	}))
}

func (f *fakeRoutes) check(t *testing.T, direct, usual, opened int32) {
	t.Helper()
	if d, u, o := f.direct.Load(), f.usual.Load(), f.opened.Load(); d != direct || u != usual || o != opened {
		t.Errorf("direct, usual, opened = %d, %d, %d, want %d, %d, %d", d, u, o, direct, usual, opened)
	}
}

var getFile = &tg.UploadGetFileRequest{}

func TestDirectRouteIsOnlyForFilesElsewhere(t *testing.T) {
	tests := []struct {
		name   string
		dc     int
		input  bin.Encoder
		direct bool
	}{
		{"file in another data centre", 5, getFile, true},
		{"file in the bot's data centre", 2, getFile, false},
		{"file with no known data centre", 0, getFile, false},
		{"not a download", 5, &tg.HelpGetConfigRequest{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeRoutes(nil)
				if err := f.invoker().Invoke(WithFileDC(context.Background(), tt.dc), tt.input, nil); err != nil {
					t.Fatal(err)
				}
				if tt.direct {
					f.check(t, 1, 0, 1)
				} else {
					f.check(t, 0, 1, 0)
				}
			})
		})
	}
}

func TestDirectRouteOpensEachDataCentreOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		var wg sync.WaitGroup
		for i := range 20 {
			wg.Go(func() {
				_ = f.invoker().Invoke(WithFileDC(context.Background(), 4+i%2), getFile, nil)
			})
		}
		wg.Wait()
		f.check(t, 20, 0, 2)
	})
}

func TestViewerLeavingDoesNotStopTheConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		ctx, cancel := context.WithTimeout(WithFileDC(context.Background(), 5), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		if err := f.invoker().Invoke(ctx, getFile, nil); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("error = %v, want %v", err, context.DeadlineExceeded)
		}
		if took := time.Since(start); took != 100*time.Millisecond {
			t.Errorf("the viewer was held for %v after leaving", took-100*time.Millisecond)
		}
		if err := f.invoker().Invoke(WithFileDC(context.Background(), 5), getFile, nil); err != nil {
			t.Fatal(err)
		}
		f.check(t, 1, 0, 1)
	})
}

func TestDirectRouteFallsBackWhenItCannotConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(errors.New("no route"))
		request := func() (took time.Duration) {
			t.Helper()
			start := time.Now()
			if err := f.invoker().Invoke(WithFileDC(context.Background(), 5), getFile, nil); err != nil {
				t.Fatal(err)
			}
			return time.Since(start)
		}
		for range 3 {
			request()
		}
		f.check(t, 0, 3, 1)

		// it tries again later, without keeping viewers waiting
		for i := range int32(2) {
			time.Sleep(directRetryDelay + time.Second)
			for range 3 {
				if took := request(); took != 0 {
					t.Errorf("waited %v for another try", took)
				}
			}
			synctest.Wait()
			f.check(t, 0, 6+3*i, 2+i)
		}

		time.Sleep(directRetryDelay + time.Second)
		f.mut.Lock()
		f.openErr = nil
		f.mut.Unlock()
		request()
		time.Sleep(2 * time.Second)
		request()
		f.check(t, 1, 10, 4)
	})
}

func TestDirectRouteWaitsAsLongAsTelegramAsks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(tgerr.New(420, "FLOOD_WAIT_1200"))
		ctx := WithFileDC(context.Background(), 5)
		for range 19 {
			if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
		}
		f.check(t, 0, 19, 1)
		time.Sleep(2 * time.Minute)
		if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		f.check(t, 0, 20, 2)
		for range 19 {
			if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
		}
		f.check(t, 0, 39, 2)
	})
}

func TestDirectRouteGivesUpOnStuckConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		f.route.open = func(ctx context.Context, _ int) (telegram.CloseInvoker, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start := time.Now()
		if err := f.invoker().Invoke(WithFileDC(context.Background(), 5), getFile, nil); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("the viewer waited %v", took)
		}
		f.check(t, 0, 1, 0)
	})
}

func TestDirectRouteErrors(t *testing.T) {
	lost := errors.New("connection lost")
	refused := tgerr.New(400, "LOCATION_INVALID")
	tests := []struct {
		name    string
		err     error
		wantErr error
		usual   int32
		opened  int32 // after a second request
	}{
		{"file is somewhere else", tgerr.New(303, "FILE_MIGRATE_4"), nil, 1, 1},
		{"login is gone", tgerr.New(401, "AUTH_KEY_UNREGISTERED"), nil, 1, 2},
		{"connection is over", errors.Join(errConnectionOver, lost), nil, 1, 2},
		{"telegram hung up", lost, nil, 1, 1},
		{"telegram refused", refused, refused, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFakeRoutes(nil)
				f.reply = func(n int32) error {
					if n == 1 {
						return tt.err
					}
					return nil
				}
				ctx := WithFileDC(context.Background(), 5)
				if err := f.invoker().Invoke(ctx, getFile, nil); !errors.Is(err, tt.wantErr) {
					t.Errorf("error = %v, want %v", err, tt.wantErr)
				}
				if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
					t.Fatal(err)
				}
				f.check(t, 2, tt.usual, tt.opened)
				synctest.Wait()
				if closed := f.dcs[0].closed.Load(); closed != (tt.opened == 2) {
					t.Errorf("first connection closed = %v", closed)
				}
			})
		})
	}
}

func TestCutDownloadDoesNotGoOnAfterTheViewerLeft(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		ctx, cancel := context.WithCancel(WithFileDC(context.Background(), 5))
		f.reply = func(int32) error {
			cancel()
			return ctx.Err()
		}
		if err := f.invoker().Invoke(ctx, getFile, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("error = %v, want %v", err, context.Canceled)
		}
		f.check(t, 1, 0, 1)
	})
}

func TestDirectRouteLimitsRequestsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		var active, most atomic.Int32
		f.reply = func(int32) error {
			if n := active.Add(1); n > most.Load() {
				most.Store(n)
			}
			time.Sleep(time.Second)
			active.Add(-1)
			return nil
		}
		var wg sync.WaitGroup
		for range 3 * directConnections {
			wg.Go(func() { _ = f.invoker().Invoke(WithFileDC(context.Background(), 5), getFile, nil) })
		}
		wg.Wait()
		if most.Load() != directConnections {
			t.Errorf("%d requests at once, want %d", most.Load(), directConnections)
		}
	})
}

func TestDirectRequestsKeepFloodHandling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		f.reply = func(n int32) error {
			if n == 1 {
				return tgerr.New(420, "FLOOD_WAIT_30")
			}
			return nil
		}
		tracker := new(floodTracker)
		mw := append(newFloodMiddleware(zap.NewNop(), tracker, 5, time.Minute, time.Millisecond, 1), f.route)
		start := time.Now()
		done := make(chan error)
		go func() { done <- chain(mw, nil).Invoke(WithFileDC(context.Background(), 5), getFile, nil) }()
		time.Sleep(10 * time.Second)
		if tracker.remaining() == 0 {
			t.Error("the wait isn't known to the bot selector")
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took < 30*time.Second {
			t.Errorf("retried after %v, want at least 30s", took)
		}
		f.check(t, 2, 0, 1)
	})
}

func TestConnectAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		aheadTurns = make(chan struct{}, 4)
		f := newFakeRoutes(nil)
		f.route.connectAhead(tg.Config{DCOptions: []tg.DCOption{
			{ID: 2}, // the bot is here already
			{ID: 4},
			{ID: 4, Ipv6: true},
			{ID: 5, MediaOnly: true},
			{ID: 5},
			{ID: 203, CDN: true}, // bots can't log in to these
		}})
		time.Sleep(3 * time.Second)
		f.check(t, 0, 0, 2)

		// downloads use the connections that were made
		start := time.Now()
		for _, dc := range []int{4, 5} {
			if err := f.invoker().Invoke(WithFileDC(context.Background(), dc), getFile, nil); err != nil {
				t.Fatal(err)
			}
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("waited %v, want no wait", took)
		}
		f.check(t, 2, 0, 2)
	})
}

func TestConnectAheadDoesNotOverloadTheServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		aheadTurns = make(chan struct{}, 4)
		var now, most, opened atomic.Int32
		cfg := tg.Config{DCOptions: []tg.DCOption{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}, {ID: 5}}}
		var bots []*fakeRoutes
		for range 20 {
			f := newFakeRoutes(nil)
			open := f.route.open
			f.route.open = func(ctx context.Context, dc int) (telegram.CloseInvoker, error) {
				most.Store(max(most.Load(), now.Add(1)))
				defer now.Add(-1)
				opened.Add(1)
				return open(ctx, dc)
			}
			bots = append(bots, f)
			f.route.connectAhead(cfg)
		}
		time.Sleep(1500 * time.Millisecond)
		if n := most.Load(); n != 4 {
			t.Errorf("%d connections were made at once, want 4", n)
		}

		// a viewer doesn't wait in line, this only takes the second it needs
		start := time.Now()
		if err := bots[19].invoker().Invoke(WithFileDC(context.Background(), 5), getFile, nil); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took != time.Second {
			t.Errorf("the viewer waited %v", took)
		}

		time.Sleep(time.Minute)
		if n := opened.Load(); n != 80 {
			t.Errorf("%d connections, want 80", n)
		}
	})
}

func TestConnectAheadUsesOneTurnForEachBot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		aheadTurns = make(chan struct{}, 4)
		f := newFakeRoutes(nil)
		f.route.connectAhead(tg.Config{DCOptions: []tg.DCOption{{ID: 1}, {ID: 3}, {ID: 4}, {ID: 5}}})
		for i := range int32(4) {
			time.Sleep(500 * time.Millisecond)
			f.check(t, 0, 0, i+1)
			time.Sleep(500 * time.Millisecond)
		}
	})
}

func TestWornOutConnectionIsReplacedInTheBackground(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFakeRoutes(nil)
		f.reply = func(n int32) error {
			switch n {
			case 1:
				time.Sleep(10 * time.Second) // a long download on the old connection
			case 2:
				return errors.Join(errLoginWorn, errors.New("cut"))
			}
			return nil
		}
		ctx := WithFileDC(context.Background(), 5)
		var wg sync.WaitGroup
		wg.Go(func() {
			if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
				t.Errorf("the long download failed: %v", err)
			}
		})
		time.Sleep(2 * time.Second)
		if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
			t.Fatalf("the cut download failed: %v", err)
		}
		start := time.Now()
		for range 5 {
			if err := f.invoker().Invoke(ctx, getFile, nil); err != nil {
				t.Fatal(err)
			}
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("viewers waited %v for the new login", took)
		}
		time.Sleep(2 * time.Second)
		f.check(t, 7, 1, 2)
		f.mut.Lock()
		defer f.mut.Unlock()
		if len(f.dcs) != 2 {
			t.Fatal("no new connection")
		}
		if f.dcs[0].closed.Load() {
			t.Error("closed while it was still downloading")
		}
		wg.Wait()
		synctest.Wait()
		if !f.dcs[0].closed.Load() || f.dcs[1].closed.Load() {
			t.Error("want only the old connection closed")
		}
		if d := f.route.get(5); d.conn != telegram.CloseInvoker(f.dcs[1]) {
			t.Error("the old connection is still used")
		}
	})
}
