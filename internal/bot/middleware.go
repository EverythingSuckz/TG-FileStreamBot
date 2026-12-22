package bot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"EverythingSuckz/fsb/config"

	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// floodWatcher logs and tracks every FLOOD_WAIT response
type floodWatcher struct {
	log     *zap.Logger
	tracker *floodTracker
}

func (m floodWatcher) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		err := next.Invoke(ctx, input, output)
		if d, ok := tgerr.AsFloodWait(err); ok {
			m.tracker.limit(d)
			m.log.Warn("Telegram asked to wait",
				zap.String("method", methodName(input)),
				zap.Duration("wait", d),
			)
		}
		return err
	}
}

// methodName: *tg.MessagesForwardMessagesRequest -> MessagesForwardMessages
func methodName(input bin.Encoder) string {
	name := fmt.Sprintf("%T", input)
	name = strings.TrimPrefix(name, "*tg.")
	name = strings.TrimSuffix(name, "Request")
	return name
}

// GetFloodMiddleware returns the flood handling used by all clients.
// waiter goes first so that retries are logged and rate limited too.
func GetFloodMiddleware(log *zap.Logger, tracker *floodTracker) []telegram.Middleware {
	return newFloodMiddleware(
		log.Named("FloodWait"),
		tracker,
		uint(config.ValueOf.FloodWaitMaxRetries),
		time.Duration(config.ValueOf.FloodWaitMaxWaitSec)*time.Second,
		time.Duration(config.ValueOf.RateLimitIntervalMs)*time.Millisecond,
		config.ValueOf.RateLimitBurst,
	)
}

func newFloodMiddleware(
	log *zap.Logger,
	tracker *floodTracker,
	maxRetries uint,
	maxWait time.Duration,
	interval time.Duration,
	burst int,
) []telegram.Middleware {
	waiter := floodwait.NewSimpleWaiter().
		WithMaxRetries(maxRetries).
		WithMaxWait(maxWait)
	limiter := ratelimit.New(rate.Every(interval), burst)
	return []telegram.Middleware{
		waiter,
		floodWatcher{log: log, tracker: tracker},
		limiter,
	}
}
