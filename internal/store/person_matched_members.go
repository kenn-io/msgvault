package store

import (
	"context"
	"fmt"
	"slices"
)

// confirmPersonMembersTx makes automatic members permanent, because the user
// confirmed them, and clears any prior person-participant unbind suppression
// for those confirmed members so future unrelated automatic matches on the
// person are not blocked by stale rejections.
func confirmPersonMembersTx(ctx context.Context, tx *loggedTx, personID int64, members []int64) error {
	if err := confirmCardDAVParticipantBindingsTx(ctx, tx, personID, members); err != nil {
		return err
	}
	if err := clearPersonParticipantRejectionTx(ctx, tx, personID, members); err != nil {
		return err
	}
	return confirmMatchedMembersTx(ctx, tx, members)
}

func clearPersonParticipantRejectionTx(ctx context.Context, tx *loggedTx, personID int64, members []int64) error {
	marks, idArgs := sortedIDPlaceholders(members)
	if marks == "" {
		return nil
	}
	args := make([]any, 0, 2*len(idArgs)+6)
	args = append(args, IdentityMatchStateRejected, IdentityMatchParticipant)
	args = append(args, idArgs...)
	args = append(args, IdentityMatchPerson, personID, IdentityMatchPerson, personID, IdentityMatchParticipant)
	args = append(args, idArgs...)
	if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
		WHERE state = ?
		  AND ((left_kind = ? AND left_id IN (`+marks+`) AND right_kind = ? AND right_id = ?)
		    OR (left_kind = ? AND left_id = ? AND right_kind = ? AND right_id IN (`+marks+`)))`,
		args...); err != nil {
		return fmt.Errorf("clear person-participant unbind suppression for person %d: %w", personID, err)
	}
	return nil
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
func (s *Store) releaseMatchedMembersTx(ctx context.Context, tx *loggedTx, people ...int64) error {
	type member struct{ person, participant int64 }
	query := `SELECT person_id, participant_id FROM person_participants WHERE match_owned = TRUE`
	ids, args := sortedIDPlaceholders(people)
	if ids == "" {
		return nil
	}
	query += " AND person_id IN (" + ids + ")"
	matched, err := queryProfileRowsTx(ctx, tx, query+" ORDER BY person_id, participant_id", func(row scanner) (*member, error) {
		var m member
		err := row.Scan(&m.person, &m.participant)
		return &m, err
	}, args...)
	if err != nil {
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
	return savedByPerson(ctx, tx, person, points)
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
