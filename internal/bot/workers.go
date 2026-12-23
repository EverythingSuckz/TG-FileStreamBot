package bot

import (
	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/stats"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/sessionMaker"
	"github.com/glebarez/sqlite"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

type Worker struct {
	ID     int
	Client *gotgproto.Client
	Self   *tg.User
	log    *zap.Logger
	flood  *floodTracker
	active atomic.Int32
	total  atomic.Int32
}

// Release must be called once the stream is over
func (w *Worker) Release() {
	w.active.Add(-1)
}

func (w *Worker) ActiveStreams() int {
	return int(w.active.Load())
}

func (w *Worker) String() string {
	return fmt.Sprintf("{Worker (%d|@%s)}", w.ID, w.Self.Username)
}

type BotWorkers struct {
	Bots     []*Worker
	starting int
	index    int
	mut      sync.Mutex
	log      *zap.Logger
}

var Workers *BotWorkers = &BotWorkers{
	log:  nil,
	Bots: make([]*Worker, 0),
}

func (w *BotWorkers) Init(log *zap.Logger) {
	w.log = log.Named("Workers")
}

func (w *BotWorkers) AddDefaultClient(client *gotgproto.Client, self *tg.User) {
	w.addBot(&Worker{
		Client: client,
		ID:     w.nextID(),
		Self:   self,
		log:    w.log,
		flood:  botFlood,
	})
	w.log.Sugar().Info("Default bot loaded")
}

func (w *BotWorkers) nextID() int {
	w.mut.Lock()
	defer w.mut.Unlock()
	w.starting++
	return w.starting
}

func (w *BotWorkers) addBot(worker *Worker) {
	w.mut.Lock()
	defer w.mut.Unlock()
	w.Bots = append(w.Bots, worker)
}

func (w *BotWorkers) Add(token string, botID int) (err error) {
	flood := new(floodTracker)
	client, err := startWorker(w.log, token, botID, flood)
	if err != nil {
		return err
	}
	w.log.Sugar().Infof("Bot @%s loaded with ID %d", client.Self.Username, botID)
	w.addBot(&Worker{
		Client: client,
		ID:     botID,
		Self:   client.Self,
		log:    w.log,
		flood:  flood,
	})
	return nil
}

// GetNextWorker picks a bot for a new stream, call Release when it's done
func GetNextWorker() *Worker {
	return Workers.next()
}

// next picks the bot with the shortest flood wait, then the fewest streams
func (w *BotWorkers) next() *Worker {
	w.mut.Lock()
	defer w.mut.Unlock()
	var best, bestWait = 0, time.Duration(0)
	for i := range w.Bots {
		// start after the last used bot so that idle bots take turns
		index := (w.index + 1 + i) % len(w.Bots)
		wait := w.Bots[index].flood.remaining()
		if i == 0 || wait < bestWait ||
			(wait == bestWait && w.Bots[index].ActiveStreams() < w.Bots[best].ActiveStreams()) {
			best, bestWait = index, wait
		}
	}
	w.index = best
	worker := w.Bots[best]
	worker.active.Add(1)
	worker.total.Add(1)
	w.log.Debug("Using worker", zap.Int("id", worker.ID), zap.Int("streams", worker.ActiveStreams()), zap.Duration("floodWait", bestWait))
	return worker
}

func StartWorkers(log *zap.Logger) (*BotWorkers, error) {
	Workers.Init(log)

	if len(config.ValueOf.MultiTokens) == 0 {
		Workers.log.Sugar().Info("No worker bot tokens provided, skipping worker initialization")
		return Workers, nil
	}
	Workers.log.Sugar().Info("Starting")
	if config.ValueOf.UseSessionFile {
		Workers.log.Sugar().Info("Using session file for workers")
		newpath := filepath.Join(".", "sessions")
		if err := os.MkdirAll(newpath, os.ModePerm); err != nil {
			Workers.log.Error("Failed to create sessions directory", zap.Error(err))
			return nil, err
		}
	}

	var wg sync.WaitGroup
	var successfulStarts int32
	totalBots := len(config.ValueOf.MultiTokens)

	for i := 0; i < totalBots; i++ {
		wg.Add(1)
		// keeps each token on its own session file across restarts
		botID := Workers.nextID()
		go func(i int) {
			defer wg.Done()

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			done := make(chan error, 1)
			go func() {
				err := Workers.Add(config.ValueOf.MultiTokens[i], botID)
				done <- err
			}()

			select {
			case err := <-done:
				if err != nil {
					Workers.log.Error("Failed to start worker", zap.Int("index", i), zap.Error(err))
				} else {
					atomic.AddInt32(&successfulStarts, 1)
				}
			case <-ctx.Done():
				Workers.log.Error("Timed out starting worker", zap.Int("index", i))
			}
		}(i)
	}

	wg.Wait() // Wait for all goroutines to finish
	Workers.log.Sugar().Infof("Successfully started %d/%d bots", successfulStarts, totalBots)
	return Workers, nil
}

func startWorker(l *zap.Logger, botToken string, index int, flood *floodTracker) (*gotgproto.Client, error) {
	log := l.Named("Worker").Sugar()
	log.Infof("Starting worker with index - %d", index)
	var sessionType sessionMaker.SessionConstructor
	var sessionFile string
	if config.ValueOf.UseSessionFile {
		sessionFile = fmt.Sprintf("sessions/worker-%d.session", index)
		sessionType = sessionMaker.SqlSession(sqlite.Open(sessionFile))
	} else {
		sessionType = sessionMaker.SimpleSession()
	}
	direct := &directRoute{log: log.Desugar().Named("Direct")}
	client, err := gotgproto.NewClient(
		int(config.ValueOf.ApiID),
		config.ValueOf.ApiHash,
		gotgproto.ClientTypeBot(botToken),
		&gotgproto.ClientOpts{
			Session:          sessionType,
			DisableCopyright: true,
			Middlewares:      append(GetFloodMiddleware(log.Desugar(), flood), direct),
		},
	)
	if err != nil {
		return nil, err
	}
	direct.use(client, sessionFile)
	return client, nil
}

func (w *BotWorkers) stats() []stats.Bot {
	w.mut.Lock()
	defer w.mut.Unlock()
	bots := make([]stats.Bot, 0, len(w.Bots))
	for _, b := range w.Bots {
		bots = append(bots, stats.Bot{
			Username:  b.Self.Username,
			DC:        b.Client.Config().ThisDC,
			Active:    b.ActiveStreams(),
			Total:     int(b.total.Load()),
			FloodWait: b.flood.remaining(),
		})
	}
	return bots
}
