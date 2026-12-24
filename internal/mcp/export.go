package mcp

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/download"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

// Chunk bounds. Each result carries its JSON as both text and structured
// content, so a 1 MiB chunk is about 2.8 MB on the wire; gateway sandboxes
// abort on much larger strings.
const (
	defaultChunkBytes = 1 << 20
	maxChunkBytes     = 4 << 20
)

// byteChunk is one verified slice of a larger object. The field names
// match the chunk contract other archive bridges use, so one client can
// download from any of them: fetch from offset 0 until complete, then
// check the concatenation against size and sha256.
type byteChunk struct {
	Offset     int64  `json:"offset"`
	Length     int64  `json:"length"`
	Size       int64  `json:"size"`
	SHA256     string `json:"sha256"`
	Complete   bool   `json:"complete"`
	DataBase64 string `json:"data_base64"`
}

// chunkArgs reads the optional offset, length, and sha256 arguments.
// present reports whether the caller supplied any of them.
func chunkArgs(args map[string]any) (req download.Request, present bool, err error) {
	req.Length = defaultChunkBytes
	if raw, ok := args[contract.ArgOffset]; ok {
		present = true
		v, isNumber := raw.(float64)
		if !isNumber || v != math.Trunc(v) || v < 0 || v > contract.MaxJSONSafeInteger {
			return req, present, errors.New("offset must be a non-negative integer")
		}
		req.Offset = int64(v)
	}
	if raw, ok := args[contract.ArgLength]; ok {
		present = true
		v, isNumber := raw.(float64)
		if !isNumber || v != math.Trunc(v) || v < 1 || v > maxChunkBytes {
			return req, present, fmt.Errorf("length must be between 1 and %d", maxChunkBytes)
		}
		req.Length = int64(v)
	}
	if raw, ok := args["sha256"]; ok {
		present = true
		value, ok := raw.(string)
		if !ok || export.ValidateContentHash(value) != nil {
			return req, present, errors.New("sha256 must be a 64-character hexadecimal digest")
		}
		req.Digest = strings.ToLower(value)
	}
	if req.Offset > 0 && req.Digest == "" {
		return req, present, errors.New("sha256 from the first chunk is required when offset is greater than zero")
	}
	return req, present, nil
}

func sliceChunk(data []byte, digest string, req download.Request) (byteChunk, error) {
	size := int64(len(data))
	if req.Offset > size {
		return byteChunk{}, fmt.Errorf("offset %d is past the end (size %d)", req.Offset, size)
	}
	end := min(req.Offset+req.Length, size)
	return byteChunk{
		Offset:     req.Offset,
		Length:     end - req.Offset,
		Size:       size,
		SHA256:     digest,
		Complete:   end == size,
		DataBase64: base64.StdEncoding.EncodeToString(data[req.Offset:end]),
	}, nil
}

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
	chunkReq, _, err := chunkArgs(args)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	snapshot, err := h.downloads.Get(ctx, download.Key{Message: ref}, chunkReq, func() (*download.Snapshot, error) {
		original, err := reader.ReadOriginalMessage(ctx, ref, download.MaxBytes)
		if err != nil {
			return nil, err
		}
		return &download.Snapshot{Data: original.MIME, Original: original}, nil
	})
	if err != nil {
		return originalExportError("read original message", err)
	}
	chunk, err := sliceChunk(snapshot.Data, snapshot.Digest, chunkReq)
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
	return contract.JSONResult(page)
}
