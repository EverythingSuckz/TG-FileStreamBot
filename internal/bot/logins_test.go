package bot

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgtest"
	"github.com/gotd/td/tgtest/cluster"
)

// fakeTelegram has real connections to data centres 2 (the bot's own), 4 and 5
type fakeTelegram struct {
	options telegram.Options
	main    *tg.Client
	dir     string

	exports  atomic.Int32
	overlaps atomic.Int32
	busy     atomic.Bool
	mut      sync.Mutex
	loggedIn map[[8]byte]bool
	sessions map[int64]bool // connections to other data centres that were used
	loginFor time.Duration
	cut      map[[8]byte]bool // logins that telegram hangs up on
}

func newFakeTelegram(t *testing.T) *fakeTelegram {
	t.Helper()
	f := &fakeTelegram{dir: t.TempDir(), loggedIn: map[[8]byte]bool{}, sessions: map[int64]bool{}, loginFor: 20 * time.Millisecond}
	c := cluster.NewCluster(cluster.Options{})
	c.Common().HandleFunc(tg.AuthExportAuthorizationRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		f.exports.Add(1)
		if f.busy.Swap(true) {
			f.overlaps.Add(1)
		}
		return server.SendResult(req, &tg.AuthExportedAuthorization{ID: 1, Bytes: []byte("login")})
	})
	c.Common().HandleFunc(tg.AuthImportAuthorizationRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		time.Sleep(f.loginFor)
		f.busy.Store(false)
		f.mut.Lock()
		f.loggedIn[req.Session.AuthKey.ID] = true
		f.sessions[req.Session.ID] = true
		f.mut.Unlock()
		return server.SendResult(req, &tg.AuthAuthorization{User: &tg.User{ID: 1}})
	})
	c.Common().HandleFunc(tg.UploadGetFileRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		f.mut.Lock()
		ok := f.loggedIn[req.Session.AuthKey.ID]
		f.sessions[req.Session.ID] = true
		cut := f.cut[req.Session.AuthKey.ID]
		f.mut.Unlock()
		if cut {
			return errors.New("hang up")
		}
		if !ok {
			return server.SendErr(req, tgerr.New(401, "AUTH_KEY_UNREGISTERED"))
		}
		time.Sleep(50 * time.Millisecond)
		return server.SendResult(req, &tg.UploadFile{Type: &tg.StorageFileUnknown{}, Bytes: []byte(strconv.Itoa(req.DC))})
	})
	c.Common().HandleFunc(tg.HelpGetNearestDCRequestTypeID, func(server *tgtest.Server, req *tgtest.Request) error {
		return server.SendErr(req, tgerr.New(500, "INTERNAL"))
	})
	for _, dc := range []int{2, 4, 5} {
		c.Dispatch(dc, "dc")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Up(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	<-c.Ready()

	f.options = telegram.Options{DC: 2, DCList: c.List(), Resolver: c.Resolver(), PublicKeys: c.Keys(), NoUpdates: true}
	main := telegram.NewClient(1, "hash", f.options)
	ready := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		main.Run(ctx, func(ctx context.Context) error {
			close(ready)
			<-ctx.Done()
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-stopped })
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		t.Fatal("can't connect to the fake telegram")
	}
	f.main = main.API()
	return f
}

func (f *fakeTelegram) path(dc int) string {
	return filepath.Join(f.dir, "bot.session-dc"+strconv.Itoa(dc))
}

// start is what happens when the bot starts, only the files are left from last time
func (f *fakeTelegram) start(path func(int) string) *dcLogins {
	return &dcLogins{appID: 1, appHash: "hash", options: f.options, main: f.main, path: path}
}

func openDC(t *testing.T, l *dcLogins, dc int) telegram.CloseInvoker {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, err := l.open(ctx, dc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func download(conn tg.Invoker) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	res, err := tg.NewClient(conn).UploadGetFile(ctx, &tg.UploadGetFileRequest{Location: &tg.InputDocumentFileLocation{}, Limit: 1024})
	if err != nil {
		return "", err
	}
	return string(res.(*tg.UploadFile).Bytes), nil
}

func checkDownload(t *testing.T, conn tg.Invoker, dc string) {
	t.Helper()
	if got, err := download(conn); err != nil || got != dc {
		t.Errorf("downloaded from %q, %v, want %q", got, err, dc)
	}
}

func TestLoginIsReusedAfterRestart(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	for range 3 {
		l := f.start(f.path)
		for _, dc := range []int{4, 5} {
			conn := openDC(t, l, dc)
			checkDownload(t, conn, strconv.Itoa(dc))
			if err := conn.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}
	}
	if n := f.exports.Load(); n != 2 {
		t.Errorf("logged in %d times, want once for each data centre", n)
	}
}

func TestLoginIsNotSavedWithoutSessionFile(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	for range 2 {
		conn := openDC(t, f.start(func(int) string { return "" }), 5)
		checkDownload(t, conn, "5")
		conn.Close()
	}
	if n := f.exports.Load(); n != 2 {
		t.Errorf("logged in %d times, want 2", n)
	}
	if files, _ := os.ReadDir(f.dir); len(files) != 0 {
		t.Errorf("saved %v", files)
	}
}

func TestLostLoginIsReplaced(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	openDC(t, f.start(f.path), 5).Close()
	f.mut.Lock()
	clear(f.loggedIn)
	f.mut.Unlock()

	conn := openDC(t, f.start(f.path), 5)
	if _, err := download(conn); !tgerr.Is(err, "AUTH_KEY_UNREGISTERED") {
		t.Fatalf("error = %v", err)
	}
	conn.Close()
	conn = openDC(t, f.start(f.path), 5)
	checkDownload(t, conn, "5")
	if n := f.exports.Load(); n != 2 {
		t.Errorf("logged in %d times, want 2", n)
	}
}

func TestUnusableLoginFileIsReplaced(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	if err := os.WriteFile(f.path(5), []byte(`{"Version":1,"Da`), 0o600); err != nil {
		t.Fatal(err)
	}
	conn := openDC(t, f.start(f.path), 5)
	checkDownload(t, conn, "5")
	conn.Close()
	if _, err := (&session.Loader{Storage: &session.FileStorage{Path: f.path(5)}}).Load(context.Background()); err != nil {
		t.Errorf("the file is still unusable: %v", err)
	}
}

func TestFailedLoginIsNotSaved(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	l := f.start(f.path)
	l.main = tg.NewClient(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return tgerr.New(420, "FLOOD_WAIT_600")
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := l.open(ctx, 5)
	if _, ok := tgerr.AsFloodWait(err); !ok {
		t.Errorf("error = %v, want the flood wait", err)
	}
	if files, _ := os.ReadDir(f.dir); len(files) != 0 {
		t.Errorf("saved %v without being logged in", files)
	}
}

func TestLoginsHappenOneAtATime(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	f.loginFor = 2 * time.Second
	l := f.start(f.path)
	var wg sync.WaitGroup
	for _, dc := range []int{4, 5} {
		wg.Go(func() { openDC(t, l, dc) })
	}
	wg.Wait()
	if n := f.exports.Load(); n != 2 {
		t.Errorf("logged in %d times, want 2", n)
	}
	if n := f.overlaps.Load(); n != 0 {
		t.Error("two logins at the same time can break each other")
	}
}

func TestMoreConnectionsOnlyWhenNeeded(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	conn := openDC(t, f.start(f.path), 5)
	for range 3 {
		checkDownload(t, conn, "5")
	}
	if n := len(f.sessions); n != 1 {
		t.Errorf("%d connections for one download after another, want 1", n)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { checkDownload(t, conn, "5") })
	}
	wg.Wait()
	f.mut.Lock()
	defer f.mut.Unlock()
	if n := len(f.sessions); n != 4 {
		t.Errorf("%d connections for 4 downloads at once, want 4", n)
	}
}

func TestClosedConnectionSaysSo(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	conn := openDC(t, f.start(f.path), 5)
	conn.Close()
	if _, err := download(conn); err == nil || !errors.Is(err, errConnectionOver) {
		t.Errorf("error = %v, want %v", err, errConnectionOver)
	}
}

// wearOut makes telegram hang up on every login it knows
func (f *fakeTelegram) wearOut() {
	f.mut.Lock()
	defer f.mut.Unlock()
	f.cut = maps.Clone(f.loggedIn)
}

// downloadUntilWorn tells if the login was given up
func downloadUntilWorn(t *testing.T, conn tg.Invoker) bool {
	t.Helper()
	var worn atomic.Bool
	var wg sync.WaitGroup
	for range 2 * wornOutCuts {
		wg.Go(func() {
			_, err := download(conn)
			if err == nil {
				t.Error("download worked on a cut connection")
			}
			if errors.Is(err, errLoginWorn) && worn.Swap(true) {
				t.Error("the login was given up twice")
			}
		})
	}
	wg.Wait()
	return worn.Load()
}

func TestWornOutLoginIsReplaced(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	openDC(t, f.start(f.path), 5).Close()
	f.wearOut()

	l := f.start(f.path)
	if !downloadUntilWorn(t, openDC(t, l, 5)) {
		t.Fatal("the login is still used")
	}
	conn := openDC(t, l, 5)
	checkDownload(t, conn, "5")
	conn.Close()
	for _, l := range []*dcLogins{l, f.start(f.path)} {
		conn = openDC(t, l, 5)
		checkDownload(t, conn, "5")
		conn.Close()
	}
	if n := f.exports.Load(); n != 2 {
		t.Errorf("logged in %d times, want 2", n)
	}
}

func TestWornOutLoginIsKeptUntilThereIsANewOne(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	openDC(t, f.start(f.path), 5).Close()
	f.wearOut()

	l := f.start(f.path)
	downloadUntilWorn(t, openDC(t, l, 5))
	l.main = tg.NewClient(telegram.InvokeFunc(func(context.Context, bin.Encoder, bin.Decoder) error {
		return tgerr.New(420, "FLOOD_WAIT_600")
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := l.open(ctx, 5); err == nil {
		t.Fatal("the worn out login was used again")
	}
	if !loadLogin(f.path(5)).valid() {
		t.Error("the only login is gone")
	}
}

func TestNewLoginIsNotReplacedSoon(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	conn := openDC(t, f.start(f.path), 5)
	f.wearOut()
	if downloadUntilWorn(t, conn) {
		t.Error("a new login every time the internet is bad reaches the limit of telegram")
	}
}

func TestOnlyManyCutsWearOutALogin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &login{ok: true}
		for range 10 {
			for range wornOutCuts - 1 {
				time.Sleep(time.Minute)
				if l.cut() {
					t.Fatal("given up after a short problem")
				}
			}
			time.Sleep(11 * time.Minute)
		}

		l.made = time.Now()
		time.Sleep(time.Hour)
		for i := range wornOutCuts {
			time.Sleep(time.Minute) // a bot isn't used all the time
			if worn := l.cut(); worn != (i == wornOutCuts-1) {
				t.Fatalf("worn = %v after %d cuts", worn, i+1)
			}
		}
	})
}

func TestOtherErrorsDoNotWearOutALogin(t *testing.T) {
	t.Parallel()
	f := newFakeTelegram(t)
	openDC(t, f.start(f.path), 5).Close()
	conn := openDC(t, f.start(f.path), 5)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for range 2 * wornOutCuts {
		if err := conn.Invoke(context.Background(), &tg.HelpGetNearestDCRequest{}, &tg.NearestDC{}); err == nil || errors.Is(err, errLoginWorn) {
			t.Fatalf("telegram's refusal: %v", err)
		}
		if err := conn.Invoke(gone, getFile, nil); err == nil || errors.Is(err, errLoginWorn) {
			t.Fatalf("viewer left: %v", err)
		}
	}
	if !loadLogin(f.path(5)).valid() {
		t.Error("the login is gone")
	}
}
