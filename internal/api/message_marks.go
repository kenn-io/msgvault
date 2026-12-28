package api

import (
	"context"
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

type messageMarksReader interface {
	LoadMessageMarks(ctx context.Context, ids []int64) (map[int64]store.MessageMarks, error)
}

func fillMessageMarks[T any](s *Server, w http.ResponseWriter, r *http.Request, rows []T, id func(*T) int64, apply func(*T, store.MessageMarks)) bool {
	return fillMessageMarksWithHandler(s, w, r, rows, id, apply, apiwire.WriteIfContextError)
}

func fillMessageMarksWithHandler[T any](s *Server, w http.ResponseWriter, r *http.Request, rows []T, id func(*T) int64, apply func(*T, store.MessageMarks), handleContextError func(http.ResponseWriter, error) bool) bool {
	reader, ok := s.store.(messageMarksReader)
	if !ok || len(rows) == 0 {
		return true
	}
	ids := make([]int64, 0, len(rows))
	for i := range rows {
		if key := id(&rows[i]); key > 0 {
			ids = append(ids, key)
		}
	}
	marks, err := reader.LoadMessageMarks(r.Context(), ids)
	if err != nil {
		if !handleContextError(w, err) {
			apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message metadata")
		}
		return false
	}
	for i := range rows {
		if mark, found := marks[id(&rows[i])]; found {
			apply(&rows[i], mark)
		}
	}
	return true
}

func (s *Server) fillQuerySummaryMarks(w http.ResponseWriter, r *http.Request, rows []query.MessageSummary) bool {
	return fillMessageMarks(s, w, r, rows, func(row *query.MessageSummary) int64 { return row.ID }, func(row *query.MessageSummary, m store.MessageMarks) {
		row.IsDraft, row.IsEdited, row.Reactions = m.IsDraft, m.IsEdited, m.Reactions
		row.ReplyToMessageID, row.AttachmentNames = m.ReplyToMessageID, m.AttachmentNames
	})
}
