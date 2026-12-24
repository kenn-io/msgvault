package searchapi

// MessageMatch is the unified excerpt shape for search_in_message and
// search_message_bodies (keyword, vector, and hybrid). Keyword matches always
// carry a raw-body char_offset and line. Vector locations are omitted when
// preprocessing prevents an exact raw-body mapping. score is set for vector
// chunk matches only.
type MessageMatch struct {
	CharOffset *int     `json:"char_offset,omitzero"`
	Snippet    string   `json:"snippet"`
	Line       *int     `json:"line,omitzero"`
	Score      *float64 `json:"score,omitzero"`
}
