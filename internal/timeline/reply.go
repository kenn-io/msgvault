package timeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/sensitive"
	"go.kenn.io/msgvault/internal/store"
)

func buildReply(ctx context.Context, src Sources, req Request, loc *time.Location, out *Timeline) error {
	ref, err := parseAnchorRef(req.Around, loc)
	if err != nil || ref.kind != "conv" {
		return fmt.Errorf("%w: reply requires a conversation", ErrInvalidRequest)
	}
	// Keep body lookups in the same snapshot as visibility and audience checks.
	ctx, release, err := src.Store.BeginReadSnapshotContext(ctx)
	if err != nil {
		return err
	}
	defer release()
	messages, err := src.Store.ListReplyMessagesContext(ctx, ref.id)
	if errors.Is(err, store.ErrMessageNotFound) {
		return ErrUnknownReference
	}
	if err != nil {
		return err
	}
	if messages.Pending {
		out.ActivityPending = true
		out.Reply = &ReplyContext{ConversationID: ref.id, Channel: "unknown", Examples: []ReplyExample{}, HistoryReason: "activity_pending", ExamplesReason: "activity_pending"}
		return nil
	}
	reply := &ReplyContext{
		ConversationID: ref.id, Channel: string(messages.Channel),
		Key: messages.Key, Examples: []ReplyExample{},
	}
	out.Reply = reply
	switch {
	case messages.Channel != store.ChannelEmail && messages.Channel != store.ChannelChat:
		reply.HistoryReason, reply.ExamplesReason = "unsupported_channel", "unsupported_channel"
		return nil
	case messages.Key == "":
		reply.HistoryReason, reply.ExamplesReason = "no_counterparty", "no_counterparty"
		return nil
	}

	seen := make(map[int64]bool)
	for _, m := range messages.History {
		if seen[m.ConversationID] {
			continue
		}
		text, err := replyText(ctx, src.Store, m.ID)
		if err != nil {
			return err
		}
		if text == "" {
			continue
		}
		seen[m.ConversationID] = true
		m.Snippet = text
		out.History = append(out.History, messageToEntry(m, req.Scope, false))
		if len(out.History) == 10 {
			break
		}
	}
	for _, m := range messages.Examples {
		text, err := replyText(ctx, src.Store, m.ID)
		if err != nil {
			return err
		}
		if text == "" {
			continue
		}
		reply.Examples = append(reply.Examples, ReplyExample{
			ConversationID: m.ConversationID, Date: m.LocalDate, Text: clipText(text, 600),
		})
		if len(reply.Examples) == 3 {
			break
		}
	}
	if len(out.History) == 0 {
		reply.HistoryReason = "no_history"
	}
	if len(reply.Examples) < 3 {
		reply.ExamplesReason = "insufficient_examples"
	}
	if messages.Key == "group" && len(out.History) == 0 && len(reply.Examples) == 0 {
		reply.HistoryReason, reply.ExamplesReason = "no_group_history", "no_group_history"
	}
	historyLimited := messages.HistoryLimited
	for convID := range messages.HistoryConversationLimited {
		if !seen[convID] {
			historyLimited = true
			break
		}
	}
	if len(out.History) < 10 && historyLimited {
		reply.HistoryReason = "candidate_limit"
	}
	if len(reply.Examples) < 3 && messages.ExamplesLimited {
		reply.ExamplesReason = "candidate_limit"
	}
	if out.ActivityPending {
		if reply.HistoryReason != "" {
			reply.HistoryReason = "activity_pending"
		}
		if reply.ExamplesReason != "" {
			reply.ExamplesReason = "activity_pending"
		}
	}
	return nil
}

func replyText(ctx context.Context, st *store.Store, id int64) (string, error) {
	body, err := st.GetMessageBodyText(ctx, id)
	if err != nil {
		return "", err
	}
	text := loops.OwnText(body)
	if len(sensitive.Scan(text)) > 0 {
		return "", nil
	}
	return text, nil
}
