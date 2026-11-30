package slack

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// writePage runs a page's message writes in one source write transaction.
//
// processMessage issues about ten store writes per message, and each one
// committed on its own: on a WAL database every commit rewrites every b-tree
// page it touched (the message, body, raw, recipient, FTS and change-journal
// indexes) and fsyncs. A backfill wrote hundreds of kilobytes per message that
// way. One transaction per page writes each touched page once per page.
//
// Download files before the transaction; resolve participants inside it so
// identity merges roll back with the page. Store calls join via its context.
//
// msgs are the messages write may persist; a caller that skips some of the
// page, such as archived thread parents, leaves them out so their files are
// not fetched.
func (imp *Importer) writePage(ctx context.Context, cc *convScope, msgs []Message, existing map[string]int64, sum *ImportSummary, write func(context.Context, []Message) error) error {
	defer func() { clear(imp.fetched) }()
	n := 0
	if !cc.filesHandledExternally {
		var err error
		n, err = imp.fetchPageFiles(ctx, cc, msgs, existing)
		if err != nil && (ctx.Err() == nil || !errors.Is(err, ctx.Err())) {
			return errors.Join(ctx.Err(), fmt.Errorf("fetch page files: %w", err))
		}
	}
	writeCtx := ctx
	if ctx.Err() != nil {
		if n == 0 {
			return ctx.Err()
		}
		// Finish the downloaded prefix before recording the interruption.
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		msgs = msgs[:n]
	}
	saved := *sum
	if err := imp.store.WithSourceIdentityWriteTxContext(writeCtx, cc.sourceID, func(ctx context.Context) error { return write(ctx, msgs) }); err != nil {
		// Identities cached during the transaction may have rolled back.
		clear(imp.res.rich)
		clear(imp.res.fallback)
		*sum = saved
		if ctx.Err() != nil {
			return errors.Join(ctx.Err(), err)
		}
		return err
	}
	return ctx.Err()
}

// processPage persists a fetched page's messages in one transaction.
func (imp *Importer) processPage(ctx context.Context, cc *convScope, msgs []Message, sum *ImportSummary) error {
	existing, err := imp.preloadPageExisting(ctx, cc, msgs)
	if err != nil {
		return err
	}
	return imp.writePage(ctx, cc, msgs, existing, sum, func(ctx context.Context, msgs []Message) error {
		for i := range msgs {
			if err := imp.processMessageWithExisting(ctx, cc, &msgs[i], existing, sum); err != nil {
				return err
			}
		}
		return nil
	})
}
