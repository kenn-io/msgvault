// Package readermarks fills in message metadata for embedded MCP reads.
package readermarks

import (
	"context"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func Search(ctx context.Context, st *store.Store, result *query.SearchFastResult) error {
	if st == nil || len(result.Conversations) == 0 {
		return Summaries(ctx, st, result.Messages)
	}
	rows := make([]query.MessageSummary, len(result.Conversations))
	for i := range result.Conversations {
		rows[i] = result.Conversations[i].MessageSummary
	}
	if err := Summaries(ctx, st, rows); err != nil {
		return err
	}
	for i := range rows {
		result.Conversations[i].MessageSummary = rows[i]
	}
	return nil
}

func Summaries(ctx context.Context, st *store.Store, rows []query.MessageSummary) error {
	if st == nil {
		return nil
	}
	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	marks, err := st.LoadMessageMarks(ctx, ids)
	if err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		m := marks[row.ID]
		row.IsDraft, row.IsEdited, row.Reactions = m.IsDraft, m.IsEdited, m.Reactions
		row.ReplyToMessageID, row.AttachmentNames = m.ReplyToMessageID, m.AttachmentNames
	}
	return nil
}

func Thread(ctx context.Context, st *store.Store, page *query.ThreadPage) error {
	if st == nil {
		return nil
	}
	ids := make([]int64, len(page.Messages))
	for i := range page.Messages {
		ids[i] = page.Messages[i].ID
	}
	marks, err := st.LoadMessageMarks(ctx, ids)
	if err != nil {
		return err
	}
	for i := range page.Messages {
		row := &page.Messages[i]
		m := marks[row.ID]
		row.IsDraft, row.IsEdited, row.Reactions = m.IsDraft, m.IsEdited, m.Reactions
		row.ReplyToMessageID, row.AttachmentNames = m.ReplyToMessageID, m.AttachmentNames
	}
	return nil
}

func Message(ctx context.Context, st *store.Store, msg *query.MessageDetail) error {
	if st == nil {
		return nil
	}
	marks, err := st.LoadMessageMarks(ctx, []int64{msg.ID})
	if err != nil {
		return err
	}
	m := marks[msg.ID]
	msg.IsDraft, msg.IsEdited, msg.Reactions = m.IsDraft, m.IsEdited, m.Reactions
	return nil
}
