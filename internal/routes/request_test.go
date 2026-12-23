package routes

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"testing"

	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/bot"
	"EverythingSuckz/fsb/internal/cache"
	"EverythingSuckz/fsb/internal/utils"

	"github.com/celestix/gotgproto"
	"github.com/celestix/gotgproto/storage"
	"github.com/gin-gonic/gin"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

const (
	movieSize = 3<<20 + 123
	// links people already shared have to keep working, never change this value
	movieLink = "/stream/7?hash=9a81cf"
)

// movieServer runs the real routes, telegram only has message 7 with a file of random data
func movieServer(t *testing.T) (server *httptest.Server, data []byte, lookups *int) {
	data = make([]byte, movieSize)
	rand.New(rand.NewSource(1)).Read(data)
	lookups = new(int)
	movie := &tg.Document{
		ID: 42, Size: movieSize, MimeType: "video/x-matroska", DCID: 4,
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "movie.mkv"}},
	}
	fake := telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			switch req := input.(type) {
			case *tg.ChannelsGetMessagesRequest:
				*lookups++
				var message tg.MessageClass = &tg.MessageEmpty{}
				if req.ID[0].(*tg.InputMessageID).ID == 7 {
					message = &tg.Message{ID: 7, Media: &tg.MessageMediaDocument{Document: movie}}
				}
				output.(*tg.MessagesMessagesBox).Messages = &tg.MessagesChannelMessages{Messages: []tg.MessageClass{message}}
			case *tg.UploadGetFileRequest:
				if dc := bot.FileDC(ctx); dc != 4 {
					t.Errorf("download was meant for data centre %d, want 4", dc)
				}
				end := min(req.Offset+int64(req.Limit), movieSize)
				output.(*tg.UploadFileBox).File = &tg.UploadFile{Bytes: bytes.Clone(data[req.Offset:end])}
			default:
				return errors.New("unexpected request")
			}
			return nil
		}
	})
	peers := storage.NewPeerStorage(nil, true)
	peers.AddPeer(logChannelID, 1, storage.TypeChannel, "")
	client := &gotgproto.Client{
		Client:      telegram.NewClient(1, "hash", telegram.Options{Middlewares: []telegram.Middleware{fake}}),
		Self:        &tg.User{ID: 1},
		PeerStorage: peers,
	}

	gin.SetMode(gin.TestMode)
	utils.Logger = zap.NewNop()
	config.ValueOf.LogChannelID = logChannelID
	config.ValueOf.HashLength = 6
	config.ValueOf.StreamConcurrency = 4
	config.ValueOf.StreamBufferCount = 8
	config.ValueOf.StreamTimeoutSec = 30
	config.ValueOf.StreamMaxRetries = 3
	cache.InitCache(zap.NewNop())
	bot.Workers.Init(zap.NewNop())
	bot.Workers.Bots = nil
	bot.Workers.AddDefaultClient(client, client.Self)
	router := gin.New()
	Load(zap.NewNop(), router)
	server = httptest.NewServer(router)
	t.Cleanup(server.Close)
	return server, data, lookups
}

func get(t *testing.T, method, url, byteRange string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, body
}

func TestStreamRequest(t *testing.T) {
	server, data, lookups := movieServer(t)
	tests := []struct {
		name         string
		byteRange    string
		status       int
		contentRange string
		want         []byte
	}{
		{"whole file", "", 200, "", data},
		{"player opens the file", "bytes=0-", 206, "bytes 0-3145850/3145851", data},
		{"player skips ahead", "bytes=2000001-", 206, "bytes 2000001-3145850/3145851", data[2000001:]},
		{"download manager part", "bytes=1000001-2000000", 206, "bytes 1000001-2000000/3145851", data[1000001:2000001]},
		{"first byte", "bytes=0-0", 206, "bytes 0-0/3145851", data[:1]},
		{"last 100 bytes", "bytes=-100", 206, "bytes 3145751-3145850/3145851", data[movieSize-100:]},
		{"end past the file", "bytes=3145800-9999999", 206, "bytes 3145800-3145850/3145851", data[3145800:]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, body := get(t, http.MethodGet, server.URL+movieLink, tt.byteRange)
			if res.StatusCode != tt.status {
				t.Fatalf("status = %d, want %d: %.100s", res.StatusCode, tt.status, body)
			}
			if !bytes.Equal(body, tt.want) {
				t.Errorf("got %d bytes, want the exact %d bytes of the range", len(body), len(tt.want))
			}
			if res.ContentLength != int64(len(tt.want)) {
				t.Errorf("Content-Length = %d, want %d", res.ContentLength, len(tt.want))
			}
			for header, want := range map[string]string{
				"Content-Range":       tt.contentRange,
				"Content-Type":        "video/x-matroska",
				"Accept-Ranges":       "bytes",
				"Content-Disposition": `inline; filename="movie.mkv"`,
			} {
				if got := res.Header.Get(header); got != want {
					t.Errorf("%s = %q, want %q", header, got, want)
				}
			}
		})
	}
	if *lookups != 1 {
		t.Errorf("asked telegram for the file details %d times, want 1", *lookups)
	}
}

func TestHeadRequestSendsNoData(t *testing.T) {
	server, _, _ := movieServer(t)
	res, body := get(t, http.MethodHead, server.URL+movieLink, "")
	if res.StatusCode != http.StatusOK || res.ContentLength != movieSize || len(body) != 0 {
		t.Errorf("status %d, length %d and %d bytes, want 200, %d and none", res.StatusCode, res.ContentLength, len(body), movieSize)
	}
}

func TestDownloadLink(t *testing.T) {
	server, _, _ := movieServer(t)
	res, _ := get(t, http.MethodGet, server.URL+movieLink+"&d=true", "bytes=0-0")
	if got, want := res.Header.Get("Content-Disposition"), `attachment; filename="movie.mkv"`; got != want {
		t.Errorf("Content-Disposition = %q, want %q", got, want)
	}
}

func TestBadRequestsAreRejected(t *testing.T) {
	server, _, _ := movieServer(t)
	tests := []struct{ name, path, byteRange string }{
		{"no hash", "/stream/7", ""},
		{"wrong hash", "/stream/7?hash=000000", ""},
		{"part of the hash", movieLink[:len(movieLink)-1], ""},
		{"not a number", "/stream/abc?hash=000000", ""},
		{"deleted file", "/stream/8?hash=000000", ""},
		{"range after the end", movieLink, "bytes=9999999-"},
		{"broken range", movieLink, "bytes=x-y"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, body := get(t, http.MethodGet, server.URL+tt.path, tt.byteRange)
			if res.StatusCode < 400 || res.StatusCode > 499 {
				t.Errorf("status = %d, want a 4xx: %.100s", res.StatusCode, body)
			}
			if len(body) > 200 {
				t.Errorf("sent %d bytes with the error", len(body))
			}
		})
	}
}
