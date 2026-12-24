package messages

import (
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query"
)

// The following named response types make every catalog output schema visible
// without changing existing JSON field names.
type SearchMetadataResponse struct {
	paginatedResponse[query.MessageSummary]

	IndexState string   `json:"index_state,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`

	Hints []query.SearchHint `json:"hints,omitempty"`
}
type SearchInMessageResponse struct {
	paginatedResponse[searchapi.MessageMatch]

	HiddenTextPresent bool `json:"hidden_text_present"`
}
type ListMessagesResponse paginatedResponse[query.MessageSummary]
type AggregateResponse struct {
	Data []query.AggregateRow `json:"data"`
}
type SearchByDomainsResponse paginatedResponse[query.MessageSummary]
