package daemonclient

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/visibility"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var _ query.OriginalMessageReader = (*Engine)(nil)

// ReadOriginalMessage fetches a message's original MIME and provenance.
func (e *Engine) ReadOriginalMessage(ctx context.Context, ref query.MessageRef, maxBytes int64) (*query.OriginalMessage, error) {
	if maxBytes < 0 || maxBytes == math.MaxInt64 {
		return nil, fmt.Errorf("max_bytes must be between 0 and %d", int64(math.MaxInt64-1))
	}
	if (ref.ID == 0) == (ref.SourceMessageID == "") {
		return nil, query.ErrInvalidMessageRef
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetCLIMessageOriginalResp, error) {
		return client.GetCLIMessageOriginalWithResponse(ctx, &generated.GetCLIMessageOriginalRequestOptions{
			Query: &generated.GetCLIMessageOriginalQuery{
				ID:              optionalPositiveInt64Value(ref.ID),
				MaxBytes:        optionalPositiveInt64Value(maxBytes),
				SourceMessageID: optionalString(ref.SourceMessageID),
				Account:         optionalString(ref.Account),
			},
		})
	})
	if err != nil {
		return nil, originalExportError(err)
	}
	body := resp.JSON200
	mime, err := base64.StdEncoding.DecodeString(body.Mime)
	if err != nil {
		return nil, fmt.Errorf("decode original MIME: %w", err)
	}
	return &query.OriginalMessage{MessageRecord: messageRecordFromGenerated(body.Message), MIME: mime}, nil
}

// ListThread fetches a page or the fixed membership of an entire conversation.
func (e *Engine) ListThread(ctx context.Context, q query.ThreadQuery) (*query.ThreadPage, error) {
	if q.All {
		q.Limit, q.Offset = 0, 0
	}
	resp, err := APIResponse(e.store, func(client *apiclient.Client) (*generated.GetCLIMessageThreadResp, error) {
		return client.GetCLIMessageThreadWithResponse(ctx, &generated.GetCLIMessageThreadRequestOptions{
			Query: &generated.GetCLIMessageThreadQuery{
				ID:              optionalPositiveInt64Value(q.ID),
				SourceMessageID: optionalString(q.SourceMessageID),
				ThreadID:        optionalString(q.ThreadID),
				Account:         optionalString(q.Account),
				Limit:           optionalPositiveInt64(q.Limit),
				Offset:          optionalPositiveInt64(q.Offset),
				All:             optionalBool(q.All),
			},
		})
	})
	if err != nil {
		return nil, originalExportError(err)
	}
	return threadPageFromGenerated(resp.JSON200), nil
}

// originalExportError maps the routes' stable error codes back to the
// query package's sentinels so callers branch the same way locally and
// through the daemon.
func originalExportError(err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.Code {
	case "invalid_request":
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: query.ErrInvalidMessageRef}
	case apiErrorCodeMessageNotFound:
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: store.ErrMessageNotFound}
	case apiErrorCodeMessageHidden:
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: visibility.ErrMessageHidden}
	case "thread_not_found":
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: query.ErrThreadNotFound}
	case "original_message_too_large":
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: query.ErrOriginalMessageTooLarge}
	case "original_mime_unavailable":
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: query.ErrOriginalMIMEUnavailable}
	case "original_export_unavailable":
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: query.ErrOriginalExportUnsupported}
	case "message_ambiguous":
		return &originalMessageError{message: apiErr.Message, apiErr: apiErr, cause: query.ErrAmbiguousReference}
	}
	return err
}

// originalMessageError keeps the daemon's explanation without appending the
// sentinel's generic text a second time.
type originalMessageError struct {
	message string
	cause   error
	apiErr  *APIError
}

func (e *originalMessageError) Error() string   { return e.message }
func (e *originalMessageError) Unwrap() []error { return []error{e.cause, e.apiErr} }

func messageRecordFromGenerated(record generated.MessageRecord) query.MessageRecord {
	return query.MessageRecord{
		MessageID:            int64Value(record.MessageID),
		SourceMessageID:      stringValue(record.SourceMessageID),
		ConversationID:       record.ConversationID,
		SourceConversationID: record.SourceConversationID,
		SourceID:             record.SourceID,
		Account:              record.Account,
		SourceType:           record.SourceType,
		LastSyncAt:           copyTime(record.LastSyncAt),
	}
}

func threadPageFromGenerated(page *generated.ThreadPage) *query.ThreadPage {
	out := &query.ThreadPage{
		MessageID:            int64Value(page.MessageID),
		SourceMessageID:      stringValue(page.SourceMessageID),
		ConversationID:       page.ConversationID,
		SourceConversationID: page.SourceConversationID,
		SourceID:             page.SourceID,
		Account:              page.Account,
		SourceType:           page.SourceType,
		LastSyncAt:           copyTime(page.LastSyncAt),
		Total:                page.Total,
		Offset:               int(page.Offset),
		HasMore:              page.HasMore,
		Messages:             make([]query.ThreadMessage, 0, len(page.Messages)),
	}
	for _, msg := range page.Messages {
		out.Messages = append(out.Messages, query.ThreadMessage{
			SenderAuth:          senderAuthFromGenerated(msg.SenderAuth),
			Readout:             senderClassFromGenerated(msg.SenderClass, msg.SenderClassBasis, msg.SenderRelationship),
			ID:                  msg.ID,
			SourceMessageID:     msg.SourceMessageID,
			Subject:             msg.Subject,
			SentAt:              copyTime(msg.SentAt),
			From:                addressesFromGenerated(msg.From),
			To:                  addressesFromGenerated(msg.To),
			Cc:                  addressesFromGenerated(msg.Cc),
			IsDraft:             boolValue(msg.IsDraft),
			IsEdited:            boolValue(msg.IsEdited),
			Reactions:           reactionsFromGenerated(msg.Reactions),
			ReplyToMessageID:    msg.ReplyToMessageID,
			AttachmentNames:     msg.AttachmentNames,
			HasRaw:              msg.HasRaw,
			AttachmentCount:     int(msg.AttachmentCount),
			DeletedFromSourceAt: copyTime(msg.DeletedFromSourceAt),
		})
	}
	return out
}

func addressesFromGenerated(addresses []generated.Address) []query.Address {
	out := make([]query.Address, 0, len(addresses))
	for _, addr := range addresses {
		out = append(out, query.Address{Email: addr.Email, Name: addr.Name})
	}
	return out
}
