package synccmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

// Mail runs a manual sync on an open archive. Credential checks apply only
// to discovery. An explicitly selected account must report its own errors.
type Mail struct {
	Store       *store.Store
	Out         io.Writer
	SkipReason  func(context.Context, *store.Source) (string, error)
	SyncAccount func(context.Context, *store.Source) error
}

type Options struct {
	Selector              sourceops.Selector
	Full                  bool
	RecoverExpiredHistory bool
	RefreshLabels         bool
}

// Run preserves the provider order and reports all account failures together.
func (m Mail) Run(ctx context.Context, opts Options) error {
	var sources []*store.Source
	var failures []string
	var err error
	if opts.Selector.SourceIDSet || opts.Selector.Account != "" {
		sources, err = m.selected(ctx, opts)
	} else {
		sources, failures, err = m.discover(ctx, opts.Full)
	}
	if err != nil {
		return err
	}
	if !opts.Full {
		// Incremental sync has always visited IMAP, Graph and then Gmail.
		order := []string{"imap", "msmail", "gmail"}
		slices.SortStableFunc(sources, func(a, b *store.Source) int {
			return slices.Index(order, a.SourceType) - slices.Index(order, b.SourceType)
		})
	}
	var interrupted error
	for _, src := range sources {
		if interrupted = ctx.Err(); interrupted != nil {
			break
		}
		if err := m.SyncAccount(ctx, src); err != nil {
			if opts.Full && ctx.Err() != nil && importer.OnlyErrorsOf(err, ctx.Err()) {
				interrupted = ctx.Err()
				break
			}
			failures = append(failures, fmt.Sprintf("%s: %v", src.Identifier, err))
		}
	}
	if len(failures) == 0 {
		return interrupted
	}
	_, _ = fmt.Fprintln(m.Out, "\nErrors:")
	for _, failure := range failures {
		_, _ = fmt.Fprintf(m.Out, "  %s\n", failure)
	}
	return errors.Join(fmt.Errorf("%d account(s) failed to sync: %s", len(failures), strings.Join(failures, "; ")), interrupted)
}

func (m Mail) selected(ctx context.Context, opts Options) ([]*store.Source, error) {
	selector := opts.Selector
	matches, legacy, err := resolveSyncSources(ctx, m.Store, selector)
	if err != nil {
		return nil, err
	}
	syncable := isIncrementalSyncableSource
	if opts.Full {
		syncable = isFullSyncableSource
	}
	if err := rejectExplicitlyRetiredSyncSources(matches, selector, syncable); err != nil {
		return nil, err
	}
	active := activeSources(matches)
	if opts.RecoverExpiredHistory && len(active) > 0 && (len(active) != 1 || active[0].SourceType != "gmail") {
		return nil, errors.New("--recover-expired-history requires one Gmail source")
	}
	var sources []*store.Source
	for _, src := range active {
		if syncable(src) && (opts.Full || src.SourceType != "") {
			sources = append(sources, src)
		}
	}
	if opts.RefreshLabels && (len(sources) != 1 || sources[0].SourceType != "gmail") {
		return nil, errors.New("--refresh-labels requires exactly one configured Gmail source; use --source-id for ambiguous accounts")
	}
	if len(sources) > 0 {
		return sources, nil
	}
	if legacy {
		// A token-only account can create its Gmail source after authentication.
		return []*store.Source{{SourceType: "gmail", Identifier: selector.Account}}, nil
	}
	supported := "gmail, imap and msmail"
	if opts.Full {
		for _, src := range matches {
			if src.SourceType == "msmail" {
				return nil, fmt.Errorf("use 'msgvault sync --source-id %d' for initial and later Microsoft Graph mail downloads", src.ID)
			}
		}
		supported = "gmail and imap"
	}
	return nil, fmt.Errorf("%s exists but its source type cannot be synced (only %s are supported)", syncSelectorLabel(selector), supported)
}

func (m Mail) discover(ctx context.Context, full bool) ([]*store.Source, []string, error) {
	all, err := m.Store.ListSourcesContext(ctx, "")
	if err != nil {
		return nil, nil, fmt.Errorf("list sources: %w", err)
	}
	supported := func(src *store.Source) bool {
		return src.SourceType == "gmail" || src.SourceType == "imap" || (!full && src.SourceType == "msmail")
	}
	if !slices.ContainsFunc(all, supported) {
		if full {
			return nil, nil, errors.New("no Gmail or IMAP accounts to sync; add one with 'msgvault add-account <gmail>' or 'msgvault add-imap'; Microsoft Graph mail uses 'msgvault sync' (file imports are not synced)")
		}
		return nil, nil, errors.New("no email accounts to sync; add one with 'msgvault add-account <gmail>', 'add-imap', or 'add-o365' (file imports are not synced)")
	}
	var sources []*store.Source
	var failures []string
	for _, src := range activeSources(all) {
		if !supported(src) {
			if full {
				_, _ = fmt.Fprintf(m.Out, "Skipping %s (unsupported source type %q)\n", src.Identifier, src.SourceType)
			}
			continue
		}
		reason, err := m.SkipReason(ctx, src)
		switch {
		case err != nil:
			failures = append(failures, fmt.Sprintf("%s: %v", src.Identifier, err))
		case reason != "":
			_, _ = fmt.Fprintln(m.Out, reason)
		default:
			sources = append(sources, src)
		}
	}
	if len(sources) == 0 {
		if len(failures) > 0 {
			return nil, nil, errors.Join(errors.New(failures[0]), ctx.Err())
		}
		return nil, nil, errors.New("no accounts are ready to sync")
	}
	return sources, failures, nil
}

func resolveSyncSources(
	ctx context.Context, st sourceops.Store,
	selector sourceops.Selector,
) ([]*store.Source, bool, error) {
	selection, err := sourceops.ResolveAllMatches(ctx, st, selector)
	if err == nil {
		return selection.Sources, false, nil
	}
	if selector.Account != "" && opserr.KindOf(err) == opserr.KindNotFound {
		return nil, true, nil
	}
	return nil, false, err
}

func rejectExplicitlyRetiredSyncSources(
	sources []*store.Source,
	selector sourceops.Selector,
	isSyncable func(*store.Source) bool,
) error {
	if slices.ContainsFunc(sources, func(src *store.Source) bool { return src.MergedIntoSourceID == 0 && isSyncable(src) }) {
		return nil
	}
	for _, source := range sources {
		if source.MergedIntoSourceID == 0 {
			continue
		}
		switch source.SourceType {
		case "gmail", "imap", "msmail", "":
			return fmt.Errorf("%s is retired: %w", syncSelectorLabel(selector), store.ErrSourceRetired)
		}
	}
	return nil
}

func isIncrementalSyncableSource(source *store.Source) bool {
	switch source.SourceType {
	case "gmail", "imap", "msmail", "":
		return true
	default:
		return false
	}
}

func isFullSyncableSource(source *store.Source) bool {
	switch source.SourceType {
	case "gmail", "imap", "":
		return true
	default:
		return false
	}
}

func activeSources(sources []*store.Source) []*store.Source {
	return slices.DeleteFunc(slices.Clone(sources), func(s *store.Source) bool { return s.MergedIntoSourceID != 0 })
}

func syncSelectorLabel(selector sourceops.Selector) string {
	if selector.SourceIDSet {
		return fmt.Sprintf("source ID %d", selector.SourceID)
	}
	return fmt.Sprintf("account %q", selector.Account)
}
