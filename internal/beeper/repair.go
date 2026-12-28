package beeper

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
)

// rawArchiveFormat is the message_raw.raw_format tag Beeper messages archive
// under; the repair reads back exactly what the importer wrote.
const rawArchiveFormat = "beeper_json"

// rederiveVersion identifies this package's derivation logic. Bump it whenever
// a change would produce different body text, snippets or attachment metadata
// for the same payload, so existing archives re-derive on their next sync.
//
//	v1 — plain-text conversion of HTML message text; link-preview classification.
//	v2 — refresh snippets and the search index even when body text is current.
//	v3 — exclude Matrix reply fallbacks from body text, snippets, and search.
//	v4 — keep link-preview media out of standalone document processing.
//	v5 — preserve Beeper source transcript provenance on attachment metadata.
//	v6 — retains HTML link targets outside Matrix reply fallbacks.
//	v7 — includes attachment transcripts in retained HTML.
//	v8 — index quoted link previews and correct failed replies.
//	v9 — keeps typed text that mentions HTML tags.
const rederiveVersion = "v9"

// repairBatchSize bounds how many archived messages are held in memory per
// pass of the walk.
const repairBatchSize = 500

// repairBatchSizeKey limits a single registered repair run without affecting
// other sources being repaired concurrently.
type repairBatchSizeKey struct{}

// checkpointSaveTimeout bounds the checkpoint write that runs after a repair
// stops early, which usually means after its context was cancelled.
const checkpointSaveTimeout = 5 * time.Second

func init() {
	rederive.Register(sourceTypeBeeper, rederiveVersion,
		func(ctx context.Context, s *store.Store, sourceID int64, progress func(string)) (*rederive.Summary, error) {
			// The pass never calls Beeper, so a nil client is correct here.
			return NewImporter(s, nil).RepairSource(ctx, sourceID, progress)
		})
}

// RepairSource re-derives stored message text and attachment classification for
// one Beeper source from the verbatim JSON archived alongside each message.
//
// Both are computed from the API payload at import time, so changing how they
// are derived leaves already-archived rows stale. Reading the archive rather
// than re-fetching keeps the pass offline, fast, and able to repair messages
// Beeper Desktop no longer holds — a re-sync could do neither.
//
// Only derived columns are rewritten: message bodies, snippets, the search
// index, and attachment metadata. Raw payloads, stored media, and sync cursors
// are left alone, so the pass is idempotent and safe to re-run. It touches no
// Beeper endpoint, so an Importer built with a nil client is valid.
func (imp *Importer) RepairSource(ctx context.Context, sourceID int64, progress func(string)) (_ *rederive.Summary, err error) {
	batchSize, _ := ctx.Value(repairBatchSizeKey{}).(int)
	if batchSize <= 0 {
		batchSize = repairBatchSize
	}
	start := time.Now()
	sum := &rederive.Summary{}

	src, err := imp.store.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return sum, err
	}
	var resume struct {
		Version string                    `json:"repair_version,omitempty"`
		AfterID int64                     `json:"repair_after_id,omitzero"`
		Other   map[string]jsontext.Value `json:",embed"`
	}
	if src.SyncConfig.Valid {
		if err := json.Unmarshal([]byte(src.SyncConfig.String), &resume); err != nil {
			return sum, fmt.Errorf("read Beeper repair checkpoint: %w", err)
		}
	}
	if resume.Version != rederiveVersion {
		resume.Version, resume.AfterID = rederiveVersion, 0
	}
	afterID := resume.AfterID
	checkpoint := func(ctx context.Context) error {
		checkpoint := resume
		checkpoint.AfterID = afterID
		blob, err := json.Marshal(checkpoint)
		if err != nil {
			return err
		}
		if err := imp.store.UpdateSourceSyncConfig(ctx, sourceID, string(blob)); err != nil {
			return err
		}
		resume = checkpoint
		return nil
	}
	defer func() {
		// A deadline can arrive within a batch. Persist only the last row whose
		// derived writes succeeded so a retry neither skips a failed row nor
		// repeats the successful prefix.
		if err != nil && afterID > resume.AfterID {
			// A cancel is the usual reason to get here, so save on a context
			// that outlives it. The timeout keeps a stuck database from
			// holding the stop.
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointSaveTimeout)
			defer cancel()
			err = errors.Join(err, checkpoint(saveCtx))
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		batch, err := imp.store.ScanArchivedRawMessagesContext(ctx, sourceID, rawArchiveFormat, afterID, batchSize)
		if err != nil {
			return sum, err
		}
		if len(batch) == 0 {
			break
		}
		rowFailed := false
		for i := range batch {
			if err := ctx.Err(); err != nil {
				return sum, err
			}
			item := &batch[i]
			sum.MessagesScanned++
			previousErrors := sum.Errors
			imp.repairMessage(ctx, item, sourceID, sum)
			if sum.Errors > previousErrors {
				rowFailed = true
				break
			}
			afterID = item.MessageID
		}
		if afterID > resume.AfterID {
			if err := checkpoint(ctx); err != nil {
				return sum, err
			}
		}
		if progress != nil {
			progress(fmt.Sprintf("%d scanned, %d bodies rewritten, %d attachments tagged",
				sum.MessagesScanned, sum.BodiesRewritten, sum.AttachmentsTagged))
		}
		if rowFailed {
			if err := ctx.Err(); err != nil {
				return sum, err
			}
			break
		}
	}
	if sum.Errors > 0 {
		// Keep the last safe cursor for the next pass; only a complete repair
		// may clear the checkpoint and become eligible for the version ledger.
		sum.Duration = time.Since(start)
		return sum, nil
	}
	if err := ctx.Err(); err != nil {
		return sum, err
	}
	resume.Version, afterID = "", 0
	if err := checkpoint(ctx); err != nil {
		return sum, err
	}
	sum.Duration = time.Since(start)
	return sum, nil
}

// repairMessage re-derives one archived message's stored text and attachment
// classification. Per-message failures are counted rather than fatal: one
// unreadable payload must not abandon the rest of the archive.
func (imp *Importer) repairMessage(ctx context.Context, item *store.ArchivedRawMessage, sourceID int64, sum *rederive.Summary) {
	var m wire.Message
	if err := json.Unmarshal(item.RawData, &m); err != nil {
		sum.Undecodable++
		return
	}
	// Reactions, tombstones, and hidden events never had a body of their own;
	// the importer skips them at persist time, so there is nothing to re-derive.
	if !persistsMessageRow(&m) {
		return
	}

	// Re-run the production mapping so repaired rows are exactly what a fresh
	// sync would now write.
	msg, text := mapMessage(&m, item.ConversationID, sourceID)

	if msg.IsSent.Valid && !msg.IsSent.Bool {
		if err := imp.store.SetMessageSentContext(ctx, item.MessageID, false); err != nil {
			sum.Errors++
			return
		}
	}

	// Refresh the whole derived-text tuple even when the body is current.
	// Snippet and FTS state can drift independently, and the store commits all
	// three fields atomically so a failure leaves the row retryable.
	bodyChanged := item.BodyText != text
	bodyHTML := MessageHTML(&m)
	if err := imp.store.UpdateMessageDerivedText(
		ctx,
		item.MessageID,
		sql.NullString{String: text, Valid: text != ""},
		sql.NullString{String: bodyHTML, Valid: bodyHTML != ""},
		msg.Snippet,
		store.FTSDoc{Body: text, FromAddr: m.SenderName},
	); err != nil {
		sum.Errors++
		return
	}
	if bodyChanged {
		sum.BodiesRewritten++
	}

	classifications := make(map[string]store.BeeperAttachmentClassification, len(m.Attachments))
	isPreview := sharedLink(&m) != ""
	for i := range m.Attachments {
		att := &m.Attachments[i]
		ref := wire.AssetRef(att)
		if ref == "" {
			continue
		}
		classifications[wire.AttachmentID(ref)] = store.BeeperAttachmentClassification{
			Metadata:  attachmentMetadataJSON(&m, att),
			IsPreview: isPreview,
			IsSticker: att.IsSticker,
		}
	}
	if len(classifications) == 0 {
		stored, err := imp.store.MessageBeeperAttachments(ctx, item.MessageID)
		if err != nil {
			sum.Errors++
			return
		}
		if len(stored) == 0 {
			return
		}
	}
	changed, err := imp.store.SetBeeperAttachmentClassifications(ctx, item.MessageID, classifications)
	if err != nil {
		sum.Errors++
		return
	}
	sum.AttachmentsTagged += changed
}
