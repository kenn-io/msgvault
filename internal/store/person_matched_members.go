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

// releaseMatchedMembersTx removes members that an automatic match added, once no
// link connects them to a confirmed member of the person anymore. Call it after
// automatic links were withdrawn. The caller holds the identity-mutation lock.
func (s *Store) releaseMatchedMembersTx(ctx context.Context, tx *loggedTx) error {
	type member struct{ person, participant int64 }
	rows, err := tx.QueryContext(ctx, `SELECT person_id, participant_id FROM person_participants pp
		WHERE match_owned = TRUE AND EXISTS (SELECT 1 FROM person_participants confirmed
			WHERE confirmed.person_id = pp.person_id AND confirmed.match_owned = FALSE)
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

	changed := cardDAVPersonSet{}
	released := map[int64]int64{}
	for _, m := range matched {
		edges, err := s.loadComponentEdgesTxContext(ctx, tx, m.participant, m.participant)
		if err != nil {
			return err
		}
		placeholders, args := sortedIDPlaceholders(slices.Concat([]int64{m.participant}, sortedComponentMembers(m.participant, edges)))
		var connected bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_participants
			WHERE person_id = ? AND match_owned = FALSE AND participant_id IN (`+placeholders+`))`,
			append([]any{m.person}, args...)...).Scan(&connected); err != nil {
			return fmt.Errorf("check matched person member %d: %w", m.participant, err)
		}
		if connected {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_participants
			WHERE person_id = ? AND participant_id = ? AND match_owned = TRUE`, m.person, m.participant); err != nil {
			return fmt.Errorf("release matched person member %d: %w", m.participant, err)
		}
		// A merge confirms its members, so this one only joined afterwards.
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_participants WHERE participant_id = ? AND split_id IS NULL
			AND merge_id IN (SELECT id FROM person_merges WHERE current_person_id = ?)`, m.participant, m.person); err != nil {
			return fmt.Errorf("remove matched person member %d from merge history: %w", m.participant, err)
		}
		changed[m.person] = struct{}{}
		released[m.participant] = m.person
	}
	if len(released) == 0 {
		return nil
	}
	if err := s.keepReleasedCardMembersTx(ctx, tx, released); err != nil {
		return err
	}
	return s.finishAutomaticMemberChangesTx(ctx, tx, changed)
}

// keepReleasedCardMembersTx adds released members back to their person, if an
// address book card of that person has their address. While the match held them,
// the card had no need to. released maps participants to people.
func (s *Store) keepReleasedCardMembersTx(ctx context.Context, tx *loggedTx, released map[int64]int64) error {
	plan, err := s.planCardDAVParticipantBindingsTx(ctx, tx, false, false)
	if err != nil {
		return fmt.Errorf("match released person members to cards: %w", err)
	}
	for _, binding := range plan.add {
		if person, ok := released[binding.participantID]; !ok || person != binding.personID {
			continue
		}
		if _, err := s.bindPersonParticipantsOwnedTx(ctx, tx, binding.personID, []int64{binding.participantID}, personMemberOwner{cardDAV: true}); err != nil {
			return err
		}
	}
	return nil
}
