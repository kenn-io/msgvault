package parcelsync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
)

const SourceType = "parcel"

type Summary struct {
	SourceID                                      int64
	Added, Updated, Skipped, Failed               int
	Enrolled, EnrollmentSkipped, EnrollmentFailed int
}

type Syncer struct {
	store              *store.Store
	client             *Client
	accountEmail       string
	enrollMailSourceID int64
	trustedReceivers   []string
	logger             *slog.Logger
	now                func() time.Time
}

func NewSyncer(st *store.Store, client *Client, accountEmail string, enrollFromMailSourceID int64) *Syncer {
	return &Syncer{store: st, client: client, accountEmail: accountEmail, enrollMailSourceID: enrollFromMailSourceID, logger: slog.Default(), now: time.Now}
}

// WithLogger sends actionable enrollment notes to the daemon's configured log.
func (s *Syncer) WithLogger(logger *slog.Logger) *Syncer {
	if logger != nil {
		s.logger = logger
	}
	return s
}

// WithTrustedMailReceivers uses the configured authentication pins for the
// enrollment mail source. Read-only syncs do not use authentication headers.
func (s *Syncer) WithTrustedMailReceivers(receivers []string) *Syncer {
	s.trustedReceivers = slices.Clone(receivers)
	return s
}

type syncState struct {
	ReadAttempts []time.Time `json:"read_attempts,omitempty"`
	AddAttempts  []time.Time `json:"add_attempts,omitempty"`
	Enrollment   mailCursor  `json:"enrollment"`
}

func (state *syncState) save(ctx context.Context, st *store.Store, sourceID int64) error {
	encoded, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode Parcel sync state: %w", err)
	}
	return st.UpdateSourceSyncState(ctx, sourceID, string(encoded))
}

var errRequestBudget = errors.New("request budget for Parcel exhausted")

func reserveAttempt(attempts *[]time.Time, now time.Time, window time.Duration) error {
	cutoff := now.Add(-window)
	*attempts = slices.DeleteFunc(*attempts, func(at time.Time) bool { return !at.After(cutoff) })
	if len(*attempts) >= 20 {
		earliest := slices.MinFunc(*attempts, time.Time.Compare)
		return fmt.Errorf("%w until %s", errRequestBudget, earliest.Add(window).Format(time.RFC3339))
	}
	*attempts = append(*attempts, now)
	return nil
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
			ErrorsCount:       int64(summary.Failed + summary.EnrollmentFailed),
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

	// Load the latest state after acquiring the lock. A competing scheduled or
	// manual run may have used request slots since source creation was checked.
	source, err = st.GetSourceByIDContext(ctx, source.ID)
	if err != nil {
		return summary, err
	}
	var state syncState
	if source.SyncCursor.String != "" && json.Unmarshal([]byte(source.SyncCursor.String), &state) != nil {
		return summary, errors.New("unreadable sync state for Parcel")
	}
	if jobctx.PreemptionRequested(ctx) {
		return summary, nil
	}
	priorEnrollment := state.Enrollment
	enrollmentErr := s.prepareEnrollment(ctx, st, &state)
	if err := reserveAttempt(&state.ReadAttempts, s.now().UTC(), time.Hour); err != nil {
		if priorEnrollment != state.Enrollment {
			err = errors.Join(err, state.save(ctx, st, source.ID))
		}
		return summary, errors.Join(err, enrollmentErr)
	}
	if err := state.save(ctx, st, source.ID); err != nil {
		return summary, err
	}
	deliveries, err := s.client.recent(ctx)
	if err != nil {
		return summary, errors.Join(err, enrollmentErr)
	}
	known, err := s.archive(ctx, st, source, run, deliveries, &summary)
	if err != nil || enrollmentErr != nil || s.enrollMailSourceID == 0 {
		return summary, errors.Join(err, enrollmentErr)
	}
	return summary, s.enrollNewDispatches(ctx, st, source.ID, run, &state, known, &summary)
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
