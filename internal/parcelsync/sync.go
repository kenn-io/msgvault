package parcelsync

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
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
	defer func() {
		// Persist the run result and release its source lock after cancellation.
		cleanup := context.WithoutCancel(ctx)
		checkpoint := &store.Checkpoint{
			MessagesProcessed: int64(summary.Added + summary.Updated + summary.Skipped + summary.Failed),
			MessagesAdded:     int64(summary.Added),
			MessagesUpdated:   int64(summary.Updated),
			ErrorsCount:       int64(summary.Failed),
		}
		if ctx.Err() != nil {
			retErr = errors.Join(retErr, ctx.Err(), st.InterruptSyncWithCheckpoint(cleanup, run, ctx.Err(), checkpoint))
			return
		}
		if jobctx.PreemptionRequested(ctx) && jobctx.ErrorAfterYield(ctx, retErr) == nil {
			retErr = st.PauseSyncWithCheckpoint(cleanup, run, checkpoint)
			return
		}
		if retErr == nil {
			retErr = st.UpdateSyncCheckpointContext(cleanup, run, checkpoint)
		}
		if retErr == nil {
			retErr = st.CompleteSyncAndPreserveSourceCursorContext(cleanup, run, source.ID, "")
			return
		}
		retErr = errors.Join(retErr, st.FailSyncWithCheckpointContext(cleanup, run, retErr.Error(), checkpoint))
	}()

	if jobctx.PreemptionRequested(ctx) {
		return summary, nil
	}
	deliveries, err := s.client.recent(ctx)
	if err != nil {
		return summary, err
	}
	err = s.archive(ctx, st, source, run, deliveries, &summary)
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
