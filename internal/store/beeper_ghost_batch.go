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
			if participant.PersonID != 0 {
				bound[participant.ParticipantID] = 0
			}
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
		// Record the edge first: a batch link claims its own members below,
		// and never inherits a claim from an earlier link.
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
		if person == 0 {
			continue
		}
		if err := recordGhostMembersTx(ctx, tx, candidate.ID, person, members, bound); err != nil {
			return err
		}
	}
	return nil
}

// A link or importer merge owns only the assignments it added. A zero
// candidate in bound denotes an assignment independent of this operation.
func recordGhostMembersTx(ctx context.Context, tx *loggedTx, candidate, person int64, members []int64, bound map[int64]int64) error {
	for _, id := range members {
		if _, exists := bound[id]; exists {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_members(candidate_id,person_id,participant_id) VALUES(?,?,?)`,
			candidate, person, id); err != nil {
			return err
		}
		bound[id] = candidate
	}
	return nil
}

// ghostMemberClaimsTx maps each bound member to the batch candidate that
// claims its binding. A zero candidate denotes an independent assignment.
func ghostMemberClaimsTx(ctx context.Context, tx *loggedTx, members []int64) (map[int64]int64, error) {
	marks, args := sortedIDPlaceholders(members)
	type binding struct{ id, candidate int64 }
	existing, err := readContactLookupRows(ctx, tx, `SELECT p.participant_id, COALESCE(m.candidate_id,0)
		FROM person_participants p LEFT JOIN beeper_ghost_link_members m
		ON m.participant_id=p.participant_id AND m.person_id=p.person_id
		WHERE p.participant_id IN (`+marks+`)`, func(row scanner) (*binding, error) {
		var b binding
		return &b, row.Scan(&b.id, &b.candidate)
	}, args...)
	if err != nil {
		return nil, err
	}
	claims := make(map[int64]int64, len(existing))
	for _, b := range existing {
		claims[b.id] = b.candidate
	}
	return claims, nil
}

// bindLinkMembersTx binds the members of a new link. When an automatic match
// owns it, a member it newly binds inherits the claim of the first endpoint
// that was already bound, so undoing that batch releases it too. An
// independently assigned endpoint passes on no claim, and neither does a
// confirmed link. A link owned by a batch records its own claims instead.
func (s *Store) bindLinkMembersTx(ctx context.Context, tx *loggedTx, personID int64, members []int64, owned, confirmed bool, owner int64, ends ...int64) (bool, error) {
	if confirmed {
		return s.bindPersonParticipantsOwnedTx(ctx, tx, personID, members, owned)
	}
	claims, err := ghostMemberClaimsTx(ctx, tx, members)
	if err != nil {
		return false, err
	}
	changed, err := s.bindPersonParticipantsOwnedTx(ctx, tx, personID, members, owned)
	if err != nil || !changed {
		return changed, err
	}
	var claim int64
	for _, end := range ends {
		if candidate, bound := claims[end]; bound {
			claim = candidate
			break
		}
	}
	if claim == 0 {
		return true, nil
	}
	var batch bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM beeper_ghost_link_edges WHERE candidate_id=?)`, owner).Scan(&batch); err != nil || batch {
		return true, err
	}
	return true, recordGhostMembersTx(ctx, tx, claim, personID, members, claims)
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
		if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_members WHERE candidate_id=?", winner); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE candidate_id=?", winner)
		return err
	}
	args = append([]any{winner}, args...)
	if _, err := tx.ExecContext(ctx, `INSERT INTO beeper_ghost_link_edges(candidate_id,batch_id)
		SELECT ?,batch_id FROM beeper_ghost_link_edges WHERE candidate_id IN (`+marks+`)
		ON CONFLICT (candidate_id,batch_id) DO NOTHING`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE beeper_ghost_link_members SET candidate_id=?
		WHERE candidate_id IN (`+marks+`)`, args...)
	return err
}

type ghostWithdrawal struct {
	candidate int64
	edge      linkEdge
	reason    string
}

// A spanning-tree rebuild can omit a redundant system assertion without
// rejecting it. Withdraw that assertion too, but don't count a missing edge.
// A link owned by an assertion this batch alone supports leaves no independent
// evidence behind its other assertions. Order that owner last, so rejecting the
// others never hands the link to a replacement.
func ghostWithdrawals(ctx context.Context, tx *loggedTx, batch int64) ([]ghostWithdrawal, error) {
	return readContactLookupRows(ctx, tx, `SELECT e.candidate_id,c.left_id,c.right_id,
		CASE WHEN EXISTS (SELECT 1 FROM beeper_ghost_link_edges other
			WHERE other.candidate_id=e.candidate_id AND other.batch_id<>e.batch_id) THEN 'other_evidence'
		 WHEN l.participant_a IS NULL AND c.state='accepted' AND c.decided_by='system' THEN 'redundant'
		 WHEN l.participant_a IS NULL THEN 'already_gone'
		 WHEN l.identity_match_candidate_id IS NULL OR c.decided_by='user' THEN 'confirmed'
		 WHEN c.state<>'accepted' OR (l.identity_match_candidate_id<>e.candidate_id AND (
			NOT EXISTS (SELECT 1 FROM beeper_ghost_link_edges own
				WHERE own.candidate_id=l.identity_match_candidate_id AND own.batch_id=e.batch_id)
			OR EXISTS (SELECT 1 FROM beeper_ghost_link_edges own
				WHERE own.candidate_id=l.identity_match_candidate_id AND own.batch_id<>e.batch_id)))
			THEN 'other_evidence'
		 ELSE '' END
		FROM beeper_ghost_link_edges e JOIN identity_match_candidates c ON c.id=e.candidate_id
		LEFT JOIN participant_links l ON l.participant_a=c.left_id AND l.participant_b=c.right_id
		WHERE e.batch_id=?
		ORDER BY CASE WHEN l.identity_match_candidate_id=e.candidate_id THEN 1 ELSE 0 END, e.candidate_id DESC`, func(row scanner) (*ghostWithdrawal, error) {
		var item ghostWithdrawal
		err := row.Scan(&item.candidate, &item.edge.a, &item.edge.b, &item.reason)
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

// ghostCountUndo tallies one outcome per physical link, even when several
// withdrawn assertions supported it, and returns the withdrawn assertions
// whose link no longer connects its endpoints.
func ghostCountUndo(result *BeeperGhostLinkResult, items []ghostWithdrawal, withdraw map[linkEdge][]int64, remaining map[int64]int64) map[int64]linkEdge {
	release := map[int64]linkEdge{}
	for _, item := range items {
		reason := item.reason
		if reason == "redundant" {
			reason = "already_gone"
		}
		duplicate := reason == "" && withdraw[item.edge][0] != item.candidate
		if slices.Contains(withdraw[item.edge], item.candidate) {
			if ghostComponent(remaining, item.edge.a) != ghostComponent(remaining, item.edge.b) {
				release[item.candidate] = item.edge
			} else if reason == "" {
				reason = "other_evidence"
			}
		}
		switch {
		case duplicate:
		case reason != "":
			result.Kept++
			result.skip("", reason)
		default:
			result.Links++
		}
	}
	return release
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
		linkChanged = true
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
	release := ghostCountUndo(result, items, withdraw, remaining)
	if err := s.releaseGhostMembersTx(ctx, tx, result, remaining, release, dryRun); err != nil || dryRun {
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
	// Membership claims are shared by all batches supporting the candidate.
	if _, err := tx.ExecContext(ctx, `DELETE FROM beeper_ghost_link_members WHERE candidate_id IN (
		SELECT e.candidate_id FROM beeper_ghost_link_edges e WHERE e.batch_id=?
		AND NOT EXISTS (SELECT 1 FROM beeper_ghost_link_edges other
			WHERE other.candidate_id=e.candidate_id AND other.batch_id<>e.batch_id))`, result.BatchID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_edges WHERE batch_id=?", result.BatchID); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE beeper_ghost_link_batches SET undone_at=CURRENT_TIMESTAMP WHERE id=?", result.BatchID)
	return err
}

func (s *Store) releaseGhostMembersTx(ctx context.Context, tx *loggedTx, result *BeeperGhostLinkResult, remaining map[int64]int64, release map[int64]linkEdge, dryRun bool) error {
	if len(release) == 0 {
		return nil
	}
	affected := map[int64]bool{}
	// A prior transfer can put a member more than one edge away from
	// its new owner. Track which roots this withdrawal just separated.
	var splits []linkEdge
	for _, e := range release {
		affected[e.a], affected[e.b] = true, true
		splits = append(splits, linkEdge{ghostComponent(remaining, e.a), ghostComponent(remaining, e.b)})
	}
	before := clustersFromEdges(splits)
	for id := range remaining {
		affected[id] = true
	}
	// A component can contain independent bindings, bindings from this
	// withdrawal, and bindings belonging to another live batch. Transfer
	// ownership in the last case so the final undo can release the whole
	// component. An independent binding always takes precedence.
	people := cardDAVPersonSet{}
	remove := map[int64]int64{}
	keep := map[int64]bool{}
	successor := map[int64]int64{}
	for chunk := range slices.Chunk(slices.Sorted(maps.Keys(affected)), 500) {
		marks, args := sortedIDPlaceholders(chunk)
		rows, err := tx.QueryContext(ctx, `SELECT p.participant_id,p.person_id,
			COALESCE(m.candidate_id,0), COALESCE(l.participant_a,0)
			FROM person_participants p
			LEFT JOIN beeper_ghost_link_members m ON m.participant_id=p.participant_id AND m.person_id=p.person_id
			LEFT JOIN identity_match_candidates c ON c.id=m.candidate_id AND c.state='accepted' AND c.decided_by='system'
				AND EXISTS (SELECT 1 FROM beeper_ghost_link_edges e WHERE e.candidate_id=c.id AND e.batch_id<>?)
			LEFT JOIN participant_links l ON l.participant_a=c.left_id AND l.participant_b=c.right_id
				AND l.identity_match_candidate_id=c.id
			WHERE p.participant_id IN (`+marks+`) ORDER BY p.participant_id`, append([]any{result.BatchID}, args...)...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id, person, candidate, anchor int64
			if err := rows.Scan(&id, &person, &candidate, &anchor); err != nil {
				_ = rows.Close()
				return err
			}
			root := ghostComponent(remaining, id)
			if before[root] == 0 {
				continue
			}
			people[person] = struct{}{}
			edge, owned := release[candidate]
			switch {
			case owned && (root == ghostComponent(remaining, edge.a) || root == ghostComponent(remaining, edge.b)):
				remove[id] = person
			case anchor != 0 && ghostComponent(remaining, anchor) == root:
				successor[root] = candidate
			case anchor != 0 && before[root] == before[ghostComponent(remaining, anchor)]:
				// The current split detached a previously transferred member.
				remove[id] = person
			default:
				keep[root] = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	groups := map[int64][]int64{}
	for _, id := range slices.Sorted(maps.Keys(remove)) {
		root := ghostComponent(remaining, id)
		if keep[root] {
			continue
		}
		if next := successor[root]; next != 0 {
			if !dryRun {
				if _, err := tx.ExecContext(ctx, `UPDATE beeper_ghost_link_members SET candidate_id=? WHERE participant_id=?`, next, id); err != nil {
					return err
				}
			}
			continue
		}
		groups[root] = append(groups[root], id)
	}
	released := map[int64][]int64{}
	for _, group := range groups {
		for _, id := range group {
			released[id] = group
		}
	}
	plan, err := s.planCardDAVParticipantBindingsTx(ctx, tx, false, false, released)
	if err != nil {
		return err
	}
	// Undo may change ownership of an existing binding, never move it to
	// another person or run a general reconciliation.
	supported := map[int64]bool{}
	for _, binding := range plan.add {
		if remove[binding.participantID] == binding.personID {
			supported[binding.participantID] = true
		}
	}
	result.Memberships += len(released) - len(supported)
	if dryRun {
		return nil
	}
	changed := cardDAVPersonSet{}
	for _, id := range slices.Sorted(maps.Keys(released)) {
		if supported[id] {
			// A detached member can still have a claim from another batch.
			if _, err := tx.ExecContext(ctx, "DELETE FROM beeper_ghost_link_members WHERE participant_id=?", id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE person_participants SET carddav_owned=TRUE WHERE participant_id=? AND person_id=?", id, remove[id]); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, "DELETE FROM person_participants WHERE participant_id=? AND person_id=?", id, remove[id]); err != nil {
				return err
			}
			changed[remove[id]] = struct{}{}
		}
		// The batch extended the active merge lineage when it bound this
		// previously unbound participant. Preserve completed splits.
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_participants
			WHERE participant_id=? AND split_id IS NULL AND merge_id IN (
				SELECT id FROM person_merges WHERE current_person_id=?
			)`, id, remove[id]); err != nil {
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
