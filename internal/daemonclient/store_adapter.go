package daemonclient

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// GetStats fetches stats from the daemon API.
func (c *Client) GetStats() (*store.Stats, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetStatsResp, error) {
		return client.GetStatsWithResponse(c.requestContext())
	})
	if err != nil {
		return nil, err
	}
	return storeStatsFromGenerated(*resp.JSON200), nil
}

// VectorIndexCoversMessageType reports whether the daemon's text-vector index
// scope includes messageType. An empty advertised scope means the text index
// covers every message type. A daemon with search by meaning off reports no
// scope, so callers offer semantic search and its error names the setup
// command.
func (c *Client) VectorIndexCoversMessageType(ctx context.Context, messageType string) (bool, error) {
	stats, err := c.vectorSearchStats(ctx)
	if err != nil {
		return false, err
	}
	if len(stats.VectorTextMessageTypes) == 0 {
		return true, nil
	}
	messageType = strings.TrimSpace(messageType)
	return slices.ContainsFunc(stats.VectorTextMessageTypes, func(indexedType string) bool {
		return strings.EqualFold(strings.TrimSpace(indexedType), messageType)
	}), nil
}

func (c *Client) vectorSearchStats(ctx context.Context) (*generated.StatsResponse, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetStatsResp, error) {
		return client.GetStatsWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.JSON200 == nil {
		return &generated.StatsResponse{}, nil
	}
	return resp.JSON200, nil
}

// parseTime parses RFC3339 time string.
func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func generatedMessageToAPIMessage(m generated.MessageSummary) store.APIMessage {
	var deletedAt *time.Time
	if m.DeletedAt != nil {
		t := parseTime(*m.DeletedAt)
		if !t.IsZero() {
			deletedAt = &t
		}
	}
	return store.APIMessage{
		SenderAuth:        senderAuthFromGenerated(m.SenderAuth),
		Readout:           senderClassFromGenerated(m.SenderClass, m.SenderClassBasis, m.SenderRelationship),
		ID:                m.ID,
		IsDraft:           boolValue(m.IsDraft),
		IsEdited:          boolValue(m.IsEdited),
		Reactions:         reactionsFromGenerated(m.Reactions),
		ReplyToMessageID:  m.ReplyToMessageID,
		AttachmentNames:   m.AttachmentNames,
		SourceID:          int64Value(m.SourceID),
		SourceMessageID:   stringValue(m.SourceMessageID),
		ConversationID:    int64Value(m.ConversationID),
		Subject:           m.Subject,
		MessageType:       stringValue(m.MessageType),
		From:              m.From,
		FromEmail:         stringValue(m.FromEmail),
		FromName:          stringValue(m.FromName),
		FromPhone:         stringValue(m.FromPhone),
		To:                m.To,
		Cc:                m.Cc,
		Bcc:               m.Bcc,
		SentAt:            parseTime(m.SentAt),
		DeletedAt:         deletedAt,
		Snippet:           m.Snippet,
		Labels:            m.Labels,
		HasAttachments:    m.HasAttachments,
		AttachmentCount:   intValue(m.AttachmentCount),
		HiddenTextPresent: m.HiddenTextPresent,
		SizeEstimate:      m.SizeBytes,
	}
}

func apiMessagesFromGenerated(msgs []generated.MessageSummary) []store.APIMessage {
	if msgs == nil {
		return nil
	}
	messages := make([]store.APIMessage, len(msgs))
	for i, m := range msgs {
		messages[i] = generatedMessageToAPIMessage(m)
	}
	return messages
}

func generatedDetailToAPIMessage(m *generated.MessageDetail) *store.APIMessage {
	if m == nil {
		return nil
	}
	var deletedAt *time.Time
	if m.DeletedAt != nil {
		t := parseTime(*m.DeletedAt)
		if !t.IsZero() {
			deletedAt = &t
		}
	}
	msg := &store.APIMessage{
		ReplyToMessageID:     m.ReplyToMessageID,
		IsDraft:              boolValue(m.IsDraft),
		IsEdited:             boolValue(m.IsEdited),
		Reactions:            reactionsFromGenerated(m.Reactions),
		RelatedMessageID:     m.RelatedMessageID,
		ImportedRecords:      importedRecordsFromGenerated(m.ImportedRecords),
		LinkedMessageIDs:     m.LinkedMessageIds,
		RawVersions:          rawVersionsFromGenerated(m.RawVersions),
		SourceConversationID: stringValue(m.SourceConversationID),
		ConversationTitle:    stringValue(m.ConversationTitle),

		ID:                m.ID,
		IsFromMe:          boolValue(m.IsFromMe),
		SenderAuth:        senderAuthFromGenerated(m.SenderAuth),
		Readout:           senderClassFromGenerated(m.SenderClass, m.SenderClassBasis, m.SenderRelationship),
		Calendar:          calendarProjectionFromGenerated(m.Calendar),
		SourceID:          int64Value(m.SourceID),
		SourceMessageID:   stringValue(m.SourceMessageID),
		ConversationID:    int64Value(m.ConversationID),
		Subject:           m.Subject,
		MessageType:       stringValue(m.MessageType),
		From:              m.From,
		FromEmail:         stringValue(m.FromEmail),
		FromName:          stringValue(m.FromName),
		FromPhone:         stringValue(m.FromPhone),
		To:                m.To,
		Cc:                m.Cc,
		Bcc:               m.Bcc,
		SentAt:            parseTime(m.SentAt),
		DeletedAt:         deletedAt,
		Snippet:           m.Snippet,
		Labels:            m.Labels,
		HasAttachments:    m.HasAttachments,
		HiddenTextPresent: m.HiddenTextPresent,
		SizeEstimate:      m.SizeBytes,
		Body:              m.Body,
		BodyText:          m.Body,
		BodyHTML:          stringValue(m.BodyHTML),
		Attachments:       apiAttachmentsFromGenerated(m.Attachments),
	}
	if m.BodyText != nil {
		msg.BodyText = *m.BodyText
	}
	return msg
}

func apiAttachmentsFromGenerated(attachments []generated.AttachmentInfo) []store.APIAttachment {
	if attachments == nil {
		return nil
	}
	out := make([]store.APIAttachment, len(attachments))
	for i, a := range attachments {
		out[i] = store.APIAttachment{
			ID:          a.ID,
			Filename:    a.Filename,
			MimeType:    a.MimeType,
			Size:        a.SizeBytes,
			ContentHash: stringValue(a.ContentHash),
			Docbank:     docbankRefsFromGenerated(a.Docbank),
			URL:         stringValue(a.URL),
		}
	}
	return out
}

// ListMessages fetches a paginated list of messages.
// Callers (API layer) always provide page-aligned offsets.
func (c *Client) ListMessages(offset, limit int) ([]store.APIMessage, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	page := (offset / limit) + 1

	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListMessagesResp, error) {
		return client.ListMessagesWithResponse(c.requestContext(), &generated.ListMessagesRequestOptions{
			Query: &generated.ListMessagesQuery{
				Page:     int64FromInt(page),
				PageSize: int64FromInt(limit),
			},
		})
	})
	if err != nil {
		return nil, 0, err
	}
	return apiMessagesFromGenerated(resp.JSON200.Messages), resp.JSON200.Total, nil
}

// GetMessage fetches a single message by ID.
func (c *Client) GetMessage(id int64) (*store.APIMessage, error) {
	return c.GetMessageContext(c.requestContext(), id)
}

// GetMessageContext fetches a single message by ID using the supplied context.
func (c *Client) GetMessageContext(ctx context.Context, id int64) (*store.APIMessage, error) {
	msg, err := c.getMessageDetail(ctx, id)
	if err != nil {
		return nil, err
	}
	return generatedDetailToAPIMessage(msg), nil
}

func (c *Client) getMessageDetail(ctx context.Context, id int64) (*generated.MessageDetail, error) {
	resp, err := APIResponseWithNotFound(
		c,
		func(client *apiclient.Client) (*generated.GetMessageResp, error) {
			return client.GetMessageWithResponse(ctx, &generated.GetMessageRequestOptions{
				PathParams: &generated.GetMessagePath{ID: id},
			})
		},
		func(*generated.GetMessageResp) error {
			return fmt.Errorf("message %d: %w", id, store.ErrMessageNotFound)
		},
	)
	if err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// SearchMessages searches messages via the daemon API.
// Callers (API layer) always provide page-aligned offsets.
func (c *Client) SearchMessages(query string, offset, limit int) ([]store.APIMessage, int64, error) {
	if limit <= 0 {
		limit = 20
	}
	page := (offset / limit) + 1

	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.SearchMessagesResp, error) {
		return client.SearchMessagesWithResponse(c.requestContext(), &generated.SearchMessagesRequestOptions{
			Query: &generated.SearchMessagesQuery{
				Q:        query,
				Page:     int64FromInt(page),
				PageSize: int64FromInt(limit),
			},
		})
	})
	if err != nil {
		return nil, 0, err
	}

	sr, err := DecodeGeneratedSearchBody[generated.SearchResult]("search", resp.Body)
	if err != nil {
		return nil, 0, err
	}

	return apiMessagesFromGenerated(sr.Messages), sr.Total, nil
}

// AccountInfo represents an account in list responses.
type AccountInfo struct {
	ID          int64  `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name,omitempty"`
	LastSyncAt  string `json:"last_sync_at,omitempty"`
	NextSyncAt  string `json:"next_sync_at,omitempty"`
	Schedule    string `json:"schedule,omitempty"`
	Enabled     bool   `json:"enabled"`
}

// ListAccounts fetches configured accounts from the daemon API.
func (c *Client) ListAccounts() ([]AccountInfo, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListAccountsResp, error) {
		return client.ListAccountsWithResponse(c.requestContext())
	})
	if err != nil {
		return nil, err
	}
	return accountInfosFromGenerated(resp.JSON200.Accounts), nil
}

func accountInfosFromGenerated(accounts []generated.AccountInfo) []AccountInfo {
	if accounts == nil {
		return nil
	}
	out := make([]AccountInfo, len(accounts))
	for i, account := range accounts {
		out[i] = AccountInfo{
			ID:          account.ID,
			Email:       account.Email,
			DisplayName: stringValue(account.DisplayName),
			LastSyncAt:  stringValue(account.LastSyncAt),
			NextSyncAt:  stringValue(account.NextSyncAt),
			Schedule:    stringValue(account.Schedule),
			Enabled:     account.Enabled,
		}
	}
	return out
}
