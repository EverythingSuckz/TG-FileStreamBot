package bot

import (
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

var (
	errConnectionOver = errors.New("connection to the data centre is over")
	errLoginWorn      = errors.New("login doesn't work well anymore")
)

// telegram starts to hang up on a login after many restarts, a new one doesn't have that problem
const (
	wornOutCuts   = 8 // one lost internet connection can cause 4
	wornOutTime   = 10 * time.Minute
	newLoginDelay = time.Hour
)

// dcLogins connects a bot to other data centres and saves the logins.
// gotd can do this too, but logs in again after every restart, which telegram limits.
type dcLogins struct {
	appID   int
	appHash string
	options telegram.Options
	main    *tg.Client
	path    func(dc int) string // no login is saved if it's empty

	once sync.Once
	turn chan struct{}
	worn sync.Map // data centres that need a new login
}

func (l *dcLogins) open(ctx context.Context, dc int) (telegram.CloseInvoker, error) {
	saved := loadLogin(l.path(dc))
	if _, worn := l.worn.Load(dc); worn {
		saved = &login{file: session.FileStorage{Path: l.path(dc)}}
	}
	options := l.options
	options.DC = dc
	options.NoUpdates = true
	options.SessionStorage = saved
	client := telegram.NewClient(l.appID, l.appHash, options)

	runCtx, cancel := context.WithCancel(context.Background())
	conn := &dcConn{client: client, login: saved, worn: func() { l.worn.Store(dc, true) }, cancel: cancel, over: make(chan struct{}), first: make(chan struct{}, 1)}
	ready := make(chan struct{})
	var runErr error
	go func() {
		defer close(conn.over)
		runErr = client.Run(runCtx, func(ctx context.Context) error {
			close(ready)
			<-ctx.Done()
			return nil
		})
	}()
	select {
	case <-ready:
	case <-conn.over:
		cancel()
		return nil, errors.Join(errConnectionOver, runErr)
	case <-ctx.Done():
		conn.Close()
		return nil, ctx.Err()
	}

	err := l.logIn(ctx, client, dc, saved)
	if err == nil {
		// no limit, gotd loses a connection if a viewer leaves while it's being made
		conn.more, err = client.Pool(0)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// logIn does one login at a time, telegram may refuse the first if another one starts
func (l *dcLogins) logIn(ctx context.Context, client *telegram.Client, dc int, saved *login) error {
	if saved.valid() {
		return nil
	}
	l.once.Do(func() { l.turn = make(chan struct{}, 1) })
	select {
	case l.turn <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-l.turn }()
	exported, err := l.main.AuthExportAuthorization(ctx, dc)
	if err != nil {
		return err
	}
	_, err = client.API().AuthImportAuthorization(ctx, &tg.AuthImportAuthorizationRequest{ID: exported.ID, Bytes: exported.Bytes})
	if err != nil {
		return err
	}
	l.worn.Delete(dc)
	return saved.save()
}

type dcConn struct {
	client *telegram.Client
	more   telegram.CloseInvoker
	login  *login
	worn   func()
	cancel context.CancelFunc
	over   chan struct{}
	first  chan struct{}
}

// Invoke only makes more connections if the first one is busy
func (c *dcConn) Invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	var err error
	select {
	case c.first <- struct{}{}:
		err = c.client.Invoke(ctx, input, output)
		<-c.first
	default:
		err = c.more.Invoke(ctx, input, output)
	}
	if auth.IsUnauthorized(err) {
		c.login.remove()
	}
	if _, answered := tgerr.As(err); err != nil && !answered && ctx.Err() == nil && c.login.cut() {
		c.worn()
		err = errors.Join(errLoginWorn, err)
	}
	select {
	case <-c.over:
		if err != nil {
			err = errors.Join(errConnectionOver, err)
		}
	default:
	}
	return err
}

func (c *dcConn) Close() error {
	if c.more != nil {
		c.more.Close()
	}
	c.cancel()
	<-c.over
	return nil
}

// login is only written to its file once telegram accepted it
type login struct {
	file session.FileStorage

	mut  sync.Mutex
	data []byte
	ok   bool
	made time.Time
	cuts []time.Time
}

func loadLogin(path string) *login {
	l := &login{file: session.FileStorage{Path: path}}
	if path == "" {
		return l
	}
	if _, err := (&session.Loader{Storage: &l.file}).Load(context.Background()); err != nil {
		return l
	}
	l.data, _ = l.file.LoadSession(context.Background())
	l.ok = l.data != nil
	return l
}

func (l *login) LoadSession(context.Context) ([]byte, error) {
	l.mut.Lock()
	defer l.mut.Unlock()
	if l.data == nil {
		return nil, session.ErrNotFound
	}
	return l.data, nil
}

func (l *login) StoreSession(_ context.Context, data []byte) error {
	l.mut.Lock()
	defer l.mut.Unlock()
	l.data = data
	return l.write()
}

func (l *login) valid() bool {
	l.mut.Lock()
	defer l.mut.Unlock()
	return l.ok
}

func (l *login) save() error {
	l.mut.Lock()
	defer l.mut.Unlock()
	l.ok = true
	l.made = time.Now()
	return l.write()
}

// cut returns true once if the login should be replaced, its file stays until there's a new one
func (l *login) cut() bool {
	l.mut.Lock()
	defer l.mut.Unlock()
	if !l.ok || time.Since(l.made) < newLoginDelay {
		return false
	}
	l.cuts = slices.DeleteFunc(l.cuts, func(t time.Time) bool { return time.Since(t) > wornOutTime })
	l.cuts = append(l.cuts, time.Now())
	if len(l.cuts) < wornOutCuts {
		return false
	}
	l.ok = false
	return true
}

func (l *login) write() error {
	if !l.ok || l.file.Path == "" {
		return nil
	}
	return l.file.StoreSession(context.Background(), l.data)
}

func (l *login) remove() {
	l.mut.Lock()
	defer l.mut.Unlock()
	l.ok = false
	if l.file.Path != "" {
		os.Remove(l.file.Path)
	}
}
