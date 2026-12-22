package routes

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/cache"
	"EverythingSuckz/fsb/internal/stats"
	"EverythingSuckz/fsb/internal/types"
	"EverythingSuckz/fsb/internal/utils"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/storage"
	"github.com/gin-gonic/gin"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

const logChannelID = 100

// stuckClient is a client whose requests hang until they're cancelled
func stuckClient(t *testing.T) (*gotgproto.Client, <-chan struct{}) {
	started := make(chan struct{}, 100)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	hang := telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, _ bin.Encoder, _ bin.Decoder) error {
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-release:
				return context.DeadlineExceeded
			}
		}
	})
	peers := storage.NewPeerStorage(nil, true)
	peers.AddPeer(logChannelID, 1, storage.TypeChannel, "")
	return &gotgproto.Client{
		Client:      telegram.NewClient(1, "hash", telegram.Options{Middlewares: []telegram.Middleware{hang}}),
		Self:        &tg.User{ID: 1},
		PeerStorage: peers,
	}, started
}

func TestStreamStopsWhenClientDisconnects(t *testing.T) {
	document := &types.File{Location: &tg.InputDocumentFileLocation{ID: 1}, FileSize: 100 << 20, ID: 1}
	photo := &types.File{Location: &tg.InputPhotoFileLocation{ID: 2}, ID: 2}
	tests := []struct {
		name   string
		cached *types.File
	}{
		{"looking up the message", nil},
		{"fetching a photo", photo},
		{"streaming a document", document},
	}

	gin.SetMode(gin.TestMode)
	utils.Logger = zap.NewNop()
	config.ValueOf.LogChannelID = logChannelID
	config.ValueOf.HashLength = 6
	config.ValueOf.StreamConcurrency = 4
	config.ValueOf.StreamBufferCount = 8
	config.ValueOf.StreamTimeoutSec = 30
	config.ValueOf.StreamMaxRetries = 3

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache.InitCache(zap.NewNop())
			hash := "000000"
			if f := tt.cached; f != nil {
				if err := cache.GetCache().Set("file:1:1", f, 60); err != nil {
					t.Fatal(err)
				}
				hash = utils.GetShortHash(utils.PackFile(f.FileName, f.FileSize, f.MimeType, f.ID))
			}
			client, started := stuckClient(t)
			bot.Workers.Init(zap.NewNop())
			bot.Workers.Bots = nil
			bot.Workers.AddDefaultClient(client, client.Self)

			finished := make(chan struct{})
			router := gin.New()
			router.Use(func(c *gin.Context) {
				defer close(finished)
				c.Next()
			})
			Load(zap.NewNop(), router)
			server := httptest.NewServer(router)
			defer server.CloseClientConnections()

			requests, failed := stats.Requests()
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/stream/1?hash="+hash, nil)
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				if res, err := http.DefaultClient.Do(req); err == nil {
					res.Body.Close()
				}
			}()

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("telegram was never called")
			}
			if got := bot.Workers.Bots[0].ActiveStreams(); got != 1 {
				t.Errorf("active streams = %d while streaming, want 1", got)
			}
			disconnect()

			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("still running 2s after the client disconnected")
			}
			if got := bot.Workers.Bots[0].ActiveStreams(); got != 0 {
				t.Errorf("active streams = %d after disconnecting, want 0", got)
			}
			if r, f := stats.Requests(); r != requests+1 || f != failed {
				t.Errorf("counted %d requests and %d failures, want 1 and 0", r-requests, f-failed)
			}
		})
	}
}

// fileClient serves zeros and fails from the given offset on
func fileClient(failFrom int64) *gotgproto.Client {
	serve := telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
		return func(_ context.Context, input bin.Encoder, output bin.Decoder) error {
			req, ok := input.(*tg.UploadGetFileRequest)
			if !ok || req.Offset >= failFrom {
				return errors.New("failed")
			}
			output.(*tg.UploadFileBox).File = &tg.UploadFile{Bytes: make([]byte, req.Limit)}
			return nil
		}
	})
	return &gotgproto.Client{
		Client: telegram.NewClient(1, "hash", telegram.Options{Middlewares: []telegram.Middleware{serve}}),
		Self:   &tg.User{ID: 1},
	}
}

func TestRequestsAreCounted(t *testing.T) {
	const size = 1 << 20
	document := &types.File{Location: &tg.InputDocumentFileLocation{ID: 1}, FileSize: size, ID: 1}
	photo := &types.File{Location: &tg.InputPhotoFileLocation{ID: 2}, ID: 2}
	tests := []struct {
		name     string
		file     *types.File
		failFrom int64
		badHash  bool
		failed   int64
		bytes    int64
	}{
		{"full download", document, size, false, 0, size},
		{"breaks halfway", document, size / 2, false, 1, size / 2},
		{"photo", photo, size, false, 0, size},
		{"wrong hash", document, size, true, 1, 0},
	}

	gin.SetMode(gin.TestMode)
	utils.Logger = zap.NewNop()
	config.ValueOf.HashLength = 6
	config.ValueOf.StreamConcurrency = 4
	config.ValueOf.StreamBufferCount = 8
	config.ValueOf.StreamTimeoutSec = 30
	config.ValueOf.StreamMaxRetries = 1

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cache.InitCache(zap.NewNop())
			if err := cache.GetCache().Set("file:1:1", tt.file, 60); err != nil {
				t.Fatal(err)
			}
			hash := "000000"
			if !tt.badHash {
				hash = utils.GetShortHash(utils.PackFile(tt.file.FileName, tt.file.FileSize, tt.file.MimeType, tt.file.ID))
			}
			client := fileClient(tt.failFrom)
			bot.Workers.Init(zap.NewNop())
			bot.Workers.Bots = nil
			bot.Workers.AddDefaultClient(client, client.Self)
			router := gin.New()
			Load(zap.NewNop(), router)
			server := httptest.NewServer(router)

			requests, failed := stats.Requests()
			served := stats.BytesServed()
			res, err := http.Get(server.URL + "/stream/1?hash=" + hash)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			server.Close()

			r, f := stats.Requests()
			if r-requests != 1 || f-failed != tt.failed {
				t.Errorf("counted %d requests and %d failures, want 1 and %d", r-requests, f-failed, tt.failed)
			}
			if got := stats.BytesServed() - served; got != tt.bytes {
				t.Errorf("counted %d bytes, want %d", got, tt.bytes)
			}
		})
	}
}
