package whatsappprovider

import (
	"context"
	"fmt"
	"slices"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"github.com/edcnogueira/meowmcp/internal/domain"
)

const (
	phoneHistoryPage = 50
	// An online phone answers in about 2s.
	phoneHistoryWait = 8 * time.Second
)

type phoneHistory struct {
	chat    types.JID
	entries []domain.PhoneEntry
}

// PhoneHistory lists what the user's phone holds of a chat in [from, to), with the chat JID the phone keys it by.
// Linked devices never receive system notices and get "message deleted" placeholders under another ID, so the phone
// is the only source of the keys that delete them.
func (p *Provider) PhoneHistory(ctx context.Context, chatJID string, from, to time.Time) (string, []domain.PhoneEntry, error) {
	cli, err := p.readyClient()
	if err != nil {
		return "", nil, err
	}
	chat, err := ParseChatJID(chatJID)
	if err != nil {
		return "", nil, err
	}
	p.historyMu.Lock()
	defer p.historyMu.Unlock()

	chats := p.aliasJIDs(ctx, cli, chat)
	// The phone keys direct chats by LID and stays silent when asked for their phone-number JID.
	slices.SortStableFunc(chats, func(a, b types.JID) int {
		switch {
		case a.Server == b.Server:
			return 0
		case a.Server == types.HiddenUserServer:
			return -1
		}
		return 1
	})

	// The phone returns what precedes the anchor: a made-up message at `to` first, then the oldest line of each page.
	anchor := types.MessageInfo{ID: cli.GenerateMessageID(), Timestamp: to}
	seen := make(map[string]struct{})
	var out []domain.PhoneEntry
	for {
		page, err := p.requestPhoneHistory(ctx, cli, chats, anchor)
		if err != nil {
			return "", nil, err
		}
		chats = []types.JID{page.chat}
		progressed := false
		for _, e := range page.entries {
			if _, dup := seen[e.Message.ID]; dup {
				continue
			}
			seen[e.Message.ID] = struct{}{}
			progressed = true
			if !e.Message.Timestamp.Before(from) && e.Message.Timestamp.Before(to) {
				out = append(out, e)
			}
		}
		if len(page.entries) < phoneHistoryPage || !progressed {
			return page.chat.String(), out, nil
		}
		oldest := page.entries[len(page.entries)-1].Message
		if oldest.Timestamp.Before(from) {
			return page.chat.String(), out, nil
		}
		anchor = types.MessageInfo{MessageSource: types.MessageSource{IsFromMe: oldest.FromMe}, ID: oldest.ID, Timestamp: oldest.Timestamp}
	}
}

func (p *Provider) requestPhoneHistory(ctx context.Context, cli *whatsmeow.Client, chats []types.JID, anchor types.MessageInfo) (phoneHistory, error) {
	for _, chat := range chats {
		select {
		case <-p.history: // late answer to an earlier request
		default:
		}
		anchor.Chat = chat
		if _, err := cli.SendPeerMessage(ctx, cli.BuildHistorySyncRequest(&anchor, phoneHistoryPage)); err != nil {
			return phoneHistory{}, fmt.Errorf("failed to ask the phone for the chat history: %w", err)
		}
		timeout := time.NewTimer(phoneHistoryWait)
	wait:
		for {
			select {
			case h := <-p.history:
				if slices.Contains(chats, h.chat) {
					timeout.Stop()
					return h, nil
				}
			case <-timeout.C:
				break wait
			case <-ctx.Done():
				timeout.Stop()
				return phoneHistory{}, ctx.Err()
			}
		}
	}
	return phoneHistory{}, domain.ErrPhoneUnreachable
}

// deliverPhoneHistory hands an on-demand history answer to PhoneHistory. It is never stored: a late answer would bring
// back messages deleted in the meantime.
func (p *Provider) deliverPhoneHistory(e *events.HistorySync) {
	for _, conv := range e.Data.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		h := phoneHistory{chat: chat.ToNonAD(), entries: make([]domain.PhoneEntry, len(conv.GetMessages()))}
		for i, hm := range conv.GetMessages() {
			h.entries[i] = PhoneEntry(hm.GetMessage())
		}
		select {
		case <-p.history: // answer nobody took
		default:
		}
		select {
		case p.history <- h:
		default:
		}
	}
}

// PhoneEntry reads one line of the phone's history: its key and what it is on screen.
func PhoneEntry(wm *waWeb.WebMessageInfo) domain.PhoneEntry {
	key := wm.GetKey()
	entry := domain.PhoneEntry{Kind: domain.EntryMessage, Message: domain.Message{
		ID:        key.GetID(),
		FromMe:    key.GetFromMe(),
		SenderJID: firstNonEmpty(key.GetParticipant(), wm.GetParticipant()),
		Timestamp: time.Unix(int64(wm.GetMessageTimestamp()), 0),
	}}
	msg := (&events.Message{RawMessage: wm.GetMessage()}).UnwrapRaw()
	switch stub := wm.GetMessageStubType(); {
	case stub == waWeb.WebMessageInfo_VIEWED_ONCE, msg.IsViewOnce, ExtractContent(msg.Message).ViewOnce:
		entry.Kind = domain.EntryViewOnce
	case stub == waWeb.WebMessageInfo_REVOKE, stub == waWeb.WebMessageInfo_ADMIN_REVOKE:
		entry.Kind = domain.EntryDeleted
	case stub != waWeb.WebMessageInfo_UNKNOWN:
		entry.Kind = domain.EntryNotice
	case proto.Size(wm.GetMessage()) == 0:
		// An iPhone lists a message its sender deleted as an empty line with no stub type.
		entry.Kind = domain.EntryDeleted
	}
	return entry
}
