// Package draftlint checks submitted draft text and computed envelopes.
package draftlint

type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}
type Warning struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Span     *Span  `json:"span,omitempty"`
	Address  string `json:"address,omitempty"`
	Flag     string `json:"flag,omitempty"`
	Message  string `json:"message"`
}

// Thread contains only conclusions from messages visible to the caller.
type Thread struct {
	LatestMine, CcOnly, NotAddressed bool
	Partial                          string
}

type Input struct {
	Kind, Channel, Body string
	To, Cc, Bcc         []string
	Thread              *Thread
	Strict, Override    bool
}
type Result struct {
	Warnings []Warning
}

func (r Result) Blocking() bool {
	for _, w := range r.Warnings {
		if w.Severity == "error" {
			return true
		}
	}
	return false
}

const (
	CodeLatestMessageIsMine   = "latest_message_is_mine"
	CodeCcOnly                = "cc_only"
	CodeNotAddressed          = "not_addressed"
	CodeThreadCheckPartial    = "thread_check_partial"
	CodeEmptyBody             = "empty_body"
	CodeUnresolvedPlaceholder = "unresolved_placeholder"
	CodeRecipientProvenance   = "recipient_provenance"
)
