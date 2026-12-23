package utils

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"EverythingSuckz/fsb/config"

	"github.com/celestix/gotgproto/storage"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
)

type channelInvoker struct{ calls int }

func (c *channelInvoker) Invoke(_ context.Context, _ bin.Encoder, output bin.Decoder) error {
	c.calls++
	channel := &tg.Channel{ID: 1234}
	channel.SetAccessHash(5)
	output.(*tg.MessagesChatsBox).Chats = &tg.MessagesChats{Chats: []tg.ChatClass{channel}}
	return nil
}

func TestGetLogChannelPeerIsCached(t *testing.T) {
	config.ValueOf.LogChannelID = 1234
	invoker := &channelInvoker{}
	peers := storage.NewPeerStorage(nil, true)
	for i := 0; i < 3; i++ {
		channel, err := GetLogChannelPeer(context.Background(), tg.NewClient(invoker), peers)
		if err != nil {
			t.Fatal(err)
		}
		if channel.ChannelID != 1234 || channel.AccessHash != 5 {
			t.Fatalf("wrong channel: %+v", channel)
		}
	}
	if invoker.calls != 1 {
		t.Errorf("asked telegram for the channel %d times, want 1", invoker.calls)
	}
}

func TestIsClientDisconnectError(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("write: broken pipe"), true},
		{context.Canceled, true},
		{fmt.Errorf("read: %w", context.Canceled), true},
		{context.DeadlineExceeded, false},
		{errors.New("pipe drained"), false},
	}
	for _, tt := range tests {
		if got := IsClientDisconnectError(tt.err); got != tt.want {
			t.Errorf("IsClientDisconnectError(%v) = %v, want %v", tt.err, got, tt.want)
		}
	}
}

func TestFileFromMediaKeepsDataCentre(t *testing.T) {
	for name, media := range map[string]tg.MessageMediaClass{
		"document": &tg.MessageMediaDocument{Document: &tg.Document{DCID: 4}},
		"photo":    &tg.MessageMediaPhoto{Photo: &tg.Photo{DCID: 4, Sizes: []tg.PhotoSizeClass{&tg.PhotoSize{Type: "x"}}}},
	} {
		file, err := FileFromMedia(media)
		if err != nil {
			t.Fatal(err)
		}
		if file.DC != 4 {
			t.Errorf("%s: data centre = %d, want 4", name, file.DC)
		}
	}
}
