package mcp

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/download"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/mcp/readermarks"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/visibility"
)

type exportEMLResponse struct {
	MessageID            int64      `json:"message_id"`
	SourceMessageID      string     `json:"source_message_id"`
	ConversationID       int64      `json:"conversation_id"`
	SourceConversationID string     `json:"source_conversation_id"`
	SourceID             int64      `json:"source_id"`
	Account              string     `json:"account"`
	SourceType           string     `json:"source_type"`
	LastSyncAt           *time.Time `json:"last_sync_at,omitzero"`
	Offset               int64      `json:"offset"`
	Length               int64      `json:"length"`
	Size                 int64      `json:"size"`
	SHA256               string     `json:"sha256"`
	Complete             bool       `json:"complete"`
	DataBase64           string     `json:"data_base64"`
}

func (h *handlers) originalMessageReader() (query.OriginalMessageReader, *contract.Result) {
	reader, ok := h.Engine.(query.OriginalMessageReader)
	if !ok {
		return nil, contract.ErrorResult(query.ErrOriginalExportUnsupported.Error())
	}
	return reader, nil
}

// messageRefArgs reads exactly one of id or source_message_id, plus account.
func messageRefArgs(args map[string]any) (query.MessageRef, error) {
	var ref query.MessageRef
	ref.Account, _ = args[contract.ArgAccount].(string)
	ref.SourceMessageID, _ = args[contract.ArgSourceMsgID].(string)
	if _, ok := args["id"]; ok {
		id, err := contract.GetIDArg(args, "id")
		if err != nil {
			return ref, err
		}
		ref.ID = id
	}
	return ref, nil
}

func (h *handlers) exportEML(ctx context.Context, req contract.Request) (*contract.Result, error) {
	reader, unsupported := h.originalMessageReader()
	if unsupported != nil {
		return unsupported, nil
	}
	args := req.GetArguments()
	ref, err := messageRefArgs(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if (ref.ID == 0) == (ref.SourceMessageID == "") {
		return contract.ErrorResult(query.ErrInvalidMessageRef.Error()), nil
	}
	chunkReq, _, err := download.ParseArgs(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	snapshot, err := h.downloads.Get(ctx, download.Key{Message: ref}, chunkReq, func() (*download.Snapshot, error) {
		original, err := reader.ReadOriginalMessage(ctx, ref, download.MaxBytes)
		if err != nil {
			return nil, err
		}
		snapshot := &download.Snapshot{Data: original.MIME, Original: original}
		snapshot.Validate = func(ctx context.Context) error {
			// Resolve the live anchor without loading the body or raw MIME again.
			page, err := reader.ListThread(ctx, query.ThreadQuery{MessageRef: ref, Limit: 1})
			if errors.Is(err, store.ErrMessageNotFound) || (err == nil && page.MessageID != original.MessageID) {
				return download.ErrExpired
			}
			return err
		}
		return snapshot, nil
	})
	if err != nil {
		return originalExportError("read original message", err)
	}
	chunk, err := download.Slice(snapshot.Data, snapshot.Digest, chunkReq)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	record := snapshot.Original.MessageRecord
	return contract.JSONResult(exportEMLResponse{
		MessageID:            record.MessageID,
		SourceMessageID:      record.SourceMessageID,
		ConversationID:       record.ConversationID,
		SourceConversationID: record.SourceConversationID,
		SourceID:             record.SourceID,
		Account:              record.Account,
		SourceType:           record.SourceType,
		LastSyncAt:           record.LastSyncAt,
		Offset:               chunk.Offset,
		Length:               chunk.Length,
		Size:                 chunk.Size,
		SHA256:               chunk.SHA256,
		Complete:             chunk.Complete,
		DataBase64:           chunk.DataBase64,
	})
}

// originalExportError turns the export sentinels into caller-facing tool
// errors and leaves anything else to the shared dependency mapping.
func originalExportError(operation string, err error) (*contract.Result, error) {
	switch {
	case errors.Is(err, download.ErrExpired), errors.Is(err, download.ErrTooLarge), errors.Is(err, query.ErrInvalidMessageRef):
		return contract.ErrorResult(err.Error()), nil
	case errors.Is(err, query.ErrOriginalMessageTooLarge):
		return contract.ErrorResult(download.ErrTooLarge.Error()), nil
	case errors.Is(err, visibility.ErrMessageHidden):
		return contract.ErrorResult(visibility.ErrMessageHidden.Error()), nil
	case errors.Is(err, store.ErrMessageNotFound):
		return contract.ErrorResult("message not found"), nil
	case errors.Is(err, query.ErrThreadNotFound):
		return contract.ErrorResult("thread not found"), nil
	case errors.Is(err, query.ErrOriginalMIMEUnavailable):
		return contract.ErrorResult("raw_mime_unavailable: the archive holds no original MIME for this message " +
			"(chat and calendar sources and some imports store none)"), nil
	case errors.Is(err, query.ErrAmbiguousReference):
		return contract.ErrorResult("message_ambiguous: " + err.Error() + "; pass account"), nil
	case errors.Is(err, query.ErrOriginalExportUnsupported):
		return contract.ErrorResult(query.ErrOriginalExportUnsupported.Error()), nil
	}
	return messages.DependencyError(operation, err)
}

func (h *handlers) listThread(ctx context.Context, req contract.Request) (*contract.Result, error) {
	reader, unsupported := h.originalMessageReader()
	if unsupported != nil {
		return unsupported, nil
	}
	args := req.GetArguments()
	ref, err := messageRefArgs(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	q := query.ThreadQuery{MessageRef: ref, Limit: query.ThreadDefaultLimit}
	q.ThreadID, _ = args[contract.ArgThreadID].(string)
	anchors := 0
	for _, set := range []bool{ref.ID != 0, ref.SourceMessageID != "", q.ThreadID != ""} {
		if set {
			anchors++
		}
	}
	if anchors != 1 {
		return contract.ErrorResult("provide exactly one of id, source_message_id, or thread_id"), nil
	}
	if raw, ok := args[contract.ArgLimit]; ok {
		v, isNumber := raw.(float64)
		if !isNumber || v != math.Trunc(v) || v < 1 || v > query.ThreadMaxLimit {
			return contract.ErrorResult(fmt.Sprintf("limit must be between 1 and %d", query.ThreadMaxLimit)), nil
		}
		q.Limit = int(v)
	}
	if raw, ok := args[contract.ArgOffset]; ok {
		v, isNumber := raw.(float64)
		if !isNumber || v != math.Trunc(v) || v < 0 || v > math.MaxInt32 {
			return contract.ErrorResult("offset must be a non-negative integer"), nil
		}
		q.Offset = int(v)
	}
	page, err := reader.ListThread(ctx, q)
	if err != nil {
		return originalExportError("list thread", err)
	}
	if err := readermarks.Thread(ctx, h.Marks, page); err != nil {
		return nil, contract.NewInternalError("load thread marks", err)
	}
	return contract.JSONResult(page)
}
