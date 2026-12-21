package utils

import (
	"context"
	"sync"
	"time"
)

// ChatPacer keeps a minimum delay between replies in the same chat
type ChatPacer struct {
	interval time.Duration

	mu   sync.Mutex
	next map[int64]time.Time
}

// NewChatPacer creates a ChatPacer, interval <= 0 disables it
func NewChatPacer(interval time.Duration) *ChatPacer {
	return &ChatPacer{
		interval: interval,
		next:     make(map[int64]time.Time),
	}
}

// Wait blocks until it's this chat's turn
func (p *ChatPacer) Wait(ctx context.Context, chatID int64) error {
	if p == nil || p.interval <= 0 {
		return nil
	}
	now := time.Now()

	p.mu.Lock()
	if len(p.next) > 4096 {
		for id, at := range p.next {
			if at.Before(now) {
				delete(p.next, id)
			}
		}
	}
	at := p.next[chatID]
	if at.Before(now) {
		at = now
	}
	p.next[chatID] = at.Add(p.interval)
	p.mu.Unlock()

	delay := time.Until(at)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Done restarts the delay from now. call it once the reply is sent
func (p *ChatPacer) Done(chatID int64) {
	if p == nil || p.interval <= 0 {
		return
	}
	at := time.Now().Add(p.interval)
	p.mu.Lock()
	defer p.mu.Unlock()
	if at.After(p.next[chatID]) {
		p.next[chatID] = at
	}
}

var SendPacer = NewChatPacer(0)

func InitSendPacer(interval time.Duration) {
	SendPacer = NewChatPacer(interval)
}
