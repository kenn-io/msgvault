package store

import (
	"context"
	"fmt"
)

// PersonChange identifies a profile to refresh or retire. IDs and UIDs refer
// to the people at the time of the change, even after subsequent merges.
type PersonChange struct {
	Sequence          int64  `json:"sequence"`
	PersonID          int64  `json:"person_id"`
	VCardUID          string `json:"vcard_uid"`
	ChangeKind        string `json:"change_kind" enum:"created,updated,merged,deleted"`
	SurvivingPersonID *int64 `json:"surviving_person_id,omitzero" nullable:"false"`
}

type PersonChangePage struct {
	Clock   int64
	Changes []PersonChange
}

// ListPersonChangesContext reads a committed prefix of the journal after the
// given sequence. A zero limit reads just the clock for start=now.
func (s *Store) ListPersonChangesContext(ctx context.Context, after int64, limit int) (PersonChangePage, error) {
	var page PersonChangePage
	if err := s.db.QueryRowContext(ctx, `
		SELECT sequence FROM person_change_clock WHERE singleton = TRUE
	`).Scan(&page.Clock); err != nil {
		return page, fmt.Errorf("read person change clock: %w", err)
	}
	if limit <= 0 || after >= page.Clock {
		return page, nil
	}
	rows, err := s.db.QueryContext(ctx, s.Rebind(`
		SELECT sequence, person_id, vcard_uid, change_kind, surviving_person_id
		FROM person_changes
		WHERE sequence > ? AND sequence <= ?
		ORDER BY sequence LIMIT ?`), after, page.Clock, limit)
	if err != nil {
		return page, fmt.Errorf("read person changes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var change PersonChange
		if err := rows.Scan(&change.Sequence, &change.PersonID, &change.VCardUID,
			&change.ChangeKind, &change.SurvivingPersonID); err != nil {
			return page, fmt.Errorf("scan person change: %w", err)
		}
		page.Changes = append(page.Changes, change)
	}
	return page, rows.Err()
}

// Serialize with the triggers and skip people already journaled if setup
// stopped between committing this transaction and recording the migration.
func seedPersonChangesTx(ctx context.Context, tx *loggedTx) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE person_change_clock SET sequence = sequence WHERE singleton = TRUE`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO person_changes (sequence, person_id, vcard_uid, change_kind)
		SELECT c.sequence + ROW_NUMBER() OVER (ORDER BY p.id), p.id, p.vcard_uid, 'created'
		FROM persons p CROSS JOIN person_change_clock c
		WHERE c.singleton = TRUE AND NOT EXISTS (
			SELECT 1 FROM person_changes ch WHERE ch.person_id = p.id
		)`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE person_change_clock SET sequence = COALESCE((SELECT MAX(sequence) FROM person_changes), 0)
		WHERE singleton = TRUE`)
	return err
}
