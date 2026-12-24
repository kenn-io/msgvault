package query

import (
	"time"
)

type PersonInboxRequest struct {
	CanonicalID int64
}

type PersonInboxRow struct {
	SourceID          int64      `json:"source_id"`
	SourceType        string     `json:"source_type"`
	SourceIdentifier  string     `json:"source_identifier"`
	ConversationCount int64      `json:"conversation_count"`
	ReceivedCount     int64      `json:"received_count"`
	SentCount         int64      `json:"sent_count"`
	LatestReceivedAt  *time.Time `json:"latest_received_at,omitempty"`
	LatestSentAt      *time.Time `json:"latest_sent_at,omitempty"`
	LatestAt          time.Time  `json:"latest_at"`
}

type PersonInboxResponse struct {
	Rows             []PersonInboxRow `json:"rows"`
	CacheRevision    string           `json:"cache_revision"`
	IdentityRevision int64            `json:"identity_revision"`
}
