package commands

import (
	"fmt"
	"strings"
	"time"

	"EverythingSuckz/fsb/config"
	"EverythingSuckz/fsb/internal/stats"
	"EverythingSuckz/fsb/internal/utils"

	"github.com/celestix/gotgproto/dispatcher"
	"github.com/celestix/gotgproto/dispatcher/handlers"
	"github.com/celestix/gotgproto/ext"
	"github.com/celestix/gotgproto/storage"
)

func (m *command) LoadStats(dispatcher dispatcher.Dispatcher) {
	log := m.log.Named("stats")
	defer log.Sugar().Info("Loaded")
	dispatcher.AddHandler(handlers.NewCommand("stats", sendStats))
}

func sendStats(ctx *ext.Context, u *ext.Update) error {
	chatId := u.EffectiveChat().GetID()
	peerChatId := ctx.PeerStorage.GetPeerById(chatId)
	if peerChatId.Type != int(storage.TypeUser) {
		return dispatcher.EndGroups
	}
	if !isOwner(chatId) {
		ctx.Reply(u, ext.ReplyTextString("Only the bot owner can use this command."), nil)
		return dispatcher.EndGroups
	}
	ctx.Reply(u, ext.ReplyTextString(statsText()), nil)
	return dispatcher.EndGroups
}

// isOwner falls back to the first allowed user when OWNER_ID isn't set
func isOwner(userID int64) bool {
	owner := config.ValueOf.OwnerID
	if owner == 0 && len(config.ValueOf.AllowedUsers) != 0 {
		owner = config.ValueOf.AllowedUsers[0]
	}
	return owner != 0 && userID == owner
}

func statsText() string {
	active := 0
	var bots strings.Builder
	for _, b := range stats.Bots() {
		active += b.Active
		fmt.Fprintf(&bots, "\n@%s (DC %d): %d active, %d total", b.Username, b.DC, b.Active, b.Total)
		if b.FloodWait > 0 {
			fmt.Fprintf(&bots, ", waiting %ds", int(b.FloodWait.Seconds())+1)
		}
	}
	total, failed := stats.Requests()
	return fmt.Sprintf("Uptime: %s\nRequests: %d (%d failed)\nData served: %s\nActive streams: %d\n\nBots:%s",
		utils.TimeFormat(uint64(time.Since(stats.StartTime).Seconds())),
		total, failed,
		stats.FormatBytes(stats.BytesServed()),
		active,
		bots.String(),
	)
}
