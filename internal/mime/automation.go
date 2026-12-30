package mime

import (
	"slices"
	"strings"

	"github.com/jhillyerd/enmime/v2"
)

// AutomationEvidenceVersion changes when parsing or classifying automation
// signals changes, so persisted loop evidence is recomputed with the new rules.
const AutomationEvidenceVersion = 7

// AutomationSignals records MIME evidence rather than deciding whether a
// conversation deserves a reply. The parser owns this value type so archive
// persistence can consume it without a mime-to-store dependency.
type AutomationSignals struct {
	AutoSubmitted   bool
	PrecedenceBulk  bool
	ListID          bool
	ListUnsubscribe bool
	CalendarPart    bool
	ReactionPart    bool
	ReadReceipt     bool
	ReplyToNoReply  bool
}

// NoReplyMarkers are the parts of a lower-case local part that IsNoReplyAddress
// recognizes. They hold no SQL LIKE wildcards.
var NoReplyMarkers = []string{"noreply", "no-reply", "donotreply", "do-not-reply"}

// IsNoReplyAddress recognizes explicit no-reply markers. Other service
// addresses such as support@example.test may accept replies, so they are not
// enough to disqualify a message by Reply-To.
func IsNoReplyAddress(address string) bool {
	address = strings.TrimSpace(address)
	local, _, ok := strings.Cut(address, "@")
	if !ok {
		return false
	}
	local = strings.ToLower(local)
	return slices.ContainsFunc(NoReplyMarkers, func(marker string) bool { return strings.Contains(local, marker) })
}

// AutomationSignals returns the header and part facts available to downstream
// rules. Missing evidence remains false, including on header-only recovery.
func (m *Message) AutomationSignals() AutomationSignals {
	// RFC 3834 permits surrounding CFWS and optional parameters. Preserve the
	// raw field on Message, but compare only its keyword with "no".
	autoSubmitted, _, _ := strings.Cut(stripAddressDecorations(m.AutoSubmitted), ";")
	autoSubmitted = strings.TrimSpace(autoSubmitted)
	autoRespond := strings.ToLower(strings.TrimSpace(m.AutoRespond))
	result := AutomationSignals{
		AutoSubmitted: autoSubmitted != "" && !strings.EqualFold(autoSubmitted, "no") ||
			autoRespond != "" && autoRespond != "no" && autoRespond != "false" && autoRespond != "0",
		ListID:          m.ListID != "",
		ListUnsubscribe: m.ListUnsubscribe,
		CalendarPart:    m.HasCalendarPart,
		ReactionPart:    m.HasReactionPart,
		ReadReceipt:     m.IsReadReceipt,
	}
	// X-Autoreply has no standard, so only an explicit affirmative counts.
	switch strings.ToLower(strings.TrimSpace(m.XAutoreply)) {
	case "yes", "true", "1":
		result.AutoSubmitted = true
	}
	switch strings.ToLower(strings.TrimSpace(m.Precedence)) {
	case "auto_reply":
		result.AutoSubmitted = true
	case "bulk", "list", "junk":
		result.PrecedenceBulk = true
	}
	for _, address := range m.ReplyTo {
		if IsNoReplyAddress(address.Email) {
			result.ReplyToNoReply = true
			break
		}
	}
	return result
}

// isReadReceipt recognizes the RFC 8098 message disposition notification
// format. Only the root part counts, so a person's reply that forwards or
// attaches a receipt stays a reply. A receipt the reader chose to send still
// reports only what happened to the message, not an answer.
func isReadReceipt(root *enmime.Part) bool {
	// enmime keeps only the parameters it uses, so read report-type from the header.
	mediaType, params, _, err := parseMediaTypeLenient(root.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "multipart/report") ||
		!strings.EqualFold(params["report-type"], "disposition-notification") {
		return false
	}
	for part := root.FirstChild; part != nil; part = part.NextSibling {
		if strings.EqualFold(part.ContentType, "message/disposition-notification") {
			return true
		}
	}
	return false
}

func hasCalendarPart(root *enmime.Part) bool {
	return root.DepthMatchFirst(func(p *enmime.Part) bool {
		return strings.EqualFold(p.ContentType, "text/calendar")
	}) != nil
}

func hasReactionPart(root *enmime.Part) bool {
	return root.DepthMatchFirst(func(p *enmime.Part) bool {
		if !strings.EqualFold(p.ContentType, "text/vnd.google.email-reaction+json") {
			return false
		}
		for ; p != nil; p = p.Parent {
			if strings.EqualFold(p.Disposition, "attachment") || hasIndependentBody(p) {
				return false
			}
		}
		return true
	}) != nil
}

// Alternative parts describe the same message. Mixed siblings can carry a separate reply.
func hasIndependentBody(part *enmime.Part) bool {
	if part.Parent == nil || !strings.EqualFold(part.Parent.ContentType, "multipart/mixed") {
		return false
	}
	for sibling := part.Parent.FirstChild; sibling != nil; sibling = sibling.NextSibling {
		// DepthMatchFirst would leave the sibling's subtree: from a part with a next
		// sibling, it walks on past the root and dereferences a nil parent.
		if sibling != part && sibling.BreadthMatchFirst(isInlineBody) != nil {
			return true
		}
	}
	return false
}

func isInlineBody(p *enmime.Part) bool {
	return (strings.EqualFold(p.ContentType, "text/plain") || strings.EqualFold(p.ContentType, "text/html")) &&
		!strings.EqualFold(p.Disposition, "attachment") && strings.TrimSpace(string(p.Content)) != ""
}
