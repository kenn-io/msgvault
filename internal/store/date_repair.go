package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// MessageDateRepairCandidate is an email row whose canonical sent time is
// missing or outside the configured plausibility range, or a PST row whose
// internal date is past that range.
type MessageDateRepairCandidate struct {
	ID              int64
	SourceMessageID string
	SentAt          sql.NullTime
	InternalDate    sql.NullTime
	LastModifiedAt  string
}

// MessageDateRepair updates one message's canonical sent time, and its
// internal date when InternalDate is valid.
type MessageDateRepair struct {
	ID                     int64
	SentAt                 time.Time
	InternalDate           sql.NullTime
	ExpectedLastModifiedAt string
}

// messageDateRepairPredicate matches rows that need a date repair. It binds
// the lower bound, then the upper bound twice. PST imports in v0.28.0 and
// earlier stored internal dates thousands of years in the future.
func (s *Store) messageDateRepairPredicate() string {
	sentAt, internalDate, bound := "sent_at", "internal_date", "?"
	if !s.IsPostgreSQL() {
		sentAt, internalDate, bound = "julianday(sent_at)", "julianday(internal_date)", "julianday(?)"
	}
	return fmt.Sprintf(`(sent_at IS NULL OR %[1]s < %[3]s OR %[1]s > %[3]s
		OR (source_message_id LIKE 'pst-%%' AND %[2]s > %[3]s))`, sentAt, internalDate, bound)
}

// ListMessageDateRepairCandidates returns email rows whose canonical sent time
// is missing or outside the inclusive bounds, and PST rows whose internal date
// is past the upper bound.
func (s *Store) ListMessageDateRepairCandidates(
	ctx context.Context,
	lowerBound, upperBound time.Time,
) ([]MessageDateRepairCandidate, error) {
	query := fmt.Sprintf(`
		SELECT id, COALESCE(source_message_id, ''), sent_at, internal_date, CAST(last_modified AS TEXT)
		FROM messages
		WHERE message_type = 'email'
		  AND %s
		ORDER BY id
	`, s.messageDateRepairPredicate())
	rows, err := s.db.QueryContext(ctx, query, lowerBound.UTC(), upperBound.UTC(), upperBound.UTC())
	if err != nil {
		return nil, fmt.Errorf("query date repair candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var candidates []MessageDateRepairCandidate
	for rows.Next() {
		var candidate MessageDateRepairCandidate
		if err := rows.Scan(
			&candidate.ID,
			&candidate.SourceMessageID,
			&candidate.SentAt,
			&candidate.InternalDate,
			&candidate.LastModifiedAt,
		); err != nil {
			return nil, fmt.Errorf("scan date repair candidate: %w", err)
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate date repair candidates: %w", err)
	}
	return candidates, nil
}

// ApplyMessageDateRepairs atomically updates candidates that are still missing
// or implausible. A row changed after planning aborts the batch instead of
// overwriting newer data.
func (s *Store) ApplyMessageDateRepairs(
	ctx context.Context,
	repairs []MessageDateRepair,
	lowerBound, upperBound time.Time,
) error {
	updateSQL := fmt.Sprintf(`
		UPDATE messages
		SET sent_at = ?, internal_date = COALESCE(?, internal_date)
		WHERE id = ?
		  AND %s
		  AND CAST(last_modified AS TEXT) = ?
	`, s.messageDateRepairPredicate())

	return s.withTxContext(ctx, func(tx *loggedTx) error {
		for _, repair := range repairs {
			result, err := tx.ExecContext(
				ctx,
				updateSQL,
				repair.SentAt.UTC(),
				repair.InternalDate,
				repair.ID,
				lowerBound.UTC(),
				upperBound.UTC(),
				upperBound.UTC(),
				repair.ExpectedLastModifiedAt,
			)
			if err != nil {
				return fmt.Errorf("update message %d dates: %w", repair.ID, err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("count message %d date repair: %w", repair.ID, err)
			}
			if affected != 1 {
				return fmt.Errorf(
					"message %d changed after date repair planning",
					repair.ID,
				)
			}
		}
		return nil
	})
}
