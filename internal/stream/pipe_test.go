package stream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand"
	"sync"
	"testing"
	"time"

	"EverythingSuckz/fsb/config"

	"github.com/celestix/gotgproto"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

// fakeFile answers download requests from memory, onRequest can change the reply
type fakeFile struct {
	data      []byte
	onRequest func(ctx context.Context, attempt int, offset int64, block []byte) ([]byte, error)

	mu       sync.Mutex
	attempts map[int64]int
}

func newFakeFile(size int) *fakeFile {
	data := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(data)
	return &fakeFile{data: data, attempts: map[int64]int{}}
}

func (f *fakeFile) invoke(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
	req := input.(*tg.UploadGetFileRequest)
	f.mu.Lock()
	f.attempts[req.Offset]++
	attempt := f.attempts[req.Offset]
	f.mu.Unlock()

	size := int64(len(f.data))
	block := f.data[min(req.Offset, size):min(req.Offset+int64(req.Limit), size)]
	if f.onRequest != nil {
		var err error
		if block, err = f.onRequest(ctx, attempt, req.Offset, block); err != nil {
			return err
		}
	}
	output.(*tg.UploadFileBox).File = &tg.UploadFile{Bytes: bytes.Clone(block)}
	return nil
}

func (f *fakeFile) requests() (total int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.attempts {
		total += n
	}
	return total
}

func (f *fakeFile) open(t testing.TB, ctx context.Context, start, end int64) io.ReadCloser {
	t.Helper()
	config.ValueOf.StreamConcurrency = 4
	config.ValueOf.StreamBufferCount = 8
	config.ValueOf.StreamTimeoutSec = 30
	config.ValueOf.StreamMaxRetries = 3
	fake := telegram.MiddlewareFunc(func(tg.Invoker) telegram.InvokeFunc { return f.invoke })
	client := &gotgproto.Client{
		Client: telegram.NewClient(1, "hash", telegram.Options{Middlewares: []telegram.Middleware{fake}}),
	}
	pipe, err := NewStreamPipe(ctx, client, &tg.InputDocumentFileLocation{ID: 1}, start, end, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pipe.Close() })
	return pipe
}

func TestStreamReturnsExactRange(t *testing.T) {
	const kb, mb = 1 << 10, 1 << 20
	const size = 40*mb + 123
	file := newFakeFile(size)
	tests := []struct {
		name       string
		start, end int64
	}{
		{"first byte", 0, 0},
		{"last byte", size - 1, size - 1},
		{"inside one block", 100, 200},
		{"exactly one block", 64 * kb, 128*kb - 1},
		{"across a block edge", 64*kb - 1, 64 * kb},
		{"unaligned, 256 KB blocks", mb + 7, 2*mb + 11},
		{"unaligned, 1 MB blocks", 3*mb + 7, 39*mb + 11},
		{"end of the file", 38*mb + 5, size - 1},
		{"whole file", 0, size - 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := io.ReadAll(file.open(t, context.Background(), tt.start, tt.end))
			if err != nil {
				t.Fatal(err)
			}
			if want := file.data[tt.start : tt.end+1]; !bytes.Equal(got, want) {
				t.Errorf("got %d bytes, want the exact %d bytes of the range", len(got), len(want))
			}
		})
	}
}

func TestStreamRejectsInvalidRange(t *testing.T) {
	if _, err := NewStreamPipe(context.Background(), nil, nil, 10, 9, zap.NewNop()); err == nil {
		t.Error("no error for a range that ends before it starts")
	}
}

func TestStreamRetriesShortBlock(t *testing.T) {
	const size = 5 << 20
	for name, offset := range map[string]int64{"first": 0, "middle": 1 << 20, "last": 4 << 20} {
		t.Run(name, func(t *testing.T) {
			file := newFakeFile(size)
			file.onRequest = func(_ context.Context, attempt int, o int64, block []byte) ([]byte, error) {
				if o == offset && attempt == 1 {
					return block[:1000], nil
				}
				return block, nil
			}
			got, err := io.ReadAll(file.open(t, context.Background(), 0, size-1))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, file.data) {
				t.Error("a short block changed the data")
			}
		})
	}
}

func TestStreamFailsInsteadOfSkippingData(t *testing.T) {
	const size, bad = 5 << 20, 1 << 20
	file := newFakeFile(size)
	file.onRequest = func(_ context.Context, _ int, offset int64, block []byte) ([]byte, error) {
		if offset == bad {
			return block[:1000], nil
		}
		return block, nil
	}
	got, err := io.ReadAll(file.open(t, context.Background(), 0, size-1))
	if !errors.Is(err, ErrPipeDrained) {
		t.Errorf("error = %v, want %v", err, ErrPipeDrained)
	}
	if !bytes.Equal(got, file.data[:bad]) {
		t.Errorf("got %d bytes, want only the %d good ones before the bad block", len(got), bad)
	}
}

func TestStreamRetriesFailedBlock(t *testing.T) {
	const size, bad = 5 << 20, 1 << 20
	tests := []struct {
		name     string
		failures int
		wantErr  error
	}{
		{"recovers on the last try", 2, nil},
		{"gives up after the last try", 3, ErrPipeDrained},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := newFakeFile(size)
			file.onRequest = func(_ context.Context, attempt int, offset int64, block []byte) ([]byte, error) {
				if offset == bad && attempt <= tt.failures {
					return nil, errors.New("connection lost")
				}
				return block, nil
			}
			got, err := io.ReadAll(file.open(t, context.Background(), 0, size-1))
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want %v", err, tt.wantErr)
			}
			want := file.data
			if tt.wantErr != nil {
				want = want[:bad]
			}
			if !bytes.Equal(got, want) {
				t.Errorf("got %d bytes, want %d correct ones", len(got), len(want))
			}
			if n := file.attempts[bad]; n != 3 {
				t.Errorf("block was requested %d times, want 3", n)
			}
		})
	}
}

func TestStreamSendsFirstBlockWithoutWaitingForTheNext(t *testing.T) {
	file := newFakeFile(5 << 20)
	file.onRequest = func(ctx context.Context, _ int, offset int64, block []byte) ([]byte, error) {
		if offset > 0 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return block, nil
	}
	pipe := file.open(t, context.Background(), 0, 5<<20-1)
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(pipe, make([]byte, 512<<10))
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the first block waited for the others")
	}
}

func TestStreamStartsNextBlockWhenOneIsDone(t *testing.T) {
	const fifth = 4 << 20
	file := newFakeFile(20 << 20)
	started := make(chan struct{})
	file.onRequest = func(ctx context.Context, _ int, offset int64, block []byte) ([]byte, error) {
		if offset == 0 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if offset == fifth {
			close(started)
		}
		return block, nil
	}
	file.open(t, context.Background(), 0, 20<<20-1)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Error("the fifth block waited for the first one")
	}
}

func TestStreamLimitsBlocksAhead(t *testing.T) {
	file := newFakeFile(100 << 20)
	var mu sync.Mutex
	var active, most int
	file.onRequest = func(_ context.Context, _ int, _ int64, block []byte) ([]byte, error) {
		mu.Lock()
		active++
		most = max(most, active)
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		active--
		mu.Unlock()
		return block, nil
	}
	file.open(t, context.Background(), 0, 100<<20-1)
	time.Sleep(300 * time.Millisecond)
	if n := file.requests(); n != 12 {
		t.Errorf("fetched %d blocks before anyone read, want 12 (8 buffered and 4 parallel)", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if most != 4 {
		t.Errorf("%d blocks at once, want 4", most)
	}
}

func TestStreamBlockSize(t *testing.T) {
	const kb, mb = 1 << 10, 1 << 20
	for size, want := range map[int64]int64{
		100 * kb: 64 * kb,
		1 * mb:   256 * kb,
		2*mb - 1: 256 * kb,
		2 * mb:   mb,
		10 * mb:  mb,
		100 * mb: mb,
	} {
		if got := calculateBlockSize(5*mb, 5*mb+size-1); got != want {
			t.Errorf("%d KB range uses %d KB blocks, want %d KB", size/kb, got/kb, want/kb)
		}
	}
}

func TestStreamStopsFetching(t *testing.T) {
	for _, how := range []string{"disconnect", "close"} {
		t.Run(how, func(t *testing.T) {
			file := newFakeFile(100 << 20)
			ctx, disconnect := context.WithCancel(context.Background())
			defer disconnect()
			pipe := file.open(t, ctx, 0, 100<<20-1)
			if _, err := io.ReadFull(pipe, make([]byte, 1<<20)); err != nil {
				t.Fatal(err)
			}
			if how == "close" {
				pipe.Close()
			} else {
				disconnect()
			}
			if _, err := io.Copy(io.Discard, pipe); err == nil {
				t.Error("no error after the stream was stopped")
			}
			time.Sleep(50 * time.Millisecond)
			before := file.requests()
			time.Sleep(200 * time.Millisecond)
			if after := file.requests(); after != before || after > 30 {
				t.Errorf("requests went from %d to %d after the stream was stopped", before, after)
			}
		})
	}
}

func BenchmarkStream(b *testing.B) {
	const size = 32 << 20
	for _, latency := range []time.Duration{0, 50 * time.Millisecond, 200 * time.Millisecond} {
		b.Run(latency.String(), func(b *testing.B) {
			file := newFakeFile(size)
			file.onRequest = func(_ context.Context, _ int, _ int64, block []byte) ([]byte, error) {
				time.Sleep(latency)
				return block, nil
			}
			b.SetBytes(size)
			for b.Loop() {
				if _, err := io.Copy(io.Discard, file.open(b, context.Background(), 0, size-1)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
