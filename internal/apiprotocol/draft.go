package apiprotocol

// DraftRequest is shared by the CLI, MCP tools and daemon. Pointers distinguish
// omitted fields from explicit empty text or an invalid zero ID.
type DraftRequest struct {
	Operation    string   `json:"operation" enum:"draft-compose,draft-reply,draft-forward,draft-get,draft-edit,draft-delete,draft-recover,draft-send-as"`
	MessageID    int64    `json:"message_id,omitzero"`
	DraftID      string   `json:"draft_id,omitempty"`
	Revision     *int64   `json:"revision,omitempty"`
	Account      *string  `json:"account,omitzero"`
	SourceID     *int64   `json:"source_id,omitempty"`
	From         *string  `json:"from,omitzero"`
	To           []string `json:"to,omitempty"`
	Cc           []string `json:"cc,omitempty"`
	Bcc          []string `json:"bcc,omitempty"`
	Subject      *string  `json:"subject,omitzero"`
	Body         *string  `json:"body,omitzero"`
	Conversation *int64   `json:"conversation,omitempty"`
	ReplyTo      *int64   `json:"reply_to,omitempty"`
	All          bool     `json:"all,omitzero"`
	Strict       bool     `json:"strict,omitzero"`
	ValidateOnly bool     `json:"validate_only,omitzero"`
	JSON         bool     `json:"json,omitzero"`
}
