package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
)

// CardDAVParticipantBindingOptions selects a snapshot preview or an ownership-only undo.
type CardDAVParticipantBindingOptions struct {
	DryRun bool `json:"dry_run"`
	Undo   bool `json:"undo"`
}

// CardDAVParticipantBindingConflict exposes only archive handles, never addresses.
type CardDAVParticipantBindingConflict struct {
	ParticipantID int64   `json:"participant_id"`
	PersonIDs     []int64 `json:"person_ids"`
	Reason        string  `json:"reason" enum:"shared_address,existing_person"`
}

// CardDAVParticipantBindingResult reports changes and conflicts for a captured state.
type CardDAVParticipantBindingResult struct {
	CardsScanned        int                                 `json:"cards_scanned"`
	ParticipantsBound   int                                 `json:"participants_bound"`
	ParticipantsUnbound int                                 `json:"participants_unbound"`
	Conflicts           int                                 `json:"conflicts"`
	ConflictDetails     []CardDAVParticipantBindingConflict `json:"conflict_details"`
}

type cardDAVParticipantBinding struct {
	personID, participantID int64
	owned, dependent        bool
}
type cardDAVParticipantBindingPlan struct {
	result      CardDAVParticipantBindingResult
	add, remove []cardDAVParticipantBinding
}

// ReconcileCardDAVParticipantBindingsContext uses retained CardDAV evidence;
// it never contacts a provider. Preview is write-free and describes its read
// snapshot. Apply always recomputes under the identity mutation lock.
func (s *Store) ReconcileCardDAVParticipantBindingsContext(ctx context.Context, options CardDAVParticipantBindingOptions) (*CardDAVParticipantBindingResult, error) {
	var result *CardDAVParticipantBindingResult
	run := s.withTxContext
	if options.DryRun {
		run = s.withReadSnapshotContext
	}
	err := run(ctx, func(tx *loggedTx) error {
		if !options.DryRun {
			if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
				return err
			}
		}
		plan, err := s.planCardDAVParticipantBindingsTx(ctx, tx, options.Undo, false, nil)
		if err != nil {
			return err
		}
		if !options.DryRun {
			if err := s.applyCardDAVParticipantBindingsTx(ctx, tx, plan); err != nil {
				return err
			}
		}
		result = &plan.result
		return nil
	})
	return result, err
}

// Callers hold the identity mutation lock, before any person/resource locks.
func (s *Store) reconcileCardDAVParticipantBindingsTx(ctx context.Context, tx *loggedTx, cleanupOnly bool) error {
	plan, err := s.planCardDAVParticipantBindingsTx(ctx, tx, false, cleanupOnly, nil)
	if err != nil {
		return err
	}
	return s.applyCardDAVParticipantBindingsTx(ctx, tx, plan)
}

func (s *Store) cleanupCardDAVParticipantBindingsTx(ctx context.Context, tx *loggedTx) error {
	var owned bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM person_participants WHERE carddav_owned = TRUE)`).Scan(&owned); err != nil {
		return err
	}
	if !owned {
		return nil
	}
	return s.reconcileCardDAVParticipantBindingsTx(ctx, tx, true)
}

// For a batch withdrawal, released maps each departing member to its group
// after the split. Plan only what CardDAV would bind if those assignments
// were absent, without changing the graph or applying unrelated matches.
func (s *Store) planCardDAVParticipantBindingsTx(ctx context.Context, tx *loggedTx, undo, cleanupOnly bool, released map[int64][]int64) (*cardDAVParticipantBindingPlan, error) {
	plan := &cardDAVParticipantBindingPlan{result: CardDAVParticipantBindingResult{ConflictDetails: []CardDAVParticipantBindingConflict{}}}
	bindings := map[int64]cardDAVParticipantBinding{}
	var wantedAddresses map[cardDAVParticipantAddress]bool
	if released != nil {
		var err error
		if wantedAddresses, err = s.cardDAVReleasedAddressesTx(ctx, tx, released, bindings); err != nil || wantedAddresses == nil {
			return plan, err
		}
	} else {
		if err := loadCardDAVBindingsTx(ctx, tx, bindings); err != nil {
			return nil, err
		}
		if undo {
			for _, id := range slices.Sorted(maps.Keys(bindings)) {
				if bindings[id].owned {
					plan.remove = append(plan.remove, bindings[id])
				}
			}
			plan.result.ParticipantsUnbound = len(plan.remove)
			return plan, nil
		}
	}
	claims, conflicted, common, uncertain, scanned, err := s.cardDAVParticipantClaimsTx(ctx, tx, wantedAddresses)
	if err != nil {
		return nil, err
	}
	plan.result.CardsScanned = scanned
	// An owned binding can still be retained without any claim.
	if released != nil && len(claims) == 0 && len(bindings) == 0 {
		return plan, nil
	}
	matched, disputed, retained, shadowed, participantKinds, err := s.cardDAVParticipantMatchesTx(ctx, tx, claims, conflicted, common, wantedAddresses)
	if err != nil {
		return nil, err
	}
	seeds := cardDAVPersonSet{}
	for id := range matched {
		if released == nil || released[id] != nil {
			seeds[id] = struct{}{}
		}
	}
	for id, binding := range bindings {
		if binding.owned {
			seeds[id] = struct{}{}
		}
	}
	component := func(id int64) ([]int64, error) {
		if members := released[id]; members != nil {
			return members, nil
		}
		edges, err := s.loadComponentEdgesTxContext(ctx, tx, id, id)
		if err != nil {
			return nil, err
		}
		return sortedComponentMembers(id, edges), nil
	}
	visited := cardDAVPersonSet{}
	for _, seed := range slices.Sorted(maps.Keys(seeds)) {
		if _, ok := visited[seed]; ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		members, err := component(seed)
		if err != nil {
			return nil, err
		}
		wanted := cardDAVPersonSet{}
		uncertainOwners := cardDAVPersonSet{}
		hasSupportedClaim := false
		for _, id := range members {
			visited[id] = struct{}{}
			for personID := range matched[id] {
				hasSupportedClaim = true
				wanted[personID] = struct{}{}
			}
			// An unreadable address may still support an existing automatic member.
			if binding, ok := bindings[id]; ok && binding.owned {
				if _, kept := retained[id][binding.personID]; kept {
					hasSupportedClaim = true
					wanted[binding.personID] = struct{}{}
				}
				kinds := uncertain[binding.personID]
				if kinds[""] || kinds[ContactAddressEmail] && participantKinds[id][ContactAddressEmail] || kinds[ContactAddressPhone] && participantKinds[id][ContactAddressPhone] {
					wanted[binding.personID] = struct{}{}
					uncertainOwners[binding.personID] = struct{}{}
				}
			}
		}
		// Disputed evidence cannot add a binding, but it can block an existing
		// supported claim anywhere in the linked participant component.
		if hasSupportedClaim {
			for _, id := range members {
				for personID := range disputed[id] {
					wanted[personID] = struct{}{}
				}
			}
		}
		localOwners := cardDAVManualOwners(bindings, members)
		owners := maps.Clone(localOwners)
		for _, id := range members {
			for _, holder := range shadowed[id] {
				peers, err := component(holder)
				if err != nil {
					return nil, err
				}
				if released != nil {
					if err := loadCardDAVHolderOwnersTx(ctx, tx, bindings, peers, released); err != nil {
						return nil, err
					}
				}
				for owner := range cardDAVManualOwners(bindings, peers) {
					owners[owner] = struct{}{}
				}
			}
		}
		var personID int64
		var reason string
		if len(wanted) > 1 {
			reason = "shared_address"
		} else {
			for id := range wanted {
				personID = id
				for owner := range owners {
					if owner != personID {
						reason = "existing_person"
					}
				}
			}
		}
		if reason != "" {
			people := cardDAVPersonSet{}
			for id := range wanted {
				people[id] = struct{}{}
			}
			for id := range owners {
				people[id] = struct{}{}
			}
			plan.result.ConflictDetails = append(plan.result.ConflictDetails, CardDAVParticipantBindingConflict{members[0], slices.Sorted(maps.Keys(people)), reason})
		}
		first := len(plan.add)
		for _, id := range members {
			binding, exists := bindings[id]
			_, incomplete := uncertainOwners[binding.personID]
			if _, manuallyOwned := localOwners[binding.personID]; exists && binding.owned && !manuallyOwned && !incomplete && (reason != "" || personID == 0 || binding.personID != personID) {
				plan.remove = append(plan.remove, binding)
			}
			// A withdrawal also lists a retained binding, which keeps it.
			if (!exists || binding.owned && (released != nil || binding.personID != personID)) && personID != 0 && reason == "" && !cleanupOnly {
				plan.add = append(plan.add, cardDAVParticipantBinding{personID: personID, participantID: id, owned: true})
			}
		}
		// A card arriving after an unassigned batch can bind the whole
		// component. Only peers without their own match depend on the link.
		if released == nil && len(members) > 1 && len(plan.add) > first {
			ownership, err := automaticBindingOwnershipTx(ctx, tx, personID, members)
			if err != nil {
				return nil, err
			}
			for i := first; i < len(plan.add); i++ {
				_, exact := matched[plan.add[i].participantID][personID]
				plan.add[i].dependent = ownership.dependent && !exact
			}
		}
	}
	plan.result.ParticipantsBound, plan.result.ParticipantsUnbound = len(plan.add), len(plan.remove)
	plan.result.Conflicts = len(plan.result.ConflictDetails)
	return plan, nil
}

func loadCardDAVBindingsTx(ctx context.Context, tx *loggedTx, bindings map[int64]cardDAVParticipantBinding) error {
	rows, err := tx.QueryContext(ctx, `SELECT person_id, participant_id, carddav_owned FROM person_participants ORDER BY participant_id`)
	if err != nil {
		return fmt.Errorf("read CardDAV membership ownership: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var binding cardDAVParticipantBinding
		if err := rows.Scan(&binding.personID, &binding.participantID, &binding.owned); err != nil {
			return err
		}
		bindings[binding.participantID] = binding
	}
	return rows.Err()
}

// cardDAVReleasedAddressesTx returns the addresses CardDAV could still match
// for a withdrawal, or nil when it can neither bind nor retain anything. Owned
// bindings of the released members join bindings, as in a general
// reconciliation: an unreadable or disputed card retains them without a claim.
func (s *Store) cardDAVReleasedAddressesTx(ctx context.Context, tx *loggedTx, released map[int64][]int64, bindings map[int64]cardDAVParticipantBinding) (map[cardDAVParticipantAddress]bool, error) {
	if len(released) == 0 {
		return nil, nil
	}
	ids := slices.Sorted(maps.Keys(released))
	err := queryInChunksContext(ctx, tx, ids, nil, `SELECT person_id, participant_id FROM person_participants
		WHERE carddav_owned = TRUE AND participant_id IN (%s)`, func(rows *loggedRows) error {
		binding := cardDAVParticipantBinding{owned: true}
		if err := rows.Scan(&binding.personID, &binding.participantID); err != nil {
			return err
		}
		bindings[binding.participantID] = binding
		return nil
	})
	if err != nil {
		return nil, err
	}
	// Most ghosts have no address. A possible match still needs Full
	// evidence and all competing cards and holders of the address.
	wanted := map[cardDAVParticipantAddress]bool{}
	err = s.visitCardDAVParticipantAddressesTx(ctx, tx, false, ids, func(_ int64, key cardDAVParticipantAddress) {
		wanted[key] = true
	})
	if err != nil || len(wanted) == 0 && len(bindings) == 0 {
		return nil, err
	}
	return wanted, nil
}

// During withdrawal only a competing address holder's component can
// supply a manual owner. Exclude memberships under review in the preview
// as well as on apply, when the physical links have already been split.
func loadCardDAVHolderOwnersTx(ctx context.Context, tx *loggedTx, bindings map[int64]cardDAVParticipantBinding, peers []int64, released map[int64][]int64) error {
	return queryInChunksContext(ctx, tx, peers, nil, `SELECT participant_id, person_id FROM person_participants
		WHERE NOT carddav_owned AND participant_id IN (%s)`, func(rows *loggedRows) error {
		var binding cardDAVParticipantBinding
		if err := rows.Scan(&binding.participantID, &binding.personID); err != nil {
			return err
		}
		if released[binding.participantID] == nil {
			bindings[binding.participantID] = binding
		}
		return nil
	})
}

// cardDAVManualOwners collects the people manually holding component members.
func cardDAVManualOwners(bindings map[int64]cardDAVParticipantBinding, members []int64) cardDAVPersonSet {
	owners := cardDAVPersonSet{}
	for _, id := range members {
		if binding, ok := bindings[id]; ok && !binding.owned {
			owners[binding.personID] = struct{}{}
		}
	}
	return owners
}

func (s *Store) applyCardDAVParticipantBindingsTx(ctx context.Context, tx *loggedTx, plan *cardDAVParticipantBindingPlan) error {
	changed := cardDAVPersonSet{}
	for _, binding := range plan.remove {
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_participants WHERE person_id = ? AND participant_id = ? AND carddav_owned = TRUE`, binding.personID, binding.participantID); err != nil {
			return fmt.Errorf("release CardDAV participant binding: %w", err)
		}
		changed[binding.personID] = struct{}{}
	}
	for _, binding := range plan.add {
		ownership := bindingOwnership{cardDAV: true, dependent: binding.dependent}
		if _, err := s.bindPersonParticipantsOwnedTx(ctx, tx, binding.personID, []int64{binding.participantID}, ownership); err != nil {
			return err
		}
		changed[binding.personID] = struct{}{}
	}
	return s.finishParticipantBindingChangesTx(ctx, tx, changed)
}

func (s *Store) finishParticipantBindingChangesTx(ctx context.Context, tx *loggedTx, changed cardDAVPersonSet) error {
	if len(changed) == 0 {
		return nil
	}
	for _, personID := range slices.Sorted(maps.Keys(changed)) {
		if err := s.advanceCardDAVAutomaticBindingBaselineTx(ctx, tx, personID); err != nil {
			return err
		}

		if err := s.markContactStateDirtyTx(ctx, tx, personID); err != nil {
			return err
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
			return err
		}
		if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID); err != nil {
			return err
		}
	}
	if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
		return err
	}
	return s.coalescePersonSweepPeopleTx(ctx, tx, slices.Sorted(maps.Keys(changed)))
}

// Confirmation is a provenance-only change: membership and its revisions stay
// unchanged. A later card edit cannot remove an explicitly confirmed binding.
func confirmCardDAVParticipantBindingsTx(ctx context.Context, tx *loggedTx, personID int64, members []int64) error {
	placeholders, args := sortedIDPlaceholders(members)
	if placeholders == "" {
		return nil
	}
	args = append([]any{personID}, args...)
	if _, err := tx.ExecContext(ctx, `DELETE FROM beeper_ghost_link_members
		WHERE person_id = ? AND participant_id IN (`+placeholders+`)`, args...); err != nil {
		return err
	}
	return clearCardDAVBindingOwnershipTx(ctx, tx, placeholders, args)
}

func clearCardDAVBindingOwnershipTx(ctx context.Context, tx *loggedTx, placeholders string, args []any) error {
	_, err := tx.ExecContext(ctx, `UPDATE person_participants SET carddav_owned = FALSE
  WHERE person_id = ? AND carddav_owned = TRUE AND participant_id IN (`+placeholders+`)`, args...)
	return err
}

// Carry only baselines proven current before automatic identity bookkeeping;
// never hide an earlier user edit behind a newer automatic person revision.
func (s *Store) advanceCardDAVAutomaticBindingBaselineTx(ctx context.Context, tx *loggedTx, personID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET person_revision_at_bind = person_revision_at_bind + 1
   WHERE person_id = ? AND person_revision_at_bind = (SELECT revision FROM persons WHERE id = ?)`, personID, personID); err != nil {
		return fmt.Errorf("advance automatic CardDAV binding baseline: %w", err)
	}
	return nil
}
