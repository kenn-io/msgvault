package slack

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

// pageWriteBatchSize caps how many Slack messages commit in one source write
// transaction. Multi-row batch persistence keeps each 50-message transaction
// to ~10 SQL statements over PostgreSQL while retaining batch WAL savings on
// SQLite. Overridable in tests.
var pageWriteBatchSize = 50

// pageWriteBatchBudget caps how long a single source write transaction keeps
// accepting additional messages before committing and starting a fresh batch.
// Overridable in tests.
var pageWriteBatchBudget = 250 * time.Millisecond

type pageMedia struct {
	messageID int64
	message   *Message
}

func (imp *Importer) currentTime() time.Time {
	if imp.now != nil {
		return imp.now()
	}
	return time.Now()
}

func (imp *Importer) batchBudgetExceeded(start time.Time) bool {
	return pageWriteBatchBudget > 0 && imp.currentTime().Sub(start) >= pageWriteBatchBudget
}

func directRecipientUserIDs(recipients []messageRecipient) []string {
	if len(recipients) == 0 {
		return nil
	}
	ids := make([]string, 0, len(recipients))
	for _, r := range recipients {
		if r.userID != "" {
			ids = append(ids, r.userID)
		}
	}
	return ids
}

func refreshDirectRecipients(recipients []messageRecipient, resolved map[string]int64) {
	for i := range recipients {
		if uid := recipients[i].userID; uid != "" {
			if pid, ok := resolved[uid]; ok {
				recipients[i].id = pid
			}
		}
	}
}

// writePage runs a batch's message writes in one source write transaction.
//
// Callers resolve the page's participants before opening the transaction so
// writes run under the shared identity lock without per-call savepoints.
//
// Stage attachment markers in the transaction and download after commit.
func (imp *Importer) writePage(ctx context.Context, cc *convScope, sum *ImportSummary, write func(context.Context) error) error {
	var pending []pageMedia
	var batchProcessed []string
	cc.mediaQueue = &pending
	cc.batchProcessed = &batchProcessed
	defer func() {
		cc.mediaQueue = nil
		cc.batchProcessed = nil
	}()
	saved := *sum
	if err := imp.store.WithSourceWriteTxContext(ctx, cc.sourceID, write); err != nil {
		for _, id := range batchProcessed {
			delete(sum.processedMessageIDs, id)
		}
		*sum = saved
		return err
	}
	for _, media := range pending {
		if err := imp.persistFiles(ctx, cc.syncID, media.messageID, media.message, cc.opts, sum); err != nil {
			return err
		}
	}
	return nil
}

// writePageBatches persists msgs in bounded source write transactions.
// Participants are resolved once for the page and re-resolved before a later
// batch only when IdentityRevision advances (such as from a concurrent
// participant merge during post-commit media downloads).
func shouldBatchInsertPG(channelID string, chunk []Message, existing map[string]int64) bool {
	if len(chunk) < 2 {
		return false
	}
	var newCount, existCount int
	for i := range chunk {
		if chunk[i].Subtype == "tombstone" {
			return false
		}
		if existing[sourceMessageID(channelID, chunk[i].TS)] != 0 {
			existCount++
		} else {
			newCount++
		}
	}
	// Only take the unchunked batch call when most rows are new inserts so
	// overlap-heavy pages stay bounded by the per-message elapsed-time budget.
	return newCount >= 2 && existCount <= 10
}

func (imp *Importer) writePageBatches(
	ctx context.Context,
	cc *convScope,
	msgs []Message,
	existing map[string]int64,
	sum *ImportSummary,
	onBatch func() func(),
	beforeMsg func(*Message),
	afterMsg func(*Message),
) error {
	if len(msgs) == 0 {
		return nil
	}
	batchSize := pageWriteBatchSize
	if batchSize <= 0 {
		batchSize = len(msgs)
	}
	// Read IdentityRevision before resolving so any concurrent participant merge
	// during or after resolvePage advances the revision and forces a refresh on
	// the next batch.
	resolvedRev, err := imp.store.IdentityRevisionContext(ctx)
	if err != nil {
		return err
	}
	recipientUsers := directRecipientUserIDs(cc.toRecipients)
	if err := imp.res.resolvePage(ctx, cc.convID, msgs, recipientUsers...); err != nil {
		return err
	}
	resolvedPage := imp.res.page
	imp.res.page = nil
	defer func() { imp.res.page = nil }()
	refreshDirectRecipients(cc.toRecipients, resolvedPage)

	for idx := 0; idx < len(msgs); {
		end := min(idx+batchSize, len(msgs))
		if idx > 0 {
			curRev, err := imp.store.IdentityRevisionContext(ctx)
			if err != nil {
				return err
			}
			if curRev != resolvedRev {
				if err := imp.res.resolvePage(ctx, cc.convID, msgs[idx:], recipientUsers...); err != nil {
					return err
				}
				resolvedPage = imp.res.page
				imp.res.page = nil
				resolvedRev = curRev
				refreshDirectRecipients(cc.toRecipients, resolvedPage)
			}
		}
		var rollback func()
		if onBatch != nil {
			rollback = onBatch()
		}
		batchStart := imp.currentTime()
		next := idx
		imp.res.page = resolvedPage
		err := imp.writePage(ctx, cc, sum, func(ctx context.Context) error {
			next = idx
			if !imp.store.IsPostgreSQL() || !shouldBatchInsertPG(cc.channelID, msgs[idx:end], existing) {
				for next < end {
					if err := imp.processBatchMessage(ctx, cc, &msgs[next], existing, sum, beforeMsg, afterMsg); err != nil {
						return err
					}
					next++
					if next < end && imp.batchBudgetExceeded(batchStart) {
						break
					}
				}
				return nil
			}
			chunkEnd := idx
			for chunkEnd < end {
				chunkEnd++
				if chunkEnd < end && imp.batchBudgetExceeded(batchStart) {
					break
				}
			}
			if err := imp.persistMessageBatch(ctx, cc, msgs[idx:chunkEnd], existing, sum, beforeMsg, afterMsg); err != nil {
				return err
			}
			next = chunkEnd
			return nil
		})
		imp.res.page = nil
		if err != nil {
			if rollback != nil {
				rollback()
			}
			return err
		}
		if pageWriteBatchBudget > 0 && batchSize > 1 && imp.currentTime().Sub(batchStart) >= pageWriteBatchBudget {
			batchSize = max(batchSize/2, 1)
		}
		idx = next
	}
	return nil
}

func (imp *Importer) processBatchMessage(
	ctx context.Context,
	cc *convScope,
	m *Message,
	existing map[string]int64,
	sum *ImportSummary,
	beforeMsg func(*Message),
	afterMsg func(*Message),
) error {
	if beforeMsg != nil {
		beforeMsg(m)
	}
	if err := imp.processMessageWithExisting(ctx, cc, m, existing, sum); err != nil {
		return err
	}
	if afterMsg != nil {
		afterMsg(m)
	}
	return nil
}

// persistMessageBatch writes a batch of Slack messages inside an open source
// write transaction, batching PersistMessagesContext and auxiliary lookups
// when no tombstone shortcut is present.
func (imp *Importer) persistMessageBatch(
	ctx context.Context,
	cc *convScope,
	chunk []Message,
	existing map[string]int64,
	sum *ImportSummary,
	beforeMsg func(*Message),
	afterMsg func(*Message),
) error {
	sequential := len(chunk) == 1 || !imp.store.IsPostgreSQL()
	if !sequential {
		for i := range chunk {
			if chunk[i].Subtype == "tombstone" {
				sequential = true
				break
			}
		}
	}
	if sequential {
		for i := range chunk {
			if err := imp.processBatchMessage(ctx, cc, &chunk[i], existing, sum, beforeMsg, afterMsg); err != nil {
				return err
			}
		}
		return nil
	}

	prepared := make([]preparedSlackMessage, len(chunk))
	batchData := make([]*store.MessagePersistData, len(chunk))
	var existingLiveSMIDs []string
	var existingNoFileIDs []int64
	for i := range chunk {
		m := &chunk[i]
		if beforeMsg != nil {
			beforeMsg(m)
		}
		p, err := imp.prepareSlackMessage(ctx, cc, m, existing, sum)
		if err != nil {
			return err
		}
		prepared[i] = p
		batchData[i] = p.data
		if p.wasExisting {
			existingLiveSMIDs = append(existingLiveSMIDs, p.data.Message.SourceMessageID)
			if !cc.filesHandledExternally && len(m.Files) == 0 {
				if id := existing[p.data.Message.SourceMessageID]; id != 0 {
					existingNoFileIDs = append(existingNoFileIDs, id)
				}
			}
		}
	}

	ids, err := imp.store.PersistMessagesContext(ctx, batchData)
	if err != nil {
		return err
	}
	for i, p := range prepared {
		existing[p.data.Message.SourceMessageID] = ids[i]
	}

	if len(existingLiveSMIDs) > 0 {
		if err := imp.store.ClearMessagesDeletedFromSourceBatchContext(ctx, cc.sourceID, existingLiveSMIDs); err != nil {
			return fmt.Errorf("clear Slack message tombstones: %w", err)
		}
	}
	var hasSlackAtt map[int64]bool
	if len(existingNoFileIDs) > 0 {
		hasSlackAtt, err = imp.store.MessagesWithSlackAttachmentsContext(ctx, existingNoFileIDs)
		if err != nil {
			return fmt.Errorf("check Slack attachments: %w", err)
		}
	}

	for i := range chunk {
		m := &chunk[i]
		p := prepared[i]
		msgID := ids[i]
		if !cc.filesHandledExternally && (len(m.Files) > 0 || hasSlackAtt[msgID]) {
			if err := imp.stageOrPersistMessageFiles(ctx, cc, msgID, m, sum); err != nil {
				return err
			}
		}
		if m.IsThreadReply() && !p.replyLinked {
			if err := imp.store.SetReplyToContext(ctx, cc.sourceID, sourceMessageID(cc.channelID, m.TS), sourceMessageID(cc.channelID, m.ThreadTS)); err != nil {
				return fmt.Errorf("link thread reply: %w", err)
			}
		}
		imp.recordProcessedMessage(cc, p.data.Message.SourceMessageID, p.wasExisting, sum)
		if afterMsg != nil {
			afterMsg(m)
		}
	}
	return nil
}

// processPage persists a fetched page's messages in bounded source write
// transactions.
func (imp *Importer) processPage(ctx context.Context, cc *convScope, msgs []Message, sum *ImportSummary) error {
	if len(msgs) == 0 {
		return nil
	}
	existing, err := imp.preloadPageExisting(ctx, cc, msgs)
	if err != nil {
		return err
	}
	return imp.writePageBatches(ctx, cc, msgs, existing, sum, nil, nil, nil)
}
