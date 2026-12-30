// Package meetingsync runs one configured meeting source on an open archive.
// The caller selects sources, checks registration where required, and reports
// the provider's summary. Each importer owns its source lock and checkpoint.
package meetingsync

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/muesli"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/omi"
	"go.kenn.io/msgvault/internal/plaud"
	"go.kenn.io/msgvault/internal/pocket"
	"go.kenn.io/msgvault/internal/store"
)

// Options describes a single scan. For cloud providers After implies a full
// scan. Local recorders use After as a filter independent of Full.
type Options struct {
	Identifier, AccountEmail string
	Location                 *time.Location
	Limit                    int
	Full                     bool
	After                    *time.Time
	Progress                 func(string)
}

func (o Options) after() time.Time {
	if o.After != nil {
		return *o.After
	}
	return time.Time{}
}

func (o Options) Granola(ctx context.Context, st *store.Store, client *granola.Client) (*granola.ImportSummary, error) {
	return granola.NewImporter(st, client).WithLocation(o.Location).Import(ctx, granola.ImportOptions{
		Identifier: o.Identifier, AccountEmail: o.AccountEmail, Limit: o.Limit,
		Full: o.Full || !o.after().IsZero(), CreatedAfter: o.after(), Progress: o.Progress,
	})
}

func (o Options) Omi(ctx context.Context, st *store.Store, client *omi.Client, explicit bool) (*omi.ImportSummary, error) {
	return omi.NewImporter(st, client).WithLocation(o.Location).Import(ctx, omi.ImportOptions{
		Identifier: o.Identifier, AccountEmail: o.AccountEmail, Limit: o.Limit,
		Full: o.Full || !o.after().IsZero(), CreatedAfter: o.after(), Progress: o.Progress, ExplicitScan: explicit,
	})
}

func (o Options) Notion(ctx context.Context, st *store.Store, client notionmeetings.Source, users notionmeetings.UserSource) (*notionmeetings.ImportSummary, error) {
	return notionmeetings.NewImporter(st, client).WithUserSource(users).WithLocation(o.Location).Import(ctx, notionmeetings.ImportOptions{
		Identifier: o.Identifier, AccountEmail: o.AccountEmail, Limit: o.Limit,
		Full: o.Full || !o.after().IsZero(), CreatedAfter: o.after(), Progress: o.Progress,
	})
}

func (o Options) Circleback(ctx context.Context, st *store.Store, mgr *circleback.Manager) (*circleback.ImportSummary, error) {
	session, err := circleback.Connect(ctx, mgr.Endpoint(), mgr.Handler(o.Identifier))
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	return circleback.NewImporter(st, session).WithLocation(o.Location).Import(ctx, circleback.ImportOptions{
		Identifier: o.Identifier, AccountEmail: o.AccountEmail, Limit: o.Limit,
		Full: o.Full || !o.after().IsZero(), CreatedAfter: o.after(), Progress: o.Progress,
	})
}

func (o Options) Plaud(ctx context.Context, st *store.Store, mgr *plaud.Manager) (*plaud.ImportSummary, error) {
	session, err := plaud.Connect(ctx, mgr.Endpoint(), mgr.Handler(o.Identifier))
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()
	opts := plaud.ImportOptions{
		Identifier: o.Identifier, AccountEmail: o.AccountEmail, Limit: o.Limit,
		Full: o.Full || o.After != nil, CreatedAfter: o.After,
	}
	if o.Progress != nil {
		opts.Progress = func(current, count int, title string) { o.Progress(fmt.Sprintf("%d/%d %s", current, count, title)) }
	}
	return plaud.NewImporter(st, session).WithLocation(o.Location).Import(ctx, opts)
}

func (o Options) Pocket(ctx context.Context, st *store.Store, client *pocket.Client) (*pocket.ImportSummary, error) {
	return pocket.NewImporter(st, client).WithLocation(o.Location).Import(ctx, pocket.ImportOptions{
		Identifier: o.Identifier, AccountEmail: o.AccountEmail, Limit: o.Limit,
		Full: o.Full || !o.after().IsZero(), StartedAfter: o.after(), Progress: o.Progress,
	})
}

func (o Options) Hex(ctx context.Context, st *store.Store, opts hex.ImportOptions) (*hex.ImportSummary, error) {
	opts.AccountEmail, opts.Progress = o.AccountEmail, o.Progress
	opts.Full, opts.Limit, opts.StartedAfter = o.Full, o.Limit, o.after()
	return hex.NewImporter(st).Import(ctx, opts)
}

func (o Options) Muesli(ctx context.Context, st *store.Store, opts muesli.ImportOptions) (*muesli.ImportSummary, error) {
	opts.AccountEmail, opts.Progress = o.AccountEmail, o.Progress
	opts.Full, opts.Limit, opts.StartedAfter = o.Full, o.Limit, o.after()
	return muesli.NewImporter(st).WithLocation(o.Location).Import(ctx, opts)
}
