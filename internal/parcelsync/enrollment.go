package parcelsync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
)

const (
	enrollmentProvider    = "parcel_enrollment"
	enrollmentUnconfirmed = "unconfirmed"
	enrollmentConfirmed   = "confirmed"
	enrollmentRefused     = "refused"
)

type mailCursor struct {
	SourceID  int64     `json:"source_id"`
	EnabledAt time.Time `json:"enabled_at"`
	AfterID   int64     `json:"after_id"`
}

func (s *Syncer) prepareEnrollment(ctx context.Context, st *store.Store, state *syncState) error {
	if s.enrollMailSourceID == 0 {
		state.Enrollment = mailCursor{}
		return nil
	}
	mail, err := st.GetSourceByIDContext(ctx, s.enrollMailSourceID)
	if err != nil {
		return fmt.Errorf("read the Parcel enrollment mail source: %w", err)
	}
	if mail.HistoryOnly || mail.MergedIntoSourceID != 0 || !enrollmentMailSource(mail.SourceType) {
		state.Enrollment = mailCursor{}
		return errors.New("enrollment in Parcel requires an active Gmail, IMAP or Microsoft Mail source")
	}
	if len(s.trustedReceivers) == 0 {
		state.Enrollment = mailCursor{}
		return errors.New("enrollment in Parcel requires a trusted sender_auth receiver for its mail source")
	}
	if state.Enrollment.SourceID == mail.ID && !state.Enrollment.EnabledAt.IsZero() {
		return nil
	}
	after, err := st.LatestMailSourceMessageID(ctx, mail.ID)
	if err != nil {
		return fmt.Errorf("set Parcel enrollment mail boundary: %w", err)
	}
	state.Enrollment = mailCursor{SourceID: mail.ID, EnabledAt: s.now().UTC(), AfterID: after}
	return nil
}

func enrollmentMailSource(kind string) bool {
	return kind == "gmail" || kind == "imap" || kind == "msmail"
}

func (s *Syncer) enrollNewDispatches(ctx context.Context, st *store.Store, sourceID, run int64, state *syncState, known map[string]bool, summary *Summary) (retErr error) {
	if err := s.reconcileEnrollments(ctx, st, sourceID, run, known); err != nil {
		return err
	}
	startID := state.Enrollment.AfterID
	defer func() {
		if state.Enrollment.AfterID != startID {
			// Keep completed local mail progress even if the worker was interrupted.
			retErr = errors.Join(retErr, state.save(context.WithoutCancel(ctx), st, sourceID))
		}
	}()

	const pageSize = 128
	var collected error
	for {
		ids, err := st.ListParcelEnrollmentMailIDs(ctx, state.Enrollment.SourceID, state.Enrollment.AfterID, pageSize)
		if err != nil {
			return errors.Join(collected, err)
		}
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return errors.Join(collected, err)
			}
			if jobctx.PreemptionRequested(ctx) {
				return errors.Join(collected, jobctx.ErrYieldedToWaiter)
			}
			dispatches, note, err := s.readDispatches(ctx, st, state.Enrollment, id)
			if err != nil {
				return errors.Join(collected, err)
			}
			if note != "" {
				summary.EnrollmentSkipped++
				s.logger.WarnContext(ctx, note, "source", SourceType, "message_id", id)
				if err := recordEnrollmentOutcome(ctx, st, run, mailItemKey(id), store.SyncRunItemStatusSkipped, "unresolved_dispatch", note); err != nil {
					return errors.Join(collected, err)
				}
			}
			for _, candidate := range dispatches {
				refused, err := s.enrollDispatch(ctx, st, sourceID, run, id, state, candidate, known, summary)
				collected = errors.Join(collected, err)
				if err != nil && !refused {
					return collected
				}
			}
			state.Enrollment.AfterID = id
		}
		if len(ids) < pageSize {
			return collected
		}
	}
}

func (s *Syncer) enrollDispatch(ctx context.Context, st *store.Store, sourceID, run, mailID int64, state *syncState, candidate enrollment, known map[string]bool, summary *Summary) (refused bool, retErr error) {
	key := packageKey(candidate.CarrierCode, candidate.TrackingNumber)
	if known[key] {
		summary.EnrollmentSkipped++
		return false, nil
	}
	receipt, err := st.GetSourceImportItemContext(ctx, sourceID, enrollmentProvider, key)
	if !errors.Is(err, store.ErrSourceImportItemNotFound) {
		if err != nil {
			return false, err
		}
		summary.EnrollmentSkipped++
		if receipt.Status == enrollmentUnconfirmed {
			const note = "Parcel has not confirmed a previous attempt. Check the delivery in Parcel."
			s.logger.WarnContext(ctx, note, "source", SourceType, "message_id", mailID)
			return false, recordEnrollmentOutcome(ctx, st, run, mailItemKey(mailID), store.SyncRunItemStatusSkipped,
				"unconfirmed_enrollment", note)
		}
		return false, nil
	}
	// A previously tracked delivery can have aged out of Parcel's recent feed.
	archived, err := st.MessageExistsBatchContext(ctx, sourceID, []string{key})
	if err != nil {
		return false, err
	}
	if archived[key] != 0 {
		summary.EnrollmentSkipped++
		return false, nil
	}
	// Recheck source ownership after reading the evidence and before reserving a POST.
	eligibleDate, err := st.ParcelEnrollmentMailSentAt(ctx, state.Enrollment.SourceID, mailID)
	if err != nil || !eligibleDate.Valid || !eligibleDate.Time.After(state.Enrollment.EnabledAt) {
		return false, err
	}
	if err := reserveAttempt(&state.AddAttempts, s.now().UTC(), 24*time.Hour); err != nil {
		return false, fmt.Errorf("enroll Parcel delivery: %w", err)
	}
	if err := state.save(ctx, st, sourceID); err != nil {
		return false, err
	}
	// Record the attempt before sending. A crash, timeout or malformed response
	// can leave it unconfirmed. Only a later read from Parcel can settle it.
	marker := store.SourceImportItem{
		SourceID: sourceID, Provider: enrollmentProvider, ProviderID: key,
		Name: mailItemKey(mailID), Status: enrollmentUnconfirmed,
	}
	if err := st.UpsertSourceImportItem(ctx, marker); err != nil {
		return false, err
	}
	err = s.client.enroll(ctx, candidate)
	// Keep remote evidence even if cancellation arrived during the request.
	cleanup := context.WithoutCancel(ctx)
	if err == nil {
		summary.Enrolled++
		marker.Status = enrollmentConfirmed
		return false, st.UpsertSourceImportItem(cleanup, marker)
	}
	summary.EnrollmentFailed++
	if errors.Is(err, errEnrollmentRefused) {
		marker.Status = enrollmentRefused
		marker.ErrorMessage = sql.NullString{String: errEnrollmentRefused.Error(), Valid: true}
		saveErr := st.UpsertSourceImportItem(cleanup, marker)
		logErr := recordEnrollmentOutcome(cleanup, st, run, marker.Name, store.SyncRunItemStatusError, "enrollment_refused", marker.ErrorMessage.String)
		return saveErr == nil && logErr == nil, errors.Join(err, saveErr, logErr)
	}
	logErr := recordEnrollmentOutcome(cleanup, st, run, marker.Name, store.SyncRunItemStatusError, "unconfirmed_enrollment",
		"The enrollment attempt may have succeeded. Check the delivery in Parcel.")
	return false, errors.Join(fmt.Errorf("enrollment outcome is unconfirmed by Parcel: %w", err), logErr)
}

func (s *Syncer) reconcileEnrollments(ctx context.Context, st *store.Store, sourceID, run int64, known map[string]bool) error {
	for key := range known {
		receipt, err := st.GetSourceImportItemContext(ctx, sourceID, enrollmentProvider, key)
		if errors.Is(err, store.ErrSourceImportItemNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if receipt.Status != enrollmentConfirmed {
			receipt.Status = enrollmentConfirmed
			receipt.ErrorMessage = sql.NullString{}
			if err := st.UpsertSourceImportItem(ctx, *receipt); err != nil {
				return err
			}
			if err := recordEnrollmentOutcome(ctx, st, run, receipt.Name, store.SyncRunItemStatusResolved, "", "Delivery found in Parcel"); err != nil {
				return err
			}
		}
	}
	return nil
}

func mailItemKey(id int64) string {
	return "mail:" + strconv.FormatInt(id, 10)
}

func recordEnrollmentOutcome(ctx context.Context, st *store.Store, run int64, mailKey, status, kind, note string) error {
	return st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: run, SourceMessageID: mailKey, Phase: "enroll", Status: status, ErrorKind: kind, ErrorMessage: note,
	})
}
