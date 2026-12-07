package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personfacts"
)

const (
	personSplitAliasRetargeted = "retired_uid_alias_retargeted"
	personSplitAliasUnchanged  = "retired_uid_alias_unchanged"
)

type personSplitLineage struct {
	participantID int64
	originSide    personMergeOriginSide
	splitID       sql.NullInt64
	personID      sql.NullInt64
}

type personSplitLineageSelection struct {
	exact            bool
	restoresAbsorbed bool
}

type personSplitAncestorRestoration struct {
	merge          *PersonMerge
	snapshot       personMergeSnapshot
	absorbedRoot   personMergeSnapshotPerson
	participantIDs []int64
	selection      personSplitLineageSelection
}

type personSplitJournalRow struct {
	tableName     string
	originalRowID sql.NullInt64
	originalKey   string
	currentRowID  sql.NullInt64
	currentKey    sql.NullString
	provenance    personMergeProvenanceKind
	originSide    personMergeOriginSide
	participantID sql.NullInt64
	action        string
	snapshotPath  string
	postMergeJSON sql.NullString
}

// SplitPersonMergeContext restores a merged profile into a fresh person.
// Selected absorbed-origin participant lineages move with it; an empty
// selection reverses a merge whose absorbed profile had no participants.
// Aggregate profile rows are restored when the selection completes their
// owning merge; a partial split otherwise moves only participant-exact
// evidence and reports the rows left behind.
func (s *Store) SplitPersonMergeContext(
	ctx context.Context, request PersonSplitRequest,
) (*PersonSplitResult, error) {
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	request.Actor = strings.TrimSpace(request.Actor)
	if err := request.validate(); err != nil {
		return nil, err
	}
	request.ParticipantIDs = request.canonicalParticipantIDs()
	return retryBusyWrite(ctx, s, "split person merge", func() (*PersonSplitResult, error) {
		return s.splitPersonMergeOnce(ctx, request)
	})
}

func (s *Store) splitPersonMergeOnce(
	ctx context.Context, request PersonSplitRequest,
) (*PersonSplitResult, error) {
	requestHash, err := personSplitRequestHash(request)
	if err != nil {
		return nil, err
	}
	var result *PersonSplitResult
	err = s.withTxContext(ctx, func(tx *loggedTx) error {
		if s.personOperationBeforeIdentityLockHook != nil {
			s.personOperationBeforeIdentityLockHook()
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		replayed, found, err := s.personSplitByIdempotencyKeyTx(
			ctx, tx, request.IdempotencyKey, requestHash,
		)
		if err != nil {
			return err
		}
		if found {
			result = replayed
			return nil
		}

		var sourceRevision int64
		var sourceUID string
		err = tx.QueryRowContext(ctx, `SELECT revision, vcard_uid FROM persons WHERE id = ?`+
			s.dialect.SelectForUpdate(), request.SourcePersonID).Scan(&sourceRevision, &sourceUID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("lock split source person: %w", err)
		}
		if sourceRevision != request.ExpectedSourceRevision {
			return ErrPersonSplitRevision
		}

		inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, request.SourcePersonID)
		if err != nil {
			return err
		}
		merge, snapshot, err := s.loadPersonSplitMergeTx(ctx, tx, request.MergeID)
		if err != nil {
			return err
		}
		if merge.CurrentPersonID == nil {
			var splitExists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM person_splits WHERE merge_id = ?
			)`, request.MergeID).Scan(&splitExists); err != nil {
				return fmt.Errorf("inspect completed person split: %w", err)
			}
			if splitExists {
				return ErrPersonMergeAlreadySplit
			}
			return ErrPersonSplitOwnership
		}
		if *merge.CurrentPersonID != request.SourcePersonID {
			return ErrPersonSplitOwnership
		}
		lineage, err := s.loadPersonSplitLineageTx(ctx, tx, request.MergeID)
		if err != nil {
			return err
		}
		selection, err := validatePersonSplitLineage(
			lineage, request.SourcePersonID, request.ParticipantIDs,
		)
		if err != nil {
			return err
		}
		if selection.restoresAbsorbed {
			reviewed, err := personSplitHasPostMergeAcceptedCandidateTx(
				ctx, tx, request.MergeID, snapshot,
			)
			if err != nil {
				return err
			}
			if reviewed {
				return ErrPersonSplitReviewed
			}
		}
		ancestorRestorations, transferredMergeIDs, err :=
			s.loadPersonSplitAncestorRestorationsTx(ctx, tx, request)
		if err != nil {
			return err
		}

		absorbedRoot, err := absorbedPersonMergeSnapshotRoot(snapshot)
		if err != nil {
			return err
		}
		newUID, err := newVCardUID()
		if err != nil {
			return err
		}
		var displayName, displayNameSourceNameID any
		var displayNameOwnerID *int64
		if selection.restoresAbsorbed && absorbedRoot.DisplayName != nil {
			displayName = *absorbedRoot.DisplayName
			displayNameOwnerID = absorbedRoot.DisplayNameSourceNameID
			if displayNameOwnerID != nil {
				displayNameSourceNameID = *displayNameOwnerID
			}
		}
		displayOwnerRows := snapshot.Rows
		displayOwnerPerson := absorbedRoot.ID
		if !selection.restoresAbsorbed {
			displayOwnerRows = nil
		}
		var newPersonID int64
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO persons (vcard_uid, display_name, display_name_source_name_id)
			VALUES (?, ?, ?) RETURNING id`,
			newUID, displayName, displayNameSourceNameID,
		).Scan(&newPersonID); err != nil {
			return fmt.Errorf("create split person: %w", err)
		}
		var splitID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO person_splits (
			merge_id, idempotency_key, request_hash, source_person_id, new_person_id,
			new_person_uid, source_revision_before, source_revision_after, actor,
			is_exact_reversal
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			request.MergeID, request.IdempotencyKey, requestHash,
			request.SourcePersonID, newPersonID, newUID,
			sourceRevision, sourceRevision+1, request.Actor, false,
		).Scan(&splitID); err != nil {
			if s.dialect.IsConflictError(err) {
				return ErrPersonSplitIdempotency
			}
			return fmt.Errorf("insert person split: %w", err)
		}

		if len(request.ParticipantIDs) > 0 {
			if err := s.deletePersonSplitCrossingLinksTx(ctx, tx, request.ParticipantIDs); err != nil {
				return err
			}
			args := []any{newPersonID, request.SourcePersonID}
			args = append(args, personMergeSnapshotIDArgs(request.ParticipantIDs)...)
			bindingResult, err := tx.ExecContext(ctx, `UPDATE person_participants
				SET person_id = ?, carddav_owned = FALSE WHERE person_id = ? AND participant_id IN (`+
				personMergeSnapshotPlaceholders(len(request.ParticipantIDs))+`)`, args...)
			if err != nil {
				return fmt.Errorf("move split participant bindings: %w", err)
			}
			if moved, err := bindingResult.RowsAffected(); err != nil {
				return fmt.Errorf("count split participant bindings: %w", err)
			} else if moved != int64(len(request.ParticipantIDs)) {
				return fmt.Errorf("%w: participant binding changed during split", ErrPersonSplitParticipants)
			}
		}

		unrestored := []PersonMergeRowRef{}
		ambiguous, err := s.restorePersonSplitRowsTx(
			ctx, tx, request.MergeID, splitID, request.SourcePersonID,
			newPersonID, snapshot.Persons[0].ID, absorbedRoot.ID, sourceUID, newUID,
			request.ParticipantIDs, selection, snapshot, &unrestored,
		)
		if err != nil {
			return err
		}
		if displayNameOwnerID != nil {
			ownerCurrent, err := s.personSplitDisplayNameOwnerCurrentTx(
				ctx, tx, newPersonID, *displayNameOwnerID,
			)
			if err != nil {
				return err
			}
			if !ownerCurrent {
				if err := s.clearPersonSplitDisplayNameOwnerTx(
					ctx, tx, newPersonID, *displayNameOwnerID,
				); err != nil {
					return err
				}
				displayName, displayNameOwnerID = nil, nil
			}
		}
		for _, ancestor := range ancestorRestorations {
			ancestorAmbiguous, err := s.restorePersonSplitRowsTx(
				ctx, tx, ancestor.merge.ID, splitID, request.SourcePersonID,
				newPersonID, ancestor.snapshot.Persons[0].ID, ancestor.absorbedRoot.ID,
				sourceUID, newUID, ancestor.participantIDs, ancestor.selection, ancestor.snapshot,
				&unrestored,
			)
			if err != nil {
				return err
			}
			ambiguous = append(ambiguous, ancestorAmbiguous...)
			if displayNameOwnerID != nil {
				ownerCurrent, err := s.personSplitDisplayNameOwnerCurrentTx(
					ctx, tx, newPersonID, *displayNameOwnerID,
				)
				if err != nil {
					return err
				}
				if !ownerCurrent {
					if err := s.clearPersonSplitDisplayNameOwnerTx(
						ctx, tx, newPersonID, *displayNameOwnerID,
					); err != nil {
						return err
					}
					displayName, displayNameOwnerID = nil, nil
				}
			}
			if ancestor.absorbedRoot.DisplayName != nil {
				if displayName == nil {
					candidateOwnerID := ancestor.absorbedRoot.DisplayNameSourceNameID
					ownerCurrent := true
					if candidateOwnerID != nil {
						ownerCurrent, err = s.personSplitDisplayNameOwnerCurrentTx(
							ctx, tx, newPersonID, *candidateOwnerID,
						)
						if err != nil {
							return err
						}
					}
					if ownerCurrent {
						displayName = *ancestor.absorbedRoot.DisplayName
						displayNameSourceNameID = nil
						displayNameOwnerID = candidateOwnerID
						if displayNameOwnerID != nil {
							displayNameSourceNameID = *displayNameOwnerID
						}
						if _, err := tx.ExecContext(ctx, `UPDATE persons SET
							display_name = ?, display_name_source_name_id = ? WHERE id = ?`,
							displayName, displayNameSourceNameID, newPersonID); err != nil {
							return fmt.Errorf("restore ancestor split display name: %w", err)
						}
						displayOwnerRows = ancestor.snapshot.Rows
						displayOwnerPerson = ancestor.absorbedRoot.ID
					}
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE person_merge_review_candidates SET
				state = 'rejected', reviewed_by = ?, reviewed_at = `+s.dialect.Now()+`
				WHERE merge_id = ? AND state = 'pending'`, request.Actor, ancestor.merge.ID); err != nil {
				return fmt.Errorf("finalize ancestor-split review candidates: %w", err)
			}
			aliasResult, err := tx.ExecContext(ctx, `UPDATE person_uid_aliases
				SET surviving_person_id = ? WHERE retired_uid = ? AND surviving_person_id = ?`,
				newPersonID, ancestor.merge.AbsorbedVCardUID, request.SourcePersonID)
			if err != nil {
				return fmt.Errorf("retarget ancestor split retired UID alias: %w", err)
			}
			if changed, err := aliasResult.RowsAffected(); err != nil {
				return fmt.Errorf("count ancestor split retired UID alias: %w", err)
			} else if changed != 1 {
				return fmt.Errorf("%w: ancestor absorbed UID alias is not owned by source",
					ErrPersonSplitParticipants)
			}
		}
		if err := s.restorePersonInstructionLinksTx(ctx, tx, request.MergeID, snapshot); err != nil {
			return err
		}
		for _, ancestor := range ancestorRestorations {
			if err := s.restorePersonInstructionLinksTx(ctx, tx, ancestor.merge.ID, ancestor.snapshot); err != nil {
				return err
			}
		}
		if selection.exact && len(unrestored) == 0 {
			orderAt := personFactPortableTime(time.Now().UTC())
			if err := s.restorePersonInstructionDecisionOrdersAfterSplitTx(
				ctx, tx, request.MergeID, request.SourcePersonID, newPersonID, orderAt,
			); err != nil {
				return err
			}
			for _, ancestor := range ancestorRestorations {
				if !ancestor.selection.exact {
					continue
				}
				if err := s.restorePersonInstructionDecisionOrdersAfterSplitTx(
					ctx, tx, ancestor.merge.ID, request.SourcePersonID, newPersonID, orderAt,
				); err != nil {
					return err
				}
			}
		}
		if err := s.markSplitPersonInstructionsTx(ctx, tx, newPersonID); err != nil {
			return err
		}
		if err := s.reconcilePersonSplitInstructionConflictsTx(
			ctx, tx, request.SourcePersonID, newPersonID,
		); err != nil {
			return err
		}
		var ownershipQuery strings.Builder
		ownershipQuery.WriteString(`UPDATE carddav_resources SET owns_display_name = FALSE WHERE person_id = ?`)
		ownershipArgs := []any{newPersonID}
		for _, row := range displayOwnerRows {
			if row.TableName != "carddav_resources" || personSplitSnapshotRowInteger(row, "person_id") != displayOwnerPerson {
				continue
			}
			owner := personSplitSnapshotColumnsByName(row.Columns)["owns_display_name"]
			if owner.Boolean != nil && *owner.Boolean {
				ownershipQuery.WriteString(" AND id <> ?")
				ownershipArgs = append(ownershipArgs, row.RowID)
			}
		}
		if _, err := tx.ExecContext(ctx, ownershipQuery.String(), ownershipArgs...); err != nil {
			return fmt.Errorf("retain split scalar source ownership: %w", err)
		}
		if selection.restoresAbsorbed {
			if _, err := tx.ExecContext(ctx, `UPDATE person_merge_review_candidates SET
				state = 'rejected', reviewed_by = ?, reviewed_at = `+s.dialect.Now()+`
				WHERE merge_id = ? AND state = 'pending'`, request.Actor, request.MergeID); err != nil {
				return fmt.Errorf("finalize exact-split review candidates: %w", err)
			}
		}
		if err := s.reconcilePersonSplitCounterpartProjectionsTx(
			ctx, tx, splitID, request.SourcePersonID, newPersonID,
		); err != nil {
			return err
		}
		aliasDisposition := personSplitAliasUnchanged
		if selection.restoresAbsorbed {
			aliasResult, err := tx.ExecContext(ctx, `UPDATE person_uid_aliases
				SET surviving_person_id = ? WHERE retired_uid = ? AND surviving_person_id = ?`,
				newPersonID, merge.AbsorbedVCardUID, request.SourcePersonID)
			if err != nil {
				return fmt.Errorf("retarget split retired UID alias: %w", err)
			}
			if changed, err := aliasResult.RowsAffected(); err != nil {
				return fmt.Errorf("count split retired UID alias: %w", err)
			} else if changed != 1 {
				return fmt.Errorf("%w: absorbed UID alias is not owned by source", ErrPersonSplitParticipants)
			}
			aliasDisposition = personSplitAliasRetargeted
		}
		for _, mergeID := range transferredMergeIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE person_merges
				SET current_person_id = ? WHERE id = ? AND current_person_id = ?`,
				newPersonID, mergeID, request.SourcePersonID); err != nil {
				return fmt.Errorf("transfer nested merge lineage: %w", err)
			}
		}

		if len(request.ParticipantIDs) == 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE person_merges SET current_person_id = NULL
				WHERE id = ? AND current_person_id = ?`, request.MergeID, request.SourcePersonID); err != nil {
				return fmt.Errorf("close root-only merge lineage: %w", err)
			}
		} else {
			lineageArgs := []any{splitID, request.SourcePersonID}
			lineageArgs = append(lineageArgs, personMergeSnapshotIDArgs(request.ParticipantIDs)...)
			if _, err := tx.ExecContext(ctx, `UPDATE person_merge_participants SET split_id = ?
				WHERE split_id IS NULL AND merge_id IN (
					SELECT id FROM person_merges WHERE current_person_id = ?
				) AND participant_id IN (`+
				personMergeSnapshotPlaceholders(len(request.ParticipantIDs))+`)`, lineageArgs...); err != nil {
				return fmt.Errorf("mark split participant lineage: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `UPDATE person_merges
				SET current_person_id = NULL
				WHERE current_person_id = ? AND NOT EXISTS (
					SELECT 1 FROM person_merge_participants lineage
					WHERE lineage.merge_id = person_merges.id
					  AND lineage.origin_side = 'absorbed'
					  AND lineage.split_id IS NULL
				)`, request.SourcePersonID); err != nil {
				return fmt.Errorf("close fully split merge lineage: %w", err)
			}
		}
		identityRevision, err := s.bumpIdentityRevisionContext(ctx, tx)
		if err != nil {
			return err
		}
		accountRevision, err := readAccountIdentityRevision(boundQuerier{ctx: ctx, q: tx})
		if err != nil {
			return err
		}
		if err := s.recomputePersonSplitActivityTx(
			ctx, tx, request.SourcePersonID, newPersonID, ContactRevisions{
				IdentityRevision: identityRevision, AccountIdentityRevision: accountRevision,
			},
		); err != nil {
			return err
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, request.SourcePersonID, newPersonID); err != nil {
			return err
		}
		if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(
			ctx, tx, request.SourcePersonID, newPersonID,
		); err != nil {
			return err
		}
		inferenceBefore[newPersonID] = personInferenceExportProjection{}
		if err := s.invalidateInferenceExportChangesTx(ctx, tx, inferenceBefore); err != nil {
			return err
		}
		exactReversal := selection.exact && len(unrestored) == 0
		if _, err := tx.ExecContext(ctx, `UPDATE person_splits
			SET is_exact_reversal = ? WHERE id = ?`, exactReversal, splitID); err != nil {
			return fmt.Errorf("record exact person split outcome: %w", err)
		}

		split, err := s.getPersonSplitTx(ctx, tx, splitID)
		if err != nil {
			return err
		}
		source, err := s.getPersonTx(ctx, tx, request.SourcePersonID)
		if err != nil {
			return err
		}
		created, err := s.getPersonTx(ctx, tx, newPersonID)
		if err != nil {
			return err
		}
		result = &PersonSplitResult{
			Split: *split, SourcePerson: *source, NewPerson: *created,
			ExactReversal: exactReversal, UIDAliasDisposition: aliasDisposition,
			AmbiguousRows: ambiguous, UnrestoredRows: unrestored,
			IdentityRevision: identityRevision,
		}
		resultJSON, err := json.Marshal(result, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("encode person split idempotency result: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_splits
			SET result_json = ?, identity_revision = ? WHERE id = ?`,
			string(resultJSON), identityRevision, splitID); err != nil {
			return fmt.Errorf("store person split idempotency result: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func personSplitHasPostMergeAcceptedCandidateTx(
	ctx context.Context, tx *loggedTx, mergeID int64, snapshot personMergeSnapshot,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT candidate.merge_id, journal.snapshot_path
		FROM person_merge_review_candidates candidate
		LEFT JOIN person_merge_rows journal
		  ON journal.merge_id = ?
		 AND journal.table_name = 'person_merge_review_candidates'
		 AND journal.origin_side = 'absorbed'
		 AND journal.original_row_id = candidate.id
		WHERE candidate.state = 'accepted'
		  AND (candidate.merge_id = ? OR journal.snapshot_path IS NOT NULL)
		ORDER BY candidate.id`, mergeID, mergeID)
	if err != nil {
		return false, fmt.Errorf("inspect exact-split review candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	snapshotByPath := make(map[string]personMergeSnapshotRow, len(snapshot.Rows))
	for index, row := range snapshot.Rows {
		snapshotByPath["rows/"+strconv.Itoa(index)] = row
	}
	for rows.Next() {
		var candidateMergeID int64
		var snapshotPath sql.NullString
		if err := rows.Scan(&candidateMergeID, &snapshotPath); err != nil {
			return false, fmt.Errorf("scan exact-split review candidate: %w", err)
		}
		if candidateMergeID == mergeID {
			return true, nil
		}
		snapshotRow, ok := snapshotByPath[snapshotPath.String]
		if !ok {
			return false, fmt.Errorf("%w: missing candidate snapshot path %q",
				ErrPersonMergeSnapshotCorrupt, snapshotPath.String)
		}
		if personSplitSnapshotRowText(snapshotRow, "state") != "accepted" {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate exact-split review candidates: %w", err)
	}
	return false, nil
}

func personSplitRequestHash(request PersonSplitRequest) (string, error) {
	canonical, err := json.Marshal(struct {
		SourcePersonID         int64   `json:"source_person_id"`
		MergeID                int64   `json:"merge_id"`
		ParticipantIDs         []int64 `json:"participant_ids"`
		ExpectedSourceRevision int64   `json:"expected_source_revision"`
		Actor                  string  `json:"actor"`
	}{request.SourcePersonID, request.MergeID, request.ParticipantIDs,
		request.ExpectedSourceRevision, request.Actor}, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode person split request: %w", err)
	}
	digest := sha256.Sum256(canonical)
	return hex.EncodeToString(digest[:]), nil
}

func (s *Store) loadPersonSplitMergeTx(
	ctx context.Context, tx *loggedTx, mergeID int64,
) (*PersonMerge, personMergeSnapshot, error) {
	merge, err := s.getPersonMergeTx(ctx, tx, mergeID)
	if err != nil {
		return nil, personMergeSnapshot{}, err
	}
	var blob []byte
	var hash string
	if err := tx.QueryRowContext(ctx, `SELECT snapshot_blob, snapshot_sha256
		FROM person_merges WHERE id = ?`+s.dialect.SelectForUpdate(), mergeID).Scan(&blob, &hash); err != nil {
		return nil, personMergeSnapshot{}, fmt.Errorf("load person merge snapshot: %w", err)
	}
	snapshot, err := decodePersonMergeSnapshot(blob, hash)
	if err != nil {
		return nil, personMergeSnapshot{}, err
	}
	return merge, snapshot, nil
}

func (s *Store) loadPersonSplitLineageTx(
	ctx context.Context, tx *loggedTx, mergeID int64,
) ([]personSplitLineage, error) {
	locked, err := tx.QueryContext(ctx, `SELECT participant_id
		FROM person_merge_participants WHERE merge_id = ? ORDER BY participant_id`+
		s.dialect.SelectForUpdate(), mergeID)
	if err != nil {
		return nil, fmt.Errorf("lock person split lineage: %w", err)
	}
	for locked.Next() {
		var participantID int64
		if err := locked.Scan(&participantID); err != nil {
			_ = locked.Close()
			return nil, fmt.Errorf("scan locked person split lineage: %w", err)
		}
	}
	if err := locked.Err(); err != nil {
		_ = locked.Close()
		return nil, fmt.Errorf("iterate locked person split lineage: %w", err)
	}
	if err := locked.Close(); err != nil {
		return nil, fmt.Errorf("close locked person split lineage: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT lineage.participant_id, lineage.origin_side,
		lineage.split_id, binding.person_id
		FROM person_merge_participants lineage
		LEFT JOIN person_participants binding ON binding.participant_id = lineage.participant_id
		WHERE lineage.merge_id = ? ORDER BY lineage.participant_id`, mergeID)
	if err != nil {
		return nil, fmt.Errorf("load person split lineage: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []personSplitLineage
	for rows.Next() {
		var item personSplitLineage
		if err := rows.Scan(&item.participantID, &item.originSide, &item.splitID, &item.personID); err != nil {
			return nil, fmt.Errorf("scan person split lineage: %w", err)
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person split lineage: %w", err)
	}
	return result, nil
}

func (s *Store) loadPersonSplitAncestorRestorationsTx(
	ctx context.Context, tx *loggedTx, request PersonSplitRequest,
) ([]personSplitAncestorRestoration, []int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM person_merges
		WHERE current_person_id = ? AND id < ? ORDER BY id`,
		request.SourcePersonID, request.MergeID)
	if err != nil {
		return nil, nil, fmt.Errorf("load earlier active person merges: %w", err)
	}
	mergeIDs := []int64{}
	for rows.Next() {
		var mergeID int64
		if err := rows.Scan(&mergeID); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("scan earlier active person merge: %w", err)
		}
		mergeIDs = append(mergeIDs, mergeID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("iterate earlier active person merges: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close earlier active person merges: %w", err)
	}

	selected := make(map[int64]struct{}, len(request.ParticipantIDs))
	for _, participantID := range request.ParticipantIDs {
		selected[participantID] = struct{}{}
	}
	restorations := []personSplitAncestorRestoration{}
	transfers := []int64{}
	for _, mergeID := range mergeIDs {
		lineage, err := s.loadPersonSplitLineageTx(ctx, tx, mergeID)
		if err != nil {
			return nil, nil, err
		}
		sourceBindings := 0
		selectedBindings := 0
		absorbedSelected := []int64{}
		survivorSelected := false
		for _, item := range lineage {
			if !item.personID.Valid || item.personID.Int64 != request.SourcePersonID {
				continue
			}
			sourceBindings++
			if _, ok := selected[item.participantID]; !ok {
				continue
			}
			selectedBindings++
			if item.originSide == personMergeOriginAbsorbed && !item.splitID.Valid {
				absorbedSelected = append(absorbedSelected, item.participantID)
			}
			survivorSelected = survivorSelected || item.originSide == personMergeOriginSurvivor
		}
		if selectedBindings == 0 {
			continue
		}
		if selectedBindings == sourceBindings {
			transfers = append(transfers, mergeID)
			continue
		}
		if survivorSelected {
			return nil, nil, ErrPersonSplitParticipants
		}
		if len(absorbedSelected) == 0 {
			continue
		}
		selection, err := validatePersonSplitLineage(
			lineage, request.SourcePersonID, absorbedSelected,
		)
		if err != nil {
			return nil, nil, err
		}
		if !selection.restoresAbsorbed {
			return nil, nil, ErrPersonSplitParticipants
		}
		merge, snapshot, err := s.loadPersonSplitMergeTx(ctx, tx, mergeID)
		if err != nil {
			return nil, nil, err
		}
		reviewed, err := personSplitHasPostMergeAcceptedCandidateTx(
			ctx, tx, mergeID, snapshot,
		)
		if err != nil {
			return nil, nil, err
		}
		if reviewed {
			return nil, nil, ErrPersonSplitReviewed
		}
		absorbedRoot, err := absorbedPersonMergeSnapshotRoot(snapshot)
		if err != nil {
			return nil, nil, err
		}
		restorations = append(restorations, personSplitAncestorRestoration{
			merge: merge, snapshot: snapshot, absorbedRoot: absorbedRoot,
			participantIDs: absorbedSelected, selection: selection,
		})
	}
	return restorations, transfers, nil
}

func validatePersonSplitLineage(
	lineage []personSplitLineage, sourceID int64, selected []int64,
) (personSplitLineageSelection, error) {
	wanted := make(map[int64]struct{}, len(selected))
	for _, id := range selected {
		wanted[id] = struct{}{}
	}
	absorbedUnsplit := 0
	absorbedTotal := 0
	matched := 0
	alreadySplit := false
	survivorLineageIntact := true
	for _, item := range lineage {
		if item.originSide == personMergeOriginSurvivor &&
			(!item.personID.Valid || item.personID.Int64 != sourceID) {
			survivorLineageIntact = false
		}
		if item.originSide == personMergeOriginAbsorbed {
			absorbedTotal++
			if !item.splitID.Valid {
				absorbedUnsplit++
			}
		}
		if _, ok := wanted[item.participantID]; !ok {
			continue
		}
		matched++
		if item.originSide != personMergeOriginAbsorbed ||
			(!item.splitID.Valid && (!item.personID.Valid || item.personID.Int64 != sourceID)) {
			return personSplitLineageSelection{}, ErrPersonSplitParticipants
		}
		alreadySplit = alreadySplit || item.splitID.Valid
	}
	if matched != len(selected) {
		return personSplitLineageSelection{}, ErrPersonSplitParticipants
	}
	if alreadySplit {
		return personSplitLineageSelection{}, ErrPersonMergeAlreadySplit
	}
	if len(selected) == 0 && absorbedTotal != 0 {
		return personSplitLineageSelection{}, ErrPersonSplitParticipants
	}
	restoresAbsorbed := len(selected) == absorbedUnsplit && absorbedUnsplit == absorbedTotal
	return personSplitLineageSelection{
		exact:            survivorLineageIntact && restoresAbsorbed,
		restoresAbsorbed: restoresAbsorbed,
	}, nil
}

func absorbedPersonMergeSnapshotRoot(
	snapshot personMergeSnapshot,
) (personMergeSnapshotPerson, error) {
	if len(snapshot.Persons) != 2 {
		return personMergeSnapshotPerson{}, fmt.Errorf("%w: merge snapshot roots", ErrPersonMergeSnapshotCorrupt)
	}
	return snapshot.Persons[1], nil
}

func (s *Store) deletePersonSplitCrossingLinksTx(
	ctx context.Context, tx *loggedTx, selected []int64,
) error {
	if len(selected) == 0 {
		return nil
	}
	if err := s.rejectAcceptedIdentityMatchesAcrossPersonSplitTx(ctx, tx, selected); err != nil {
		return err
	}
	args := append(personMergeSnapshotIDArgs(selected), personMergeSnapshotIDArgs(selected)...)
	placeholders := personMergeSnapshotPlaceholders(len(selected))
	if _, err := tx.ExecContext(ctx, `DELETE FROM participant_links
		WHERE (participant_a IN (`+placeholders+`) AND participant_b NOT IN (`+placeholders+`))
		   OR (participant_b IN (`+placeholders+`) AND participant_a NOT IN (`+placeholders+`))`,
		append(args, args...)...); err != nil {
		return fmt.Errorf("cut split identity links: %w", err)
	}
	return nil
}

func (s *Store) restorePersonSplitRowsTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID, splitID, sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
	selected []int64,
	selection personSplitLineageSelection,
	snapshot personMergeSnapshot,
	unrestored *[]PersonMergeRowRef,
) ([]PersonMergeRowRef, error) {
	journal, err := loadPersonSplitJournalTx(ctx, tx, mergeID)
	if err != nil {
		return nil, err
	}
	selectedSet := make(map[int64]struct{}, len(selected))
	for _, participantID := range selected {
		selectedSet[participantID] = struct{}{}
	}
	rowsByPath := make(map[string]personMergeSnapshotRow, len(snapshot.Rows))
	for index, row := range snapshot.Rows {
		rowsByPath["rows/"+strconv.Itoa(index)] = row
	}

	move := make([]personSplitJournalRow, 0, len(journal))
	ambiguous := make([]PersonMergeRowRef, 0)
	for _, row := range journal {
		eligible := selection.exact ||
			(selection.restoresAbsorbed && row.originSide == personMergeOriginAbsorbed)
		if !eligible && row.provenance == personMergeProvenanceParticipantExact &&
			row.participantID.Valid {
			_, eligible = selectedSet[row.participantID.Int64]
		}
		if eligible {
			move = append(move, row)
			continue
		}
		if row.originSide == personMergeOriginAbsorbed {
			ambiguous = append(ambiguous, personSplitJournalRef(row))
		}
	}
	unsupportedCandidates, err := s.personSplitUnsupportedGeneratedCandidatesTx(
		ctx, tx, move, rowsByPath,
	)
	if err != nil {
		return nil, err
	}
	unsupportedEvidence, err := s.personSplitUnsupportedGeneratedEvidenceTx(
		ctx, tx, move, rowsByPath, unsupportedCandidates,
	)
	if err != nil {
		return nil, err
	}

	// Recreate deleted and removed deduplicated rows first. Proposals and suspended
	// instructions must precede deduplicated instructions so collision handling can
	// preserve post-merge owner edits. Existing dependent rows are reversed later.
	slices.SortStableFunc(move, func(left, right personSplitJournalRow) int {
		priority := personSplitRestorePriority(left.tableName) -
			personSplitRestorePriority(right.tableName)
		if priority != 0 {
			return priority
		}
		if left.tableName == personInstructionsTableName &&
			right.tableName == personInstructionsTableName {
			leftProposal := personSplitSnapshotRowText(rowsByPath[left.snapshotPath], "status") ==
				string(personfacts.InstructionStatusProposed)
			rightProposal := personSplitSnapshotRowText(rowsByPath[right.snapshotPath], "status") ==
				string(personfacts.InstructionStatusProposed)
			if leftProposal != rightProposal {
				if leftProposal {
					return -1
				}
				return 1
			}
			leftSuspended := personSplitSnapshotRowText(rowsByPath[left.snapshotPath], "status") ==
				string(personfacts.InstructionStatusSuspended)
			rightSuspended := personSplitSnapshotRowText(rowsByPath[right.snapshotPath], "status") ==
				string(personfacts.InstructionStatusSuspended)
			if leftSuspended != rightSuspended {
				if leftSuspended {
					return -1
				}
				return 1
			}
		}
		if left.tableName != "person_fact_pin_events" ||
			right.tableName != "person_fact_pin_events" ||
			!left.originalRowID.Valid || !right.originalRowID.Valid {
			return 0
		}
		if left.originalRowID.Int64 < right.originalRowID.Int64 {
			return -1
		}
		if left.originalRowID.Int64 > right.originalRowID.Int64 {
			return 1
		}
		return 0
	})
	for _, row := range move {
		if row.provenance == personMergeProvenanceDerived || row.action == "recomputed" {
			if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
				return nil, err
			}
			continue
		}
		if row.action != "deleted_snapshot" &&
			(row.action != personMergeActionDeduplicated || personSplitJournalRowWasRetained(row)) {
			continue
		}
		snapshotRow, ok := rowsByPath[row.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				ErrPersonMergeSnapshotCorrupt, row.snapshotPath)
		}
		if personSplitSnapshotHasUnsupportedCandidate(
			snapshotRow, unsupportedCandidates, unsupportedEvidence,
		) {
			appendPersonSplitUnrestoredRow(unrestored, selection, row)
			if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
				ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
				survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, false,
			); err != nil {
				return nil, err
			}
			if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
				return nil, err
			}
			continue
		}
		var instructionLifecycleChanged bool
		if row.action == personMergeActionDeduplicated {
			var restore bool
			snapshotRow, restore, instructionLifecycleChanged, err = s.preparePersonSplitDeduplicatedRowTx(
				ctx, tx, row, snapshotRow,
			)
			if err != nil {
				return nil, err
			}
			if !restore {
				appendPersonSplitUnrestoredRow(unrestored, selection, row)
				// Deleting or reassigning the surviving merged row is post-merge
				// user state. Do not recreate a duplicate under stale ownership.
				if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
					ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
					survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, false,
				); err != nil {
					return nil, err
				}
				if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
					return nil, err
				}
				continue
			}
		}
		dependenciesPresent, err := s.personSplitSnapshotDependenciesPresentTx(
			ctx, tx, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return nil, err
		}
		recordTargetPresent, err := s.personSplitSnapshotRecordTargetPresentTx(
			ctx, tx, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return nil, err
		}
		dependenciesPresent = dependenciesPresent && recordTargetPresent
		if !dependenciesPresent {
			appendPersonSplitUnrestoredRow(unrestored, selection, row)
			// Dependency removal after the merge is user state. Preserve the
			// deleted row instead of turning an exact split into an FK failure.
			if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
				ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
				survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, false,
			); err != nil {
				return nil, err
			}
			if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
				return nil, err
			}
			continue
		}
		reusesCanonicalInstruction, err := s.personSplitHasCanonicalSurvivorInstructionTx(
			ctx, tx, row, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return nil, err
		}
		if reusesCanonicalInstruction {
			// A later nested merge may already have left this survivor's
			// instruction on the current source person. Keep that canonical row
			// instead of recreating the snapshot under the same live key.
			if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
				return nil, err
			}
			continue
		}
		if row.tableName == personInstructionsTableName && instructionLifecycleChanged &&
			personSplitInstructionHasLiveStatus(personSplitSnapshotColumnsByName(snapshotRow.Columns)) {
			if err := s.supersedeRestoredPersonSplitCollisionTx(
				ctx, tx, mergeID, splitID, newPersonID,
				personSplitSnapshotRowText(snapshotRow, "instruction_key"), snapshotRow.RowID,
				time.Now().UTC(),
			); err != nil {
				return nil, err
			}
		}
		if err := s.insertPersonSplitSnapshotRowTx(
			ctx, tx, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
		); err != nil {
			return nil, err
		}
		if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
			ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, false,
		); err != nil {
			return nil, err
		}
		if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
			return nil, err
		}
	}
	for _, row := range move {
		if row.provenance == personMergeProvenanceDerived || row.action == "recomputed" ||
			row.action == "deleted_snapshot" ||
			(row.action == personMergeActionDeduplicated && !personSplitJournalRowWasRetained(row)) {
			continue
		}
		snapshotRow, ok := rowsByPath[row.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				ErrPersonMergeSnapshotCorrupt, row.snapshotPath)
		}
		if personSplitSnapshotHasUnsupportedCandidate(
			snapshotRow, unsupportedCandidates, unsupportedEvidence,
		) {
			appendPersonSplitUnrestoredRow(unrestored, selection, row)
			if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
				ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
				survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, false,
			); err != nil {
				return nil, err
			}
			if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
				return nil, err
			}
			continue
		}
		replaced, err := s.personSplitPresenceRowReplacedTx(ctx, tx, row)
		if err != nil {
			return nil, err
		}
		if replaced {
			if err := s.insertPersonSplitSnapshotRowTx(
				ctx, tx, snapshotRow, sourceID, newPersonID,
				survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
			); err != nil {
				return nil, err
			}
			if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
				ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
				survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, true,
			); err != nil {
				return nil, err
			}
			if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
				return nil, err
			}
			continue
		}
		if err := s.restoreExistingPersonSplitRowTx(
			ctx, tx, mergeID, splitID, row, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
		); err != nil {
			return nil, err
		}
		if err := s.rebasePriorPersonMergeRowsAfterSplitTx(
			ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID, false,
		); err != nil {
			return nil, err
		}
		if err := markPersonSplitJournalRowTx(ctx, tx, mergeID, splitID, row); err != nil {
			return nil, err
		}
	}
	return ambiguous, nil
}

func (s *Store) personSplitDisplayNameOwnerCurrentTx(
	ctx context.Context, tx *loggedTx, personID, nameID int64,
) (bool, error) {
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_names
		WHERE person_id = ? AND id = ? AND name_kind = ?
		  AND active_until IS NULL AND superseded_at IS NULL
	)`, personID, nameID, PersonNameFormatted).Scan(&current)
	if err != nil {
		return false, fmt.Errorf("check split display-name owner %d for person %d: %w", nameID, personID, err)
	}
	return current, nil
}

func (s *Store) clearPersonSplitDisplayNameOwnerTx(
	ctx context.Context, tx *loggedTx, personID, nameID int64,
) error {
	if _, err := tx.ExecContext(ctx, `UPDATE persons
		SET display_name = NULL, display_name_source_name_id = NULL
		WHERE id = ? AND display_name_source_name_id = ?`, personID, nameID); err != nil {
		return fmt.Errorf("clear retired split display-name owner %d for person %d: %w", nameID, personID, err)
	}
	return nil
}

func (s *Store) personSplitHasCanonicalSurvivorInstructionTx(
	ctx context.Context,
	tx *loggedTx,
	journal personSplitJournalRow,
	snapshot personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (bool, error) {
	if journal.tableName != personInstructionsTableName ||
		journal.originSide != personMergeOriginSurvivor {
		return false, nil
	}
	historicalPersonID, present := personMergeSnapshotIntegerColumn(
		snapshot, personMergePersonIDColumn,
	)
	if !present {
		return false, fmt.Errorf("%w: missing split instruction person", ErrPersonMergeSnapshotCorrupt)
	}
	targetPersonID, resolved, err := s.personSplitResolvePersonReferenceTx(
		ctx, tx, historicalPersonID, sourceID, newPersonID,
		survivorSnapshotID, absorbedSnapshotID,
	)
	if err != nil {
		return false, err
	}
	if !resolved || targetPersonID != sourceID {
		return false, nil
	}
	instructionKey := personSplitSnapshotRowText(snapshot, "instruction_key")
	if instructionKey == "" {
		return false, fmt.Errorf("%w: missing split instruction key", ErrPersonMergeSnapshotCorrupt)
	}
	var existing int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM person_instructions
		WHERE person_id = ? AND instruction_key = ? AND id <> ?
		  AND status IN ('proposed', 'active', 'suspended')
		ORDER BY id LIMIT 1`,
		targetPersonID, instructionKey, snapshot.RowID,
	).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("find canonical split instruction: %w", err)
	}
	return existing > 0, nil
}

func appendPersonSplitUnrestoredRow(
	rows *[]PersonMergeRowRef, selection personSplitLineageSelection, row personSplitJournalRow,
) {
	if !selection.exact &&
		(!selection.restoresAbsorbed || row.originSide != personMergeOriginAbsorbed) {
		return
	}
	var originalID *int64
	if row.originalRowID.Valid {
		id := row.originalRowID.Int64
		originalID = &id
	}
	*rows = append(*rows, PersonMergeRowRef{
		TableName: row.tableName, OriginalRowID: originalID,
		OriginalKey: row.originalKey, Action: row.action,
	})
}

func (s *Store) personSplitUnsupportedGeneratedCandidatesTx(
	ctx context.Context,
	tx *loggedTx,
	journal []personSplitJournalRow,
	rowsByPath map[string]personMergeSnapshotRow,
) (map[int64]struct{}, error) {
	candidates := make(map[int64]personMergeSnapshotRow)
	supportSources := make(map[int64][]int64)
	for _, item := range journal {
		row, ok := rowsByPath[item.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				ErrPersonMergeSnapshotCorrupt, item.snapshotPath)
		}
		switch row.TableName {
		case identityMatchCandidatesTableName:
			candidates[row.RowID] = row
		case identityMatchCandidateSourcesTableName:
			candidateID := personSplitSnapshotRowInteger(row, "candidate_id")
			sourceID := personSplitSnapshotRowInteger(row, sourceIDColumnName)
			if candidateID > 0 && sourceID > 0 {
				supportSources[candidateID] = append(supportSources[candidateID], sourceID)
			}
		}
	}
	unsupported := make(map[int64]struct{})
	for candidateID, candidate := range candidates {
		source := Provenance(personSplitSnapshotRowText(candidate, "source"))
		if source != ProvenanceArchiveObservation && source != ProvenanceExtraction &&
			source != ProvenanceEnrichment {
			continue
		}
		if personSplitSnapshotRowText(candidate, "decided_by") == string(ProvenanceUser) {
			continue
		}
		var supported bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM identity_match_candidate_sources support
			JOIN sources source ON source.id = support.source_id
			WHERE support.candidate_id = ?
		)`, candidateID).Scan(&supported); err != nil {
			return nil, fmt.Errorf("inspect current split candidate support: %w", err)
		}
		for _, sourceID := range supportSources[candidateID] {
			if supported {
				break
			}
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS (SELECT 1 FROM sources WHERE id = ?)`, sourceID,
			).Scan(&supported); err != nil {
				return nil, fmt.Errorf("inspect restored split candidate support: %w", err)
			}
		}
		if !supported {
			unsupported[candidateID] = struct{}{}
		}
	}
	return unsupported, nil
}

func (s *Store) personSplitUnsupportedGeneratedEvidenceTx(
	ctx context.Context,
	tx *loggedTx,
	journal []personSplitJournalRow,
	rowsByPath map[string]personMergeSnapshotRow,
	unsupportedCandidates map[int64]struct{},
) (map[int64]struct{}, error) {
	evidenceRows := make(map[int64]personMergeSnapshotRow)
	supportSources := make(map[int64][]int64)
	for _, item := range journal {
		row, ok := rowsByPath[item.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				ErrPersonMergeSnapshotCorrupt, item.snapshotPath)
		}
		switch row.TableName {
		case identityMatchEvidenceTableName:
			evidenceRows[row.RowID] = row
		case identityMatchEvidenceSourcesTableName:
			evidenceID := personSplitSnapshotRowInteger(row, "evidence_id")
			sourceID := personSplitSnapshotRowInteger(row, sourceIDColumnName)
			if evidenceID > 0 && sourceID > 0 {
				supportSources[evidenceID] = append(supportSources[evidenceID], sourceID)
			}
		}
	}
	unsupported := make(map[int64]struct{})
	for evidenceID, evidence := range evidenceRows {
		candidateID := personSplitSnapshotRowInteger(evidence, "candidate_id")
		if _, skip := unsupportedCandidates[candidateID]; skip {
			unsupported[evidenceID] = struct{}{}
			continue
		}
		source := Provenance(personSplitSnapshotRowText(evidence, "source"))
		if source != ProvenanceArchiveObservation && source != ProvenanceExtraction &&
			source != ProvenanceEnrichment {
			continue
		}
		var supported bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM identity_match_evidence_sources support
			JOIN sources source ON source.id = support.source_id
			WHERE support.evidence_id = ?
		)`, evidenceID).Scan(&supported); err != nil {
			return nil, fmt.Errorf("inspect current split evidence support: %w", err)
		}
		for _, sourceID := range supportSources[evidenceID] {
			if supported {
				break
			}
			if err := tx.QueryRowContext(ctx,
				`SELECT EXISTS (SELECT 1 FROM sources WHERE id = ?)`, sourceID,
			).Scan(&supported); err != nil {
				return nil, fmt.Errorf("inspect restored split evidence support: %w", err)
			}
		}
		if !supported {
			unsupported[evidenceID] = struct{}{}
		}
	}
	return unsupported, nil
}

func personSplitSnapshotHasUnsupportedCandidate(
	row personMergeSnapshotRow,
	unsupportedCandidates, unsupportedEvidence map[int64]struct{},
) bool {
	switch row.TableName {
	case identityMatchCandidatesTableName:
		_, skip := unsupportedCandidates[row.RowID]
		return skip
	case identityMatchCandidateSourcesTableName:
		_, skip := unsupportedCandidates[personSplitSnapshotRowInteger(row, "candidate_id")]
		return skip
	case identityMatchEvidenceTableName:
		_, candidateUnsupported := unsupportedCandidates[personSplitSnapshotRowInteger(row, "candidate_id")]
		_, evidenceUnsupported := unsupportedEvidence[row.RowID]
		return candidateUnsupported || evidenceUnsupported
	case identityMatchEvidenceSourcesTableName:
		_, skip := unsupportedEvidence[personSplitSnapshotRowInteger(row, "evidence_id")]
		return skip
	case "identity_match_candidate_redirects":
		_, skip := unsupportedCandidates[personSplitSnapshotRowInteger(row, "surviving_candidate_id")]
		return skip
	default:
		return false
	}
}

type personSplitSnapshotDependency struct {
	column, table, key string
}

var errPersonSplitReferenceMissing = errors.New("person split reference target is missing")

var personSplitSnapshotDependencies = map[string][]personSplitSnapshotDependency{
	personRelationshipsTableName: {
		{column: "relationship_type_id", table: "relationship_types", key: "id"},
	},
	identityMatchCandidateSourcesTableName: {
		{column: sourceIDColumnName, table: "sources", key: "id"},
	},
	identityMatchEvidenceSourcesTableName: {
		{column: sourceIDColumnName, table: "sources", key: "id"},
	},
}

var personSplitSnapshotColumnDependencies = map[string]map[string]personSplitSnapshotDependency{
	personInstructionsTableName: {
		"contact_point_id": {column: "contact_point_id", table: "person_contact_points", key: "id"},
		"supersedes_id":    {column: "supersedes_id", table: personInstructionsTableName, key: "id"},
	},
	"person_instruction_events": {
		"instruction_id": {column: "instruction_id", table: personInstructionsTableName, key: "id"},
	},
	personRelationshipReviewsTableName: {
		"accepted_relationship_id": {
			column: "accepted_relationship_id", table: personRelationshipsTableName, key: "id",
		},
		"matched_person_id": {
			column: "matched_person_id", table: "persons", key: "id",
		},
	},
	identityMatchCandidatesTableName: {
		"service_id": {
			column: "service_id", table: "communication_services", key: "id",
		},
	},
}

func (s *Store) personSplitSnapshotDependenciesPresentTx(
	ctx context.Context,
	tx *loggedTx,
	row personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (bool, error) {
	for _, dependency := range personSplitSnapshotDependencies[row.TableName] {
		value := personSplitSnapshotRowInteger(row, dependency.column)
		if value <= 0 {
			return false, fmt.Errorf("%w: missing %s dependency %q",
				ErrPersonMergeSnapshotCorrupt, row.TableName, dependency.column)
		}
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+
			personSplitIdentifier(dependency.table)+` WHERE `+
			personSplitIdentifier(dependency.key)+` = ?)`, value).Scan(&present); err != nil {
			return false, fmt.Errorf("inspect %s split dependency %s: %w",
				row.TableName, dependency.column, err)
		}
		if !present {
			return false, nil
		}
	}
	spec, ok := personMergeTableRegistry[row.TableName]
	if !ok {
		return false, fmt.Errorf("%w: unregistered split table %q",
			ErrPersonMergeInvalid, row.TableName)
	}
	for _, reference := range spec.PersonReferences {
		if reference.Kind == personMergeReferencePolymorphic &&
			personSplitSnapshotRowText(row, reference.KindColumn) != reference.KindValue {
			continue
		}
		historicalID := personSplitSnapshotRowInteger(row, reference.IDColumn)
		if historicalID <= 0 {
			continue
		}
		_, present, err := s.personSplitResolvePersonReferenceTx(
			ctx, tx, historicalID, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return false, err
		}
		if !present && !personSplitNullablePersonReference(row.TableName, reference.IDColumn) {
			return false, nil
		}
	}
	return true, nil
}

func (s *Store) personSplitSnapshotColumnDependencyPresentTx(
	ctx context.Context,
	tx *loggedTx,
	row personMergeSnapshotRow,
	column personMergeSnapshotColumn,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (bool, error) {
	dependencies := personSplitSnapshotColumnDependencies[row.TableName]
	dependency, ok := dependencies[column.Name]
	if !ok || column.Value.Integer == nil {
		return true, nil
	}
	if dependency.table == "persons" {
		_, present, err := s.personSplitResolvePersonReferenceTx(
			ctx, tx, *column.Value.Integer, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		return present, err
	}
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+
		personSplitIdentifier(dependency.table)+` WHERE `+
		personSplitIdentifier(dependency.key)+` = ?)`, *column.Value.Integer).Scan(&present); err != nil {
		return false, fmt.Errorf("inspect %s split column dependency %s: %w",
			row.TableName, dependency.column, err)
	}
	return present, nil
}

func (s *Store) personSplitSnapshotRecordTargetPresentTx(
	ctx context.Context,
	tx *loggedTx,
	row personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (bool, error) {
	if (row.TableName != personAttributeValuesTableName &&
		row.TableName != "organization_attribute_values") ||
		personSplitSnapshotRowText(row, "value_record_type") != "person" {
		return true, nil
	}
	targetID := personSplitSnapshotRowInteger(row, "value_record_id")
	if targetID <= 0 {
		return false, fmt.Errorf("%w: missing %s record target",
			ErrPersonMergeSnapshotCorrupt, row.TableName)
	}
	_, present, err := s.personSplitResolvePersonReferenceTx(
		ctx, tx, targetID, sourceID, newPersonID,
		survivorSnapshotID, absorbedSnapshotID,
	)
	if err != nil {
		return false, fmt.Errorf("inspect %s split record target: %w", row.TableName, err)
	}
	return present, nil
}

func personSplitNullablePersonReference(table, column string) bool {
	return (table == personRelationshipReviewsTableName && column == "matched_person_id") ||
		(table == "person_uid_aliases" && column == "surviving_person_id") ||
		(table == "person_merges" && column == "current_person_id")
}

func (s *Store) personSplitResolvePersonReferenceTx(
	ctx context.Context,
	tx *loggedTx,
	historicalID, sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (int64, bool, error) {
	switch historicalID {
	case survivorSnapshotID:
		return sourceID, true, nil
	case absorbedSnapshotID:
		return newPersonID, true, nil
	}
	var resolvedID int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM persons WHERE id = ?`, historicalID).
		Scan(&resolvedID)
	if err == nil {
		return resolvedID, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, fmt.Errorf("resolve split person reference %d: %w", historicalID, err)
	}
	err = tx.QueryRowContext(ctx, `SELECT
		COALESCE(alias.surviving_person_id, merge_record.current_person_id)
		FROM person_merges merge_record
		LEFT JOIN person_uid_aliases alias
		  ON alias.retired_uid = merge_record.absorbed_uid
		JOIN persons current_person
		  ON current_person.id = COALESCE(alias.surviving_person_id, merge_record.current_person_id)
		WHERE merge_record.absorbed_person_id = ?
		ORDER BY merge_record.id DESC LIMIT 1`, historicalID).Scan(&resolvedID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("resolve split person merge lineage %d: %w", historicalID, err)
	}
	return resolvedID, true, nil
}

func personSplitJournalRowWasRetained(row personSplitJournalRow) bool {
	if row.action != personMergeActionDeduplicated {
		return false
	}
	if row.originalRowID.Valid && row.currentRowID.Valid {
		return row.originalRowID.Int64 == row.currentRowID.Int64
	}
	return !row.originalRowID.Valid && !row.currentRowID.Valid &&
		row.currentKey.Valid && row.originalKey == row.currentKey.String
}

func (s *Store) reconcilePersonSplitCounterpartProjectionsTx(
	ctx context.Context, tx *loggedTx, splitID, sourceID, newPersonID int64,
) error {
	// A fresh person ID can reverse the stable ordering used by symmetric
	// relationship rows, so restore their canonical endpoint order first.
	if _, err := tx.ExecContext(ctx, `UPDATE person_relationships SET
		source_person_id = target_person_id,
		target_person_id = source_person_id
		WHERE id IN (
			SELECT original_row_id FROM person_merge_rows
			WHERE split_id = ? AND table_name = 'person_relationships'
			  AND original_row_id IS NOT NULL
		)
		AND source_person_id > target_person_id
		AND relationship_type_id IN (
			SELECT id FROM relationship_types WHERE is_symmetric = TRUE
		)`, splitID); err != nil {
		return fmt.Errorf("canonicalize split relationships: %w", err)
	}
	queries := []struct {
		query string
		args  []any
	}{
		{
			query: `SELECT source_person_id FROM person_relationships WHERE id IN (
				SELECT original_row_id FROM person_merge_rows
				WHERE split_id = ? AND table_name = 'person_relationships'
			) UNION SELECT target_person_id FROM person_relationships WHERE id IN (
				SELECT original_row_id FROM person_merge_rows
				WHERE split_id = ? AND table_name = 'person_relationships'
			)`,
			args: []any{splitID, splitID},
		},
		{
			query: `SELECT value.person_id FROM person_attribute_values value
				JOIN person_merge_rows journal ON journal.original_row_id = value.id
				WHERE journal.split_id = ? AND journal.table_name = 'person_attribute_values'
				  AND journal.provenance_kind = 'inbound_reference'`,
			args: []any{splitID},
		},
		{
			query: `SELECT employment.person_id
				FROM organization_attribute_values value
				JOIN person_merge_rows journal ON journal.original_row_id = value.id
				JOIN employments employment ON employment.organization_id = value.organization_id
				WHERE journal.split_id = ?
				  AND journal.table_name = 'organization_attribute_values'
				  AND journal.provenance_kind = 'inbound_reference'`,
			args: []any{splitID},
		},
		{
			query: `SELECT review.person_id
				FROM person_relationship_reviews review
				JOIN person_merge_rows journal ON journal.original_row_id = review.id
				WHERE journal.split_id = ?
				  AND journal.table_name = 'person_relationship_reviews'`,
			args: []any{splitID},
		},
	}
	people := []int64{}
	for _, item := range queries {
		ids, err := personMergeRowIDsTx(ctx, tx, item.query, item.args...)
		if err != nil {
			return fmt.Errorf("load split counterpart projections: %w", err)
		}
		for _, personID := range ids {
			if personID != sourceID && personID != newPersonID {
				people = append(people, personID)
			}
		}
	}
	return s.bumpPersonVCardProjectionsTx(ctx, tx, people...)
}

func loadPersonSplitJournalTx(
	ctx context.Context, tx *loggedTx, mergeID int64,
) ([]personSplitJournalRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT table_name, original_row_id,
		original_row_key, current_row_id, current_row_key, provenance_kind, origin_side,
		participant_id, action, snapshot_path, post_merge_row_json
		FROM person_merge_rows WHERE merge_id = ? AND split_id IS NULL
		ORDER BY table_name, original_row_key`, mergeID)
	if err != nil {
		return nil, fmt.Errorf("load person split journal: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []personSplitJournalRow{}
	for rows.Next() {
		var row personSplitJournalRow
		if err := rows.Scan(
			&row.tableName, &row.originalRowID, &row.originalKey,
			&row.currentRowID, &row.currentKey, &row.provenance, &row.originSide,
			&row.participantID, &row.action, &row.snapshotPath, &row.postMergeJSON,
		); err != nil {
			return nil, fmt.Errorf("scan person split journal: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person split journal: %w", err)
	}
	return result, nil
}

func personSplitJournalRef(row personSplitJournalRow) PersonMergeRowRef {
	var id *int64
	if row.originalRowID.Valid {
		value := row.originalRowID.Int64
		id = &value
	}
	return PersonMergeRowRef{
		TableName: row.tableName, OriginalRowID: id,
		OriginalKey: row.originalKey, Action: row.action,
	}
}

func personSplitRestorePriority(table string) int {
	switch table {
	case identityMatchCandidatesTableName, personRelationshipsTableName, personAttributeValuesTableName:
		return 10
	case "identity_match_candidate_redirects", identityMatchCandidateSourcesTableName,
		identityMatchEvidenceTableName, personRelationshipReviewsTableName,
		personMergeReviewCandidatesTableName, "person_instruction_events":
		return 20
	case identityMatchEvidenceSourcesTableName:
		return 30
	default:
		return 15
	}
}

func (s *Store) restoreExistingPersonSplitRowTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID, splitID int64,
	journal personSplitJournalRow,
	row personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) error {
	spec, ok := personMergeTableRegistry[row.TableName]
	if !ok {
		return fmt.Errorf("%w: unregistered split table %q", ErrPersonMergeInvalid, row.TableName)
	}
	var err error
	if row.TableName == personInstructionsTableName &&
		journal.originSide == personMergeOriginSurvivor {
		row, err = s.personSplitPreviouslyReversedInstructionBaselineTx(ctx, tx, mergeID, journal, row)
		if err != nil {
			return err
		}
	}
	where, whereArgs, err := personSplitCurrentRowWhere(spec, journal)
	if err != nil {
		return err
	}
	currentRows, err := s.capturePersonMergeQueryTx(ctx, tx, spec,
		`SELECT * FROM `+personSplitIdentifier(row.TableName)+` WHERE `+where,
		whereArgs, absorbedSnapshotID)
	if err != nil {
		return err
	}
	if len(currentRows) == 0 {
		// A supported post-merge deletion is user state, not merge damage.
		// Leave the row absent and close its journal entry below.
		return nil
	}
	if len(currentRows) != 1 {
		return fmt.Errorf("%w: current %s row is missing", ErrPersonSplitParticipants, row.TableName)
	}
	recordTargetPresent, err := s.personSplitSnapshotRecordTargetPresentTx(
		ctx, tx, row, sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID,
	)
	if err != nil {
		return err
	}
	currentByName := personSplitSnapshotColumnsByName(currentRows[0].Columns)
	postByName := map[string]personMergeSnapshotValue{}
	if journal.postMergeJSON.Valid {
		var post personMergeSnapshotRow
		if err := json.Unmarshal([]byte(journal.postMergeJSON.String), &post); err != nil {
			return fmt.Errorf("%w: decode %s post-merge row: %w",
				ErrPersonMergeSnapshotCorrupt, row.TableName, err)
		}
		postByName = personSplitSnapshotColumnsByName(post.Columns)
	}
	instructionLifecycleChanged := row.TableName == personInstructionsTableName &&
		personSplitInstructionLifecycleChanged(currentByName, postByName)
	preserveForLaterMerge := false
	if row.TableName == personInstructionsTableName && journal.originSide == personMergeOriginSurvivor {
		instructionID := currentByName["id"].Integer
		if instructionID != nil {
			preserveForLaterMerge, err = personSplitSurvivorInstructionHasLaterMergeTx(
				ctx, tx, mergeID, *instructionID, postByName,
			)
			if err != nil {
				return fmt.Errorf("check later instruction merge before split restore: %w", err)
			}
		}
	}
	preserveInstructionLifecycle := row.TableName == personInstructionsTableName &&
		(preserveForLaterMerge || personSplitInstructionLifecycleMustPreserve(currentByName, postByName))
	preserveInstructionContent := row.TableName == personInstructionsTableName &&
		(preserveForLaterMerge || (instructionLifecycleChanged && personSplitInstructionHasTrustedContent(currentByName)))
	keyColumns := make(map[string]struct{}, len(spec.keyColumns()))
	for _, name := range spec.keyColumns() {
		keyColumns[name] = struct{}{}
	}
	assignments := make([]string, 0, len(row.Columns))
	args := make([]any, 0, len(row.Columns)+3)
	var restoredInstructionPersonID int64
	for _, column := range row.Columns {
		if preserveInstructionLifecycle && personSplitInstructionLifecycleColumn(column.Name) {
			continue
		}
		if preserveInstructionContent && personSplitInstructionContentColumn(column.Name) {
			continue
		}
		if !recordTargetPresent &&
			(column.Name == "active_until" || column.Name == "superseded_at") {
			continue
		}
		if personSplitRevisionedTable(row.TableName) &&
			(column.Name == "revision" || column.Name == "updated_at") {
			continue
		}
		dependencyPresent, err := s.personSplitSnapshotColumnDependencyPresentTx(
			ctx, tx, row, column, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return err
		}
		if !dependencyPresent {
			continue
		}
		value, restore, personReference, err := s.personSplitExistingColumnValueTx(
			ctx, tx, column, row, spec, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
		)
		if err != nil {
			return err
		}
		if restore && personReference && journal.postMergeJSON.Valid {
			postValue, hasPost := postByName[column.Name]
			currentValue, hasCurrent := currentByName[column.Name]
			if hasPost && hasCurrent && !reflect.DeepEqual(currentValue, postValue) {
				restore = false
			}
		}
		if !restore && !personReference && journal.postMergeJSON.Valid {
			_, isKey := keyColumns[column.Name]
			postValue, hasPost := postByName[column.Name]
			currentValue, hasCurrent := currentByName[column.Name]
			// A repointed composite row is the same physical fact under a
			// merge-created key. Restore that key only while it still matches
			// the recorded post-merge state; ordinary keys remain immutable.
			if (!isKey || journal.action == "repointed") && hasPost && hasCurrent &&
				!reflect.DeepEqual(column.Value, postValue) &&
				reflect.DeepEqual(currentValue, postValue) {
				value = personSplitSnapshotValue(column.Value)
				restore = true
			}
		}
		if !restore {
			continue
		}
		if value != nil && row.TableName == personInstructionsTableName &&
			personSplitInstructionTimestampColumn(column.Name) {
			value, err = personSplitInstructionTimestampValue(value)
			if err != nil {
				return fmt.Errorf("%w: restore person instruction %s timestamp: %w",
					ErrPersonMergeSnapshotCorrupt, column.Name, err)
			}
		}
		if row.TableName == personInstructionsTableName && column.Name == personMergePersonIDColumn {
			if personID, ok := value.(int64); ok {
				restoredInstructionPersonID = personID
			}
		}
		assignments = append(assignments, personSplitIdentifier(column.Name)+" = ?")
		args = append(args, value)
	}
	if row.TableName == personInstructionsTableName && instructionLifecycleChanged &&
		personSplitInstructionHasLiveStatus(currentByName) && restoredInstructionPersonID > 0 {
		currentID := currentByName["id"].Integer
		instructionKey := currentByName["instruction_key"].Text
		if currentID != nil && instructionKey != nil {
			if err := s.supersedeRestoredPersonSplitCollisionTx(
				ctx, tx, mergeID, splitID, restoredInstructionPersonID,
				*instructionKey, *currentID, time.Now().UTC(),
			); err != nil {
				return err
			}
		}
	}
	if personSplitRevisionedTable(row.TableName) {
		assignments = append(assignments,
			"revision = revision + 1", "updated_at = "+s.dialect.Now())
	}
	if len(assignments) == 0 {
		return nil
	}
	args = append(args, whereArgs...)
	result, err := tx.ExecContext(ctx, `UPDATE `+personSplitIdentifier(row.TableName)+
		` SET `+strings.Join(assignments, ", ")+` WHERE `+where, args...)
	if err != nil {
		return fmt.Errorf("restore split row %s: %w", row.TableName, err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("count restored split row %s: %w", row.TableName, err)
	} else if changed != 1 {
		return fmt.Errorf("%w: current %s row is missing", ErrPersonSplitParticipants, row.TableName)
	}
	return nil
}

func (s *Store) personSplitPreviouslyReversedInstructionBaselineTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID int64,
	journal personSplitJournalRow,
	current personMergeSnapshotRow,
) (personMergeSnapshotRow, error) {
	if mergeID <= 0 || !journal.originalRowID.Valid || journal.originalRowID.Int64 <= 0 {
		return current, nil
	}
	return s.personSplitInstructionBaselineTx(ctx, tx, mergeID, journal.originalRowID.Int64, current)
}

// personSplitInstructionBaselineTx resolves the instruction row that undoing
// mergeID should restore, given current, the row mergeID captured. An
// earlier merge of the same instruction that was split after mergeID was
// made left its own changes in current, because mergeID still held the row
// then. Its pre-merge row replaces them, resolved the same way against any
// still earlier merge, so a chain of merges undone oldest first unwinds
// fully. When the owner changed the instruction between the two merges, as
// seen against the row the earlier merge left, current is kept whole: a
// confirmation approves the wording it confirmed, and an edit keeps its
// lifecycle.
func (s *Store) personSplitInstructionBaselineTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID, originalRowID int64,
	current personMergeSnapshotRow,
) (personMergeSnapshotRow, error) {
	var priorMergeID int64
	var snapshotPath string
	var priorPostJSON sql.NullString
	var exactReversal, splitAfterMerge bool
	// A prior split that finished before this merge already left its
	// restoration in the row this merge captured, with any owner edits made
	// since. Only a split that reversed the earlier merge after this one was
	// made restores a baseline this merge's snapshot lacks.
	err := tx.QueryRowContext(ctx, `SELECT prior.merge_id, prior.snapshot_path, prior.post_merge_row_json,
		COALESCE(split.is_exact_reversal, FALSE),
		COALESCE(split.identity_revision > current_merge.identity_revision, TRUE)
		FROM person_merge_rows prior
		LEFT JOIN person_splits split ON split.id = prior.split_id
		JOIN person_merges current_merge ON current_merge.id = ?
		WHERE prior.merge_id < ? AND prior.table_name = ? AND prior.original_row_id = ?
		ORDER BY prior.merge_id DESC LIMIT 1`,
		mergeID, mergeID, personInstructionsTableName, originalRowID,
	).Scan(&priorMergeID, &snapshotPath, &priorPostJSON, &exactReversal, &splitAfterMerge)
	if errors.Is(err, sql.ErrNoRows) {
		return current, nil
	}
	if err != nil {
		return personMergeSnapshotRow{}, fmt.Errorf("load prior split instruction restoration baseline: %w", err)
	}
	if !exactReversal || !splitAfterMerge {
		return current, nil
	}
	if priorPostJSON.Valid {
		var post personMergeSnapshotRow
		if err := json.Unmarshal([]byte(priorPostJSON.String), &post); err != nil {
			return personMergeSnapshotRow{}, fmt.Errorf("%w: decode prior instruction post-merge row: %w",
				ErrPersonMergeSnapshotCorrupt, err)
		}
		postColumns := personSplitSnapshotColumnsByName(post.Columns)
		currentColumns := personSplitSnapshotColumnsByName(current.Columns)
		if personSplitInstructionLifecycleChanged(currentColumns, postColumns) ||
			personSplitInstructionContentChanged(currentColumns, postColumns) {
			return current, nil
		}
	}
	if !strings.HasPrefix(snapshotPath, "rows/") {
		return personMergeSnapshotRow{}, fmt.Errorf("%w: invalid prior split instruction snapshot path %q",
			ErrPersonMergeSnapshotCorrupt, snapshotPath)
	}
	rowIndex, err := strconv.Atoi(strings.TrimPrefix(snapshotPath, "rows/"))
	if err != nil || rowIndex < 0 {
		return personMergeSnapshotRow{}, fmt.Errorf("%w: invalid prior split instruction snapshot path %q",
			ErrPersonMergeSnapshotCorrupt, snapshotPath)
	}
	_, priorSnapshot, err := s.loadPersonSplitMergeTx(ctx, tx, priorMergeID)
	if err != nil {
		return personMergeSnapshotRow{}, fmt.Errorf("load prior split instruction snapshot: %w", err)
	}
	if rowIndex >= len(priorSnapshot.Rows) {
		return personMergeSnapshotRow{}, fmt.Errorf("%w: prior split instruction snapshot row is missing",
			ErrPersonMergeSnapshotCorrupt)
	}
	baseline := priorSnapshot.Rows[rowIndex]
	if baseline.TableName != personInstructionsTableName || baseline.RowID != originalRowID {
		return personMergeSnapshotRow{}, fmt.Errorf("%w: prior split instruction snapshot row does not match its journal",
			ErrPersonMergeSnapshotCorrupt)
	}
	// Merge IDs strictly decrease, so the chain ends.
	baseline, err = s.personSplitInstructionBaselineTx(ctx, tx, priorMergeID, originalRowID, baseline)
	if err != nil {
		return personMergeSnapshotRow{}, err
	}
	baselineColumns := personSplitSnapshotColumnsByName(baseline.Columns)
	for index := range current.Columns {
		name := current.Columns[index].Name
		if !personSplitInstructionLifecycleColumn(name) && !personSplitInstructionContentColumn(name) {
			continue
		}
		if value, ok := baselineColumns[name]; ok {
			current.Columns[index].Value = value
		}
	}
	return current, nil
}

// personSplitInstructionContentChanged reports whether an instruction's
// wording differs from post, the row a merge left.
func personSplitInstructionContentChanged(current, post map[string]personMergeSnapshotValue) bool {
	for name, value := range current {
		if !personSplitInstructionContentColumn(name) {
			continue
		}
		if baseline, ok := post[name]; ok && !reflect.DeepEqual(value, baseline) {
			return true
		}
	}
	return false
}

// personSplitSurvivorInstructionHasLaterMergeTx reports whether a later,
// still-applied merge changed the instruction after this merge left it as
// post. A later merge that only flagged a conflict changed system markers,
// not anything an owner decided, so it does not hold the earlier baseline in
// place; the split recomputes conflicts afterwards.
func personSplitSurvivorInstructionHasLaterMergeTx(
	ctx context.Context, tx *loggedTx, mergeID, instructionID int64,
	post map[string]personMergeSnapshotValue,
) (bool, error) {
	if mergeID <= 0 || instructionID <= 0 {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT post_merge_row_json
		FROM person_merge_rows
		WHERE merge_id > ? AND table_name = ? AND split_id IS NULL
		  AND (original_row_id = ? OR current_row_id = ?)`,
		mergeID, personInstructionsTableName, instructionID, instructionID)
	if err != nil {
		return false, fmt.Errorf("inspect later instruction merge journal: %w", err)
	}
	var laterPosts []sql.NullString
	for rows.Next() {
		var later sql.NullString
		if err := rows.Scan(&later); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan later instruction merge journal: %w", err)
		}
		laterPosts = append(laterPosts, later)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close later instruction merge journal: %w", err)
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read later instruction merge journal: %w", err)
	}
	for _, later := range laterPosts {
		if len(post) == 0 || !later.Valid {
			return true, nil
		}
		var laterRow personMergeSnapshotRow
		if err := json.Unmarshal([]byte(later.String), &laterRow); err != nil {
			return false, fmt.Errorf("%w: decode later instruction post-merge row: %w",
				ErrPersonMergeSnapshotCorrupt, err)
		}
		if !personSplitInstructionOnlyMarkersChanged(post, personSplitSnapshotColumnsByName(laterRow.Columns)) {
			return true, nil
		}
	}
	return false, nil
}

// personSplitInstructionOnlyMarkersChanged reports whether later differs from
// post only in its revision, timestamp, or a system review marker.
func personSplitInstructionOnlyMarkersChanged(post, later map[string]personMergeSnapshotValue) bool {
	if len(post) != len(later) {
		return false
	}
	for name, value := range later {
		baseline, ok := post[name]
		if !ok {
			return false
		}
		if reflect.DeepEqual(value, baseline) || name == "revision" || name == "updated_at" {
			continue
		}
		if name == "review_state" && value.Text != nil {
			switch personfacts.InstructionReviewState(*value.Text) {
			case personfacts.InstructionReviewMerged,
				personfacts.InstructionReviewSplit,
				personfacts.InstructionReviewConflict,
				personfacts.InstructionReviewEvidenceLost:
				continue
			case personfacts.InstructionReviewNone,
				personfacts.InstructionReviewUnsure:
				// These states can reflect an owner decision.
			}
		}
		return false
	}
	return true
}

func personSplitSnapshotColumnsByName(
	columns []personMergeSnapshotColumn,
) map[string]personMergeSnapshotValue {
	result := make(map[string]personMergeSnapshotValue, len(columns))
	for _, column := range columns {
		result[column.Name] = column.Value
	}
	return result
}

func rebasePersonMergePostRowReferences(
	encoded sql.NullString,
	current personMergeSnapshotRow,
	spec personMergeTableSpec,
	replacements map[int64]int64,
) (sql.NullString, bool, error) {
	if !encoded.Valid || encoded.String == "" {
		return encoded, false, nil
	}
	var post personMergeSnapshotRow
	if err := json.Unmarshal([]byte(encoded.String), &post); err != nil {
		return sql.NullString{}, false, fmt.Errorf("%w: decode rebased %s post-merge row: %w",
			ErrPersonMergeSnapshotCorrupt, spec.TableName, err)
	}
	currentByName := personSplitSnapshotColumnsByName(current.Columns)
	changed := false
	for _, reference := range spec.PersonReferences {
		if reference.Kind == personMergeReferencePolymorphic &&
			personSplitSnapshotRowText(post, reference.KindColumn) != reference.KindValue {
			continue
		}
		for index := range post.Columns {
			column := &post.Columns[index]
			if column.Name != reference.IDColumn || column.Value.Integer == nil {
				continue
			}
			target, ok := replacements[*column.Value.Integer]
			if !ok {
				continue
			}
			currentValue, ok := currentByName[column.Name]
			if !ok || currentValue.Integer == nil || *currentValue.Integer != target {
				continue
			}
			column.Value = currentValue
			changed = true
		}
	}
	if !changed {
		return encoded, false, nil
	}
	postByName := personSplitSnapshotColumnsByName(post.Columns)
	keyColumns := make([]personMergeSnapshotColumn, 0, len(spec.keyColumns()))
	for _, name := range spec.keyColumns() {
		value, ok := postByName[name]
		if !ok {
			return sql.NullString{}, false, fmt.Errorf("%w: rebased %s post-merge key",
				ErrPersonMergeSnapshotCorrupt, spec.TableName)
		}
		keyColumns = append(keyColumns, personMergeSnapshotColumn{Name: name, Value: value})
	}
	rowKey, err := canonicalPersonMergeSnapshotRowKey(keyColumns, spec.keyColumns())
	if err != nil {
		return sql.NullString{}, false, err
	}
	post.RowKey = rowKey
	rebased, err := json.Marshal(post, json.Deterministic(true))
	if err != nil {
		return sql.NullString{}, false, fmt.Errorf("encode rebased %s post-merge row: %w",
			spec.TableName, err)
	}
	return sql.NullString{String: string(rebased), Valid: true}, true, nil
}

// rebasePersonMergePostRowIntegerColumnTo aligns a prior journal's integer
// reference with the target of its restored physical row.
func rebasePersonMergePostRowIntegerColumnTo(
	encoded sql.NullString,
	spec personMergeTableSpec,
	columnName string,
	targetID int64,
) (sql.NullString, error) {
	if targetID <= 0 {
		return sql.NullString{}, fmt.Errorf("%w: invalid %s post-merge %s target",
			ErrPersonMergeSnapshotCorrupt, spec.TableName, columnName)
	}
	return rebasePersonMergePostRowNullableIntegerColumnTo(
		encoded, spec, columnName,
		personMergeSnapshotValue{Kind: personMergeSnapshotInteger, Integer: &targetID},
	)
}

func rebasePersonMergePostRowNullableIntegerColumnTo(
	encoded sql.NullString,
	spec personMergeTableSpec,
	columnName string,
	target personMergeSnapshotValue,
) (sql.NullString, error) {
	if target.Kind != personMergeSnapshotNull &&
		(target.Kind != personMergeSnapshotInteger || target.Integer == nil || *target.Integer <= 0) {
		return sql.NullString{}, fmt.Errorf("%w: invalid %s post-merge %s target",
			ErrPersonMergeSnapshotCorrupt, spec.TableName, columnName)
	}
	if !encoded.Valid || encoded.String == "" {
		return encoded, nil
	}
	var post personMergeSnapshotRow
	if err := json.Unmarshal([]byte(encoded.String), &post); err != nil {
		return sql.NullString{}, fmt.Errorf("%w: decode %s post-merge row: %w",
			ErrPersonMergeSnapshotCorrupt, spec.TableName, err)
	}
	column, ok := personSplitSnapshotColumnsByName(post.Columns)[columnName]
	if !ok || (column.Kind != personMergeSnapshotNull &&
		(column.Kind != personMergeSnapshotInteger || column.Integer == nil)) {
		return sql.NullString{}, fmt.Errorf("%w: missing %s post-merge %s",
			ErrPersonMergeSnapshotCorrupt, spec.TableName, columnName)
	}
	if column.Kind == target.Kind &&
		(target.Kind == personMergeSnapshotNull || *column.Integer == *target.Integer) {
		return encoded, nil
	}
	for index := range post.Columns {
		if post.Columns[index].Name == columnName {
			post.Columns[index].Value = target
			break
		}
	}
	postByName := personSplitSnapshotColumnsByName(post.Columns)
	keyColumns := make([]personMergeSnapshotColumn, 0, len(spec.keyColumns()))
	for _, name := range spec.keyColumns() {
		value, ok := postByName[name]
		if !ok {
			return sql.NullString{}, fmt.Errorf("%w: rebased %s post-merge key",
				ErrPersonMergeSnapshotCorrupt, spec.TableName)
		}
		keyColumns = append(keyColumns, personMergeSnapshotColumn{Name: name, Value: value})
	}
	rowKey, err := canonicalPersonMergeSnapshotRowKey(keyColumns, spec.keyColumns())
	if err != nil {
		return sql.NullString{}, err
	}
	post.RowKey = rowKey
	rebased, err := json.Marshal(post, json.Deterministic(true))
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encode rebased %s post-merge row: %w",
			spec.TableName, err)
	}
	return sql.NullString{String: string(rebased), Valid: true}, nil
}

func (s *Store) personSplitExistingColumnValueTx(
	ctx context.Context,
	tx *loggedTx,
	column personMergeSnapshotColumn,
	row personMergeSnapshotRow,
	spec personMergeTableSpec,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) (any, bool, bool, error) {
	if spec.TableName == "vcard_resource_envelopes" && column.Name == "canonical_person_uid" {
		switch personSplitSnapshotRowInteger(row, "person_id") {
		case absorbedSnapshotID:
			return newUID, true, false, nil
		case survivorSnapshotID:
			return sourceUID, true, false, nil
		}
	}
	for _, reference := range spec.PersonReferences {
		if reference.IDColumn != column.Name {
			continue
		}
		if reference.Kind == personMergeReferencePolymorphic &&
			personSplitSnapshotRowText(row, reference.KindColumn) != reference.KindValue {
			continue
		}
		if column.Value.Integer == nil {
			return nil, true, true, nil
		}
		resolvedID, present, err := s.personSplitResolvePersonReferenceTx(
			ctx, tx, *column.Value.Integer, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return nil, false, true, err
		}
		if !present {
			return nil, false, true, nil
		}
		return resolvedID, true, true, nil
	}
	return nil, false, false, nil
}

func (s *Store) insertPersonSplitSnapshotRowTx(
	ctx context.Context,
	tx *loggedTx,
	row personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) error {
	spec, ok := personMergeTableRegistry[row.TableName]
	if !ok {
		return fmt.Errorf("%w: unregistered split table %q", ErrPersonMergeInvalid, row.TableName)
	}
	if row.TableName == identityMatchCandidatesTableName {
		if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidate_redirects
			WHERE retired_candidate_id = ?`, row.RowID); err != nil {
			return fmt.Errorf("remove split candidate redirect: %w", err)
		}
	}
	columns := make([]string, 0, len(row.Columns))
	args := make([]any, 0, len(row.Columns))
	for _, column := range row.Columns {
		if row.TableName == "person_fact_pin_events" && column.Name == "id" {
			continue
		}
		if personSplitRevisionedTable(row.TableName) && column.Name == "updated_at" {
			continue
		}
		columns = append(columns, personSplitIdentifier(column.Name))
		dependencyPresent, err := s.personSplitSnapshotColumnDependencyPresentTx(
			ctx, tx, row, column, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return err
		}
		var value any
		if dependencyPresent {
			value, err = s.personSplitSnapshotColumnValueTx(
				ctx, tx, column, row, spec, sourceID, newPersonID,
				survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
			)
			if errors.Is(err, errPersonSplitReferenceMissing) {
				value = nil
			} else if err != nil {
				return err
			}
		}
		if value != nil && row.TableName == personInstructionsTableName &&
			personSplitInstructionTimestampColumn(column.Name) {
			value, err = personSplitInstructionTimestampValue(value)
			if err != nil {
				return fmt.Errorf("%w: restore person instruction %s timestamp: %w",
					ErrPersonMergeSnapshotCorrupt, column.Name, err)
			}
		}
		if personSplitRevisionedTable(row.TableName) && column.Name == "revision" {
			revision, ok := value.(int64)
			if !ok {
				return fmt.Errorf("%w: invalid %s revision", ErrPersonMergeSnapshotCorrupt, row.TableName)
			}
			value = revision + 1
		}
		args = append(args, value)
	}
	table := personSplitIdentifier(row.TableName)
	insert := `INSERT INTO ` + table
	if s.IsPostgreSQL() && row.TableName != "person_fact_pin_events" {
		insert += ` (` + strings.Join(columns, ", ") + `) OVERRIDING SYSTEM VALUE`
	} else {
		insert += ` (` + strings.Join(columns, ", ") + `)`
	}
	insert += ` VALUES (` + personMergeSnapshotPlaceholders(len(columns)) + `)`
	if _, err := tx.ExecContext(ctx, insert, args...); err != nil {
		return fmt.Errorf("recreate split row %s: %w", row.TableName, err)
	}
	return nil
}

func personSplitInstructionTimestampColumn(name string) bool {
	switch name {
	case "stated_at", "valid_from", "valid_until", "confirmed_at", "created_at", "updated_at":
		return true
	default:
		return false
	}
}

func personSplitInstructionTimestampValue(value any) (any, error) {
	switch timestamp := value.(type) {
	case time.Time:
		return timestamp.UTC(), nil
	case string:
		parsed, err := parseDBTime(timestamp)
		if err != nil {
			return nil, err
		}
		return parsed.UTC(), nil
	default:
		return nil, fmt.Errorf("%T is not a timestamp", value)
	}
}

func personSplitRevisionedTable(table string) bool {
	switch table {
	case "vcard_resource_envelopes", personRelationshipsTableName, "employments", personInstructionsTableName:
		return true
	default:
		return false
	}
}

func (s *Store) personSplitSnapshotColumnValueTx(
	ctx context.Context,
	tx *loggedTx,
	column personMergeSnapshotColumn,
	row personMergeSnapshotRow,
	spec personMergeTableSpec,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) (any, error) {
	value := personSplitSnapshotValue(column.Value)
	for _, reference := range spec.PersonReferences {
		if reference.IDColumn != column.Name {
			continue
		}
		if reference.Kind == personMergeReferencePolymorphic &&
			personSplitSnapshotRowText(row, reference.KindColumn) != reference.KindValue {
			continue
		}
		if column.Value.Integer == nil {
			return value, nil
		}
		resolvedID, present, err := s.personSplitResolvePersonReferenceTx(
			ctx, tx, *column.Value.Integer, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID,
		)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, errPersonSplitReferenceMissing
		}
		return resolvedID, nil
	}
	if spec.TableName == "vcard_resource_envelopes" && column.Name == "canonical_person_uid" {
		switch personSplitSnapshotRowInteger(row, "person_id") {
		case absorbedSnapshotID:
			return newUID, nil
		case survivorSnapshotID:
			return sourceUID, nil
		}
	}
	return value, nil
}

func personSplitSnapshotRowText(row personMergeSnapshotRow, name string) string {
	for _, column := range row.Columns {
		if column.Name == name && column.Value.Text != nil {
			return *column.Value.Text
		}
	}
	return ""
}

func personSplitSnapshotRowInteger(row personMergeSnapshotRow, name string) int64 {
	for _, column := range row.Columns {
		if column.Name == name && column.Value.Integer != nil {
			return *column.Value.Integer
		}
	}
	return 0
}

func personSplitSnapshotValue(value personMergeSnapshotValue) any {
	switch value.Kind {
	case personMergeSnapshotNull:
		return nil
	case personMergeSnapshotInteger:
		if value.Integer != nil {
			return *value.Integer
		}
	case personMergeSnapshotReal:
		if value.Real != nil {
			return *value.Real
		}
	case personMergeSnapshotBoolean:
		if value.Boolean != nil {
			return *value.Boolean
		}
	case personMergeSnapshotText:
		if value.Text != nil {
			return *value.Text
		}
	case personMergeSnapshotBytes:
		return value.Bytes
	}
	return nil
}

type priorPersonMergeJournalRow struct {
	mergeID       int64
	action        string
	originalRowID sql.NullInt64
	originalKey   string
	currentRowID  sql.NullInt64
	currentKey    sql.NullString
	postMergeJSON sql.NullString
}

// rebasePriorPersonMergeRowsAfterSplitTx keeps older unsplit journals pointed
// at the physical row produced by this split. Merge reconciliation performs
// the forward rebase when rows move or collapse; the inverse operation must do
// the same or a later reversal of the older merge follows a stale key.
func (s *Store) rebasePriorPersonMergeRowsAfterSplitTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID int64,
	journal personSplitJournalRow,
	snapshotRow personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
	replacement bool,
) error {
	spec, ok := personMergeTableRegistry[journal.tableName]
	if !ok {
		return fmt.Errorf("%w: unregistered split table %q", ErrPersonMergeInvalid, journal.tableName)
	}
	newRowID, newRowKey, exists, err := s.personSplitRestoredRowLocatorTx(
		ctx, tx, spec, snapshotRow, sourceID, newPersonID,
		survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
	)
	if err != nil {
		return err
	}
	var rebasedCurrent *personMergeSnapshotRow
	if exists {
		where, args, err := personSplitCurrentRowWhere(spec, personSplitJournalRow{
			currentRowID: newRowID, currentKey: newRowKey,
		})
		if err != nil {
			return err
		}
		currentRows, err := s.capturePersonMergeQueryTx(ctx, tx, spec,
			`SELECT * FROM `+personSplitIdentifier(spec.TableName)+` WHERE `+where,
			args, absorbedSnapshotID)
		if err != nil {
			return err
		}
		if len(currentRows) != 1 {
			return fmt.Errorf("%w: rebased %s row is missing",
				ErrPersonSplitParticipants, journal.tableName)
		}
		rebasedCurrent = &currentRows[0]
	}

	rows, err := tx.QueryContext(ctx, `SELECT merge_id, action, original_row_id,
		original_row_key, current_row_id, current_row_key, post_merge_row_json
		FROM person_merge_rows
		WHERE merge_id <> ? AND table_name = ? AND split_id IS NULL
		ORDER BY merge_id, original_row_key`, mergeID, journal.tableName)
	if err != nil {
		return fmt.Errorf("load prior %s split journals: %w", journal.tableName, err)
	}
	defer func() { _ = rows.Close() }()
	prior := []priorPersonMergeJournalRow{}
	for rows.Next() {
		var item priorPersonMergeJournalRow
		if err := rows.Scan(
			&item.mergeID, &item.action, &item.originalRowID, &item.originalKey,
			&item.currentRowID, &item.currentKey, &item.postMergeJSON,
		); err != nil {
			return fmt.Errorf("scan prior %s split journal: %w", journal.tableName, err)
		}
		prior = append(prior, item)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate prior %s split journals: %w", journal.tableName, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close prior %s split journals: %w", journal.tableName, err)
	}

	recreated := replacement || journal.action == "deleted_snapshot" ||
		(journal.action == personMergeActionDeduplicated && !personSplitJournalRowWasRetained(journal))
	for _, item := range prior {
		locatorMatch := personSplitJournalLocatorsEqual(
			item.currentRowID, item.currentKey, journal.currentRowID, journal.currentKey,
		)
		lineageMatch, err := priorPersonMergeJournalMatchesSplitOriginal(item, spec, journal)
		if err != nil {
			return err
		}
		restoredDeduplicatedInstruction := false
		if journal.tableName == personInstructionsTableName &&
			item.action == personMergeActionDeduplicated && locatorMatch {
			restoredDeduplicatedInstruction = lineageMatch
			if !restoredDeduplicatedInstruction {
				restoredDeduplicatedInstruction, err = priorPersonMergeJournalSharesRestoredSplitLineageTx(
					ctx, tx, item.mergeID, newPersonID,
				)
				if err != nil {
					return err
				}
			}
		}
		if (recreated && !lineageMatch && !restoredDeduplicatedInstruction) ||
			(!recreated && !locatorMatch) {
			continue
		}
		action := "deleted_snapshot"
		var currentRowID, currentRowKey any
		if exists {
			action = "moved"
			if item.action == personMergeActionDeduplicated &&
				(!recreated || restoredDeduplicatedInstruction) {
				action = personMergeActionDeduplicated
			}
			if newRowID.Valid {
				currentRowID = newRowID.Int64
			}
			if newRowKey.Valid {
				currentRowKey = newRowKey.String
			}
		}
		var rebasedPostMergeJSON sql.NullString
		if !exists {
			rebasedPostMergeJSON = sql.NullString{}
		} else {
			var err error
			rebasedPostMergeJSON, _, err = rebasePersonMergePostRowReferences(
				item.postMergeJSON, *rebasedCurrent, spec, map[int64]int64{
					absorbedSnapshotID: newPersonID,
					sourceID:           newPersonID,
				},
			)
			if err != nil {
				return err
			}
			switch journal.tableName {
			case personInstructionsTableName:
				instructionID := personSplitSnapshotRowInteger(*rebasedCurrent, "id")
				rebasedPostMergeJSON, err = rebasePersonMergePostRowIntegerColumnTo(
					rebasedPostMergeJSON, spec, "id", instructionID,
				)
				if err != nil {
					return fmt.Errorf("rebase prior instruction identity after split: %w", err)
				}
			case "person_instruction_events":
				// instruction_id is an event reference, not a person reference.
				instructionID, ok := personSplitSnapshotColumnsByName(
					rebasedCurrent.Columns,
				)["instruction_id"]
				if !ok {
					return fmt.Errorf("%w: missing current person_instruction_events instruction_id",
						ErrPersonMergeSnapshotCorrupt)
				}
				rebasedPostMergeJSON, err = rebasePersonMergePostRowNullableIntegerColumnTo(
					rebasedPostMergeJSON, spec, "instruction_id", instructionID,
				)
				if err != nil {
					return fmt.Errorf("rebase prior instruction event target after split: %w", err)
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_merge_rows SET
			action = ?, current_row_id = ?, current_row_key = ?, post_merge_row_json = ?
			WHERE merge_id = ? AND table_name = ? AND original_row_key = ?
			  AND split_id IS NULL`, action, currentRowID, currentRowKey, rebasedPostMergeJSON,
			item.mergeID, journal.tableName, item.originalKey); err != nil {
			return fmt.Errorf("rebase prior %s journal after split: %w", journal.tableName, err)
		}
		if exists {
			if err := syncPersonMergeRowPersonRefsTx(
				ctx, tx, item.mergeID, journal.tableName, item.originalKey,
				*rebasedCurrent, spec,
			); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_row_person_refs
			WHERE merge_id = ? AND table_name = ? AND original_row_key = ?`,
			item.mergeID, journal.tableName, item.originalKey); err != nil {
			return fmt.Errorf("clear prior %s split person references: %w", journal.tableName, err)
		}
	}
	return nil
}

func priorPersonMergeJournalSharesRestoredSplitLineageTx(
	ctx context.Context, tx *loggedTx, mergeID, restoredPersonID int64,
) (bool, error) {
	var related bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_merge_participants prior_lineage
		JOIN person_participants restored_participant
		  ON restored_participant.participant_id = prior_lineage.participant_id
		WHERE prior_lineage.merge_id = ?
		  AND prior_lineage.origin_side = 'absorbed'
		  AND prior_lineage.split_id IS NULL
		  AND restored_participant.person_id = ?
	)`, mergeID, restoredPersonID).Scan(&related)
	if err != nil {
		return false, fmt.Errorf("check prior instruction merge lineage: %w", err)
	}
	return related, nil
}

// personSplitPresenceRowColumns names the row-presence opt-in tables and the
// columns that identify one grant. A grant whose columns differ from the
// post-merge state was replaced after the merge, so an exact split inserts the
// snapshot row for the new person instead of moving the live grant back.
var personSplitPresenceRowColumns = map[string][]string{
	"person_tracking":          {"tracked_at"},
	"person_brief_enrollments": {"enabled_at", "actor"},
}

func (s *Store) personSplitPresenceRowReplacedTx(
	ctx context.Context, tx *loggedTx, journal personSplitJournalRow,
) (bool, error) {
	columns, presence := personSplitPresenceRowColumns[journal.tableName]
	if !presence || !journal.postMergeJSON.Valid {
		return false, nil
	}
	var post personMergeSnapshotRow
	if err := json.Unmarshal([]byte(journal.postMergeJSON.String), &post); err != nil {
		return false, fmt.Errorf("%w: decode %s post-merge row: %w",
			ErrPersonMergeSnapshotCorrupt, journal.tableName, err)
	}
	spec := personMergeTableRegistry[journal.tableName]
	where, args, err := personSplitCurrentRowWhere(spec, journal)
	if err != nil {
		return false, err
	}
	current, err := s.capturePersonMergeQueryTx(ctx, tx, spec,
		`SELECT * FROM `+personSplitIdentifier(journal.tableName)+` WHERE `+where, args, 0)
	if err != nil {
		return false, err
	}
	if len(current) == 0 {
		return false, nil
	}
	if len(current) != 1 {
		return false, fmt.Errorf("%w: current %s row is ambiguous",
			ErrPersonSplitParticipants, journal.tableName)
	}
	currentColumns := personSplitSnapshotColumnsByName(current[0].Columns)
	postColumns := personSplitSnapshotColumnsByName(post.Columns)
	for _, column := range columns {
		if !reflect.DeepEqual(currentColumns[column], postColumns[column]) {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) personSplitRestoredRowLocatorTx(
	ctx context.Context,
	tx *loggedTx,
	spec personMergeTableSpec,
	row personMergeSnapshotRow,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) (sql.NullInt64, sql.NullString, bool, error) {
	if spec.TableName == "person_fact_pin_events" {
		var restoredID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM person_fact_pin_events
			WHERE person_id = ? ORDER BY id DESC LIMIT 1`, newPersonID).Scan(&restoredID)
		if errors.Is(err, sql.ErrNoRows) {
			return sql.NullInt64{}, sql.NullString{}, false, nil
		}
		if err != nil {
			return sql.NullInt64{}, sql.NullString{}, false,
				fmt.Errorf("locate restored person fact pin event: %w", err)
		}
		encoded, err := personMergeIntegerRowKey(spec.keyColumns(), restoredID)
		if err != nil {
			return sql.NullInt64{}, sql.NullString{}, false, err
		}
		return sql.NullInt64{Int64: restoredID, Valid: true},
			sql.NullString{String: encoded, Valid: true}, true, nil
	}
	columnsByName := make(map[string]personMergeSnapshotColumn, len(row.Columns))
	for _, column := range row.Columns {
		columnsByName[column.Name] = column
	}
	keyNames := spec.keyColumns()
	keyColumns := make([]personMergeSnapshotColumn, 0, len(keyNames))
	for _, name := range keyNames {
		column, ok := columnsByName[name]
		if !ok {
			return sql.NullInt64{}, sql.NullString{}, false,
				fmt.Errorf("%w: missing %s split key %q", ErrPersonMergeSnapshotCorrupt, spec.TableName, name)
		}
		value, err := s.personSplitSnapshotColumnValueTx(
			ctx, tx, column, row, spec, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
		)
		if errors.Is(err, errPersonSplitReferenceMissing) {
			return sql.NullInt64{}, sql.NullString{}, false, nil
		}
		if err != nil {
			return sql.NullInt64{}, sql.NullString{}, false, err
		}
		normalized, err := normalizePersonMergeSnapshotValue(value, string(column.Value.Kind))
		if err != nil {
			return sql.NullInt64{}, sql.NullString{}, false,
				fmt.Errorf("%w: normalize %s split key: %w", ErrPersonMergeSnapshotCorrupt, spec.TableName, err)
		}
		keyColumns = append(keyColumns, personMergeSnapshotColumn{Name: name, Value: normalized})
	}
	encoded, err := canonicalPersonMergeSnapshotRowKey(keyColumns, keyNames)
	if err != nil {
		return sql.NullInt64{}, sql.NullString{}, false, err
	}
	where, args, err := personSplitRowKeyWhere(spec, encoded)
	if err != nil {
		return sql.NullInt64{}, sql.NullString{}, false, err
	}
	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM `+personSplitIdentifier(spec.TableName)+
		` WHERE `+where+` LIMIT 1`, args...).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullInt64{}, sql.NullString{}, false, nil
	}
	if err != nil {
		return sql.NullInt64{}, sql.NullString{}, false,
			fmt.Errorf("locate restored %s split row: %w", spec.TableName, err)
	}
	rowID := sql.NullInt64{}
	if len(keyColumns) == 1 && keyColumns[0].Value.Integer != nil {
		rowID = sql.NullInt64{Int64: *keyColumns[0].Value.Integer, Valid: true}
	}
	return rowID, sql.NullString{String: encoded, Valid: true}, true, nil
}

func personSplitJournalLocatorsEqual(
	leftID sql.NullInt64, leftKey sql.NullString,
	rightID sql.NullInt64, rightKey sql.NullString,
) bool {
	if leftID.Valid || rightID.Valid {
		return leftID.Valid && rightID.Valid && leftID.Int64 == rightID.Int64
	}
	return leftKey.Valid && rightKey.Valid && leftKey.String == rightKey.String
}

func priorPersonMergeJournalMatchesSplitOriginal(
	prior priorPersonMergeJournalRow,
	spec personMergeTableSpec,
	current personSplitJournalRow,
) (bool, error) {
	if prior.originalRowID.Valid && current.originalRowID.Valid &&
		prior.originalRowID.Int64 == current.originalRowID.Int64 {
		return true, nil
	}
	if prior.originalKey == current.originalKey {
		return true, nil
	}
	if !prior.postMergeJSON.Valid || prior.postMergeJSON.String == "" {
		return false, nil
	}
	var post personMergeSnapshotRow
	if err := json.Unmarshal([]byte(prior.postMergeJSON.String), &post); err != nil {
		return false, fmt.Errorf("%w: decode prior %s post-merge row: %w",
			ErrPersonMergeSnapshotCorrupt, spec.TableName, err)
	}
	postKey := post.RowKey
	if postKey == "" {
		columns := personSplitSnapshotColumnsByName(post.Columns)
		keyColumns := make([]personMergeSnapshotColumn, 0, len(spec.keyColumns()))
		for _, name := range spec.keyColumns() {
			value, ok := columns[name]
			if !ok {
				return false, fmt.Errorf("%w: prior %s post-merge key",
					ErrPersonMergeSnapshotCorrupt, spec.TableName)
			}
			keyColumns = append(keyColumns, personMergeSnapshotColumn{Name: name, Value: value})
		}
		var err error
		postKey, err = canonicalPersonMergeSnapshotRowKey(keyColumns, spec.keyColumns())
		if err != nil {
			return false, err
		}
	}
	return postKey == current.originalKey, nil
}

func personSplitCurrentRowWhere(
	spec personMergeTableSpec, row personSplitJournalRow,
) (string, []any, error) {
	if row.currentRowID.Valid && len(spec.keyColumns()) == 1 {
		return personSplitIdentifier(spec.keyColumns()[0]) + " = ?",
			[]any{row.currentRowID.Int64}, nil
	}
	if !row.currentKey.Valid {
		return "", nil, fmt.Errorf("%w: current split row key is missing", ErrPersonSplitParticipants)
	}
	return personSplitRowKeyWhere(spec, row.currentKey.String)
}

func (s *Store) preparePersonSplitDeduplicatedRowTx(
	ctx context.Context,
	tx *loggedTx,
	journal personSplitJournalRow,
	original personMergeSnapshotRow,
) (personMergeSnapshotRow, bool, bool, error) {
	spec, ok := personMergeTableRegistry[journal.tableName]
	if !ok {
		return original, false, false,
			fmt.Errorf("%w: unregistered split table %q", ErrPersonMergeInvalid, journal.tableName)
	}
	where, args, err := personSplitCurrentRowWhere(spec, journal)
	if err != nil {
		return original, false, false, err
	}
	currentRows, err := s.capturePersonMergeQueryTx(ctx, tx, spec,
		`SELECT * FROM `+personSplitIdentifier(journal.tableName)+` WHERE `+where,
		args, 0)
	if err != nil {
		return original, false, false, err
	}
	if len(currentRows) == 0 || !journal.postMergeJSON.Valid {
		return original, false, false, nil
	}
	if len(currentRows) != 1 {
		return original, false, false, fmt.Errorf("%w: current %s row is ambiguous",
			ErrPersonSplitParticipants, journal.tableName)
	}
	var post personMergeSnapshotRow
	if err := json.Unmarshal([]byte(journal.postMergeJSON.String), &post); err != nil {
		return original, false, false, fmt.Errorf("%w: decode deduplicated %s post-merge row: %w",
			ErrPersonMergeSnapshotCorrupt, journal.tableName, err)
	}
	currentByName := personSplitSnapshotColumnsByName(currentRows[0].Columns)
	postByName := personSplitSnapshotColumnsByName(post.Columns)
	instructionLifecycleChanged := original.TableName == personInstructionsTableName &&
		personSplitInstructionLifecycleChanged(currentByName, postByName)
	instructionContentChanged := original.TableName == personInstructionsTableName &&
		instructionLifecycleChanged && personSplitInstructionHasConfirmation(currentByName)
	protected := make(map[string]struct{}, len(spec.keyColumns())+len(spec.PersonReferences)*2)
	for _, name := range spec.keyColumns() {
		protected[name] = struct{}{}
	}
	for _, reference := range spec.PersonReferences {
		protected[reference.IDColumn] = struct{}{}
		if reference.Kind == personMergeReferencePolymorphic {
			protected[reference.KindColumn] = struct{}{}
		}
	}
	for name := range protected {
		currentValue, hasCurrent := currentByName[name]
		postValue, hasPost := postByName[name]
		if hasCurrent != hasPost || (hasCurrent && !reflect.DeepEqual(currentValue, postValue)) {
			return original, false, instructionLifecycleChanged, nil
		}
	}
	preserveInstructionLifecycle := original.TableName == personInstructionsTableName &&
		personSplitInstructionLifecycleMustPreserve(currentByName, postByName)
	reconciled := original
	reconciled.Columns = slices.Clone(original.Columns)
	for index := range reconciled.Columns {
		name := reconciled.Columns[index].Name
		if _, fixed := protected[name]; fixed || name == "updated_at" {
			continue
		}
		currentValue, hasCurrent := currentByName[name]
		postValue, hasPost := postByName[name]
		if name == "revision" && original.TableName == personInstructionsTableName {
			originalRevision := reconciled.Columns[index].Value.Integer
			if originalRevision == nil || !hasCurrent || currentValue.Integer == nil {
				return original, false, false, fmt.Errorf("%w: invalid %s revision",
					ErrPersonMergeSnapshotCorrupt, original.TableName)
			}
			if *currentValue.Integer > *originalRevision {
				reconciled.Columns[index].Value = currentValue
			}
			continue
		}
		if hasCurrent && hasPost && (!reflect.DeepEqual(currentValue, postValue) ||
			(preserveInstructionLifecycle && personSplitInstructionLifecycleColumn(name)) ||
			(instructionContentChanged && personSplitInstructionContentColumn(name))) {
			reconciled.Columns[index].Value = currentValue
		}
	}
	return reconciled, true, instructionLifecycleChanged, nil
}

func personSplitInstructionContentColumn(name string) bool {
	return name == "original_text" || name == "value_text"
}

func personSplitInstructionHasConfirmation(columns map[string]personMergeSnapshotValue) bool {
	confirmedAt, hasConfirmedAt := columns["confirmed_at"]
	confirmedBy, hasConfirmedBy := columns["confirmed_by"]
	return hasConfirmedAt && confirmedAt.Kind != personMergeSnapshotNull &&
		hasConfirmedBy && confirmedBy.Text != nil && *confirmedBy.Text != ""
}

func personSplitInstructionHasTrustedContent(columns map[string]personMergeSnapshotValue) bool {
	origin := columns["origin"].Text
	return personSplitInstructionHasConfirmation(columns) ||
		(origin != nil && *origin == string(personfacts.InstructionOriginOwner))
}

func personSplitRowKeyWhere(
	spec personMergeTableSpec, encoded string,
) (string, []any, error) {
	var key []personMergeSnapshotColumn
	if err := json.Unmarshal([]byte(encoded), &key); err != nil {
		return "", nil, fmt.Errorf("%w: decode split row key: %w", ErrPersonMergeSnapshotCorrupt, err)
	}
	wanted := spec.keyColumns()
	if len(key) != len(wanted) {
		return "", nil, fmt.Errorf("%w: split row key shape", ErrPersonMergeSnapshotCorrupt)
	}
	predicates := make([]string, len(key))
	args := make([]any, len(key))
	for index, column := range key {
		if column.Name != wanted[index] {
			return "", nil, fmt.Errorf("%w: split row key column", ErrPersonMergeSnapshotCorrupt)
		}
		predicates[index] = personSplitIdentifier(column.Name) + " = ?"
		args[index] = personSplitSnapshotValue(column.Value)
	}
	return strings.Join(predicates, " AND "), args, nil
}

func personSplitIdentifier(value string) string {
	// All callers use the closed merge-table registry or schema-derived column
	// names. Quote them defensively anyway so malformed snapshot data can never
	// turn validation into a process-wide panic.
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func markPersonSplitJournalRowTx(
	ctx context.Context, tx *loggedTx, mergeID, splitID int64, row personSplitJournalRow,
) error {
	result, err := tx.ExecContext(ctx, `UPDATE person_merge_rows SET split_id = ?
		WHERE merge_id = ? AND table_name = ? AND original_row_key = ? AND split_id IS NULL`,
		splitID, mergeID, row.tableName, row.originalKey)
	if err != nil {
		return fmt.Errorf("mark split row journal: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("count split row journal: %w", err)
	} else if changed != 1 {
		return fmt.Errorf("%w: split row journal changed", ErrPersonMergeAlreadySplit)
	}
	return nil
}

func (s *Store) personSplitByIdempotencyKeyTx(
	ctx context.Context, tx *loggedTx, key, requestHash string,
) (*PersonSplitResult, bool, error) {
	var splitID int64
	var storedHash string
	var storedResult sql.NullString
	var storedIdentityRevision sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT id, request_hash, result_json, identity_revision
		FROM person_splits WHERE idempotency_key = ?`, key).Scan(
		&splitID, &storedHash, &storedResult, &storedIdentityRevision,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("load person split idempotency key: %w", err)
	}
	if storedHash != requestHash {
		return nil, false, ErrPersonSplitIdempotency
	}
	if storedResult.Valid && storedResult.String != "" {
		var result PersonSplitResult
		if err := json.Unmarshal([]byte(storedResult.String), &result); err != nil {
			return nil, false, fmt.Errorf("decode person split idempotency result: %w", err)
		}
		if !storedIdentityRevision.Valid || storedIdentityRevision.Int64 <= 0 ||
			result.IdentityRevision != storedIdentityRevision.Int64 {
			return nil, false, errors.New("person split idempotency revision is missing or inconsistent")
		}
		return &result, true, nil
	}
	return nil, false, errors.New("person split idempotency result is missing")
}

func (s *Store) getPersonSplitTx(
	ctx context.Context, tx *loggedTx, splitID int64,
) (*PersonSplit, error) {
	var split PersonSplit
	err := tx.QueryRowContext(ctx, `SELECT id, merge_id, source_person_id,
		new_person_id, new_person_uid, source_revision_before,
		source_revision_after, actor, is_exact_reversal, created_at
		FROM person_splits WHERE id = ?`, splitID).Scan(
		&split.ID, &split.MergeID, &split.SourcePersonID, &split.NewPersonID,
		&split.NewPersonUID, &split.SourceRevisionBefore, &split.SourceRevisionAfter,
		&split.Actor, &split.ExactReversal, &split.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPersonSplitNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get person split %d: %w", splitID, err)
	}
	return &split, nil
}

// recomputePersonSplitActivityTx reclassifies materialized activity from its
// native participant evidence after bindings are divided. Messages remain
// immutable; only the derived activity links and contact aggregates change.
func (s *Store) recomputePersonSplitActivityTx(
	ctx context.Context,
	tx *loggedTx,
	sourceID, newPersonID int64,
	revisions ContactRevisions,
) error {
	contactIDs, err := s.reclassifyPersonActivityTx(
		ctx, tx, []int64{sourceID, newPersonID}, revisions,
	)
	if err != nil {
		return err
	}
	for _, personID := range contactIDs {
		if err := s.recomputeContactStateTx(ctx, tx, personID, revisions, true); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) restorePersonInstructionLinksTx(ctx context.Context, tx *loggedTx, mergeID int64, snapshot personMergeSnapshot) error {
	for _, row := range snapshot.Rows {
		if row.TableName != personInstructionsTableName {
			continue
		}
		target := personSplitSnapshotRowInteger(row, "supersedes_id")
		if target <= 0 {
			continue
		}
		var action, originSide string
		var postJSON sql.NullString
		var currentRowID sql.NullInt64
		err := tx.QueryRowContext(ctx, `SELECT action, origin_side, post_merge_row_json, current_row_id
			FROM person_merge_rows
			WHERE merge_id=? AND table_name=? AND original_row_id=? AND split_id IS NOT NULL`,
			mergeID, personInstructionsTableName, row.RowID,
		).Scan(&action, &originSide, &postJSON, &currentRowID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load split instruction supersession baseline: %w", err)
		}
		if personMergeOriginSide(originSide) == personMergeOriginSurvivor {
			postByName := map[string]personMergeSnapshotValue{}
			if postJSON.Valid {
				var post personMergeSnapshotRow
				if err := json.Unmarshal([]byte(postJSON.String), &post); err != nil {
					return fmt.Errorf("%w: decode post-merge instruction row: %w",
						ErrPersonMergeSnapshotCorrupt, err)
				}
				postByName = personSplitSnapshotColumnsByName(post.Columns)
			}
			preserveForLaterMerge, err := personSplitSurvivorInstructionHasLaterMergeTx(
				ctx, tx, mergeID, row.RowID, postByName,
			)
			if err != nil {
				return fmt.Errorf("check later instruction merge before link restore: %w", err)
			}
			if preserveForLaterMerge {
				continue
			}
		}
		if !postJSON.Valid && action != personMergeActionDeletedSnapshot {
			continue
		}
		// A deduplicated row's post-merge state belongs to the copy that
		// absorbed it. The recreated row had no life after the merge and may
		// have been recreated before the row it replaces, so its link is
		// restored here, once every target exists.
		if action == personMergeActionDeduplicated && currentRowID.Valid && currentRowID.Int64 != row.RowID {
			postJSON = sql.NullString{}
		}
		var postSupersedes *int64
		if postJSON.Valid {
			var post personMergeSnapshotRow
			if err := json.Unmarshal([]byte(postJSON.String), &post); err != nil {
				return fmt.Errorf("%w: decode post-merge instruction link: %w",
					ErrPersonMergeSnapshotCorrupt, err)
			}
			postColumn, ok := personSplitSnapshotColumnsByName(post.Columns)["supersedes_id"]
			if !ok || (postColumn.Kind != personMergeSnapshotInteger && postColumn.Kind != personMergeSnapshotNull) {
				return fmt.Errorf("%w: post-merge instruction supersession is missing or invalid",
					ErrPersonMergeSnapshotCorrupt)
			}
			postSupersedes = postColumn.Integer
		}

		var personID int64
		var kind, scopeKey string
		var currentSupersedes sql.NullInt64
		err = tx.QueryRowContext(ctx, `SELECT person_id, kind, scope_key, supersedes_id
			FROM person_instructions WHERE id=?`, row.RowID).Scan(
			&personID, &kind, &scopeKey, &currentSupersedes,
		)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load restored split instruction link: %w", err)
		}
		if postJSON.Valid && ((postSupersedes == nil && currentSupersedes.Valid) ||
			(postSupersedes != nil && (!currentSupersedes.Valid || currentSupersedes.Int64 != *postSupersedes))) {
			// An owner changed the link after the merge. Keep that decision.
			continue
		}
		instructionKind := personfacts.InstructionKind(kind)
		if !personfacts.SingleValuedInstructionKind(instructionKind) {
			continue
		}
		var targetPersonID int64
		var targetKind, targetScopeKey string
		err = tx.QueryRowContext(ctx, `SELECT person_id, kind, scope_key
			FROM person_instructions WHERE id=?`, target).Scan(
			&targetPersonID, &targetKind, &targetScopeKey,
		)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("load split instruction supersession target: %w", err)
		}
		if targetPersonID != personID || targetKind != kind || targetScopeKey != scopeKey {
			continue
		}
		query := `UPDATE person_instructions SET supersedes_id=?
			WHERE id=? AND person_id=? AND kind=? AND scope_key=?
			AND EXISTS (SELECT 1 FROM person_instructions target
				WHERE target.id=? AND target.person_id=person_instructions.person_id
				AND target.kind=person_instructions.kind
				AND target.scope_key=person_instructions.scope_key)`
		args := []any{target, row.RowID, personID, kind, scopeKey, target}
		if currentSupersedes.Valid {
			query += ` AND supersedes_id=?`
			args = append(args, currentSupersedes.Int64)
		} else {
			query += ` AND supersedes_id IS NULL`
		}
		if _, err := tx.ExecContext(ctx, query, args...); err != nil {
			return fmt.Errorf("restore split instruction supersession: %w", err)
		}
	}
	return nil
}
func (s *Store) markSplitPersonInstructionsTx(ctx context.Context, tx *loggedTx, newPersonID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE person_instruction_events SET person_id=? WHERE instruction_id IN (SELECT id FROM person_instructions WHERE person_id=?)`, newPersonID, newPersonID); err != nil {
		return fmt.Errorf("reparent split instruction events: %w", err)
	}
	now := personFactPortableTime(time.Now().UTC())
	rows, err := listPersonInstructionRows(ctx, tx, personInstructionSelect+` WHERE i.person_id=? ORDER BY i.id`, now, newPersonID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		reviewState := personfacts.InstructionReviewNone
		if instructionLive(row) {
			reviewState = personfacts.InstructionReviewSplit
			if row.ReviewState == personfacts.InstructionReviewUnsure {
				reviewState = personfacts.InstructionReviewUnsure
			}
		}
		if _, err = tx.ExecContext(ctx, `UPDATE person_instructions SET review_state=? WHERE id=?`, reviewState, row.ID); err != nil {
			return fmt.Errorf("mark split instruction: %w", err)
		}
		if err = appendPersonInstructionEventTx(ctx, tx, &row, personfacts.InstructionActionSplitMoved, "system", now, map[string]any{}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) restorePersonInstructionDecisionOrdersAfterSplitTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID, sourcePersonID, newPersonID int64,
	at time.Time,
) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,instruction_id,detail_json
		FROM person_instruction_events
		WHERE person_id=? AND action='merge_moved' AND instruction_id IS NOT NULL
		ORDER BY id DESC`, sourcePersonID)
	if err != nil {
		return fmt.Errorf("load split instruction decision-order snapshots: %w", err)
	}
	type collisionEvent struct {
		eventID               int64
		survivorInstructionID int64
		detail                personInstructionMergeEventDetail
	}
	collisions := make([]collisionEvent, 0)
	for rows.Next() {
		var event collisionEvent
		var detailJSON string
		if err := rows.Scan(&event.eventID, &event.survivorInstructionID, &detailJSON); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan split instruction decision-order snapshot: %w", err)
		}
		if err := json.Unmarshal([]byte(detailJSON), &event.detail); err != nil {
			_ = rows.Close()
			return fmt.Errorf("decode split instruction decision-order snapshot: %w", err)
		}
		if event.detail.MergeID != mergeID || !event.detail.Collision ||
			event.detail.AbsorbedInstructionID <= 0 ||
			event.detail.SurvivorDecisionOrder == nil ||
			event.detail.AbsorbedDecisionOrder == nil {
			continue
		}
		collisions = append(collisions, event)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate split instruction decision-order snapshots: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close split instruction decision-order snapshots: %w", err)
	}

	seen := make(map[int64]struct{}, len(collisions))
	for _, collision := range collisions {
		if _, ok := seen[collision.survivorInstructionID]; ok {
			continue
		}
		seen[collision.survivorInstructionID] = struct{}{}
		for _, instruction := range []struct {
			id    int64
			order *personInstructionOwnerDecisionOrderSnapshot
		}{
			{collision.survivorInstructionID, collision.detail.SurvivorDecisionOrder},
			{collision.detail.AbsorbedInstructionID, collision.detail.AbsorbedDecisionOrder},
		} {
			var restored PersonInstruction
			var confirmedAt sql.NullTime
			if err := tx.QueryRowContext(ctx, `SELECT id,person_id,instruction_key,confirmed_at
				FROM person_instructions WHERE id=?`, instruction.id).Scan(
				&restored.ID, &restored.PersonID, &restored.InstructionKey, &confirmedAt,
			); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return fmt.Errorf("load restored split instruction decision order: %w", err)
			}
			if restored.PersonID != sourcePersonID && restored.PersonID != newPersonID {
				continue
			}
			if confirmedAt.Valid {
				restored.ConfirmedAt = &confirmedAt.Time
			}
			order := instruction.order
			if instruction.id == collision.survivorInstructionID {
				laterDecision, err := s.personInstructionHasDecisionAfterEventTx(
					ctx, tx, instruction.id, collision.eventID,
				)
				if err != nil {
					return fmt.Errorf("check later instruction decisions after split target: %w", err)
				}
				if laterDecision {
					effectiveOrder, err := s.personInstructionOwnerDecisionOrderTx(ctx, tx, restored)
					if err != nil {
						return fmt.Errorf("load effective instruction decision order after split: %w", err)
					}
					order = &personInstructionOwnerDecisionOrderSnapshot{
						DecidedAt: effectiveOrder.decidedAt,
						EventID:   effectiveOrder.eventID,
					}
				}
			}
			detail := map[string]any{
				"collision":                true,
				"merge_id":                 mergeID,
				"lifecycle_decision_order": order,
			}
			if err := appendPersonInstructionEventTx(
				ctx, tx, &restored, personfacts.InstructionActionSplitMoved,
				"system", at, detail,
			); err != nil {
				return fmt.Errorf("restore split instruction decision order: %w", err)
			}
		}
	}
	return nil
}

func (s *Store) personInstructionHasDecisionAfterEventTx(
	ctx context.Context, tx *loggedTx, instructionID, eventID int64,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT action,detail_json
		FROM person_instruction_events
		WHERE instruction_id=? AND id>? AND action IN
			('propose','edit','confirm','unsure','adopt','merge_moved','split_moved')
		ORDER BY id`, instructionID, eventID)
	if err != nil {
		return false, fmt.Errorf("load later person instruction decisions: %w", err)
	}
	type decisionEvent struct {
		action string
		detail string
	}
	events := make([]decisionEvent, 0)
	for rows.Next() {
		var event decisionEvent
		if err := rows.Scan(&event.action, &event.detail); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan later person instruction decision: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate later person instruction decisions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close later person instruction decisions: %w", err)
	}
	for _, event := range events {
		if event.action != string(personfacts.InstructionActionMergeMoved) &&
			event.action != string(personfacts.InstructionActionSplitMoved) {
			return true, nil
		}
		var detail personInstructionMergeEventDetail
		if err := json.Unmarshal([]byte(event.detail), &detail); err != nil {
			return false, fmt.Errorf("decode later person instruction move decision: %w", err)
		}
		if detail.Collision && detail.LifecycleDecisionOrder != nil {
			reversed, err := s.personInstructionMoveMarkerReversedTx(ctx, tx, instructionID, detail)
			if err != nil {
				return false, fmt.Errorf("check later person instruction move marker reversal: %w", err)
			}
			if reversed {
				continue
			}
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) reconcilePersonSplitInstructionConflictsTx(
	ctx context.Context, tx *loggedTx, sourceID, newPersonID int64,
) error {
	now := personFactPortableTime(time.Now().UTC())
	_, err := tx.ExecContext(ctx, `UPDATE person_instructions
		SET review_state = CASE WHEN EXISTS (
			SELECT 1 FROM person_instructions other
			WHERE other.person_id = person_instructions.person_id
			  AND other.kind = person_instructions.kind
			  AND other.scope_key = person_instructions.scope_key
			  AND other.status = 'active'
			  AND other.instruction_key <> person_instructions.instruction_key
		) THEN 'conflict' ELSE 'split' END,
		revision = revision + 1, updated_at = ?
		WHERE person_id IN (?, ?) AND status = 'active'
		  AND kind IN ('address_as', 'prefer_channel')
		  AND (
			(review_state = 'conflict' AND NOT EXISTS (
				SELECT 1 FROM person_instructions other
				WHERE other.person_id = person_instructions.person_id
				  AND other.kind = person_instructions.kind
				  AND other.scope_key = person_instructions.scope_key
				  AND other.status = 'active'
				  AND other.instruction_key <> person_instructions.instruction_key
			)) OR
			(review_state <> 'conflict' AND EXISTS (
				SELECT 1 FROM person_instructions other
				WHERE other.person_id = person_instructions.person_id
				  AND other.kind = person_instructions.kind
				  AND other.scope_key = person_instructions.scope_key
				  AND other.status = 'active'
				  AND other.instruction_key <> person_instructions.instruction_key
			))
		)`, now, sourceID, newPersonID)
	if err != nil {
		return fmt.Errorf("reconcile split instruction conflicts: %w", err)
	}
	return nil
}

// Lifecycle columns must reverse or retain an owner decision together. In
// particular, restoring only half of the confirmation pair violates its CHECK.
func personSplitInstructionLifecycleColumn(name string) bool {
	switch name {
	case "origin", "stated_at", "generation_id", "source_observation_id", "status", "adopted", "valid_from", "valid_until", "confirmed_at", "confirmed_by", "review_state":
		return true
	default:
		return false
	}
}

func personSplitInstructionLifecycleChanged(current, post map[string]personMergeSnapshotValue) bool {
	for name, value := range current {
		if personSplitInstructionLifecycleColumn(name) {
			// Merge and split review states are system markers. They must not
			// make an earlier lifecycle baseline look owner-edited.
			if name == "review_state" && value.Text != nil {
				switch personfacts.InstructionReviewState(*value.Text) {
				case personfacts.InstructionReviewMerged,
					personfacts.InstructionReviewSplit,
					personfacts.InstructionReviewConflict,
					personfacts.InstructionReviewEvidenceLost:
					continue
				case personfacts.InstructionReviewNone,
					personfacts.InstructionReviewUnsure:
					// These states can reflect an owner decision.
				}
			}
			if baseline, ok := post[name]; ok && !reflect.DeepEqual(value, baseline) {
				return true
			}
		}
	}
	return false
}

func personSplitInstructionLifecycleMustPreserve(
	current, post map[string]personMergeSnapshotValue,
) bool {
	if personSplitInstructionLifecycleChanged(current, post) {
		return true
	}
	status := current["status"].Text
	if status == nil {
		return false
	}
	switch personfacts.InstructionStatus(*status) {
	case personfacts.InstructionStatusSuperseded, personfacts.InstructionStatusExpired,
		personfacts.InstructionStatusRevoked, personfacts.InstructionStatusRejected:
		return true
	default:
		return false
	}
}

func personSplitInstructionHasLiveStatus(columns map[string]personMergeSnapshotValue) bool {
	status := columns["status"].Text
	if status == nil {
		return false
	}
	switch personfacts.InstructionStatus(*status) {
	case personfacts.InstructionStatusProposed, personfacts.InstructionStatusActive,
		personfacts.InstructionStatusSuspended:
		return true
	default:
		return false
	}
}

func (s *Store) supersedeRestoredPersonSplitCollisionTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID, splitID, personID int64,
	instructionKey string,
	exceptID int64,
	now time.Time,
) error {
	var conflictingID int64
	err := tx.QueryRowContext(ctx, `SELECT instruction.id
		FROM person_instructions instruction
		JOIN person_merge_rows journal
		  ON journal.merge_id = ? AND journal.table_name = ?
		 AND journal.original_row_id = instruction.id
		WHERE journal.split_id = ? AND journal.action = 'deleted_snapshot'
		  AND instruction.person_id = ? AND instruction.instruction_key = ?
		  AND instruction.id <> ? AND instruction.status IN ('proposed','active','suspended')
		ORDER BY instruction.id LIMIT 1`,
		mergeID, personInstructionsTableName, splitID, personID, instructionKey, exceptID,
	).Scan(&conflictingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find restored instruction collision: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE person_instructions
		SET status = 'superseded', review_state = 'none',
		    revision = revision + 1, updated_at = ?
		WHERE id = ? AND status IN ('proposed','active','suspended')`, now, conflictingID)
	if err != nil {
		return fmt.Errorf("supersede restored instruction collision: %w", err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("count superseded restored instructions: %w", err)
	} else if changed != 1 {
		return fmt.Errorf("%w: restored instruction changed", ErrPersonSplitParticipants)
	}
	conflicting := &PersonInstruction{
		ID: conflictingID, PersonID: personID, InstructionKey: instructionKey,
	}
	if err := appendPersonInstructionEventTx(
		ctx, tx, conflicting, personfacts.InstructionActionSupersede, "system:split",
		now, map[string]string{"reason": "post_merge_confirmation"},
	); err != nil {
		return err
	}
	return nil
}
