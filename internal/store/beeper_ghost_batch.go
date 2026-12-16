package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
)

func (s *Store) applyBeeperGhostLinksTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, plan []ghostLink) error {
	if err := tx.QueryRowContext(ctx, "INSERT INTO beeper_ghost_link_batches DEFAULT VALUES RETURNING id").Scan(&result.BatchID); err != nil {
		return err
	}
	bound := make(map[int64]int64)
	for _, cluster := range result.Clusters {
		for _, participant := range cluster.Participants {
			bound[participant.ParticipantID] = participant.PersonID
		}
	}
	for _, link := range plan {
		edges, err := s.loadComponentEdgesTxContext(ctx, tx, link.A, link.B)
		if err != nil {
			return err
		}
		person, members, err := s.personForClusterUnionTx(ctx, tx, link.A, link.B, edges)
		if err != nil {
			return err
		}

		// A system decision on behalf of this explicit batch is independent
		// of the importer's observation pairs. Never adopt an existing decision.
		input := IdentityMatchCandidateInput{
			Basis: IdentityMatchStableProviderID, NormalizedValue: &link.Key,
			State: IdentityMatchStateCandidate, Source: ProvenanceSystem,
			SourceRef: new(fmt.Sprintf("beeper-batch:%d", result.BatchID)),
		}
		candidate, created, err := s.upsertIdentityMatchCandidateTx(ctx, tx, input, IdentityMatchParticipant, link.A, IdentityMatchParticipant, link.B, nil, false)
		if err != nil {
			return err
		}
		if !created {
			return ErrIdentityMatchReviewStale
		}
		if _, _, err := s.decideIdentityMatchCandidateTx(ctx, tx, candidate.ID, IdentityMatchStateAccepted, string(ProvenanceSystem), nil, nil); err != nil {
			return err
		}
		if _, err := s.insertParticipantLinkTx(ctx, tx, link.A, link.B, candidate.ID, false, person, members, edges); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE identity_match_candidates SET application_pending=FALSE WHERE id=?`, candidate.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_edges(candidate_id,batch_id) VALUES(?,?)`,
			candidate.ID, result.BatchID); err != nil {
			return err
		}
		if person == 0 {
			continue
		}
		for _, id := range members {
			if bound[id] != 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_members(candidate_id,person_id,participant_id) VALUES(?,?,?)`,
				candidate.ID, person, id); err != nil {
				return err
			}
			bound[id] = person
		}
	}
	return nil
}

// A batch may follow a redirect only when it owns every acceptance being
// collapsed. A separate acceptance must survive undo, even if its ID loses.
func mergeGhostCandidateOwnershipTx(ctx context.Context, tx *loggedTx, group []identityMatchCandidateMergeRow) error {
	var accepted []int64
	for _, c := range group {
		if c.State == IdentityMatchStateAccepted {
			accepted = append(accepted, c.ID)
		}
	}
	if len(accepted) == 0 {
		return nil
	}
	winner := group[0].ID
	marks, args := sortedIDPlaceholders(accepted)
	var count, batches int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT batch_id)
		FROM beeper_ghost_link_edges WHERE candidate_id IN (`+marks+`)`, args...).Scan(&count, &batches); err != nil {
		return err
	}
	if count != len(accepted) || batches != 1 {
		_, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE candidate_id=?", winner)
		return err
	}
	if accepted[0] != winner {
		if _, err := tx.ExecContext(ctx, `UPDATE beeper_ghost_link_edges SET candidate_id=?
			WHERE candidate_id=? AND NOT EXISTS (
				SELECT 1 FROM beeper_ghost_link_edges WHERE candidate_id=?
			)`, winner, accepted[0], winner); err != nil {
			return err
		}
	}
	if count > 1 {
		_, err := tx.ExecContext(ctx, `UPDATE beeper_ghost_link_members SET candidate_id=?
			WHERE candidate_id IN (`+marks+`)`, append([]any{winner}, args...)...)
		return err
	}
	return nil
}

type ghostWithdrawal struct {
	candidate int64
	edge      linkEdge
	reason    string
}

// Only an unchanged system candidate still owning its original edge can be
// withdrawn. A deleted/recreated link has a different owner (or none).
func ghostWithdrawals(ctx context.Context, tx *loggedTx, batch int64) ([]ghostWithdrawal, error) {
	return readContactLookupRows(ctx, tx, `SELECT e.candidate_id,c.left_id,c.right_id,
		CASE WHEN l.participant_a IS NULL THEN 'already_gone'
		 WHEN l.identity_match_candidate_id IS NULL OR c.decided_by='user' THEN 'confirmed'
		 WHEN l.identity_match_candidate_id<>e.candidate_id OR c.state<>'accepted' THEN 'other_evidence'
		 ELSE '' END
		FROM beeper_ghost_link_edges e JOIN identity_match_candidates c ON c.id=e.candidate_id
		LEFT JOIN participant_links l ON l.participant_a=c.left_id AND l.participant_b=c.right_id
		WHERE e.batch_id=? ORDER BY e.candidate_id DESC`, func(row scanner) (*ghostWithdrawal, error) {
		var item ghostWithdrawal
		err := row.Scan(&item.candidate, &item.edge.a, &item.edge.b, &item.reason)
		return &item, err
	}, batch)
}

// Model the same replacement paths as rejectSystemAcceptedIdentityMatchTxContext
// without writing during a preview. Only accepted assertions within the old
// component can reconnect a split.
func (s *Store) ghostRemainingComponents(ctx context.Context, tx *loggedTx, withdraw map[linkEdge]int64) (map[int64]int64, error) {
	edges, err := s.loadLinkEdgesTxContext(ctx, tx)
	if err != nil {
		return nil, err
	}
	before := clustersFromEdges(edges)
	edges = slices.DeleteFunc(edges, func(e linkEdge) bool { return withdraw[e] != 0 })
	rows, err := tx.QueryContext(ctx, `SELECT id,left_id,right_id FROM identity_match_candidates
		WHERE left_kind='participant' AND right_kind='participant' AND state='accepted'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var e linkEdge
		if err := rows.Scan(&id, &e.a, &e.b); err != nil {
			return nil, err
		}
		if withdraw[e] != id && before[e.a] != 0 && before[e.a] == before[e.b] {
			edges = append(edges, e)
		}
	}
	return clustersFromEdges(edges), rows.Err()
}

func (s *Store) undoBeeperGhostLinksTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, dryRun bool) error {
	var done bool
	err := tx.QueryRowContext(ctx, "SELECT undone_at IS NOT NULL FROM beeper_ghost_link_batches WHERE id=?", result.BatchID).Scan(&done)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrBeeperBatchNotFound
	}
	if err != nil || done {
		return err
	}
	items, err := ghostWithdrawals(ctx, tx, result.BatchID)
	if err != nil {
		return err
	}
	var remaining map[int64]int64
	if dryRun {
		withdraw := map[linkEdge]int64{}
		for _, item := range items {
			if item.reason == "" {
				withdraw[item.edge] = item.candidate
			}
		}
		remaining, err = s.ghostRemainingComponents(ctx, tx, withdraw)
		if err != nil {
			return err
		}
	} else {
		for _, item := range items {
			if item.reason != "" {
				continue
			}
			if _, _, err := s.decideIdentityMatchCandidateTx(ctx, tx, item.candidate,
				IdentityMatchStateRejected, string(ProvenanceUser), new("Undid Beeper link batch"), nil); err != nil {
				return err
			}
		}
		// Re-read after the normal rejection machinery restores any
		// remaining accepted paths across the split.
		edges, err := s.loadLinkEdgesTxContext(ctx, tx)
		if err != nil {
			return err
		}
		remaining = clustersFromEdges(edges)
	}
	release := map[int64]bool{}
	for _, item := range items {
		reason := item.reason
		if reason == "" && ghostComponent(remaining, item.edge.a) == ghostComponent(remaining, item.edge.b) {
			reason = "other_evidence"
		}
		if reason != "" {
			result.Kept++
			result.skip("", reason)
			continue
		}
		result.Links++
		release[item.candidate] = true
	}
	if err := s.releaseGhostMembersTx(ctx, tx, result, remaining, release, dryRun); err != nil || dryRun {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE batch_id=?", result.BatchID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE beeper_ghost_link_batches SET undone_at=CURRENT_TIMESTAMP WHERE id=?", result.BatchID)
	return err
}

func (s *Store) releaseGhostMembersTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, remaining map[int64]int64, release map[int64]bool, dryRun bool) error {
	bound, err := ghostBindings(ctx, tx)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.participant_id,m.person_id,m.candidate_id,c.left_id,c.right_id
		FROM beeper_ghost_link_members m JOIN beeper_ghost_link_edges e ON e.candidate_id=m.candidate_id
		JOIN identity_match_candidates c ON c.id=e.candidate_id WHERE e.batch_id=?`, result.BatchID)
	if err != nil {
		return err
	}
	remove := map[int64]bool{}
	for rows.Next() {
		var id, person, candidate, a, b int64
		if err := rows.Scan(&id, &person, &candidate, &a, &b); err != nil {
			_ = rows.Close()
			return err
		}
		left, right := ghostComponent(remaining, a), ghostComponent(remaining, b)
		root := ghostComponent(remaining, id)
		if release[candidate] && bound[id] == person && left != right && (root == left || root == right) {
			remove[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	// A subsequent decision or another batch can bind a peer. Never
	// partially unbind a surviving component.
	keep := map[int64]bool{}
	for id := range bound {
		if !remove[id] {
			keep[ghostComponent(remaining, id)] = true
		}
	}
	changed := cardDAVPersonSet{}
	for _, id := range slices.Sorted(maps.Keys(remove)) {
		if keep[ghostComponent(remaining, id)] {
			continue
		}
		result.Memberships++
		if dryRun {
			continue
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM person_participants WHERE participant_id=? AND person_id=?", id, bound[id]); err != nil {
			return err
		}
		// The batch extended the active merge lineage when it bound this
		// previously unbound participant. Preserve completed splits.
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_participants
			WHERE participant_id=? AND split_id IS NULL AND merge_id IN (
				SELECT id FROM person_merges WHERE current_person_id=?
			)`, id, bound[id]); err != nil {
			return err
		}
		changed[bound[id]] = struct{}{}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := s.finishParticipantBindingChangesTx(ctx, tx, changed); err != nil {
		return err
	}
	return s.publishPersonIdentityScopeChangesTx(ctx, tx, slices.Sorted(maps.Keys(changed)))
}
