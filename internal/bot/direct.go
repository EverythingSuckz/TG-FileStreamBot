package bot

import (
	"context"
	"sync"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
)

const (
	directConnections = 4
	directOpenTimeout = 10 * time.Second
	directRetryDelay  = time.Minute
)

type fileDCKey struct{}

// WithFileDC tells the bot which data centre has the file that ctx is used to download
func WithFileDC(ctx context.Context, dc int) context.Context {
	return context.WithValue(ctx, fileDCKey{}, dc)
}

// FileDC returns 0 if the data centre isn't known
func FileDC(ctx context.Context) int {
	dc, _ := ctx.Value(fileDCKey{}).(int)
	return dc
}

// directRoute sends downloads straight to the file's data centre.
// Without it telegram refuses each one and it has to be sent again.
type directRoute struct {
	log  *zap.Logger
	home func() int
	open func(ctx context.Context, dc int) (telegram.CloseInvoker, error)

	mut sync.Mutex
	dcs map[int]*directDC
}

type directDC struct {
	ready    chan struct{} // closed once opening is over
	conn     telegram.CloseInvoker
	failedAt time.Time
	slots    chan struct{}
}

// use must be called once the client has started
func (d *directRoute) use(client *gotgproto.Client) {
	defer d.connectAhead(client.Config())
	d.mut.Lock()
	defer d.mut.Unlock()
	d.home = func() int { return client.Config().ThisDC }
	d.open = func(ctx context.Context, dc int) (telegram.CloseInvoker, error) {
		// gotd loses a connection if a viewer leaves while it's being made,
		// with a limit here the pool would run out, slots limits it instead
		return client.Client.DC(ctx, dc, 0)
	}
}

// connectAhead saves the first viewer of a file elsewhere from waiting for the connection
func (d *directRoute) connectAhead(cfg tg.Config) {
	for _, dc := range cfg.DCOptions {
		if !dc.CDN {
			d.get(dc.ID)
		}
	}
}

func (d *directRoute) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		id := FileDC(ctx)
		if _, ok := input.(*tg.UploadGetFileRequest); !ok || id == 0 {
			return next.Invoke(ctx, input, output)
		}
		dc := d.get(id)
		if dc == nil {
			return next.Invoke(ctx, input, output)
		}
		select {
		case <-dc.ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		if dc.conn == nil {
			return next.Invoke(ctx, input, output)
		}
		err := dc.invoke(ctx, input, output)
		if auth.IsUnauthorized(err) {
			d.forget(id, dc)
			return next.Invoke(ctx, input, output)
		}
		if tgerr.Is(err, "FILE_MIGRATE") {
			return next.Invoke(ctx, input, output)
		}
		return err
	}
}

func (dc *directDC) invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	select {
	case dc.slots <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-dc.slots }()
	return dc.conn.Invoke(ctx, input, output)
}

// get returns nil if the direct route can't be used
func (d *directRoute) get(id int) *directDC {
	d.mut.Lock()
	defer d.mut.Unlock()
	if d.open == nil || id == d.home() {
		return nil
	}
	old, ok := d.dcs[id]
	if ok && (old.failedAt.IsZero() || time.Since(old.failedAt) < directRetryDelay) {
		return old
	}
	dc := &directDC{ready: make(chan struct{}), slots: make(chan struct{}, directConnections)}
	go d.connect(id, dc, d.open)
	if ok {
		// nobody waits for another try, connect replaces old if it works
		old.failedAt = time.Now()
		return old
	}
	if d.dcs == nil {
		d.dcs = map[int]*directDC{}
	}
	d.dcs[id] = dc
	return dc
}

// connect doesn't use the viewer's ctx, others may be waiting for it too
func (d *directRoute) connect(id int, dc *directDC, open func(context.Context, int) (telegram.CloseInvoker, error)) {
	defer close(dc.ready)
	ctx, cancel := context.WithTimeout(context.Background(), directOpenTimeout)
	defer cancel()
	start := time.Now()
	conn, err := open(ctx, id)
	d.mut.Lock()
	defer d.mut.Unlock()
	if err != nil {
		dc.failedAt = time.Now()
		d.log.Warn("Can't connect to the data centre, using the slower way", zap.Int("dc", id), zap.Error(err))
		return
	}
	dc.conn = conn
	d.dcs[id] = dc
	d.log.Debug("Connected to data centre", zap.Int("dc", id), zap.Duration("took", time.Since(start)))
}

func (d *directRoute) forget(id int, dc *directDC) {
	d.mut.Lock()
	defer d.mut.Unlock()
	if d.dcs[id] == dc {
		delete(d.dcs, id)
		go dc.conn.Close()
	}
}
