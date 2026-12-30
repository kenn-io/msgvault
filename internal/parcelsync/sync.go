package parcelsync

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncerr"
)

const SourceType = "parcel"

type Summary struct {
	SourceID                        int64
	Added, Updated, Skipped, Failed int
}
type Syncer struct {
	store        *store.Store
	client       *Client
	accountEmail string
	loc          *time.Location
	now          func() time.Time
}

func NewSyncer(st *store.Store, client *Client, accountEmail string) *Syncer {
	return &Syncer{store: st, client: client, accountEmail: accountEmail, loc: time.Local, now: time.Now}
}

func (s *Syncer) Sync(ctx context.Context) (summary Summary, retErr error) {
	account, err := apiimport.NormalizeEmail("Parcel account address", s.accountEmail)
	if err != nil {
		return summary, err
	}
	source, err := s.store.GetOrCreateSourceContext(ctx, SourceType, account)
	if err != nil {
		return summary, err
	}
	summary.SourceID = source.ID
	run, err := s.store.StartSyncContext(ctx, source.ID, SourceType)
	if err != nil {
		return summary, err
	}
	st := s.store.ScopedToSync(source.ID, run)
	var state resumeState
	defer func() { retErr = s.finish(ctx, st, run, source.ID, &state, summary, retErr) }()
	defer func() { syncerr.Recovered(recover(), &retErr) }()

	if state, err = s.resume(ctx, source.ID); err != nil {
		return summary, err
	}
	if jobctx.PreemptionRequested(ctx) {
		return summary, nil
	}
	if !state.Fetched {
		if err = s.fetch(ctx, &state); err != nil {
			return summary, err
		}
	}
	err = s.archive(ctx, st, source, run, &state, &summary)
	return summary, err
}

func countWrite(result apiimport.Write, summary *Summary) {
	switch {
	case result.Created:
		summary.Added++
	case result.Changed:
		summary.Updated++
	default:
		summary.Skipped++
	}
}
