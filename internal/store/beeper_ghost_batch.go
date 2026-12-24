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
		// Record the batch before binding any new members through this edge.
		if _, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_edges(candidate_id,batch_id) VALUES(?,?)`,
			candidate.ID, result.BatchID); err != nil {
			return err
		}
		if _, err := s.insertParticipantLinkTx(ctx, tx, link.A, link.B, candidate.ID, false, person, members, edges); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE identity_match_candidates SET application_pending=FALSE WHERE id=?`, candidate.ID); err != nil {
			return err
		}
	}
	// The reviewed snapshot distinguishes newly bound peers from existing ones.
	for _, cluster := range result.Clusters {
		if cluster.Conflict != "" {
			continue
		}
		for _, member := range cluster.Participants {
			if member.PersonID != 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_members(batch_id,person_id,participant_id)
				SELECT ?,person_id,participant_id FROM person_participants WHERE participant_id=?`, result.BatchID, member.ParticipantID); err != nil {
				return err
			}
		}
	}
	return nil
}

// A redirect can turn several batches into independent claims on one
// candidate. An acceptance outside those batches protects the link outright.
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
	var owned int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT candidate_id)
		FROM beeper_ghost_link_edges WHERE candidate_id IN (`+marks+`)`, args...).Scan(&owned); err != nil {
		return err
	}
	if owned != len(accepted) {
		_, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE candidate_id=?", winner)
		return err
	}
	args = append([]any{winner}, args...)
	_, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_edges(candidate_id,batch_id)
		SELECT ?,batch_id FROM beeper_ghost_link_edges WHERE candidate_id IN (`+marks+`)
		ON CONFLICT (candidate_id,batch_id) DO NOTHING`, args...)
	return err
}

type ghostWithdrawal struct {
	candidate int64
	edge      linkEdge
	reason    string
}

// A spanning-tree rebuild can omit a redundant system assertion without
// rejecting it. Withdraw that assertion too, but don't count a missing edge.
// Reject non-owners before the owner. Even when another batch owns the
// physical link, this batch's assertion must not restore it on a later undo.
func ghostWithdrawals(ctx context.Context, tx *loggedTx, batch int64) ([]ghostWithdrawal, error) {
	return readContactLookupRows(ctx, tx, `SELECT e.candidate_id,c.left_id,c.right_id,
		CASE WHEN EXISTS (SELECT 1 FROM beeper_ghost_link_edges other
			WHERE other.candidate_id=e.candidate_id AND other.batch_id<>e.batch_id) THEN 'other_evidence'
		 WHEN l.participant_a IS NULL AND c.state='accepted' AND c.decided_by='system' THEN 'redundant'
		 WHEN l.participant_a IS NULL THEN 'already_gone'
		 WHEN l.identity_match_candidate_id IS NULL OR c.decided_by='user' THEN 'confirmed'
		 WHEN c.state<>'accepted' THEN 'other_evidence'
		 ELSE '' END
		FROM beeper_ghost_link_edges e JOIN identity_match_candidates c ON c.id=e.candidate_id
		LEFT JOIN participant_links l ON l.participant_a=c.left_id AND l.participant_b=c.right_id
		WHERE e.batch_id=?
		ORDER BY COALESCE(l.identity_match_candidate_id,0)=e.candidate_id, e.candidate_id DESC`, func(row scanner) (*ghostWithdrawal, error) {
		var item ghostWithdrawal
		err := row.Scan(&item.candidate, &item.edge.a, &item.edge.b, &item.reason)
		return &item, err
	}, batch)
}

// Load only components touched by this batch. After withdrawal both
// endpoints are seeds so a split cannot hide either side.
// Several assertions can support one physical link, so each edge keeps all of them.
func (s *Store) ghostRemainingComponents(ctx context.Context, tx *loggedTx, items []ghostWithdrawal, withdraw map[linkEdge][]int64, dryRun bool) (map[int64]int64, error) {
	seeds := map[int64]bool{}
	for _, item := range items {
		edge := item.edge
		seeds[edge.a], seeds[edge.b] = true, true
	}
	var edges []linkEdge
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(seeds)), 500) {
		part, err := s.loadComponentEdgesTxContext(ctx, tx, chunk...)
		if err != nil {
			return nil, err
		}
		edges = append(edges, part...)
	}
	if !dryRun {
		return clustersFromEdges(edges), nil
	}

	// Preview the replacement paths used by rejectSystemAcceptedIdentityMatchTxContext.
	// Only assertions within the original component can reconnect a split.
	before := clustersFromEdges(edges)
	edges = slices.DeleteFunc(edges, func(e linkEdge) bool { return len(withdraw[e]) > 0 })
	args := []any{IdentityMatchStateAccepted, IdentityMatchParticipant, IdentityMatchParticipant}
	err := queryInChunksContext(ctx, tx, slices.Sorted(maps.Keys(before)), args, `SELECT id, left_id, right_id
		FROM identity_match_candidates WHERE state = ? AND left_kind = ? AND right_kind = ?
		AND left_id IN (%s)`, func(rows *loggedRows) error {
		var id int64
		var edge linkEdge
		if err := rows.Scan(&id, &edge.a, &edge.b); err != nil {
			return err
		}
		if before[edge.a] == before[edge.b] && !slices.Contains(withdraw[edge], id) {
			edges = append(edges, edge)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return clustersFromEdges(edges), nil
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
	before, err := s.currentIdentityRevisionTxContext(ctx, tx)
	if err != nil {
		return err
	}
	items, err := ghostWithdrawals(ctx, tx, result.BatchID)
	if err != nil {
		return err
	}
	withdraw := map[linkEdge][]int64{}
	var redundant []int64
	for _, item := range items {
		if item.reason == "redundant" {
			redundant = append(redundant, item.candidate)
			withdraw[item.edge] = append(withdraw[item.edge], item.candidate)
		}
	}
	// Rejection recovery must not use a redundant assertion from this batch.
	if !dryRun {
		if err := s.rejectAcceptedIdentityMatchCandidatesTx(ctx, tx, redundant, "undoing Beeper batch"); err != nil {
			return err
		}
	}
	for _, item := range items {
		if item.reason != "" {
			continue
		}
		withdraw[item.edge] = append(withdraw[item.edge], item.candidate)
		if !dryRun {
			if _, _, err := s.decideIdentityMatchCandidateTx(ctx, tx, item.candidate,
				IdentityMatchStateRejected, string(ProvenanceUser), new("Undid Beeper link batch"), nil); err != nil {
				return err
			}
		}
	}
	remaining, err := s.ghostRemainingComponents(ctx, tx, items, withdraw, dryRun)
	if err != nil {
		return err
	}
	// Count a physical link once even when a merge put several keys on it.
	// Both resulting components may contain dependent assignments.
	split := map[int64]bool{}
	retained := map[int64]bool{}
	for _, item := range items {
		reason := item.reason
		if reason == "redundant" {
			reason = "already_gone"
		}
		if reason == "" && withdraw[item.edge][0] != item.candidate {
			continue
		}
		if reason == "" || reason == "already_gone" {
			a, b := ghostComponent(remaining, item.edge.a), ghostComponent(remaining, item.edge.b)
			if a != b {
				split[a], split[b] = true, true
				if reason == "" {
					result.Links++
					continue
				}
			} else if reason == "" {
				reason = "other_evidence"
			}
		}
		if reason == "confirmed" || reason == "other_evidence" {
			retained[ghostComponent(remaining, item.edge.a)] = true
		}
		result.keep(reason)
	}
	if err := s.releaseGhostMembersTx(ctx, tx, result, remaining, split, retained, dryRun); err != nil || dryRun {
		return err
	}
	if len(split) > 0 {
		if err := s.cleanupCardDAVParticipantBindingsTx(ctx, tx); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_members WHERE batch_id=?", result.BatchID); err != nil {
		return err
	}
	// Replacing a link's owner or cleaning up address-book matches advances the
	// revision even when no link or batch membership is removed.
	after, err := s.currentIdentityRevisionTxContext(ctx, tx)
	if err != nil {
		return err
	}
	if after != before {
		result.IdentityRevision = after
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE batch_id=?", result.BatchID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE beeper_ghost_link_batches SET undone_at=CURRENT_TIMESTAMP WHERE id=?", result.BatchID)
	return err
}

func ghostSplitMembers(remaining map[int64]int64, split map[int64]bool) []int64 {
	affected := maps.Clone(split)
	for id, root := range remaining {
		if split[root] {
			affected[id] = true
		}
	}
	return slices.Sorted(maps.Keys(affected))
}

func (s *Store) releaseGhostMembersTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, remaining map[int64]int64, split, retained map[int64]bool, dryRun bool) error {
	if len(split) == 0 {
		return nil
	}
	people := cardDAVPersonSet{}
	var remove []cardDAVParticipantBinding
	err := queryInChunksContext(ctx, tx, ghostSplitMembers(remaining, split), nil,
		`SELECT p.person_id,p.participant_id,COALESCE(m.batch_id,0) FROM person_participants p
		LEFT JOIN beeper_ghost_link_members m ON m.participant_id=p.participant_id AND m.person_id=p.person_id
		WHERE p.participant_id IN (%s)`, func(rows *loggedRows) error {
			var b cardDAVParticipantBinding
			var batchID int64
			if err := rows.Scan(&b.personID, &b.participantID, &batchID); err != nil {
				return err
			}
			people[b.personID] = struct{}{}
			if batchID == 0 {
				retained[ghostComponent(remaining, b.participantID)] = true
			} else if batchID == result.BatchID {
				remove = append(remove, b)
			}
			return nil
		})
	if err != nil {
		return err
	}
	remove = slices.DeleteFunc(remove, func(b cardDAVParticipantBinding) bool {
		return retained[ghostComponent(remaining, b.participantID)]
	})
	result.Memberships = len(remove)
	if dryRun {
		return nil
	}
	changed := cardDAVPersonSet{}
	for _, b := range remove {
		if _, err := tx.ExecContext(ctx, "DELETE FROM person_participants WHERE participant_id=? AND person_id=?", b.participantID, b.personID); err != nil {
			return err
		}
		changed[b.personID] = struct{}{}
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_participants
			WHERE participant_id=? AND split_id IS NULL AND merge_id IN (
				SELECT id FROM person_merges WHERE current_person_id=?
			)`, b.participantID, b.personID); err != nil {
			return err
		}
	}
	if err := s.finishParticipantBindingChangesTx(ctx, tx, changed); err != nil {
		return err
	}
	scope := slices.Sorted(maps.Keys(people))
	for person := range changed {
		delete(people, person)
	}
	return s.finishParticipantUnlinkTx(ctx, tx, scope, slices.Sorted(maps.Keys(people)))
}
