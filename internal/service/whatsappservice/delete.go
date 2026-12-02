package whatsappservice

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/jamillosantos/logctx"
	"go.uber.org/zap"

	"github.com/edcnogueira/meowmcp/internal/domain"
	"github.com/edcnogueira/meowmcp/internal/providers/whatsappprovider"
	"github.com/edcnogueira/meowmcp/internal/repositories/messagesrepo"
)

const deleteBatchSize = 100

type DeleteForMeRequest struct {
	Chat       string
	MessageIDs []string
	Days       []time.Time
	// Kinds narrows Days to these kinds of line; empty wipes the whole days.
	Kinds []domain.EntryKind
}

type DeleteForMeResponse struct {
	Chat    domain.Chat
	Deleted int
	// PhoneUnreachable: the phone did not list every day, so on those only the messages stored here were deleted.
	PhoneUnreachable bool
}

func (s *Service) DeleteForMe(ctx context.Context, req *DeleteForMeRequest) (DeleteForMeResponse, error) {
	if len(req.MessageIDs) == 0 && len(req.Days) == 0 {
		return DeleteForMeResponse{}, errors.New("required: message_ids or dates")
	}
	if len(req.Kinds) > 0 && len(req.Days) == 0 {
		return DeleteForMeResponse{}, errors.New("kinds needs dates: it selects what to delete on those days")
	}
	canonical, aliases, err := s.resolveChat(ctx, req.Chat)
	if err != nil {
		return DeleteForMeResponse{}, err
	}
	chat, err := s.chatInfo(ctx, canonical, aliases)
	if err != nil {
		return DeleteForMeResponse{}, err
	}
	resp := DeleteForMeResponse{Chat: chat}

	ids := make([]string, len(req.MessageIDs))
	for i, id := range req.MessageIDs {
		ids[i] = strings.TrimSpace(id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	msgs := make([]domain.Message, 0, len(ids))
	for _, id := range ids {
		m, err := s.messages.GetMessage(ctx, aliases, id)
		if err != nil {
			return resp, fmt.Errorf("message_id %s: %w", id, err)
		}
		msgs = append(msgs, m)
	}
	phoneChat, placeholders, err := s.phonePlaceholders(ctx, canonical, msgs)
	if err != nil {
		return resp, err
	}
	if len(placeholders) > 0 {
		if err := s.whatsapp.DeleteForMe(ctx, phoneChat, placeholders); err != nil {
			return resp, err
		}
	}
	for batch := range slices.Chunk(msgs, deleteBatchSize) {
		if err := s.whatsapp.DeleteForMe(ctx, canonical, batch); err != nil {
			return resp, err
		}
		if err := s.forget(ctx, aliases, batch); err != nil {
			return resp, err
		}
		resp.Deleted += len(batch)
	}

	for _, day := range req.Days {
		n, listed, err := s.deleteDay(ctx, canonical, aliases, day, req.Kinds)
		resp.Deleted += n
		if err != nil {
			return resp, err
		}
		resp.PhoneUnreachable = resp.PhoneUnreachable || !listed
	}
	return resp, nil
}

// phonePlaceholders finds, for each stored message its sender deleted, the "message deleted" line the phone shows in
// its place. The phone keeps that line under another ID, so deleting the stored ID alone leaves it on screen.
func (s *Service) phonePlaceholders(ctx context.Context, chatJID string, msgs []domain.Message) (phoneChat string, out []domain.Message, err error) {
	for _, m := range msgs {
		if m.Text != whatsappprovider.DeletedMessageText {
			continue
		}
		var entries []domain.PhoneEntry
		phoneChat, entries, err = s.whatsapp.PhoneHistory(ctx, chatJID, m.Timestamp, m.Timestamp.Add(time.Second))
		if err != nil {
			return "", nil, fmt.Errorf("message_id %s: %w", m.ID, err)
		}
		for _, e := range entries {
			if e.Kind == domain.EntryDeleted && e.Message.FromMe == m.FromMe {
				out = append(out, e.Message)
			}
		}
	}
	return phoneChat, out, nil
}

// deleteDay deletes the lines the phone lists for the day by the phone's own keys, then what is stored here of the
// day. Without the phone's list (listed false) only the stored messages go.
func (s *Service) deleteDay(ctx context.Context, chatJID string, aliases []string, day time.Time, kinds []domain.EntryKind) (deleted int, listed bool, err error) {
	end := day.AddDate(0, 0, 1)
	phoneChat, entries, err := s.whatsapp.PhoneHistory(ctx, chatJID, day, end)
	if err != nil && (len(kinds) > 0 || !errors.Is(err, domain.ErrPhoneUnreachable)) {
		return 0, false, fmt.Errorf("failed to list %s on the phone: %w", day.Format(time.DateOnly), err)
	}
	listed = err == nil
	wanted := func(kind domain.EntryKind) bool { return len(kinds) == 0 || slices.Contains(kinds, kind) }

	onPhone := make(map[string]struct{}, len(entries))
	targets := make([]domain.Message, 0, len(entries))
	for _, e := range entries {
		if wanted(e.Kind) {
			onPhone[e.Message.ID] = struct{}{}
			targets = append(targets, e.Message)
		}
	}
	for batch := range slices.Chunk(targets, deleteBatchSize) {
		if err := s.whatsapp.DeleteForMe(ctx, phoneChat, batch); err != nil {
			return deleted, listed, err
		}
		deleted += len(batch)
	}

	var cursor int64
	for {
		rows, err := s.messages.ListMessages(ctx, &messagesrepo.ListMessagesRequest{
			ChatJIDs: aliases,
			After:    day,
			Before:   end,
			Forward:  true,
			AfterSeq: cursor,
			Limit:    deleteBatchSize,
		})
		if err != nil {
			return deleted, listed, fmt.Errorf("failed to load messages of %s: %w", day.Format(time.DateOnly), err)
		}
		if len(rows) == 0 {
			return deleted, listed, nil
		}
		cursor = rows[len(rows)-1].Seq

		var gone, unsent []domain.Message
		for _, m := range rows {
			kind := storedKind(m)
			_, sent := onPhone[m.ID]
			if !sent && !wanted(kind) {
				continue
			}
			gone = append(gone, m)
			// A stored deleted message went above under the ID the phone lists it by, or the phone no longer has it.
			if !sent && !(listed && kind == domain.EntryDeleted) {
				unsent = append(unsent, m)
			}
		}
		if len(unsent) > 0 {
			if err := s.whatsapp.DeleteForMe(ctx, chatJID, unsent); err != nil {
				return deleted, listed, err
			}
			deleted += len(unsent)
		}
		if err := s.forget(ctx, aliases, gone); err != nil {
			return deleted, listed, err
		}
	}
}

func storedKind(m domain.Message) domain.EntryKind {
	switch {
	case m.Text == whatsappprovider.DeletedMessageText:
		return domain.EntryDeleted
	case m.ViewOnce:
		return domain.EntryViewOnce
	}
	return domain.EntryMessage
}

// forget removes messages already deleted on WhatsApp from the local history, with their stored media.
func (s *Service) forget(ctx context.Context, aliases []string, msgs []domain.Message) error {
	if len(msgs) == 0 {
		return nil
	}
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	if err := s.messages.DeleteMessages(ctx, aliases, ids); err != nil {
		return fmt.Errorf("failed to delete messages from local history: %w", err)
	}
	for _, m := range msgs {
		if m.MediaFile == "" {
			continue
		}
		if err := os.Remove(m.MediaFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logctx.Error(ctx, "failed to remove media file of deleted message",
				zap.String("chat_jid", m.ChatJID), zap.String("message_id", m.ID), zap.Error(err))
		}
	}
	return nil
}
