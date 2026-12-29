package queryapi

import (
	"time"

	"go.kenn.io/msgvault/internal/query"
)

// AggregateResponse represents aggregate query results.
type AggregateResponse struct {
	IndexState       string             `json:"index_state,omitempty"`
	ViewType         string             `json:"view_type"`
	Rows             []AggregateRowJSON `json:"rows"`
	AppliedSourceIDs []int64            `json:"applied_source_ids,omitempty"`
}

// AggregateRowJSON represents a single aggregate row in JSON format.
type AggregateRowJSON struct {
	Key             string `json:"key"`
	Count           int64  `json:"count"`
	TotalSize       int64  `json:"total_size"`
	AttachmentSize  int64  `json:"attachment_size"`
	AttachmentCount int64  `json:"attachment_count"`
	TotalUnique     int64  `json:"total_unique"`
}

// TotalStatsResponse represents detailed stats with filters.
//
// MessageCount is the total over the filtered population; unless the request
// sets hide_deleted=true it includes messages deleted from their source
// account (the archive retains them). ActiveMessages and
// SourceDeletedMessages break that total into its two populations so a client
// can label it rather than guess which semantic the number carries.
type TotalStatsResponse struct {
	IndexState            string  `json:"index_state,omitempty"`
	MessageCount          int64   `json:"message_count"`
	ActiveMessages        int64   `json:"active_messages"`
	SourceDeletedMessages int64   `json:"source_deleted_messages"`
	TotalSize             int64   `json:"total_size"`
	AttachmentCount       int64   `json:"attachment_count"`
	AttachmentSize        int64   `json:"attachment_size"`
	LabelCount            int64   `json:"label_count"`
	AccountCount          int64   `json:"account_count"`
	AppliedSearchScope    *bool   `json:"applied_search_scope,omitzero" nullable:"false"`
	AppliedSourceIDs      []int64 `json:"applied_source_ids,omitempty"`
}

type TextConversationRow struct {
	ConversationID   int64  `json:"conversation_id"`
	Title            string `json:"title"`
	SourceType       string `json:"source_type"`
	MessageCount     int64  `json:"message_count"`
	ParticipantCount int64  `json:"participant_count"`
	LastMessageAt    string `json:"last_message_at,omitempty"`
	LastPreview      string `json:"last_preview"`
}

type TextConversationsResponse struct {
	CacheRevision string                `json:"cache_revision"`
	Count         int                   `json:"count"`
	HasMore       bool                  `json:"has_more"`
	Offset        int                   `json:"offset"`
	Limit         int                   `json:"limit"`
	Conversations []TextConversationRow `json:"conversations"`
}

// toAggregateRowJSON converts query.AggregateRow to JSON format.
func toAggregateRowJSON(row query.AggregateRow) AggregateRowJSON {
	return AggregateRowJSON{
		Key:             row.Key,
		Count:           row.Count,
		TotalSize:       row.TotalSize,
		AttachmentSize:  row.AttachmentSize,
		AttachmentCount: row.AttachmentCount,
		TotalUnique:     row.TotalUnique,
	}
}

func toTextConversationRow(row query.ConversationRow) TextConversationRow {
	var lastMessageAt string
	if !row.LastMessageAt.IsZero() {
		lastMessageAt = row.LastMessageAt.UTC().Format(time.RFC3339)
	}
	return TextConversationRow{
		ConversationID:   row.ConversationID,
		Title:            row.Title,
		SourceType:       row.SourceType,
		MessageCount:     row.MessageCount,
		ParticipantCount: row.ParticipantCount,
		LastMessageAt:    lastMessageAt,
		LastPreview:      row.LastPreview,
	}
}

// StatsResponse converts query.TotalStats to JSON format.
func StatsResponse(stats *query.TotalStats) *TotalStatsResponse {
	if stats == nil {
		return nil
	}
	return &TotalStatsResponse{
		MessageCount:          stats.MessageCount,
		ActiveMessages:        stats.ActiveMessageCount,
		SourceDeletedMessages: stats.SourceDeletedMessageCount,
		TotalSize:             stats.TotalSize,
		AttachmentCount:       stats.AttachmentCount,
		AttachmentSize:        stats.AttachmentSize,
		LabelCount:            stats.LabelCount,
		AccountCount:          stats.AccountCount,
	}
}
