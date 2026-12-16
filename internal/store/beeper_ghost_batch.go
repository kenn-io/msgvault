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
	ownsLink  bool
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
		 ELSE '' END, COALESCE(l.identity_match_candidate_id,0)=e.candidate_id AS owns_link
		FROM beeper_ghost_link_edges e JOIN identity_match_candidates c ON c.id=e.candidate_id
		LEFT JOIN participant_links l ON l.participant_a=c.left_id AND l.participant_b=c.right_id
		WHERE e.batch_id=?
		ORDER BY owns_link, e.candidate_id DESC`, func(row scanner) (*ghostWithdrawal, error) {
		var item ghostWithdrawal
		err := row.Scan(&item.candidate, &item.edge.a, &item.edge.b, &item.reason, &item.ownsLink)
		return &item, err
	}, batch)
}

// Load only components touched by this batch. After withdrawal both
// endpoints are seeds so a split cannot hide either side.
// Several assertions can support one physical link, so each edge keeps all of them.
func (s *Store) ghostRemainingComponents(ctx context.Context, tx *loggedTx, withdraw map[linkEdge][]int64, dryRun bool) (map[int64]int64, error) {
	seeds := map[int64]bool{}
	for edge := range withdraw {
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
	err := visitAcceptedParticipantMatchesTx(ctx, tx, before, func(id int64, edge linkEdge, _ bool) {
		if !slices.Contains(withdraw[edge], id) {
			edges = append(edges, edge)
		}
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
	var linkChanged bool
	for _, item := range items {
		if item.reason != "" {
			continue
		}
		withdraw[item.edge] = append(withdraw[item.edge], item.candidate)
		linkChanged = linkChanged || item.ownsLink
		if !dryRun {
			if _, _, err := s.decideIdentityMatchCandidateTx(ctx, tx, item.candidate,
				IdentityMatchStateRejected, string(ProvenanceUser), new("Undid Beeper link batch"), nil); err != nil {
				return err
			}
		}
	}
	remaining, err := s.ghostRemainingComponents(ctx, tx, withdraw, dryRun)
	if err != nil {
		return err
	}
	// Count a physical link once even when a merge put several keys on it.
	// Both resulting components may contain dependent assignments.
	split := map[int64]bool{}
	for _, item := range items {
		reason := item.reason
		if reason == "redundant" {
			reason = "already_gone"
		}
		if reason == "" {
			if withdraw[item.edge][0] != item.candidate {
				continue
			}
			a, b := ghostComponent(remaining, item.edge.a), ghostComponent(remaining, item.edge.b)
			if a != b {
				split[a], split[b] = true, true
				result.Links++
				continue
			}
			reason = "other_evidence"
		}
		result.keep(reason)
	}
	if err := s.releaseGhostMembersTx(ctx, tx, result, remaining, split, dryRun); err != nil || dryRun {
		return err
	}
	// Replacing a link owner also advances the revision, even when no link
	// or membership was removed.
	if linkChanged {
		result.IdentityRevision, err = s.currentIdentityRevisionTxContext(ctx, tx)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE batch_id=?", result.BatchID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE beeper_ghost_link_batches SET undone_at=CURRENT_TIMESTAMP WHERE id=?", result.BatchID)
	return err
}

// Manual unlink preserves the endpoint's assignment. If no batch link
// remains on this side of the split, all its assignments are independent.
func retireUnlinkedGhostMembersTx(ctx context.Context, tx *loggedTx, endpoint int64, component map[int64]struct{}) error {
	ids := slices.Sorted(maps.Keys(component))
	var pending bool
	err := queryInChunksContext(ctx, tx, ids, nil, `SELECT 1 FROM participant_links l
		JOIN beeper_ghost_link_edges e ON e.candidate_id=l.identity_match_candidate_id
		WHERE l.participant_a IN (%s) LIMIT 1`, func(*loggedRows) error {
		pending = true
		return nil
	})
	if err != nil {
		return err
	}
	if pending {
		ids = []int64{endpoint}
	}
	// Retained members no longer inherit CardDAV ownership through the
	// batch. Leave independent bindings and reassigned participants alone.
	if err := execInChunksContext(ctx, tx, ids, nil, `UPDATE person_participants SET carddav_owned = FALSE
		WHERE participant_id IN (%s) AND carddav_owned = TRUE AND EXISTS (
			SELECT 1 FROM beeper_ghost_link_members m
			WHERE m.participant_id = person_participants.participant_id
			  AND m.person_id = person_participants.person_id
		)`); err != nil {
		return err
	}
	return execInChunksContext(ctx, tx, ids, nil, "DELETE FROM beeper_ghost_link_members WHERE participant_id IN (%s)")
}

// A reviewed rejection that actually splits a link keeps the assignments, as a
// manual unlink does. Batch undo decides through decideIdentityMatchCandidateTx
// directly and releases its members itself, so it never reaches this. An
// accepted match whose link was never applied splits nothing.
func (s *Store) retireRejectedGhostMembersTx(ctx context.Context, tx *loggedTx, before *IdentityMatchCandidate, state IdentityMatchState) error {
	if before.State != IdentityMatchStateAccepted || before.ApplicationPending || state != IdentityMatchStateRejected ||
		before.LeftKind != IdentityMatchParticipant || before.RightKind != IdentityMatchParticipant {
		return nil
	}
	edges, err := s.loadComponentEdgesTxContext(ctx, tx, before.LeftID, before.RightID)
	if err != nil {
		return err
	}
	left := componentOf(before.LeftID, edges)
	if _, joined := left[before.RightID]; joined {
		return nil
	}
	if err := retireUnlinkedGhostMembersTx(ctx, tx, before.LeftID, left); err != nil {
		return err
	}
	return retireUnlinkedGhostMembersTx(ctx, tx, before.RightID, componentOf(before.RightID, edges))
}

func (s *Store) releaseGhostMembersTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, remaining map[int64]int64, split map[int64]bool, dryRun bool) error {
	if len(split) == 0 {
		return nil
	}
	// Include singleton roots as well as participants still linked after undo.
	affected := maps.Clone(split)
	for id, root := range remaining {
		if split[root] {
			affected[id] = true
		}
	}
	people := cardDAVPersonSet{}
	anchored := map[int64]bool{}
	pending := map[int64]bool{}
	groups := map[int64][]int64{}
	dependents := map[int64]cardDAVParticipantBinding{}
	err := queryInChunksContext(ctx, tx, slices.Sorted(maps.Keys(affected)), []any{result.BatchID},
		`SELECT member.id,COALESCE(p.person_id,0),m.participant_id IS NOT NULL,COALESCE(p.carddav_owned,FALSE),
			EXISTS (SELECT 1 FROM participant_links l JOIN beeper_ghost_link_edges e ON e.candidate_id=l.identity_match_candidate_id
				WHERE l.participant_a=member.id AND e.batch_id<>?)
			FROM participants member
			LEFT JOIN person_participants p ON p.participant_id=member.id
			LEFT JOIN beeper_ghost_link_members m ON m.participant_id=p.participant_id AND m.person_id=p.person_id
			WHERE member.id IN (%s) ORDER BY member.id`, func(rows *loggedRows) error {
			var binding cardDAVParticipantBinding
			var live bool
			if err := rows.Scan(&binding.participantID, &binding.personID, &binding.dependent, &binding.owned, &live); err != nil {
				return err
			}
			id, person := binding.participantID, binding.personID
			root := ghostComponent(remaining, id)
			pending[root] = pending[root] || live
			// Even an unassigned peer can supply the group's exact card match.
			groups[root] = append(groups[root], id)
			if person == 0 {
				return nil
			}
			people[person] = struct{}{}
			anchored[root] = anchored[root] || (!binding.dependent && !binding.owned)
			if binding.dependent {
				dependents[id] = binding
			}
			return nil
		})
	if err != nil {
		return err
	}
	// Only groups with existing assignments and no manual anchor need review.
	released := map[int64][]int64{}
	for root, group := range groups {
		if hasAnchor, assigned := anchored[root]; !assigned || hasAnchor {
			continue
		}
		for _, id := range group {
			released[id] = group
		}
	}
	plan, err := s.planCardDAVParticipantBindingsTx(ctx, tx, false, false, released)
	if err != nil {
		return err
	}
	// A card may have moved to the other side of the split. Only CardDAV
	// can withdraw an existing automatic binding outside the batch ledger.
	removed := map[int64]bool{}
	for _, binding := range plan.remove {
		removed[binding.participantID] = true
		if _, tracked := dependents[binding.participantID]; !tracked {
			dependents[binding.participantID] = binding
		}
	}
	// Undo may change ownership of an existing binding, never move it to
	// another person or run a general reconciliation.
	supported := map[int64]bool{}
	for _, binding := range plan.add {
		if dependents[binding.participantID].personID == binding.personID {
			supported[binding.participantID] = true
		}
	}
	for id, binding := range dependents {
		// Unreadable evidence can retain an owned binding without a new claim.
		if binding.owned {
			supported[id] = !removed[id]
		}
		if released[id] != nil && !supported[id] {
			result.Memberships++
		}
	}
	if dryRun {
		return nil
	}
	changed := cardDAVPersonSet{}
	for _, id := range slices.Sorted(maps.Keys(dependents)) {
		binding := dependents[id]
		root := ghostComponent(remaining, id)
		// An anchor or exact card may support just one peer after a later split.
		if binding.dependent && !pending[root] && (anchored[root] || supported[id]) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_members WHERE participant_id=?", id); err != nil {
				return err
			}
		}
		if anchored[root] {
			continue
		}
		if supported[id] {
			if !binding.owned {
				if _, err := tx.ExecContext(ctx, "UPDATE person_participants SET carddav_owned=TRUE WHERE participant_id=? AND person_id=?", id, binding.personID); err != nil {
					return err
				}
			}
		} else {
			if _, err := tx.ExecContext(ctx, "DELETE FROM person_participants WHERE participant_id=? AND person_id=?", id, binding.personID); err != nil {
				return err
			}
			changed[binding.personID] = struct{}{}
		}
		if !binding.dependent {
			continue
		}
		// The batch extended the active merge lineage when it bound this
		// previously unbound participant. Preserve completed splits.
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_participants
			WHERE participant_id=? AND split_id IS NULL AND merge_id IN (
				SELECT id FROM person_merges WHERE current_person_id=?
			)`, id, binding.personID); err != nil {
			return err
		}
	}
	if err := s.finishParticipantBindingChangesTx(ctx, tx, changed); err != nil {
		return err
	}
	// A split changes identity scope even if promotion or a retained card
	// preserved every membership. Binding changes already invalidated enrichment.
	scope := slices.Sorted(maps.Keys(people))
	for person := range changed {
		delete(people, person)
	}
	return s.finishParticipantUnlinkTx(ctx, tx, scope, slices.Sorted(maps.Keys(people)))
}
