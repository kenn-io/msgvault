// Package profile registers and syncs configured Chatwoot inboxes.
package profile

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

const chatwootConfigHint = `Add a [[chatwoot]] profile with identifier, url, account_id and api_key_env to config.toml.
Set the named token environment variable on the daemon host`

// Runtime supplies the provider client and the per-inbox sync recorder.
type Runtime struct {
	NewClient     func(string, int64, string) (*chatwoot.Client, error)
	RecordAttempt func(context.Context, string, string, error) error
}

type RunOptions struct {
	Inboxes []int64
	Limit   int
	Full    bool
	NoMedia bool
}

func Resolve(args []string, cfg *config.Config, inboxScoped bool) ([]config.ChatwootSource, error) {
	if len(cfg.Chatwoot) == 0 {
		return nil, errors.New("no [[chatwoot]] profiles configured\n\n" + chatwootConfigHint)
	}
	if len(args) > 0 {
		src := cfg.GetChatwootSource(args[0])
		if src == nil {
			return nil, fmt.Errorf("no [[chatwoot]] profile with identifier %q", args[0])
		}
		return []config.ChatwootSource{*src}, nil
	}
	if inboxScoped && len(cfg.Chatwoot) > 1 {
		return nil, errors.New("pass an identifier with --inbox when several Chatwoot profiles are configured")
	}
	return cfg.Chatwoot, nil
}

func (r Runtime) client(src config.ChatwootSource) (*chatwoot.Client, error) {
	token := os.Getenv(src.APIKeyEnv)
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("chatwoot profile %q needs %s in the daemon environment", src.Identifier, src.APIKeyEnv)
	}
	return r.NewClient(src.URL, src.AccountID, token)
}

func warnUnavailableInboxes(src config.ChatwootSource, ids []int64, inboxes []chatwoot.Inbox) {
	for _, id := range ids {
		if src.InboxIncluded(id) && !slices.ContainsFunc(inboxes, func(inbox chatwoot.Inbox) bool { return inbox.ID == id }) {
			slog.Warn("Configured Chatwoot inbox is inaccessible", "inbox", id, "profile", src.Identifier)
		}
	}
}

func (r Runtime) Register(ctx context.Context, st *store.Store, src config.ChatwootSource) ([]*store.Source, error) {
	client, err := r.client(src)
	if err != nil {
		return nil, err
	}
	inboxes, err := client.ListInboxes(ctx)
	if err != nil {
		return nil, fmt.Errorf("discover Chatwoot inboxes: %w", err)
	}
	warnUnavailableInboxes(src, src.Inboxes, inboxes)
	var selected []chatwoot.Inbox
	for _, inbox := range inboxes {
		if src.InboxIncluded(inbox.ID) {
			selected = append(selected, inbox)
		}
	}
	if len(selected) == 0 {
		return nil, errors.New("no accessible Chatwoot inboxes selected by this profile")
	}
	return chatwoot.NewImporter(st, client).Register(ctx, selected)
}

func ResolveInboxes(ctx context.Context, st *store.Store, src config.ChatwootSource, requested []int64) ([]int64, error) {
	sources, err := st.ListSourcesContext(ctx, chatwoot.SourceType)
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
			slog.Warn("Configured Chatwoot inbox is not registered; run add-chatwoot", "inbox", id, "profile", src.Identifier)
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

func importOptions(src config.ChatwootSource, inboxID int64, cfg *config.Config) chatwoot.ImportOptions {
	return chatwoot.ImportOptions{
		InboxID: inboxID, SelfAgentIDs: src.SelfAgentIDs, IncludePrivate: src.PrivateIncluded(),
		ReconcileInterval: src.ReconcileInterval(), Policy: src.MediaPolicy(),
		RecordingMaxBytes: src.EffectiveRecordingMaxBytes(),
		AttachmentsDir:    cfg.AttachmentsDir(),
	}
}

func (r Runtime) Import(ctx context.Context, st *store.Store, src config.ChatwootSource, run RunOptions, cfg *config.Config) (*chatwoot.ImportSummary, error) {
	ids, err := ResolveInboxes(ctx, st, src, run.Inboxes)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	client, err := r.client(src)
	if err != nil {
		for _, id := range ids {
			_ = r.RecordAttempt(ctx, chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, src.AccountID, id), err)
		}
		return nil, err
	}
	inboxes, err := client.ListInboxes(ctx)
	if err != nil {
		for _, id := range ids {
			_ = r.RecordAttempt(ctx, chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, src.AccountID, id), err)
		}
		return nil, fmt.Errorf("discover Chatwoot inboxes: %w", err)
	}
	warnUnavailableInboxes(src, ids, inboxes)
	ids = slices.DeleteFunc(ids, func(id int64) bool {
		return !slices.ContainsFunc(inboxes, func(inbox chatwoot.Inbox) bool { return inbox.ID == id })
	})
	imp := chatwoot.NewImporter(st, client)
	sum := &chatwoot.ImportSummary{}
	var errs []error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		opts := importOptions(src, id, cfg)
		opts.Limit, opts.Full, opts.NoMedia = run.Limit, run.Full, run.NoMedia
		got, err := imp.Import(ctx, opts)
		_ = r.RecordAttempt(ctx, chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, src.AccountID, id), err)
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

func PrintSummary(out io.Writer, identifier string, sum *chatwoot.ImportSummary) {
	_, _ = fmt.Fprintf(out, "Chatwoot %s: %d inbox(es), %d messages processed (%d added), %d meetings, %d media failures\n", identifier, sum.Sources, sum.MessagesProcessed, sum.MessagesAdded, sum.Meetings, sum.MediaFailures)
	if sum.Partial {
		_, _ = fmt.Fprintln(out, "Unfinished history or artifact work will resume on the next sync.")
	}
}
