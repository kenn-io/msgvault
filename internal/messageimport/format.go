package messageimport

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"html"
	"net/url"
	"strings"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/textutil"
)

// Snapshot is one normalized message as msgvault stores it.
type Snapshot struct {
	SenderIdentifierType string
	SourceIdentifier     string
	SourceDisplayName    string
	AccountEmail         string
	SourceMessageID      string
	SourceConversationID string
	ConversationTitle    string
	MessageType          string
	Title                string
	SentAt               sql.NullTime
	BodyText             string
	BodyHTML             string
	Snippet              string
	Metadata             []byte
	Raw                  []byte
	Related              []MessageReference
	Sender               MessageImportSender
}

type messageMetadata struct {
	Platform               string                       `json:"platform"`
	SourceIdentifier       string                       `json:"source_identifier"`
	ExternalMessageID      string                       `json:"external_message_id"`
	ExternalConversationID string                       `json:"external_conversation_id"`
	URL                    string                       `json:"url,omitempty"`
	ProviderMetadata       map[string]any               `json:"provider_metadata,omitempty"`
	ImportedRecords        []mailrecords.ImportedRecord `json:"imported_records,omitempty"`
}

// BuildSnapshot stores the normalized message as raw evidence, so an
// unchanged retry produces identical bytes.
func BuildSnapshot(req NormalizedRequest) (Snapshot, error) {
	snapshot, err := buildMessageSnapshot(SourceType, req.Source.Identifier, req)
	if err != nil {
		return Snapshot{}, err
	}
	snapshot.SourceDisplayName = req.Source.DisplayName
	snapshot.AccountEmail = req.Source.AccountEmail
	return snapshot, nil
}

// buildMessageSnapshot builds the stored form of one message for a source of
// type platform.
func buildMessageSnapshot(platform, sourceIdentifier string, req NormalizedRequest) (Snapshot, error) {
	message := req.Message
	raw, err := json.Marshal(message, json.Deterministic(true))
	if err != nil {
		return Snapshot{}, fmt.Errorf("marshal canonical message: %w", err)
	}
	metadata, err := json.Marshal(messageMetadata{
		Platform:               platform,
		SourceIdentifier:       sourceIdentifier,
		ExternalMessageID:      message.ExternalID,
		ExternalConversationID: message.Conversation.ExternalID,
		URL:                    message.URL,
		ProviderMetadata:       message.Metadata,
		ImportedRecords:        message.Records,
	}, json.Deterministic(true))
	if err != nil {
		return Snapshot{}, fmt.Errorf("marshal message metadata: %w", err)
	}

	bodyText, bodyHTML := renderBodies(req.Body, req.BodyFormat, message.URL)
	return Snapshot{
		SourceIdentifier:     sourceIdentifier,
		SourceMessageID:      message.ExternalID,
		SourceConversationID: message.Conversation.ExternalID,
		ConversationTitle:    message.Conversation.Title,
		MessageType:          message.MessageType,
		Title:                message.Title,
		SentAt:               sql.NullTime{Time: req.SentAt, Valid: message.SentAt != ""},
		BodyText:             bodyText,
		BodyHTML:             bodyHTML,
		Snippet:              textutil.PrefixRunes(bodyText, 200),
		Metadata:             metadata,
		Raw:                  raw,
		Related:              message.Related,
		Sender:               message.Sender,
	}, nil
}

// renderBodies returns the stored plain-text body and, for HTML messages,
// the HTML body. Markdown is stored as text. The message URL ends both, so
// readers can open the original and search can find it.
func renderBodies(body string, format BodyFormat, messageURL string) (string, string) {
	text, htmlBody := body, ""
	if format == BodyFormatHTML {
		text, htmlBody = mime.HTMLBodyText(body), body
	}
	if messageURL == "" {
		return text, htmlBody
	}
	if text == "" {
		text = messageURL
	} else {
		text += "\n\n" + messageURL
	}
	if htmlBody != "" {
		escaped := html.EscapeString(messageURL)
		htmlBody += "\n<p><a href=\"" + escaped + "\">" + escaped + "</a></p>"
	}
	return text, htmlBody
}

// senderIdentifier is the participant identifier value of a sender without
// an email or phone. A URL names the same sender in every source. An ID or a
// name means something only inside its source, so it carries the source
// identifier, escaped so that it cannot contain the ":" separator.
func senderIdentifier(sourceIdentifier string, sender MessageImportSender) (canonical, legacy string) {
	switch {
	case sender.ID != "":
		return boundedIdentifier("id", url.QueryEscape(sourceIdentifier)+":"+sender.ID), ""
	case sender.URL != "":
		return identityURL(sender.URL)
	default:
		return boundedIdentifier("name", url.QueryEscape(sourceIdentifier)+":"+sender.Name), ""
	}
}

// maxIdentifierValueBytes keeps a participant identifier inside
// PostgreSQL's B-tree entry limit (about 2,700 bytes), which the unique
// index on participant identifiers must hold.
const maxIdentifierValueBytes = 1024

// boundedIdentifier is kind:value, or kind-sha256:<digest of value> when the
// value is too long to index. The digest names the same sender every time,
// so a long URL is still one sender across sources.
func boundedIdentifier(kind, value string) string {
	identifier := kind + ":" + value
	if len(identifier) <= maxIdentifierValueBytes {
		return identifier
	}
	digest := sha256.Sum256([]byte(value))
	return kind + "-sha256:" + hex.EncodeToString(digest[:])
}

// identityURL returns the canonical identifier and, for HTTP roots,
// the slashless spelling that older archives may already use.
func identityURL(value string) (canonical, legacy string) {
	parsed, err := url.Parse(value)
	if err != nil {
		return boundedIdentifier("url", value), ""
	}
	parsed.Host = strings.ToLower(parsed.Host)
	if (parsed.Scheme == "http" || parsed.Scheme == "https") && (parsed.EscapedPath() == "" || parsed.EscapedPath() == "/") {
		parsed.Path = ""
		legacy = boundedIdentifier("url", parsed.String())
		parsed.Path = "/"
	}
	return boundedIdentifier("url", parsed.String()), legacy
}
