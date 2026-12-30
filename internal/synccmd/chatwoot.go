package synccmd

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

// ChatwootOptions narrows one profile sync.
type ChatwootOptions struct {
	Inboxes []int64
	Limit   int
	Full    bool
	NoMedia bool
}

// OpenChatwoot builds a profile's client.
type OpenChatwoot func(config.ChatwootSource) (*chatwoot.Client, error)

func (e SourceEnv) warnUnavailableInboxes(src config.ChatwootSource, ids []int64, inboxes []chatwoot.Inbox) {
	for _, id := range ids {
		if src.InboxIncluded(id) && !slices.ContainsFunc(inboxes, func(inbox chatwoot.Inbox) bool { return inbox.ID == id }) {
			e.Logger.Warn("Configured Chatwoot inbox is inaccessible", "inbox", id, "profile", src.Identifier)
		}
	}
}

// RegisterChatwoot adds the inboxes a profile selects.
func (e SourceEnv) RegisterChatwoot(ctx context.Context, src config.ChatwootSource, open OpenChatwoot) ([]*store.Source, error) {
	client, err := open(src)
	if err != nil {
		return nil, err
	}
	inboxes, err := client.ListInboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("discover Chatwoot inboxes: %w", err)
	}
	e.warnUnavailableInboxes(src, src.Inboxes, inboxes)
	var selected []chatwoot.Inbox
	for _, inbox := range inboxes {
		if src.InboxIncluded(inbox.ID) {
			selected = append(selected, inbox)
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("no accessible Chatwoot inboxes selected by this profile")
	}
	return chatwoot.NewImporter(e.Store, client).Register(ctx, selected)
}

// ChatwootInboxes returns the registered inboxes to sync. It returns none
// when every inbox the profile selects is retired.
func (e SourceEnv) ChatwootInboxes(ctx context.Context, src config.ChatwootSource, requested []int64) ([]int64, error) {
	sources, err := e.Store.ListSourcesContext(ctx, chatwoot.SourceType)
	if err != nil {
		return nil, fmt.Errorf("list registered Chatwoot sources: %w", err)
	}
	canonical, err := chatwoot.CanonicalURL(src.URL)
	if err != nil {
		return nil, err
	}
	registered := map[int64]*store.Source{}
	retiredIncluded := false
	var ids []int64
	for _, source := range sources {
		baseURL, accountID, id, ok := chatwoot.ParseSourceIdentifier(source.Identifier)
		if !ok || baseURL != canonical || accountID != src.AccountID {
			continue
		}
		registered[id] = source
		if src.InboxIncluded(id) {
			if source.MergedIntoSourceID != 0 {
				retiredIncluded = true
				continue
			}
			ids = append(ids, id)
		}
	}
	for _, id := range src.Inboxes {
		if src.InboxIncluded(id) && registered[id] == nil {
			e.Logger.Warn("Configured Chatwoot inbox is not registered; run add-chatwoot", "inbox", id, "profile", src.Identifier)
		}
	}
	if len(requested) > 0 {
		ids = nil
		for _, id := range requested {
			if !src.InboxIncluded(id) {
				return nil, fmt.Errorf("chatwoot inbox %d is excluded by profile %q", id, src.Identifier)
			}
			if registered[id] == nil {
				return nil, fmt.Errorf("chatwoot inbox %d is not registered; run msgvault add-chatwoot %s", id, src.Identifier)
			}
			if registered[id].MergedIntoSourceID != 0 {
				return nil, fmt.Errorf("chatwoot inbox %d: %w", id, store.ErrSourceRetired)
			}
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		if retiredIncluded && len(requested) == 0 {
			return nil, nil
		}
		return nil, fmt.Errorf("no included Chatwoot inboxes registered for %q; run msgvault add-chatwoot %s", src.Identifier, src.Identifier)
	}
	slices.Sort(ids)
	return ids, nil
}

// ChatwootImportOptions applies a profile's policies to one inbox.
func ChatwootImportOptions(src config.ChatwootSource, inboxID int64, cfg *config.Config) chatwoot.ImportOptions {
	return chatwoot.ImportOptions{
		InboxID: inboxID, SelfAgentIDs: src.SelfAgentIDs, IncludePrivate: src.PrivateIncluded(),
		ReconcileInterval: src.ReconcileInterval(), Policy: src.MediaPolicy(),
		RecordingMaxBytes: src.EffectiveRecordingMaxBytes(),
		AttachmentsDir:    cfg.AttachmentsDir(),
	}
}

// Chatwoot syncs one profile. An inbox that fails does not stop the others.
// The summary is nil when no inbox was attempted.
func (e SourceEnv) Chatwoot(ctx context.Context, src config.ChatwootSource, run ChatwootOptions, open OpenChatwoot) (*chatwoot.ImportSummary, error) {
	ids, err := e.ChatwootInboxes(ctx, src, run.Inboxes)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	record := func(id int64, err error) {
		e.Record(ctx, chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, src.AccountID, id), err)
	}
	client, err := open(src)
	if err != nil {
		for _, id := range ids {
			record(id, err)
		}
		return nil, err
	}
	inboxes, err := client.ListInboxes(ctx)
	if err != nil {
		for _, id := range ids {
			record(id, err)
		}
		return nil, fmt.Errorf("discover Chatwoot inboxes: %w", err)
	}
	e.warnUnavailableInboxes(src, ids, inboxes)
	ids = slices.DeleteFunc(ids, func(id int64) bool {
		return !slices.ContainsFunc(inboxes, func(inbox chatwoot.Inbox) bool { return inbox.ID == id })
	})
	imp := chatwoot.NewImporter(e.Store, client)
	sum := &chatwoot.ImportSummary{}
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		opts := ChatwootImportOptions(src, id, e.Config)
		opts.Limit, opts.Full, opts.NoMedia = run.Limit, run.Full, run.NoMedia
		got, err := imp.Import(ctx, opts)
		record(id, err)
		if got != nil {
			sum.Sources += got.Sources
			sum.MessagesAdded += got.MessagesAdded
			sum.MessagesProcessed += got.MessagesProcessed
			sum.Meetings += got.Meetings
			sum.MediaFailures += got.MediaFailures
			sum.Partial = sum.Partial || got.Partial
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("chatwoot inbox %d: %w", id, err))
		}
	}
	return sum, errors.Join(errs...)
}
