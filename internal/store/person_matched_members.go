package store

import (
	"context"
	"fmt"
	"slices"
)

// confirmPersonMembersTx makes automatic members permanent, because the user
// confirmed them.
func confirmPersonMembersTx(ctx context.Context, tx *loggedTx, personID int64, members []int64) error {
	if err := confirmCardDAVParticipantBindingsTx(ctx, tx, personID, members); err != nil {
		return err
	}
	return confirmMatchedMembersTx(ctx, tx, members)
}

func confirmMatchedMembersTx(ctx context.Context, tx *loggedTx, members []int64) error {
	placeholders, args := sortedIDPlaceholders(members)
	if placeholders == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_participants SET match_owned = FALSE
		WHERE match_owned = TRUE AND participant_id IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("confirm matched person members: %w", err)
	}
	return nil
}

func (s *Store) linkedMembersTx(ctx context.Context, tx *loggedTx, id int64) ([]int64, error) {
	edges, err := s.loadComponentEdgesTxContext(ctx, tx, id, id)
	if err != nil {
		return nil, err
	}
	return sortedComponentMembers(id, edges), nil
}

// Keep automatic members supported by a confirmed member or a saved address.
func (s *Store) releaseMatchedMembersTx(ctx context.Context, tx *loggedTx) error {
	type member struct{ person, participant int64 }
	rows, err := tx.QueryContext(ctx, `SELECT person_id, participant_id FROM person_participants
		WHERE match_owned = TRUE
		ORDER BY person_id, participant_id`)
	if err != nil {
		return fmt.Errorf("list matched person members: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var matched []member
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.person, &m.participant); err != nil {
			return fmt.Errorf("scan matched person member: %w", err)
		}
		matched = append(matched, m)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("list matched person members: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("list matched person members: %w", err)
	}

	var unlinked []int64
	for _, m := range matched {
		members, err := s.linkedMembersTx(ctx, tx, m.participant)
		if err != nil {
			return err
		}
		connected, err := s.supportedMember(ctx, tx, m.person, members)
		if err != nil {
			return fmt.Errorf("check matched person member %d: %w", m.participant, err)
		}
		if !connected {
			unlinked = append(unlinked, m.participant)
		}
	}
	return s.releaseUnlinkedMembersTx(ctx, tx, unlinked)
}

func (s *Store) supportedMember(ctx context.Context, tx *loggedTx, person int64, members []int64) (bool, error) {
	placeholders, args := sortedIDPlaceholders(members)
	var connected bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_participants
		WHERE person_id = ? AND match_owned = FALSE AND participant_id IN (`+placeholders+`))`, append([]any{person}, args...)...).Scan(&connected)
	if err != nil || connected {
		return connected, err
	}
	points, err := s.normalizedMemberContacts(ctx, tx, members)
	if err != nil {
		return false, err
	}
	for _, point := range points {
		match, args := personCreateCuratedMatch(point.kind, point.normalized)
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_contact_points c
			WHERE `+match+` AND `+savedPoint+` AND c.person_id = ?)`, append(args, person)...).Scan(&connected)
		if err != nil || connected {
			return connected, err
		}
	}
	return false, nil
}

// releaseUnlinkedMembersTx hands matched members to the address book, and removes
// those that no card supports.
func (s *Store) releaseUnlinkedMembersTx(ctx context.Context, tx *loggedTx, members []int64) error {
	placeholders, args := sortedIDPlaceholders(members)
	if placeholders == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_participants SET carddav_owned = TRUE
		WHERE match_owned = TRUE AND participant_id IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("hand matched person members to cards: %w", err)
	}
	plan, err := s.planCardDAVParticipantBindingsTx(ctx, tx, false, true)
	if err != nil {
		return fmt.Errorf("check matched person members against cards: %w", err)
	}
	plan.remove = slices.DeleteFunc(plan.remove, func(binding cardDAVParticipantBinding) bool {
		return !slices.Contains(members, binding.participantID)
	})
	for _, binding := range plan.remove {
		// A merge confirms its members, so this one only joined afterwards.
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_participants WHERE participant_id = ? AND split_id IS NULL
			AND merge_id IN (SELECT id FROM person_merges WHERE current_person_id = ?)`, binding.participantID, binding.personID); err != nil {
			return fmt.Errorf("remove matched person member %d from merge history: %w", binding.participantID, err)
		}
	}
	if err := s.applyCardDAVParticipantBindingsTx(ctx, tx, plan); err != nil {
		return err
	}
	return confirmMatchedMembersTx(ctx, tx, members)
}
