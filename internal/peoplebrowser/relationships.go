package peoplebrowser

import "go.kenn.io/msgvault/internal/query"

type RelationshipListRequest struct {
	Cadence       string
	DueWithinDays *int
	Cursor        string
	Limit         int
	ShowAll       bool
}

type RelationshipListPage struct {
	Rows             []query.RelationshipRow `json:"rows"`
	TotalCount       int64                   `json:"total_count"`
	CacheRevision    string                  `json:"cache_revision"`
	IdentityRevision int64                   `json:"identity_revision"`
	NextCursor       string                  `json:"next_cursor,omitempty"`
}
