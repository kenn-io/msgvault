package slack

import (
	"context"
)

type pageMedia struct {
	messageID int64
	message   *Message
}

// writePage runs a page's message writes in one source write transaction.
//
// processMessage issues about ten store writes per message, and each one
// committed on its own: on a WAL database every commit rewrites every b-tree
// page it touched (the message, body, raw, recipient, FTS and change-journal
// indexes) and fsyncs. A backfill wrote hundreds of kilobytes per message that
// way. One transaction per page writes each touched page once per page.
//
// Stage attachment markers in the transaction and download after commit.
func (imp *Importer) writePage(ctx context.Context, cc *convScope, sum *ImportSummary, write func(context.Context) error) error {
	var pending []pageMedia
	cc.mediaQueue = &pending
	defer func() { cc.mediaQueue = nil }()
	saved := *sum
	// The page's participants were resolved before it opened; the next page
	// resolves its own.
	defer func() { imp.res.page = nil }()
	if err := imp.store.WithSourceIdentityWriteTxContext(ctx, cc.sourceID, write); err != nil {
		// Identities cached during the transaction may have rolled back.
		clear(imp.res.rich)
		clear(imp.res.fallback)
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

// processPage persists a fetched page's messages in one transaction.
func (imp *Importer) processPage(ctx context.Context, cc *convScope, msgs []Message, sum *ImportSummary) error {
	existing, err := imp.preloadPageExisting(ctx, cc, msgs)
	if err != nil {
		return err
	}
	if err := imp.res.resolvePage(ctx, cc.convID, msgs); err != nil {
		return err
	}
	return imp.writePage(ctx, cc, sum, func(ctx context.Context) error {
		for i := range msgs {
			if err := imp.processMessageWithExisting(ctx, cc, &msgs[i], existing, sum); err != nil {
				return err
			}
		}
		return nil
	})
}
