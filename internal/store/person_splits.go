package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/dbschema"
	"go.kenn.io/msgvault/internal/store/personmerge"
)

const (
	personSplitAliasRetargeted           = "retired_uid_alias_retargeted"
	personSplitAliasUnchanged            = "retired_uid_alias_unchanged"
	organizationAttributeValuesTableName = "organization_attribute_values"
)

type deferredReferenceReactivation struct {
	mergeID      int64
	tableName    string
	ownerID      int64
	definitionID int64
	targetID     int64
}

type personSplitLineage struct {
	participantID int64
	originSide    personmerge.OriginSide
	splitID       sql.NullInt64
	personID      sql.NullInt64
}

type personSplitLineageSelection struct {
	exact            bool
	restoresAbsorbed bool
}

type personSplitAncestorRestoration struct {
	merge          *PersonMerge
	snapshot       personmerge.Snapshot
	absorbedRoot   personmerge.Person
	participantIDs []int64
	selection      personSplitLineageSelection
}

type personSplitJournalRow struct {
	tableName     string
	originalRowID sql.NullInt64
	originalKey   string
	currentRowID  sql.NullInt64
	currentKey    sql.NullString
	provenance    personmerge.ProvenanceKind
	originSide    personmerge.OriginSide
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

		cleanCards, err := s.cleanCardDAVResourcesTx(ctx, tx, 0, request.SourcePersonID)
		if err != nil {
			return err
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
		// A split cannot tell which identity the user removed. Keep both off that book.
		if err := copyCardDAVPublishOptOutsTx(ctx, tx, request.SourcePersonID, newPersonID); err != nil {
			return err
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
			// The user decides here who belongs to whom.
			if _, err := tx.ExecContext(ctx, `UPDATE person_participants SET match_owned = FALSE
				WHERE person_id = ? AND match_owned = TRUE`, request.SourcePersonID); err != nil {
				return fmt.Errorf("confirm members of split person: %w", err)
			}
			if err := s.cutPersonSplitLinksTx(ctx, tx, request.SourcePersonID, request.ParticipantIDs, lineage); err != nil {
				return err
			}
			args := []any{newPersonID, request.SourcePersonID}
			args = appendInt64Args(args, request.ParticipantIDs)
			bindingResult, err := tx.ExecContext(ctx, `UPDATE person_participants
				SET person_id = ?, carddav_owned = FALSE WHERE person_id = ? AND participant_id IN (`+
				placeholders(len(request.ParticipantIDs))+`)`, args...)
			if err != nil {
				return fmt.Errorf("move split participant bindings: %w", err)
			}
			if moved, err := bindingResult.RowsAffected(); err != nil {
				return fmt.Errorf("count split participant bindings: %w", err)
			} else if moved != int64(len(request.ParticipantIDs)) {
				return fmt.Errorf("%w: participant binding changed during split", personmerge.ErrSplitParticipants)
			}
		}

		unrestored := []PersonMergeRowRef{}
		deferredReactivations := []deferredReferenceReactivation{}
		ambiguous, err := s.restorePersonSplitRowsTx(
			ctx, tx, request.MergeID, splitID, request.SourcePersonID,
			newPersonID, snapshot.Persons[0].ID, absorbedRoot.ID, sourceUID, newUID,
			request.ParticipantIDs, selection, snapshot, &unrestored, &deferredReactivations,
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
				&unrestored, &deferredReactivations,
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
					personmerge.ErrSplitParticipants)
			}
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
				return fmt.Errorf("%w: absorbed UID alias is not owned by source", personmerge.ErrSplitParticipants)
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
			lineageArgs = appendInt64Args(lineageArgs, request.ParticipantIDs)
			if _, err := tx.ExecContext(ctx, `UPDATE person_merge_participants SET split_id = ?
				WHERE split_id IS NULL AND merge_id IN (
					SELECT id FROM person_merges WHERE current_person_id = ?
				) AND participant_id IN (`+
				placeholders(len(request.ParticipantIDs))+`)`, lineageArgs...); err != nil {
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
		if err := s.runDeferredReferenceReactivationsTx(
			ctx, tx, deferredReactivations, selection, &unrestored,
		); err != nil {
			return err
		}
		identityRevision, err := s.bumpIdentityRevisionContext(ctx, tx)
		if err != nil {
			return err
		}
		accountRevision, err := dbcore.AccountIdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		if err := s.recomputePersonSplitActivityTx(
			ctx, tx, request.SourcePersonID, newPersonID, activityrecord.Revisions{
				IdentityRevision: identityRevision, AccountIdentityRevision: accountRevision,
			},
		); err != nil {
			return err
		}
		if err := s.bumpSplitPersonsTx(ctx, tx, request.SourcePersonID, newPersonID, newUID, request.Actor); err != nil {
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
		if err := s.refreshCardDAVLocalHashesTx(ctx, tx, cleanCards); err != nil {
			return err
		}
		exactReversal := selection.exact && len(unrestored) == 0 && len(ambiguous) == 0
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

// bumpSplitPersonsTx advances both split profiles' revisions, then restores the
// source's delivery restrictions on the new person in the same transaction.
func (s *Store) bumpSplitPersonsTx(
	ctx context.Context, tx *loggedTx, sourceID, newID int64, newUID, actor string,
) error {
	if err := s.bumpPersonRevisionsTx(ctx, tx, sourceID, newID); err != nil {
		return err
	}
	return s.splitDeliveryRestrictionsTx(ctx, tx, sourceID, newUID, actor)
}

func personSplitHasPostMergeAcceptedCandidateTx(
	ctx context.Context, tx *loggedTx, mergeID int64, snapshot personmerge.Snapshot,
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
	snapshotByPath := make(map[string]personmerge.Row, len(snapshot.Rows))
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
				personmerge.ErrSnapshotCorrupt, snapshotPath.String)
		}
		if personmerge.RowText(snapshotRow, "state") != "accepted" {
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
) (*PersonMerge, personmerge.Snapshot, error) {
	merge, err := s.getPersonMergeTx(ctx, tx, mergeID)
	if err != nil {
		return nil, personmerge.Snapshot{}, err
	}
	var blob []byte
	var hash string
	if err := tx.QueryRowContext(ctx, `SELECT snapshot_blob, snapshot_sha256
		FROM person_merges WHERE id = ?`+s.dialect.SelectForUpdate(), mergeID).Scan(&blob, &hash); err != nil {
		return nil, personmerge.Snapshot{}, fmt.Errorf("load person merge snapshot: %w", err)
	}
	snapshot, err := personmerge.Decode(blob, hash)
	if err != nil {
		return nil, personmerge.Snapshot{}, err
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
			if item.originSide == personmerge.Absorbed && !item.splitID.Valid {
				absorbedSelected = append(absorbedSelected, item.participantID)
			}
			survivorSelected = survivorSelected || item.originSide == personmerge.Survivor
		}
		if selectedBindings == 0 {
			continue
		}
		if selectedBindings == sourceBindings {
			transfers = append(transfers, mergeID)
			continue
		}
		if survivorSelected {
			return nil, nil, personmerge.ErrSplitParticipants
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
			return nil, nil, personmerge.ErrSplitParticipants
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
		if item.originSide == personmerge.Survivor &&
			(!item.personID.Valid || item.personID.Int64 != sourceID) {
			survivorLineageIntact = false
		}
		if item.originSide == personmerge.Absorbed {
			absorbedTotal++
			if !item.splitID.Valid {
				absorbedUnsplit++
			}
		}
		if _, ok := wanted[item.participantID]; !ok {
			continue
		}
		matched++
		if item.originSide != personmerge.Absorbed ||
			(!item.splitID.Valid && (!item.personID.Valid || item.personID.Int64 != sourceID)) {
			return personSplitLineageSelection{}, personmerge.ErrSplitParticipants
		}
		alreadySplit = alreadySplit || item.splitID.Valid
	}
	if matched != len(selected) {
		return personSplitLineageSelection{}, personmerge.ErrSplitParticipants
	}
	if alreadySplit {
		return personSplitLineageSelection{}, ErrPersonMergeAlreadySplit
	}
	if len(selected) == 0 && absorbedTotal != 0 {
		return personSplitLineageSelection{}, personmerge.ErrSplitParticipants
	}
	restoresAbsorbed := len(selected) == absorbedUnsplit && absorbedUnsplit == absorbedTotal
	return personSplitLineageSelection{
		exact:            survivorLineageIntact && restoresAbsorbed,
		restoresAbsorbed: restoresAbsorbed,
	}, nil
}

func absorbedPersonMergeSnapshotRoot(
	snapshot personmerge.Snapshot,
) (personmerge.Person, error) {
	if len(snapshot.Persons) != 2 {
		return personmerge.Person{}, fmt.Errorf("%w: merge snapshot roots", personmerge.ErrSnapshotCorrupt)
	}
	return snapshot.Persons[1], nil
}

// cutPersonSplitLinksTx separates the selected addresses, then reconnects
// addresses of the source person that were joined only through them.
func (s *Store) cutPersonSplitLinksTx(
	ctx context.Context, tx *loggedTx, sourceID int64, selected []int64, lineage []personSplitLineage,
) error {
	if len(selected) == 0 {
		return nil
	}
	if err := s.rejectAcceptedIdentityMatchesAcrossPersonSplitTx(ctx, tx, selected); err != nil {
		return err
	}
	groups, err := s.personSplitNeighborsTx(ctx, tx, sourceID, selected)
	if err != nil {
		return err
	}
	args := appendInt64Args(nil, selected)
	args = append(args, args...)
	marks := placeholders(len(selected))
	if _, err := tx.ExecContext(ctx, `DELETE FROM participant_links
		WHERE (participant_a IN (`+marks+`) AND participant_b NOT IN (`+marks+`))
		   OR (participant_b IN (`+marks+`) AND participant_a NOT IN (`+marks+`))`,
		append(args, args...)...); err != nil {
		return fmt.Errorf("cut split identity links: %w", err)
	}
	joinedAt, err := loadPersonMergeJoinsTx(ctx, tx, sourceID)
	if err != nil {
		return err
	}
	survivors := make(map[int64]bool)
	for _, item := range lineage {
		survivors[item.participantID] = item.originSide == personmerge.Survivor
	}
	for _, group := range groups {
		var pairs []linkEdge
		for i, a := range group {
			for _, b := range group[i+1:] {
				// Survivors joined only through the selected addresses were separate
				// before this merge, so reversing it separates them again.
				if survivors[a] && survivors[b] {
					continue
				}
				pairs = append(pairs, linkEdge{a: a, b: b})
			}
		}
		// Link the earliest joined first, so reversing a later merge leaves them connected.
		slices.SortStableFunc(pairs, func(x, y linkEdge) int {
			return cmp.Compare(joinedAt(x.a, x.b), joinedAt(y.a, y.b))
		})
		for _, pair := range pairs {
			if err := s.linkSeparateParticipantsTx(ctx, tx, pair.a, pair.b); err != nil {
				return fmt.Errorf("reconnect split source participants: %w", err)
			}
		}
	}
	return nil
}

// loadPersonMergeJoinsTx returns a function that gives the merge that brought
// two addresses together, or 0 when no active merge did.
func loadPersonMergeJoinsTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (func(a, b int64) int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.merge_id, p.participant_id, p.origin_side
		FROM person_merge_participants p JOIN person_merges m ON m.id = p.merge_id
		WHERE m.current_person_id = ? AND p.split_id IS NULL`, personID)
	if err != nil {
		return nil, fmt.Errorf("load person merge joins: %w", err)
	}
	defer func() { _ = rows.Close() }()
	sides := make(map[int64]map[int64]string)
	for rows.Next() {
		var mergeID, participantID int64
		var side string
		if err := rows.Scan(&mergeID, &participantID, &side); err != nil {
			return nil, fmt.Errorf("scan person merge joins: %w", err)
		}
		if sides[mergeID] == nil {
			sides[mergeID] = make(map[int64]string)
		}
		sides[mergeID][participantID] = side
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person merge joins: %w", err)
	}
	return func(a, b int64) int64 {
		for mergeID, side := range sides {
			if side[a] != "" && side[b] != "" && side[a] != side[b] {
				return mergeID
			}
		}
		return 0
	}, nil
}

// personSplitNeighborsTx groups remaining source addresses by the component being split.
func (s *Store) personSplitNeighborsTx(
	ctx context.Context, tx *loggedTx, sourceID int64, selected []int64,
) ([][]int64, error) {
	kept, err := personMergeRowIDsTx(ctx, tx,
		`SELECT participant_id FROM person_participants WHERE person_id = ? ORDER BY participant_id`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("load split source participants: %w", err)
	}
	kept = slices.DeleteFunc(kept, func(id int64) bool { return slices.Contains(selected, id) })
	var groups [][]int64
	seen := make(map[int64]struct{})
	for _, id := range selected {
		if _, done := seen[id]; done {
			continue
		}
		edges, err := s.loadComponentEdgesTxContext(ctx, tx, id, id)
		if err != nil {
			return nil, err
		}
		component := componentOf(id, edges)
		maps.Copy(seen, component)
		groups = append(groups, slices.DeleteFunc(slices.Clone(kept), func(id int64) bool {
			_, ok := component[id]
			return !ok
		}))
	}
	return groups, nil
}

func (s *Store) restorePersonSplitRowsTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID, splitID, sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
	selected []int64,
	selection personSplitLineageSelection,
	snapshot personmerge.Snapshot,
	unrestored *[]PersonMergeRowRef,
	deferredReactivations *[]deferredReferenceReactivation,
) ([]PersonMergeRowRef, error) {
	journal, err := loadPersonSplitJournalTx(ctx, tx, mergeID)
	if err != nil {
		return nil, err
	}
	selectedSet := make(map[int64]struct{}, len(selected))
	for _, participantID := range selected {
		selectedSet[participantID] = struct{}{}
	}
	rowsByPath := make(map[string]personmerge.Row, len(snapshot.Rows))
	for index, row := range snapshot.Rows {
		rowsByPath["rows/"+strconv.Itoa(index)] = row
	}

	move := make([]personSplitJournalRow, 0, len(journal))
	ambiguous := make([]PersonMergeRowRef, 0)
	for _, row := range journal {
		eligible := selection.exact ||
			(selection.restoresAbsorbed && row.originSide == personmerge.Absorbed)
		if !eligible && row.provenance == personmerge.ParticipantExact &&
			row.participantID.Valid {
			_, eligible = selectedSet[row.participantID.Int64]
		}
		if eligible {
			move = append(move, row)
			continue
		}
		if row.originSide == personmerge.Absorbed {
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

	// Recreate deleted and removed deduplicated parent rows first. Existing dependent
	// rows may need their merge-time foreign-key remaps reversed afterward.
	slices.SortStableFunc(move, func(left, right personSplitJournalRow) int {
		priority := personSplitRestorePriority(left.tableName) -
			personSplitRestorePriority(right.tableName)
		if priority != 0 || left.tableName != "person_fact_pin_events" ||
			right.tableName != "person_fact_pin_events" ||
			!left.originalRowID.Valid || !right.originalRowID.Valid {
			return priority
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
		if row.provenance == personmerge.Derived || row.action == "recomputed" {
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
				personmerge.ErrSnapshotCorrupt, row.snapshotPath)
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
		if row.action == personMergeActionDeduplicated {
			var restore bool
			snapshotRow, restore, err = s.preparePersonSplitDeduplicatedRowTx(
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
	// Restore non-deduplicated rows before deduplicated rows (and absorbed
	// profile rows off the source person before inbound/survivor rows) so live
	// links reach their post-split endpoints and vacate ordinal slots before
	// closed deduplicated rows decide whether to reactivate.
	splitRestoreRank := func(row personSplitJournalRow) int {
		dedupOffset := 0
		if row.action == personMergeActionDeduplicated {
			dedupOffset = 3
		}
		if row.originSide == personmerge.Absorbed && row.provenance != personmerge.InboundReference {
			return dedupOffset
		}
		if row.originSide == personmerge.Absorbed {
			return dedupOffset + 1
		}
		return dedupOffset + 2
	}
	slices.SortStableFunc(move, func(left, right personSplitJournalRow) int {
		return cmp.Compare(splitRestoreRank(left), splitRestoreRank(right))
	})
	for _, row := range move {
		if row.provenance == personmerge.Derived || row.action == "recomputed" ||
			row.action == "deleted_snapshot" ||
			(row.action == personMergeActionDeduplicated && !personSplitJournalRowWasRetained(row)) {
			continue
		}
		snapshotRow, ok := rowsByPath[row.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				personmerge.ErrSnapshotCorrupt, row.snapshotPath)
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
		conflictRef, hasConflict, err := s.restoreExistingPersonSplitRowTx(
			ctx, tx, mergeID, row, snapshotRow, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
			deferredReactivations,
		)
		if err != nil {
			return nil, err
		}
		if hasConflict {
			ambiguous = append(ambiguous, conflictRef)
			appendPersonSplitUnrestoredRow(unrestored, selection, row)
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

func appendPersonSplitUnrestoredRow(
	rows *[]PersonMergeRowRef, selection personSplitLineageSelection, row personSplitJournalRow,
) {
	if !selection.exact &&
		(!selection.restoresAbsorbed || row.originSide != personmerge.Absorbed) {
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
	rowsByPath map[string]personmerge.Row,
) (map[int64]struct{}, error) {
	candidates := make(map[int64]personmerge.Row)
	supportSources := make(map[int64][]int64)
	for _, item := range journal {
		row, ok := rowsByPath[item.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				personmerge.ErrSnapshotCorrupt, item.snapshotPath)
		}
		switch row.TableName {
		case personmerge.IdentityMatchCandidatesTableName:
			candidates[row.RowID] = row
		case personmerge.IdentityMatchCandidateSourcesTableName:
			candidateID := personSplitSnapshotRowInteger(row, "candidate_id")
			sourceID := personSplitSnapshotRowInteger(row, dbschema.SourceIDColumnName)
			if candidateID > 0 && sourceID > 0 {
				supportSources[candidateID] = append(supportSources[candidateID], sourceID)
			}
		}
	}
	unsupported := make(map[int64]struct{})
	for candidateID, candidate := range candidates {
		source := Provenance(personmerge.RowText(candidate, "source"))
		if source != ProvenanceArchiveObservation && source != ProvenanceExtraction &&
			source != ProvenanceEnrichment {
			continue
		}
		if personmerge.RowText(candidate, "decided_by") == string(ProvenanceUser) {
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
	rowsByPath map[string]personmerge.Row,
	unsupportedCandidates map[int64]struct{},
) (map[int64]struct{}, error) {
	evidenceRows := make(map[int64]personmerge.Row)
	supportSources := make(map[int64][]int64)
	for _, item := range journal {
		row, ok := rowsByPath[item.snapshotPath]
		if !ok {
			return nil, fmt.Errorf("%w: missing split snapshot path %q",
				personmerge.ErrSnapshotCorrupt, item.snapshotPath)
		}
		switch row.TableName {
		case personmerge.IdentityMatchEvidenceTableName:
			evidenceRows[row.RowID] = row
		case personmerge.IdentityMatchEvidenceSourcesTableName:
			evidenceID := personSplitSnapshotRowInteger(row, "evidence_id")
			sourceID := personSplitSnapshotRowInteger(row, dbschema.SourceIDColumnName)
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
		source := Provenance(personmerge.RowText(evidence, "source"))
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
	row personmerge.Row,
	unsupportedCandidates, unsupportedEvidence map[int64]struct{},
) bool {
	switch row.TableName {
	case personmerge.IdentityMatchCandidatesTableName:
		_, skip := unsupportedCandidates[row.RowID]
		return skip
	case personmerge.IdentityMatchCandidateSourcesTableName:
		_, skip := unsupportedCandidates[personSplitSnapshotRowInteger(row, "candidate_id")]
		return skip
	case personmerge.IdentityMatchEvidenceTableName:
		_, candidateUnsupported := unsupportedCandidates[personSplitSnapshotRowInteger(row, "candidate_id")]
		_, evidenceUnsupported := unsupportedEvidence[row.RowID]
		return candidateUnsupported || evidenceUnsupported
	case personmerge.IdentityMatchEvidenceSourcesTableName:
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
	personmerge.PersonRelationshipsTableName: {
		{column: "relationship_type_id", table: "relationship_types", key: "id"},
	},
	personmerge.IdentityMatchCandidateSourcesTableName: {
		{column: dbschema.SourceIDColumnName, table: "sources", key: "id"},
	},
	personmerge.IdentityMatchEvidenceSourcesTableName: {
		{column: dbschema.SourceIDColumnName, table: "sources", key: "id"},
	},
}

var personSplitSnapshotColumnDependencies = map[string]map[string]personSplitSnapshotDependency{
	personmerge.PersonRelationshipReviewsTableName: {
		"accepted_relationship_id": {
			column: "accepted_relationship_id", table: personmerge.PersonRelationshipsTableName, key: "id",
		},
		"matched_person_id": {
			column: "matched_person_id", table: "persons", key: "id",
		},
	},
	personmerge.IdentityMatchCandidatesTableName: {
		"service_id": {
			column: "service_id", table: "communication_services", key: "id",
		},
	},
}

func (s *Store) personSplitSnapshotDependenciesPresentTx(
	ctx context.Context,
	tx *loggedTx,
	row personmerge.Row,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (bool, error) {
	for _, dependency := range personSplitSnapshotDependencies[row.TableName] {
		value := personSplitSnapshotRowInteger(row, dependency.column)
		if value <= 0 {
			return false, fmt.Errorf("%w: missing %s dependency %q",
				personmerge.ErrSnapshotCorrupt, row.TableName, dependency.column)
		}
		var present bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+
			dbschema.QuoteIdentifier(dependency.table)+` WHERE `+
			dbschema.QuoteIdentifier(dependency.key)+` = ?)`, value).Scan(&present); err != nil {
			return false, fmt.Errorf("inspect %s split dependency %s: %w",
				row.TableName, dependency.column, err)
		}
		if !present {
			return false, nil
		}
	}
	spec, ok := personmerge.Lookup(row.TableName)
	if !ok {
		return false, fmt.Errorf("%w: unregistered split table %q",
			personmerge.ErrInvalid, row.TableName)
	}
	for _, reference := range spec.PersonReferences {
		if reference.Kind == personmerge.Polymorphic &&
			personmerge.RowText(row, reference.KindColumn) != reference.KindValue {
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
	row personmerge.Row,
	column personmerge.Column,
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
		dbschema.QuoteIdentifier(dependency.table)+` WHERE `+
		dbschema.QuoteIdentifier(dependency.key)+` = ?)`, *column.Value.Integer).Scan(&present); err != nil {
		return false, fmt.Errorf("inspect %s split column dependency %s: %w",
			row.TableName, dependency.column, err)
	}
	return present, nil
}

func (s *Store) personSplitSnapshotRecordTargetPresentTx(
	ctx context.Context,
	tx *loggedTx,
	row personmerge.Row,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
) (bool, error) {
	if (row.TableName != personmerge.PersonAttributeValuesTableName &&
		row.TableName != "organization_attribute_values") ||
		personmerge.RowText(row, "value_record_type") != "person" {
		return true, nil
	}
	targetID := personSplitSnapshotRowInteger(row, "value_record_id")
	if targetID <= 0 {
		return false, fmt.Errorf("%w: missing %s record target",
			personmerge.ErrSnapshotCorrupt, row.TableName)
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
	return (table == personmerge.PersonRelationshipReviewsTableName && column == "matched_person_id") ||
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
	case personmerge.IdentityMatchCandidatesTableName, personmerge.PersonRelationshipsTableName, personmerge.PersonAttributeValuesTableName:
		return 10
	case "identity_match_candidate_redirects", personmerge.IdentityMatchCandidateSourcesTableName,
		personmerge.IdentityMatchEvidenceTableName, personmerge.PersonRelationshipReviewsTableName,
		personmerge.ReviewCandidatesTableName:
		return 20
	case personmerge.IdentityMatchEvidenceSourcesTableName:
		return 30
	default:
		return 15
	}
}

func (s *Store) restoreExistingPersonSplitRowTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID int64,
	journal personSplitJournalRow,
	row personmerge.Row,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
	deferredReactivations *[]deferredReferenceReactivation,
) (PersonMergeRowRef, bool, error) {
	spec, ok := personmerge.Lookup(row.TableName)
	if !ok {
		return PersonMergeRowRef{}, false, fmt.Errorf("%w: unregistered split table %q", personmerge.ErrInvalid, row.TableName)
	}
	where, whereArgs, err := personmerge.CurrentRowWhere(spec, journal.currentRowID, journal.currentKey)
	if err != nil {
		return PersonMergeRowRef{}, false, err
	}
	currentRows, err := personmerge.CaptureQuery(ctx, tx, spec,
		`SELECT * FROM `+dbschema.QuoteIdentifier(row.TableName)+` WHERE `+where,
		whereArgs, absorbedSnapshotID)
	if err != nil {
		return PersonMergeRowRef{}, false, err
	}
	if len(currentRows) == 0 {
		// A supported post-merge deletion is user state, not merge damage.
		// Leave the row absent and close its journal entry below.
		return PersonMergeRowRef{}, false, nil
	}
	if len(currentRows) != 1 {
		return PersonMergeRowRef{}, false, fmt.Errorf("%w: current %s row is missing", personmerge.ErrSplitParticipants, row.TableName)
	}
	recordTargetPresent, err := s.personSplitSnapshotRecordTargetPresentTx(
		ctx, tx, row, sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID,
	)
	if err != nil {
		return PersonMergeRowRef{}, false, err
	}
	currentByName := personSplitSnapshotColumnsByName(currentRows[0].Columns)
	postByName := map[string]personmerge.Value{}
	if journal.postMergeJSON.Valid {
		var post personmerge.Row
		if err := json.Unmarshal([]byte(journal.postMergeJSON.String), &post); err != nil {
			return PersonMergeRowRef{}, false, fmt.Errorf("%w: decode %s post-merge row: %w",
				personmerge.ErrSnapshotCorrupt, row.TableName, err)
		}
		postByName = personSplitSnapshotColumnsByName(post.Columns)
	}
	closedByLaterMergeDedup, err := s.rowClosedByLaterMergeDeduplicationTx(
		ctx, tx, mergeID, row.TableName, journal.currentRowID, currentByName,
	)
	if err != nil {
		return PersonMergeRowRef{}, false, err
	}
	keyColumns := make(map[string]struct{}, len(spec.KeyNames()))
	for _, name := range spec.KeyNames() {
		keyColumns[name] = struct{}{}
	}
	assignments := make([]string, 0, len(row.Columns))
	args := make([]any, 0, len(row.Columns)+3)
	assignedValues := make(map[string]any, len(row.Columns))
	for _, column := range row.Columns {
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
			return PersonMergeRowRef{}, false, err
		}
		if !dependencyPresent {
			continue
		}
		value, restore, personReference, err := s.personSplitExistingColumnValueTx(
			ctx, tx, column, row, spec, sourceID, newPersonID,
			survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
		)
		if err != nil {
			return PersonMergeRowRef{}, false, err
		}
		if restore && personReference && journal.postMergeJSON.Valid {
			postValue, hasPost := postByName[column.Name]
			currentValue, hasCurrent := currentByName[column.Name]
			if hasPost && hasCurrent && !reflect.DeepEqual(currentValue, postValue) {
				restore = false
			}
		}
		// When a person-reference column belongs to neither merged person in
		// the pre-merge snapshot nor the split endpoints today (for example,
		// after another merge on the opposite end of a link was already split
		// and rebased this journal), leave that endpoint alone.
		if restore && personReference && column.Value.Integer != nil &&
			*column.Value.Integer != survivorSnapshotID && *column.Value.Integer != absorbedSnapshotID {
			if currentValue, hasCurrent := currentByName[column.Name]; hasCurrent && currentValue.Integer != nil &&
				*currentValue.Integer != sourceID && *currentValue.Integer != newPersonID {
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
				value = personmerge.SQLValue(column.Value)
				restore = true
			}
			// If a later enclosing merge closed this reference row solely as a
			// self-reference or duplicate inbound reference, or an earlier
			// split transferred deduplication ownership to this merge,
			// reactivate it when splitting separates the two people again.
			isPersonRefTable := row.TableName == personmerge.PersonAttributeValuesTableName ||
				row.TableName == organizationAttributeValuesTableName
			transferredDedup := isPersonRefTable &&
				journal.action == personMergeActionDeduplicated &&
				personSplitEffectiveRecordType(currentByName, assignedValues) == "person" &&
				hasPost && (reflect.DeepEqual(currentValue, postValue) || postValue.Kind == personmerge.Null)
			if !restore && recordTargetPresent &&
				(column.Name == "active_until" || column.Name == "superseded_at") &&
				hasCurrent && currentValue.Kind != personmerge.Null &&
				((closedByLaterMergeDedup && column.Value.Kind == personmerge.Null) || transferredDedup) {
				value = nil
				restore = true
			}
		}
		if !restore || (row.TableName == "carddav_resources" && column.Name == "local_hash") {
			continue
		}
		assignments = append(assignments, dbschema.QuoteIdentifier(column.Name)+" = ?")
		args = append(args, value)
		assignedValues[column.Name] = value
	}
	// Guard person-reference attribute reactivation: never reactivate a
	// self-reference, never resurrect a deduplicated link whose surviving
	// merged link was deliberately cleared, and never create a duplicate active
	// link when another active merge still keeps both links colliding. For
	// multi-value attributes whose ordinal slot is already occupied on the
	// owner, move the reactivated row to the next free ordinal.
	deferredDueToDuplicate := false
	if row.TableName == personmerge.PersonAttributeValuesTableName ||
		row.TableName == organizationAttributeValuesTableName {
		assignments, args, deferredDueToDuplicate, err = s.reconcileSplitReferenceReactivationTx(
			ctx, tx, row.TableName, journal.currentRowID, currentByName,
			assignments, args, assignedValues, deferredReactivations,
		)
		if err != nil {
			return PersonMergeRowRef{}, false, err
		}
	}
	if deferredDueToDuplicate && journal.currentRowID.Valid {
		if err := s.transferDeduplicatedReferenceToActiveMergesTx(
			ctx, tx, mergeID, row.TableName, journal.currentRowID.Int64,
		); err != nil {
			return PersonMergeRowRef{}, false, err
		}
	}
	if personSplitRevisionedTable(row.TableName) {
		assignments = append(assignments,
			"revision = revision + 1", "updated_at = "+s.dialect.Now())
	}
	if len(assignments) == 0 {
		return PersonMergeRowRef{}, false, nil
	}
	if conflictRef, hasConflict, err := s.findActiveAttributeSlotConflictTx(
		ctx, tx, row.TableName, journal.currentRowID, currentByName, assignedValues,
	); err != nil {
		return PersonMergeRowRef{}, false, err
	} else if hasConflict {
		return conflictRef, true, nil
	}
	args = append(args, whereArgs...)
	result, err := tx.ExecContext(ctx, `UPDATE `+dbschema.QuoteIdentifier(row.TableName)+
		` SET `+strings.Join(assignments, ", ")+` WHERE `+where, args...)
	if err != nil {
		return PersonMergeRowRef{}, false, fmt.Errorf("restore split row %s: %w", row.TableName, err)
	}
	if changed, err := result.RowsAffected(); err != nil {
		return PersonMergeRowRef{}, false, fmt.Errorf("count restored split row %s: %w", row.TableName, err)
	} else if changed != 1 {
		return PersonMergeRowRef{}, false, fmt.Errorf("%w: current %s row is missing", personmerge.ErrSplitParticipants, row.TableName)
	}
	if deferredReactivations != nil &&
		(row.TableName == personmerge.PersonAttributeValuesTableName || row.TableName == organizationAttributeValuesTableName) {
		if item, ok := buildDeferredReferenceReactivation(mergeID, row.TableName, currentByName, assignedValues); ok {
			*deferredReactivations = append(*deferredReactivations, item)
		}
	}
	return PersonMergeRowRef{}, false, nil
}

func personSplitEffectiveInt64(
	currentByName map[string]personmerge.Value, assignedValues map[string]any, col string,
) (int64, bool) {
	if val, ok := assignedValues[col]; ok {
		if n, ok := val.(int64); ok {
			return n, true
		}
		return 0, false
	}
	v, ok := currentByName[col]
	if ok && v.Integer != nil {
		return *v.Integer, true
	}
	return 0, false
}

func personSplitEffectiveRecordType(
	currentByName map[string]personmerge.Value, assignedValues map[string]any,
) string {
	if val, ok := assignedValues["value_record_type"]; ok {
		if s, ok := val.(string); ok {
			return s
		}
		return ""
	}
	if v, ok := currentByName["value_record_type"]; ok && v.Text != nil {
		return *v.Text
	}
	return ""
}

func personSplitEffectiveNil(
	currentByName map[string]personmerge.Value, assignedValues map[string]any, col string,
) bool {
	if val, ok := assignedValues[col]; ok {
		return val == nil
	}
	v, ok := currentByName[col]
	return !ok || v.Kind == personmerge.Null
}

func personSplitRowCurrentlyClosed(currentByName map[string]personmerge.Value) bool {
	if v, ok := currentByName["active_until"]; ok && v.Kind != personmerge.Null {
		return true
	}
	if v, ok := currentByName["superseded_at"]; ok && v.Kind != personmerge.Null {
		return true
	}
	return false
}

func (s *Store) activePersonReferenceExistsTx(
	ctx context.Context,
	tx *loggedTx,
	tableName string,
	ownerID, definitionID, targetID, excludeRowID int64,
) (bool, error) {
	ownerCol := "person_id"
	if tableName == organizationAttributeValuesTableName {
		ownerCol = "organization_id"
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM `+dbschema.QuoteIdentifier(tableName)+`
		WHERE `+ownerCol+` = ? AND definition_id = ?
		  AND value_record_type = 'person' AND value_record_id = ?
		  AND active_until IS NULL AND superseded_at IS NULL
		  AND id <> ?
	)`, ownerID, definitionID, targetID, excludeRowID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check active person reference on %s: %w", tableName, err)
	}
	return exists, nil
}

func (s *Store) reconcileSplitReferenceReactivationTx(
	ctx context.Context,
	tx *loggedTx,
	tableName string,
	currentRowID sql.NullInt64,
	currentByName map[string]personmerge.Value,
	assignments []string,
	args []any,
	assignedValues map[string]any,
	deferredReactivations *[]deferredReferenceReactivation,
) ([]string, []any, bool, error) {
	if !currentRowID.Valid || personSplitEffectiveRecordType(currentByName, assignedValues) != "person" {
		return assignments, args, false, nil
	}
	if !personSplitRowCurrentlyClosed(currentByName) {
		return assignments, args, false, nil
	}
	if !personSplitEffectiveNil(currentByName, assignedValues, "active_until") ||
		!personSplitEffectiveNil(currentByName, assignedValues, "superseded_at") {
		return assignments, args, false, nil
	}
	ownerCol := "person_id"
	if tableName == organizationAttributeValuesTableName {
		ownerCol = "organization_id"
	}
	effectiveOwner, okEffOwner := personSplitEffectiveInt64(currentByName, assignedValues, ownerCol)
	effectiveTarget, okEffTarget := personSplitEffectiveInt64(currentByName, assignedValues, "value_record_id")
	effectiveDef, okEffDef := personSplitEffectiveInt64(currentByName, assignedValues, "definition_id")
	if !okEffOwner || !okEffTarget || !okEffDef {
		return assignments, args, false, nil
	}
	if tableName == personmerge.PersonAttributeValuesTableName && effectiveOwner == effectiveTarget {
		assignments, args = dropSplitAssignments(assignments, args, assignedValues, "active_until", "superseded_at")
		return assignments, args, false, nil
	}
	curOwnerVal, hasCurOwner := currentByName[ownerCol]
	curTargetVal, hasCurTarget := currentByName["value_record_id"]
	curDefVal, hasCurDef := currentByName["definition_id"]
	if hasCurOwner && curOwnerVal.Integer != nil &&
		hasCurTarget && curTargetVal.Integer != nil &&
		hasCurDef && curDefVal.Integer != nil {
		isSelfRefClosure := tableName == personmerge.PersonAttributeValuesTableName &&
			*curOwnerVal.Integer == *curTargetVal.Integer
		if !isSelfRefClosure {
			survivingActive := hasDeferredReferenceReactivation(
				deferredReactivations, tableName,
				*curOwnerVal.Integer, *curDefVal.Integer, *curTargetVal.Integer,
			)
			if !survivingActive {
				var err error
				survivingActive, err = s.activePersonReferenceExistsTx(
					ctx, tx, tableName, *curOwnerVal.Integer, *curDefVal.Integer,
					*curTargetVal.Integer, currentRowID.Int64,
				)
				if err != nil {
					return nil, nil, false, err
				}
			}
			if !survivingActive {
				assignments, args = dropSplitAssignments(assignments, args, assignedValues, "active_until", "superseded_at")
				return assignments, args, false, nil
			}
		}
	}
	restoredDuplicate, err := s.activePersonReferenceExistsTx(
		ctx, tx, tableName, effectiveOwner, effectiveDef, effectiveTarget, currentRowID.Int64,
	)
	if err != nil {
		return nil, nil, false, err
	}
	if restoredDuplicate {
		assignments, args = dropSplitAssignments(assignments, args, assignedValues, "active_until", "superseded_at")
		return assignments, args, true, nil
	}
	effectiveOrd, okOrd := personSplitEffectiveInt64(currentByName, assignedValues, "ordinal")
	if !okOrd {
		return assignments, args, false, nil
	}
	quotedTable := dbschema.QuoteIdentifier(tableName)
	var slotTaken bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM `+quotedTable+`
		WHERE `+ownerCol+` = ? AND definition_id = ? AND ordinal = ?
		  AND active_until IS NULL AND superseded_at IS NULL AND id <> ?
	)`, effectiveOwner, effectiveDef, effectiveOrd, currentRowID.Int64).Scan(&slotTaken); err != nil {
		return nil, nil, false, fmt.Errorf("check reactivation slot in %s: %w", tableName, err)
	}
	if !slotTaken {
		return assignments, args, false, nil
	}
	var cardinality string
	if err := tx.QueryRowContext(ctx,
		`SELECT cardinality FROM attribute_definitions WHERE id = ?`, effectiveDef,
	).Scan(&cardinality); err != nil {
		return nil, nil, false, fmt.Errorf("load attribute cardinality for %s reactivation: %w", tableName, err)
	}
	if cardinality != string(AttributeCardinalityMulti) {
		return assignments, args, false, nil
	}
	var maxOrd int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(ordinal), -1) FROM `+quotedTable+`
		WHERE `+ownerCol+` = ? AND definition_id = ?
		  AND active_until IS NULL AND superseded_at IS NULL`,
		effectiveOwner, effectiveDef).Scan(&maxOrd); err != nil {
		return nil, nil, false, fmt.Errorf("read max ordinal for %s reactivation: %w", tableName, err)
	}
	nextOrd := maxOrd + 1
	assignments, args = dropSplitAssignments(assignments, args, assignedValues, "ordinal")
	assignments = append(assignments, dbschema.QuoteIdentifier("ordinal")+" = ?")
	args = append(args, nextOrd)
	assignedValues["ordinal"] = nextOrd
	return assignments, args, false, nil
}

func hasDeferredReferenceReactivation(
	items *[]deferredReferenceReactivation,
	tableName string, ownerID, definitionID, targetID int64,
) bool {
	if items == nil {
		return false
	}
	for _, item := range *items {
		if item.tableName == tableName &&
			item.ownerID == ownerID &&
			item.definitionID == definitionID &&
			item.targetID == targetID {
			return true
		}
	}
	return false
}

// transferDeduplicatedReferenceToActiveMergesTx hands deduplication ownership
// for a closed person-reference row to any still-active unsplit merges that
// also touched that row, when the current split kept it closed solely because
// another active merge still keeps its restored endpoints colliding with an
// active link.
func (s *Store) transferDeduplicatedReferenceToActiveMergesTx(
	ctx context.Context, tx *loggedTx, splitMergeID int64, tableName string, currentRowID int64,
) error {
	if _, err := tx.ExecContext(ctx, `UPDATE person_merge_rows
		SET action = ?
		WHERE table_name = ?
		  AND current_row_id = ?
		  AND split_id IS NULL
		  AND merge_id <> ?
		  AND action <> ?
		  AND merge_id IN (
			SELECT id FROM person_merges WHERE current_person_id IS NOT NULL
		  )`,
		personMergeActionDeduplicated, tableName, currentRowID,
		splitMergeID, personMergeActionDeduplicated,
	); err != nil {
		return fmt.Errorf("transfer deduplicated %s row %d to active merges: %w",
			tableName, currentRowID, err)
	}
	return nil
}

func dropSplitAssignments(
	assignments []string, args []any, assignedValues map[string]any, dropCols ...string,
) ([]string, []any) {
	drop := make(map[string]struct{}, len(dropCols))
	for _, col := range dropCols {
		drop[dbschema.QuoteIdentifier(col)+" = ?"] = struct{}{}
		delete(assignedValues, col)
	}
	keptAssign := make([]string, 0, len(assignments))
	keptArgs := make([]any, 0, len(args))
	for i, assign := range assignments {
		if _, skip := drop[assign]; skip {
			continue
		}
		keptAssign = append(keptAssign, assign)
		keptArgs = append(keptArgs, args[i])
	}
	return keptAssign, keptArgs
}

// buildDeferredReferenceReactivation returns a deferred reactivation request
// when an active person-reference attribute moved off its pre-split
// (owner, target) pair during this split (either because its owner moved or its
// target repointed). Closed/cleared references must never resurrect
// deduplicated copies.
func buildDeferredReferenceReactivation(
	mergeID int64,
	tableName string,
	currentByName map[string]personmerge.Value,
	assignedValues map[string]any,
) (deferredReferenceReactivation, bool) {
	if personSplitEffectiveRecordType(currentByName, assignedValues) != "person" {
		return deferredReferenceReactivation{}, false
	}
	if personSplitRowCurrentlyClosed(currentByName) {
		return deferredReferenceReactivation{}, false
	}
	ownerCol := "person_id"
	if tableName == organizationAttributeValuesTableName {
		ownerCol = "organization_id"
	}
	curOwner, okCurOwner := currentByName[ownerCol]
	curTarget, okCurTarget := currentByName["value_record_id"]
	curDef, okCurDef := currentByName["definition_id"]
	if !okCurOwner || curOwner.Integer == nil ||
		!okCurTarget || curTarget.Integer == nil ||
		!okCurDef || curDef.Integer == nil {
		return deferredReferenceReactivation{}, false
	}
	effOwner, okEffOwner := personSplitEffectiveInt64(currentByName, assignedValues, ownerCol)
	effTarget, okEffTarget := personSplitEffectiveInt64(currentByName, assignedValues, "value_record_id")
	if !okEffOwner || !okEffTarget {
		return deferredReferenceReactivation{}, false
	}
	if effOwner == *curOwner.Integer && effTarget == *curTarget.Integer {
		return deferredReferenceReactivation{}, false
	}
	return deferredReferenceReactivation{
		mergeID:      mergeID,
		tableName:    tableName,
		ownerID:      *curOwner.Integer,
		definitionID: *curDef.Integer,
		targetID:     *curTarget.Integer,
	}, true
}

func (s *Store) runDeferredReferenceReactivationsTx(
	ctx context.Context,
	tx *loggedTx,
	items []deferredReferenceReactivation,
	selection personSplitLineageSelection,
	unrestored *[]PersonMergeRowRef,
) error {
	type dedupKey struct {
		tableName    string
		ownerID      int64
		definitionID int64
		targetID     int64
	}
	seen := make(map[dedupKey]struct{}, len(items))
	for _, item := range items {
		key := dedupKey{
			tableName:    item.tableName,
			ownerID:      item.ownerID,
			definitionID: item.definitionID,
			targetID:     item.targetID,
		}
		if _, done := seen[key]; done {
			continue
		}
		seen[key] = struct{}{}
		if err := s.reactivateDeduplicatedReferenceTx(ctx, tx, item, selection, unrestored); err != nil {
			return err
		}
	}
	return nil
}

// reactivateDeduplicatedReferenceTx restores a closed person-reference row
// from another still-active merge (on either end of the link) after split
// restorations and merge transfers complete, provided no active reference
// remains for (owner, definition, target), the restored link would not be a
// self-reference, and no other active merge still suppresses that row.
func (s *Store) reactivateDeduplicatedReferenceTx(
	ctx context.Context,
	tx *loggedTx,
	item deferredReferenceReactivation,
	selection personSplitLineageSelection,
	unrestored *[]PersonMergeRowRef,
) error {
	if item.tableName == personmerge.PersonAttributeValuesTableName && item.ownerID == item.targetID {
		return nil
	}
	ownerCol := "person_id"
	selfGuard := " AND v.person_id <> v.value_record_id"
	if item.tableName == organizationAttributeValuesTableName {
		ownerCol = "organization_id"
		selfGuard = ""
	}
	quotedTable := dbschema.QuoteIdentifier(item.tableName)
	var alreadyActive bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM `+quotedTable+`
		WHERE `+ownerCol+` = ? AND definition_id = ?
		  AND value_record_type = 'person' AND value_record_id = ?
		  AND active_until IS NULL AND superseded_at IS NULL
	)`, item.ownerID, item.definitionID, item.targetID).Scan(&alreadyActive); err != nil {
		return fmt.Errorf("check remaining person reference on %s: %w", item.tableName, err)
	}
	if alreadyActive {
		return nil
	}
	var candidateID int64
	var candidateOrd int64
	err := tx.QueryRowContext(ctx, `SELECT v.id, v.ordinal
		FROM `+quotedTable+` v
		JOIN person_merge_rows r ON r.table_name = ? AND r.current_row_id = v.id
		JOIN person_merges m ON m.id = r.merge_id
		WHERE m.current_person_id IS NOT NULL
		  AND m.id <> ?
		  AND r.action = 'deduplicated'
		  AND r.split_id IS NULL
		  AND v.`+ownerCol+` = ?
		  AND v.definition_id = ?
		  AND v.value_record_type = 'person'
		  AND v.value_record_id = ?
		  AND (v.active_until IS NOT NULL OR v.superseded_at IS NOT NULL)`+selfGuard+`
		ORDER BY m.id ASC, v.id ASC
		LIMIT 1`,
		item.tableName, item.mergeID,
		item.ownerID, item.definitionID, item.targetID,
	).Scan(&candidateID, &candidateOrd)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find deduplicated person reference in %s: %w", item.tableName, err)
	}
	var slotTaken bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM `+quotedTable+`
		WHERE `+ownerCol+` = ? AND definition_id = ? AND ordinal = ?
		  AND active_until IS NULL AND superseded_at IS NULL
	)`, item.ownerID, item.definitionID, candidateOrd).Scan(&slotTaken); err != nil {
		return fmt.Errorf("check slot for reactivated person reference in %s: %w", item.tableName, err)
	}
	if slotTaken {
		var cardinality string
		if err := tx.QueryRowContext(ctx,
			`SELECT cardinality FROM attribute_definitions WHERE id = ?`, item.definitionID,
		).Scan(&cardinality); err != nil {
			return fmt.Errorf("load cardinality for reactivated person reference in %s: %w", item.tableName, err)
		}
		if cardinality != string(AttributeCardinalityMulti) {
			if selection.exact && unrestored != nil {
				id := candidateID
				*unrestored = append(*unrestored, PersonMergeRowRef{
					TableName:     item.tableName,
					OriginalRowID: &id,
					OriginalKey:   strconv.FormatInt(candidateID, 10),
					Action:        personMergeActionDeduplicated,
				})
			}
			return nil
		}
		var maxOrd int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(ordinal), -1) FROM `+quotedTable+`
			WHERE `+ownerCol+` = ? AND definition_id = ?
			  AND active_until IS NULL AND superseded_at IS NULL`,
			item.ownerID, item.definitionID).Scan(&maxOrd); err != nil {
			return fmt.Errorf("read max ordinal for reactivated person reference in %s: %w", item.tableName, err)
		}
		candidateOrd = maxOrd + 1
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+quotedTable+`
		SET ordinal = ?, active_until = NULL, superseded_at = NULL
		WHERE id = ?`, candidateOrd, candidateID); err != nil {
		return fmt.Errorf("reactivate deduplicated person reference %d in %s: %w", candidateID, item.tableName, err)
	}
	return nil
}

// findActiveAttributeSlotConflictTx detects when reactivating a closed
// attribute row would collide with a newer active row occupying the same
// (owner_id, definition_id, ordinal) unique slot.
func (s *Store) findActiveAttributeSlotConflictTx(
	ctx context.Context,
	tx *loggedTx,
	tableName string,
	currentRowID sql.NullInt64,
	currentByName map[string]personmerge.Value,
	assignedValues map[string]any,
) (PersonMergeRowRef, bool, error) {
	if !currentRowID.Valid {
		return PersonMergeRowRef{}, false, nil
	}
	var ownerCol string
	switch tableName {
	case personmerge.PersonAttributeValuesTableName:
		ownerCol = "person_id"
	case organizationAttributeValuesTableName:
		ownerCol = "organization_id"
	default:
		return PersonMergeRowRef{}, false, nil
	}
	effectiveNil := func(col string) bool {
		if val, ok := assignedValues[col]; ok {
			return val == nil
		}
		v, ok := currentByName[col]
		return !ok || v.Kind == personmerge.Null
	}
	if !effectiveNil("active_until") || !effectiveNil("superseded_at") {
		return PersonMergeRowRef{}, false, nil
	}
	ownerID, okOwner := personSplitEffectiveInt64(currentByName, assignedValues, ownerCol)
	defID, okDef := personSplitEffectiveInt64(currentByName, assignedValues, "definition_id")
	ordinal, okOrd := personSplitEffectiveInt64(currentByName, assignedValues, "ordinal")
	if !okOwner || !okDef || !okOrd {
		return PersonMergeRowRef{}, false, nil
	}
	var conflictID int64
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM `+dbschema.QuoteIdentifier(tableName)+`
		WHERE `+ownerCol+` = ? AND definition_id = ? AND ordinal = ?
		  AND active_until IS NULL AND superseded_at IS NULL AND id <> ?
		ORDER BY id DESC LIMIT 1`,
		ownerID, defID, ordinal, currentRowID.Int64,
	).Scan(&conflictID)
	if errors.Is(err, sql.ErrNoRows) {
		return PersonMergeRowRef{}, false, nil
	}
	if err != nil {
		return PersonMergeRowRef{}, false, fmt.Errorf("check active attribute slot conflict in %s: %w", tableName, err)
	}
	return PersonMergeRowRef{
		TableName:     tableName,
		OriginalRowID: &conflictID,
		OriginalKey:   strconv.FormatInt(conflictID, 10),
		Action:        "post_merge_edit",
	}, true, nil
}

func (s *Store) rowClosedByLaterMergeDeduplicationTx(
	ctx context.Context,
	tx *loggedTx,
	mergeID int64,
	tableName string,
	currentRowID sql.NullInt64,
	currentByName map[string]personmerge.Value,
) (bool, error) {
	if !currentRowID.Valid ||
		(tableName != personmerge.PersonAttributeValuesTableName && tableName != organizationAttributeValuesTableName) {
		return false, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.post_merge_row_json
		FROM person_merge_rows r
		JOIN person_merges m ON m.id = r.merge_id
		WHERE m.current_person_id IS NOT NULL
		  AND m.id > ?
		  AND r.table_name = ?
		  AND r.current_row_id = ?
		  AND r.action = 'deduplicated'
		  AND r.split_id IS NULL
		ORDER BY m.id ASC`, mergeID, tableName, currentRowID.Int64)
	if err != nil {
		return false, fmt.Errorf("check later merge deduplication for %s row %d: %w", tableName, currentRowID.Int64, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var postJSON sql.NullString
		if err := rows.Scan(&postJSON); err != nil {
			return false, fmt.Errorf("scan later merge deduplication for %s row %d: %w", tableName, currentRowID.Int64, err)
		}
		if !postJSON.Valid || postJSON.String == "" {
			return true, nil
		}
		var post personmerge.Row
		if err := json.Unmarshal([]byte(postJSON.String), &post); err != nil {
			return false, fmt.Errorf("%w: decode later deduplication %s post-merge row: %w",
				personmerge.ErrSnapshotCorrupt, tableName, err)
		}
		laterPostByName := personSplitSnapshotColumnsByName(post.Columns)
		if reflect.DeepEqual(currentByName["active_until"], laterPostByName["active_until"]) &&
			reflect.DeepEqual(currentByName["superseded_at"], laterPostByName["superseded_at"]) {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate later merge deduplication for %s row %d: %w", tableName, currentRowID.Int64, err)
	}
	return false, nil
}

func personSplitSnapshotColumnsByName(
	columns []personmerge.Column,
) map[string]personmerge.Value {
	result := make(map[string]personmerge.Value, len(columns))
	for _, column := range columns {
		result[column.Name] = column.Value
	}
	return result
}

func rebasePersonMergePostRowReferences(
	encoded sql.NullString,
	current personmerge.Row,
	spec personmerge.TableSpec,
	replacements map[int64]int64,
) (sql.NullString, bool, error) {
	if !encoded.Valid || encoded.String == "" {
		return encoded, false, nil
	}
	var post personmerge.Row
	if err := json.Unmarshal([]byte(encoded.String), &post); err != nil {
		return sql.NullString{}, false, fmt.Errorf("%w: decode rebased %s post-merge row: %w",
			personmerge.ErrSnapshotCorrupt, spec.TableName, err)
	}
	currentByName := personSplitSnapshotColumnsByName(current.Columns)
	changed := false
	for _, reference := range spec.PersonReferences {
		if reference.Kind == personmerge.Polymorphic &&
			personmerge.RowText(post, reference.KindColumn) != reference.KindValue {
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
	keyColumns := make([]personmerge.Column, 0, len(spec.KeyNames()))
	for _, name := range spec.KeyNames() {
		value, ok := postByName[name]
		if !ok {
			return sql.NullString{}, false, fmt.Errorf("%w: rebased %s post-merge key",
				personmerge.ErrSnapshotCorrupt, spec.TableName)
		}
		keyColumns = append(keyColumns, personmerge.Column{Name: name, Value: value})
	}
	rowKey, err := personmerge.CanonicalRowKey(keyColumns, spec.KeyNames())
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

func (s *Store) personSplitExistingColumnValueTx(
	ctx context.Context,
	tx *loggedTx,
	column personmerge.Column,
	row personmerge.Row,
	spec personmerge.TableSpec,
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
		if reference.Kind == personmerge.Polymorphic &&
			personmerge.RowText(row, reference.KindColumn) != reference.KindValue {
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
	row personmerge.Row,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) error {
	spec, ok := personmerge.Lookup(row.TableName)
	if !ok {
		return fmt.Errorf("%w: unregistered split table %q", personmerge.ErrInvalid, row.TableName)
	}
	if row.TableName == personmerge.IdentityMatchCandidatesTableName {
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
		columns = append(columns, dbschema.QuoteIdentifier(column.Name))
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
		if personSplitRevisionedTable(row.TableName) && column.Name == "revision" {
			revision, ok := value.(int64)
			if !ok {
				return fmt.Errorf("%w: invalid %s revision", personmerge.ErrSnapshotCorrupt, row.TableName)
			}
			value = revision + 1
		}
		args = append(args, value)
	}
	table := dbschema.QuoteIdentifier(row.TableName)
	insert := `INSERT INTO ` + table
	if s.IsPostgreSQL() && row.TableName != "person_fact_pin_events" {
		insert += ` (` + strings.Join(columns, ", ") + `) OVERRIDING SYSTEM VALUE`
	} else {
		insert += ` (` + strings.Join(columns, ", ") + `)`
	}
	insert += ` VALUES (` + placeholders(len(columns)) + `)`
	if _, err := tx.ExecContext(ctx, insert, args...); err != nil {
		return fmt.Errorf("recreate split row %s: %w", row.TableName, err)
	}
	return nil
}

func personSplitRevisionedTable(table string) bool {
	switch table {
	case "vcard_resource_envelopes", personmerge.PersonRelationshipsTableName, "employments":
		return true
	default:
		return false
	}
}

func (s *Store) personSplitSnapshotColumnValueTx(
	ctx context.Context,
	tx *loggedTx,
	column personmerge.Column,
	row personmerge.Row,
	spec personmerge.TableSpec,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
) (any, error) {
	value := personmerge.SQLValue(column.Value)
	for _, reference := range spec.PersonReferences {
		if reference.IDColumn != column.Name {
			continue
		}
		if reference.Kind == personmerge.Polymorphic &&
			personmerge.RowText(row, reference.KindColumn) != reference.KindValue {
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

func personSplitSnapshotRowInteger(row personmerge.Row, name string) int64 {
	for _, column := range row.Columns {
		if column.Name == name && column.Value.Integer != nil {
			return *column.Value.Integer
		}
	}
	return 0
}

type priorPersonMergeJournalRow struct {
	mergeID       int64
	originalRowID sql.NullInt64
	originalKey   string
	currentRowID  sql.NullInt64
	currentKey    sql.NullString
	action        string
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
	snapshotRow personmerge.Row,
	sourceID, newPersonID, survivorSnapshotID, absorbedSnapshotID int64,
	sourceUID, newUID string,
	replacement bool,
) error {
	spec, ok := personmerge.Lookup(journal.tableName)
	if !ok {
		return fmt.Errorf("%w: unregistered split table %q", personmerge.ErrInvalid, journal.tableName)
	}
	newRowID, newRowKey, exists, err := s.personSplitRestoredRowLocatorTx(
		ctx, tx, spec, snapshotRow, sourceID, newPersonID,
		survivorSnapshotID, absorbedSnapshotID, sourceUID, newUID,
	)
	if err != nil {
		return err
	}
	var rebasedCurrent *personmerge.Row
	if exists {
		where, args, err := personmerge.CurrentRowWhere(spec, newRowID, newRowKey)
		if err != nil {
			return err
		}
		currentRows, err := personmerge.CaptureQuery(ctx, tx, spec,
			`SELECT * FROM `+dbschema.QuoteIdentifier(spec.TableName)+` WHERE `+where,
			args, absorbedSnapshotID)
		if err != nil {
			return err
		}
		if len(currentRows) != 1 {
			return fmt.Errorf("%w: rebased %s row is missing",
				personmerge.ErrSplitParticipants, journal.tableName)
		}
		rebasedCurrent = &currentRows[0]
	}

	rows, err := tx.QueryContext(ctx, `SELECT merge_id, original_row_id,
		original_row_key, current_row_id, current_row_key, action, post_merge_row_json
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
			&item.mergeID, &item.originalRowID, &item.originalKey,
			&item.currentRowID, &item.currentKey, &item.action, &item.postMergeJSON,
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
		if (recreated && !lineageMatch) || (!recreated && !locatorMatch) {
			continue
		}
		action := "deleted_snapshot"
		var currentRowID, currentRowKey any
		if exists {
			action = "moved"
			if item.action == personMergeActionDeduplicated {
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
	var post personmerge.Row
	if err := json.Unmarshal([]byte(journal.postMergeJSON.String), &post); err != nil {
		return false, fmt.Errorf("%w: decode %s post-merge row: %w",
			personmerge.ErrSnapshotCorrupt, journal.tableName, err)
	}
	spec, _ := personmerge.Lookup(journal.tableName)
	where, args, err := personmerge.CurrentRowWhere(spec, journal.currentRowID, journal.currentKey)
	if err != nil {
		return false, err
	}
	current, err := personmerge.CaptureQuery(ctx, tx, spec,
		`SELECT * FROM `+dbschema.QuoteIdentifier(journal.tableName)+` WHERE `+where, args, 0)
	if err != nil {
		return false, err
	}
	if len(current) == 0 {
		return false, nil
	}
	if len(current) != 1 {
		return false, fmt.Errorf("%w: current %s row is ambiguous",
			personmerge.ErrSplitParticipants, journal.tableName)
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
	spec personmerge.TableSpec,
	row personmerge.Row,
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
		encoded, err := personMergeIntegerRowKey(spec.KeyNames(), restoredID)
		if err != nil {
			return sql.NullInt64{}, sql.NullString{}, false, err
		}
		return sql.NullInt64{Int64: restoredID, Valid: true},
			sql.NullString{String: encoded, Valid: true}, true, nil
	}
	columnsByName := make(map[string]personmerge.Column, len(row.Columns))
	for _, column := range row.Columns {
		columnsByName[column.Name] = column
	}
	keyNames := spec.KeyNames()
	keyColumns := make([]personmerge.Column, 0, len(keyNames))
	for _, name := range keyNames {
		column, ok := columnsByName[name]
		if !ok {
			return sql.NullInt64{}, sql.NullString{}, false,
				fmt.Errorf("%w: missing %s split key %q", personmerge.ErrSnapshotCorrupt, spec.TableName, name)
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
		normalized, err := personmerge.NormalizeValue(value, string(column.Value.Kind))
		if err != nil {
			return sql.NullInt64{}, sql.NullString{}, false,
				fmt.Errorf("%w: normalize %s split key: %w", personmerge.ErrSnapshotCorrupt, spec.TableName, err)
		}
		keyColumns = append(keyColumns, personmerge.Column{Name: name, Value: normalized})
	}
	encoded, err := personmerge.CanonicalRowKey(keyColumns, keyNames)
	if err != nil {
		return sql.NullInt64{}, sql.NullString{}, false, err
	}
	where, args, err := personmerge.RowKeyWhere(spec, encoded)
	if err != nil {
		return sql.NullInt64{}, sql.NullString{}, false, err
	}
	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM `+dbschema.QuoteIdentifier(spec.TableName)+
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
	spec personmerge.TableSpec,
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
	var post personmerge.Row
	if err := json.Unmarshal([]byte(prior.postMergeJSON.String), &post); err != nil {
		return false, fmt.Errorf("%w: decode prior %s post-merge row: %w",
			personmerge.ErrSnapshotCorrupt, spec.TableName, err)
	}
	postKey := post.RowKey
	if postKey == "" {
		columns := personSplitSnapshotColumnsByName(post.Columns)
		keyColumns := make([]personmerge.Column, 0, len(spec.KeyNames()))
		for _, name := range spec.KeyNames() {
			value, ok := columns[name]
			if !ok {
				return false, fmt.Errorf("%w: prior %s post-merge key",
					personmerge.ErrSnapshotCorrupt, spec.TableName)
			}
			keyColumns = append(keyColumns, personmerge.Column{Name: name, Value: value})
		}
		var err error
		postKey, err = personmerge.CanonicalRowKey(keyColumns, spec.KeyNames())
		if err != nil {
			return false, err
		}
	}
	return postKey == current.originalKey, nil
}

func (s *Store) preparePersonSplitDeduplicatedRowTx(
	ctx context.Context,
	tx *loggedTx,
	journal personSplitJournalRow,
	original personmerge.Row,
) (personmerge.Row, bool, error) {
	spec, ok := personmerge.Lookup(journal.tableName)
	if !ok {
		return original, false,
			fmt.Errorf("%w: unregistered split table %q", personmerge.ErrInvalid, journal.tableName)
	}
	where, args, err := personmerge.CurrentRowWhere(spec, journal.currentRowID, journal.currentKey)
	if err != nil {
		return original, false, err
	}
	currentRows, err := personmerge.CaptureQuery(ctx, tx, spec,
		`SELECT * FROM `+dbschema.QuoteIdentifier(journal.tableName)+` WHERE `+where,
		args, 0)
	if err != nil {
		return original, false, err
	}
	if len(currentRows) == 0 || !journal.postMergeJSON.Valid {
		return original, false, nil
	}
	if len(currentRows) != 1 {
		return original, false, fmt.Errorf("%w: current %s row is ambiguous",
			personmerge.ErrSplitParticipants, journal.tableName)
	}
	var post personmerge.Row
	if err := json.Unmarshal([]byte(journal.postMergeJSON.String), &post); err != nil {
		return original, false, fmt.Errorf("%w: decode deduplicated %s post-merge row: %w",
			personmerge.ErrSnapshotCorrupt, journal.tableName, err)
	}
	currentByName := personSplitSnapshotColumnsByName(currentRows[0].Columns)
	postByName := personSplitSnapshotColumnsByName(post.Columns)
	protected := make(map[string]struct{}, len(spec.KeyNames())+len(spec.PersonReferences)*2)
	for _, name := range spec.KeyNames() {
		protected[name] = struct{}{}
	}
	for _, reference := range spec.PersonReferences {
		protected[reference.IDColumn] = struct{}{}
		if reference.Kind == personmerge.Polymorphic {
			protected[reference.KindColumn] = struct{}{}
		}
	}
	for name := range protected {
		currentValue, hasCurrent := currentByName[name]
		postValue, hasPost := postByName[name]
		if hasCurrent != hasPost || (hasCurrent && !reflect.DeepEqual(currentValue, postValue)) {
			return original, false, nil
		}
	}
	reconciled := original
	reconciled.Columns = slices.Clone(original.Columns)
	for index := range reconciled.Columns {
		name := reconciled.Columns[index].Name
		if _, fixed := protected[name]; fixed || name == "updated_at" {
			continue
		}
		currentValue, hasCurrent := currentByName[name]
		postValue, hasPost := postByName[name]
		if hasCurrent && hasPost && !reflect.DeepEqual(currentValue, postValue) {
			reconciled.Columns[index].Value = currentValue
		}
	}
	return reconciled, true, nil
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
	revisions activityrecord.Revisions,
) error {
	contactIDs, err := s.reclassifyPersonActivityTx(
		ctx, tx, []int64{sourceID, newPersonID}, revisions,
	)
	if err != nil {
		return err
	}
	for _, personID := range contactIDs {
		if err := activityrecord.RecomputeContact(ctx, s.coreTx(tx), s.ActivityRules(), personID, revisions, true); err != nil {
			return err
		}
	}
	return nil
}
