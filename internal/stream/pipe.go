package stream

import (
	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/utils"
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/celestix/gotgproto"
	"github.com/gotd/td/tg"
	"go.uber.org/zap"
)

// calculateBlockSize func determines optimal block size based on the range requested.
// Smaller ranges use smaller blocks to reduce wasted bandwidth during seeks.
func calculateBlockSize(start, end int64) int64 {
	size := end - start + 1

	switch {
	case size < 512*1024: // < 512KB
		return 64 * 1024 // 64KB blocks
	case size < 2*1024*1024: // < 2MB
		return 256 * 1024 // 256KB blocks
	default:
		return 1024 * 1024 // 1MB blocks by default
	}
}

// StreamPipe reads data from Telegram with concurrent prefetching. implements `io.ReadCloser`.
// credits: [teldrive](https://github.com/tgdrive/teldrive/blob/1071a6e8b5a4076cacc5a0989ef245fae517d837/internal/reader/tg_reader.go)
type StreamPipe struct {
	ctx    context.Context
	cancel context.CancelFunc
	log    *zap.Logger

	// tg connection
	client   *gotgproto.Client
	location tg.InputFileLocationClass

	// range stuff
	start      int64
	end        int64
	blockSize  int64
	totalBytes int64

	// prefetch pipeline
	blockQueue chan chan blockResult

	// current read state
	currentBlock []byte
	blockOffset  int64
	bytesRead    int64

	// lifecycle
	closeOnce sync.Once
}

// class function which creates a StreamPipe with default configuration.
func NewStreamPipe(
	ctx context.Context,
	client *gotgproto.Client,
	location tg.InputFileLocationClass,
	start, end int64,
	log *zap.Logger,
) (io.ReadCloser, error) {

	if start > end {
		return nil, fmt.Errorf("invalid range: start (%d) > end (%d)", start, end)
	}

	ctx, cancel := context.WithCancel(ctx)

	totalBytes := end - start + 1
	blockSize := calculateBlockSize(start, end)

	p := &StreamPipe{
		ctx:        ctx,
		cancel:     cancel,
		log:        log.Named("StreamPipe"),
		client:     client,
		location:   location,
		start:      start,
		end:        end,
		blockSize:  blockSize,
		totalBytes: totalBytes,
		blockQueue: make(chan chan blockResult, config.ValueOf.StreamBufferCount+config.ValueOf.StreamConcurrency),
	}

	// start prefetching in background
	go p.prefetch()

	return p, nil
}

// Read implements io.Reader
func (p *StreamPipe) Read(buf []byte) (n int, err error) {
	if p.bytesRead >= p.totalBytes {
		p.log.Sugar().Debug("EOF (bytesread == contentLength)")
		return 0, io.EOF
	}

	// need a new block?
	if p.blockOffset >= int64(len(p.currentBlock)) {
		block, err := p.nextBlock()
		if err != nil {
			return 0, err
		}
		p.currentBlock = block
		p.blockOffset = 0
	}

	// copy available data
	n = copy(buf, p.currentBlock[p.blockOffset:])
	p.blockOffset += int64(n)
	p.bytesRead += int64(n)

	return n, nil
}

// Close implements io.Closer.
// it cancels prefetching and releases resources.
func (p *StreamPipe) Close() error {
	p.closeOnce.Do(func() {
		p.cancel()
	})
	return nil
}

// blockResult holds the outcome of a single block download.
type blockResult struct {
	data []byte
	err  error
}

// nextBlock waits for the next block in order.
func (p *StreamPipe) nextBlock() ([]byte, error) {
	var result chan blockResult
	select {
	case next, ok := <-p.blockQueue:
		if !ok {
			return nil, ErrPipeDrained
		}
		result = next
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}

	select {
	case res := <-result:
		if res.err != nil {
			if p.ctx.Err() == nil {
				p.log.Error("block download failed", zap.Error(res.err))
			}
			p.cancel()
			return nil, ErrPipeDrained
		}
		return res.data, nil
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

// prefetch queues the blocks in order and starts a new one as soon as another is done.
func (p *StreamPipe) prefetch() {
	defer close(p.blockQueue)

	alignedStart := p.start - (p.start % p.blockSize)
	totalBlocks := (p.end-alignedStart)/p.blockSize + 1
	slots := make(chan struct{}, config.ValueOf.StreamConcurrency)

	for n := range totalBlocks {
		result := make(chan blockResult, 1)
		select {
		case p.blockQueue <- result:
		case <-p.ctx.Done():
			return
		}
		select {
		case slots <- struct{}{}:
		case <-p.ctx.Done():
			return
		}
		go func() {
			defer func() { <-slots }()
			data, err := p.fetch(alignedStart + n*p.blockSize)
			result <- blockResult{data: data, err: err}
		}()
	}
}

// fetch downloads the block at offset and cuts it to the requested range.
func (p *StreamPipe) fetch(offset int64) ([]byte, error) {
	needed := min(p.blockSize, p.end-offset+1)
	data, err := p.downloadBlockWithRetry(offset, needed)
	if err != nil {
		return nil, err
	}
	return data[max(0, p.start-offset):needed], nil
}

// downloadBlockWithRetry fetches a block with exponential backoff retry.
// a block with less than needed bytes counts as failed.
func (p *StreamPipe) downloadBlockWithRetry(offset, needed int64) ([]byte, error) {
	var lastErr error

	// TODO: make configurable later
	backoff := 100 * time.Millisecond   // initial backoff = 100ms
	const maxBackoff = 15 * time.Second // max backoff = 15s

	for attempt := 0; attempt < config.ValueOf.StreamMaxRetries; attempt++ {
		// check context before each attempt
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}

		ctx, cancel := context.WithTimeout(p.ctx, time.Duration(config.ValueOf.StreamTimeoutSec)*time.Second)
		data, err := utils.TimeFuncWithResult(p.log, "downloadBlock", func() ([]byte, error) {
			return p.downloadBlock(ctx, offset)
		})
		cancel()

		if err == nil && int64(len(data)) < needed {
			err = fmt.Errorf("%w: got %d of %d bytes", ErrShortBlock, len(data), needed)
		}
		if err == nil {
			return data, nil
		}

		lastErr = err

		// don't retry on context cancellation
		if p.ctx.Err() != nil {
			return nil, p.ctx.Err()
		}

		// exponential backoff
		select {
		case <-time.After(backoff):
			backoff *= 2
			// making sure backoff doesn't grow indefinitely in case of persistent failures
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		case <-p.ctx.Done():
			return nil, p.ctx.Err()
		}
	}

	return nil, fmt.Errorf("%w: %v", ErrMaxRetriesExceeded, lastErr)
}

// downloadBlock fetches a single block from Telegram.
func (p *StreamPipe) downloadBlock(ctx context.Context, offset int64) ([]byte, error) {
	p.log.Sugar().Debugf("Downloading block at offset %d (block size: %d)", offset, p.blockSize)
	res, err := p.client.API().UploadGetFile(ctx, &tg.UploadGetFileRequest{
		Offset:   offset,
		Limit:    int(p.blockSize),
		Location: p.location,
	})

	if err != nil {
		return nil, err
	}

	switch result := res.(type) {
	case *tg.UploadFile:
		return result.Bytes, nil
	case *tg.UploadFileCDNRedirect:
		// handle CDN redirect if needed (not implemented here, but could be added)
		// https://core.telegram.org/cdn
		return nil, fmt.Errorf("CDN redirect not supported in this implementation (redirect to DC %d)", result.DCID)
	default:
		return nil, fmt.Errorf("unexpected response type: %T", res)
	}
}
