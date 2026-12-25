package messages

import (
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query"
)

// SearchMetadataResponse is the output schema for search_metadata.
type SearchMetadataResponse = MetadataPage[query.MessageSummary]

type MetadataPage[T any] struct {
	paginatedResponse[T]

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
