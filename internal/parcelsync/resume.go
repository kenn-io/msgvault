package parcelsync

import (
	"context"
	"encoding/json/v2"
	"errors"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
)

// resumeState is a run's progress, saved as its checkpoint when the run
// yields. A continuation reuses the deliveries Parcel already returned and
// picks up at the first delivery or archived message not yet handled.
type resumeState struct {
	Fetched    bool            `json:"fetched"`
	Deliveries []delivery      `json:"deliveries"`
	Seen       map[string]bool `json:"seen"`
	Next       int             `json:"next"`
	AfterID    int64           `json:"after_id"`
	Match      matchState      `json:"match"`
	start      string
	loaded     bool
}

// matchState is how far the search for one delivery's mail got: the last mail
// checked and the links found so far. A pass that yields mid-match leaves it in
// the checkpoint, so the next pass checks only the mail after it.
type matchState struct {
	Key   string                           `json:"key"`
	After int64                            `json:"after"`
	Refs  []messageimport.MessageReference `json:"refs"`
}

// matching returns the progress of key's mail search, starting a new one when
// the saved progress belongs to another delivery.
func (r *resumeState) matching(key string) *matchState {
	if r.Match.Key != key {
		r.Match = matchState{Key: key}
	}
	return &r.Match
}

func (r *resumeState) token() string {
	raw, err := json.Marshal(r)
	if err != nil {
		return ""
	}
	return string(raw)
}

// resume loads the checkpoint of an unfinished earlier pass, whether the
// scheduler marked this run a continuation or merged a tick into it: Parcel may
// no longer return the deliveries the earlier pass fetched, so starting over
// would lose those it hadn't archived. A checkpoint that can't be read starts
// over.
func (s *Syncer) resume(ctx context.Context, sourceID int64) (resumeState, error) {
	var state resumeState
	prior, err := s.store.GetLatestCheckpointedSyncByType(ctx, sourceID, SourceType)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return state, err
	}
	if err == nil && json.Unmarshal([]byte(prior.CursorBefore.String), &state) != nil {
		state = resumeState{}
	}
	state.Next = min(max(state.Next, 0), len(state.Deliveries))
	if state.Seen == nil {
		state.Seen = map[string]bool{}
	}
	state.start = state.token()
	state.loaded = true
	return state, nil
}

func (s *Syncer) fetch(ctx context.Context, state *resumeState) error {
	deliveries, err := s.client.recent(ctx)
	if err == nil {
		state.Fetched, state.Deliveries = true, deliveries
	}
	return err
}

// stopError reports why a pass must stop at its next safe point.
func stopError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobctx.PreemptionRequested(ctx) {
		return jobctx.ErrYieldedToWaiter
	}
	return nil
}

// stopped reports whether err ended an item because the pass is stopping, so
// the item is unfinished.
func stopped(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, jobctx.ErrYieldedToWaiter)
}

// finish records how the pass ended. A stopped pass keeps its state for the
// next one.
func (s *Syncer) finish(ctx context.Context, st *store.Store, run, sourceID int64, state *resumeState, summary Summary, retErr error) error {
	// Persist the run result and release its source lock after cancellation.
	cleanup := context.WithoutCancel(ctx)
	checkpoint := &store.Checkpoint{
		MessagesProcessed: int64(summary.Added + summary.Updated + summary.Skipped + summary.Failed),
		MessagesAdded:     int64(summary.Added),
		MessagesUpdated:   int64(summary.Updated),
		ErrorsCount:       int64(summary.Failed),
	}
	if ctx.Err() != nil {
		if state.loaded {
			checkpoint.PageToken = state.token()
		}
		return errors.Join(retErr, ctx.Err(), st.InterruptSyncWithCheckpoint(cleanup, run, ctx.Err(), checkpoint))
	}
	if jobctx.PreemptionRequested(ctx) && jobctx.ErrorAfterYield(ctx, retErr) == nil {
		if state.loaded {
			checkpoint.PageToken = state.token()
		}
		err := st.PauseSyncWithCheckpoint(cleanup, run, checkpoint)
		if err == nil && checkpoint.PageToken != state.start {
			jobctx.RecordProgress(ctx)
		}
		return err
	}
	if retErr == nil {
		retErr = st.UpdateSyncCheckpointContext(cleanup, run, checkpoint)
	}
	if retErr == nil {
		return st.CompleteSyncAndPreserveSourceCursorContext(cleanup, run, sourceID, "")
	}
	if state.loaded {
		if state.Fetched && state.Next >= len(state.Deliveries) {
			checkpoint.PageToken = (&resumeState{}).token()
		} else {
			checkpoint.PageToken = state.token()
		}
	}
	return errors.Join(retErr, st.FailSyncWithCheckpointContext(cleanup, run, retErr.Error(), checkpoint))
}
