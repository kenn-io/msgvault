package slack

import (
	"context"
	"time"
)

// pageWriteBatchSize caps how many Slack messages commit in one source write
// transaction. Keeping each transaction bounded prevents large Slack pages from
// holding row-exclusive table locks and crossing slow-transaction thresholds
// over networked PostgreSQL while retaining batch WAL savings on SQLite.
// Overridable in tests.
var pageWriteBatchSize = 20

// pageWriteBatchBudget caps how long a single source write transaction keeps
// accepting additional messages before committing and starting a fresh batch.
// Checking elapsed time after each message bounds transaction duration well
// below the 1000ms slow-transaction warning threshold even during elevated DB
// round-trip latency. Overridable in tests.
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

// writePageBatches persists msgs in bounded source write transactions,
// resolving each batch's participants right before opening its transaction so
// concurrent participant merges between batches cannot leave stale IDs in
// imp.res.page.
func (imp *Importer) writePageBatches(
	ctx context.Context,
	cc *convScope,
	msgs []Message,
	sum *ImportSummary,
	onBatch func() func(),
	each func(ctx context.Context, m *Message) error,
) error {
	if len(msgs) == 0 {
		return nil
	}
	batchSize := pageWriteBatchSize
	if batchSize <= 0 {
		batchSize = len(msgs)
	}
	defer func() { imp.res.page = nil }()
	for idx := 0; idx < len(msgs); {
		end := min(idx+batchSize, len(msgs))
		if err := imp.res.resolvePage(ctx, cc.convID, msgs[idx:end]); err != nil {
			return err
		}
		var rollback func()
		if onBatch != nil {
			rollback = onBatch()
		}
		batchStart := imp.currentTime()
		next := idx
		err := imp.writePage(ctx, cc, sum, func(ctx context.Context) error {
			next = idx
			for next < end {
				if err := each(ctx, &msgs[next]); err != nil {
					return err
				}
				next++
				if next < end && imp.batchBudgetExceeded(batchStart) {
					break
				}
			}
			return nil
		})
		imp.res.page = nil
		if err != nil {
			if rollback != nil {
				rollback()
			}
			return err
		}
		idx = next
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
	return imp.writePageBatches(ctx, cc, msgs, sum, nil, func(ctx context.Context, m *Message) error {
		return imp.processMessageWithExisting(ctx, cc, m, existing, sum)
	})
}
