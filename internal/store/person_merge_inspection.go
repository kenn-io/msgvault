package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/personmerge"
)

func (s *Store) ListPersonMergesContext(
	ctx context.Context, personID int64,
) ([]PersonMergeSummary, error) {
	return s.ListPersonMergesPageContext(ctx, personID, 100, 0)
}

func (s *Store) ListPersonMergesPageContext(
	ctx context.Context, personID int64, limit, offset int,
) ([]PersonMergeSummary, error) {
	if personID <= 0 {
		return nil, ErrPersonNotFound
	}
	if limit <= 0 {
		limit = 100
	}
	limit = min(limit, 500)
	if offset < 0 {
		offset = 0
	}
	result := []PersonMergeSummary{}
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		if _, err := s.getPersonTx(ctx, tx, personID); err != nil {
			return err
		}
		services, err := personMergeServicesTx(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT
			merge_record.id, merge_record.survivor_person_id_at_merge,
			merge_record.absorbed_person_id, merge_record.current_person_id,
			merge_record.survivor_uid, merge_record.absorbed_uid,
			merge_record.survivor_revision_before, merge_record.absorbed_revision_before,
			merge_record.survivor_revision_after, merge_record.actor,
			merge_record.snapshot_version, merge_record.snapshot_sha256, merge_record.created_at, merge_record.snapshot_blob,
			(SELECT COUNT(*) FROM person_merge_participants lineage_count
			 WHERE lineage_count.merge_id = merge_record.id),
			(SELECT COUNT(*) FROM person_merge_rows row_count
			 WHERE row_count.merge_id = merge_record.id),
			(SELECT COUNT(*) FROM person_splits split_count
			 WHERE split_count.merge_id = merge_record.id OR split_count.id IN (
				SELECT split_lineage.split_id FROM person_merge_participants split_lineage
				WHERE split_lineage.merge_id = merge_record.id)),
			(SELECT COUNT(*) FROM person_merge_review_candidates candidate_count
			 WHERE candidate_count.merge_id = merge_record.id AND candidate_count.state = 'pending')
			FROM person_merges merge_record
			WHERE merge_record.current_person_id = ?
			   OR EXISTS (
				SELECT 1 FROM person_splits split_record
				WHERE (split_record.merge_id = merge_record.id OR split_record.id IN (
					SELECT split_lineage.split_id FROM person_merge_participants split_lineage
					WHERE split_lineage.merge_id = merge_record.id))
				  AND (split_record.source_person_id = ? OR split_record.new_person_id = ?)
			   )
			   OR EXISTS (
				SELECT 1 FROM person_merge_participants lineage
				JOIN person_participants binding
				  ON binding.participant_id = lineage.participant_id
				WHERE lineage.merge_id = merge_record.id AND binding.person_id = ?
			   )
			ORDER BY merge_record.id DESC LIMIT ? OFFSET ?`,
			personID, personID, personID, personID, limit, offset)
		if err != nil {
			return fmt.Errorf("list person merge summaries: %w", err)
		}
		mergeIDs := []int64{}
		snapshotBlobs := [][]byte{}
		for rows.Next() {
			var summary PersonMergeSummary
			var currentID sql.NullInt64
			var snapshotBlob []byte
			if err := rows.Scan(
				&summary.Merge.ID, &summary.Merge.SurvivorPersonID,
				&summary.Merge.AbsorbedPersonID, &currentID,
				&summary.Merge.SurvivorVCardUID, &summary.Merge.AbsorbedVCardUID,
				&summary.Merge.SurvivorRevisionBefore, &summary.Merge.AbsorbedRevisionBefore,
				&summary.Merge.SurvivorRevisionAfter, &summary.Merge.Actor,
				&summary.Merge.SnapshotVersion, &summary.Merge.SnapshotSHA256,
				&summary.Merge.CreatedAt, &snapshotBlob, &summary.ParticipantCount, &summary.RowCount,
				&summary.SplitCount, &summary.PendingCandidateCount,
			); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan person merge summary: %w", err)
			}
			if currentID.Valid {
				summary.Merge.CurrentPersonID = &currentID.Int64
			}
			summary.RowActionCounts = map[string]int{}
			mergeIDs = append(mergeIDs, summary.Merge.ID)
			snapshotBlobs = append(snapshotBlobs, snapshotBlob)
			result = append(result, summary)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate person merge summaries: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close person merge summaries: %w", err)
		}
		for index, blob := range snapshotBlobs {
			result[index].Labels = personMergeRecordedLabels(blob, result[index].Merge.SnapshotSHA256, services, nil)
		}
		if len(mergeIDs) == 0 {
			return nil
		}
		actionRows, err := tx.QueryContext(ctx, `SELECT merge_id, action, COUNT(*)
			FROM person_merge_rows WHERE merge_id IN (`+
			placeholders(len(mergeIDs))+`)
			GROUP BY merge_id, action ORDER BY merge_id, action`,
			appendInt64Args(nil, mergeIDs)...)
		if err != nil {
			return fmt.Errorf("count person merge page row actions: %w", err)
		}
		summariesByID := make(map[int64]*PersonMergeSummary, len(result))
		for index := range result {
			summariesByID[result[index].Merge.ID] = &result[index]
		}
		for actionRows.Next() {
			var mergeID int64
			var action string
			var count int
			if err := actionRows.Scan(&mergeID, &action, &count); err != nil {
				_ = actionRows.Close()
				return fmt.Errorf("scan person merge page row action: %w", err)
			}
			summariesByID[mergeID].RowActionCounts[action] = count
		}
		if err := actionRows.Err(); err != nil {
			_ = actionRows.Close()
			return fmt.Errorf("iterate person merge page row actions: %w", err)
		}
		if err := actionRows.Close(); err != nil {
			return fmt.Errorf("close person merge page row actions: %w", err)
		}
		lineage, err := tx.QueryContext(ctx, `SELECT merge_id, participant_id, origin_side, split_id
			FROM person_merge_participants WHERE merge_id IN (`+placeholders(len(mergeIDs))+`) ORDER BY merge_id, participant_id`, appendInt64Args(nil, mergeIDs)...)
		if err != nil {
			return fmt.Errorf("list merge page participants: %w", err)
		}
		defer func() { _ = lineage.Close() }()
		var participantIDs []int64
		for lineage.Next() {
			var participant PersonMergeParticipant
			var splitID sql.NullInt64
			if err := lineage.Scan(&participant.MergeID, &participant.ParticipantID, &participant.OriginSide, &splitID); err != nil {
				return fmt.Errorf("scan merge page participant: %w", err)
			}
			if splitID.Valid {
				participant.SplitID = &splitID.Int64
			}
			labels := &summariesByID[participant.MergeID].Labels
			labels.Participants = append(labels.Participants, participant)
			participantIDs = append(participantIDs, participant.ParticipantID)
		}
		if err := lineage.Err(); err != nil {
			return err
		}
		if err := lineage.Close(); err != nil {
			return err
		}
		return s.loadPersonMergePageIdentities(ctx, tx, result, participantIDs)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) GetPersonMergeContext(
	ctx context.Context, mergeID int64,
) (*PersonMergeDetail, error) {
	if mergeID <= 0 {
		return nil, ErrPersonMergeNotFound
	}
	var detail *PersonMergeDetail
	var currentParticipantIDs []int64
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		merge, err := s.getPersonMergeTx(ctx, tx, mergeID)
		if err != nil {
			return err
		}
		participants, err := listPersonMergeParticipantsTx(ctx, tx, mergeID)
		if err != nil {
			return err
		}
		rows, err := listPersonMergeRowsTx(ctx, tx, mergeID)
		if err != nil {
			return err
		}
		splits, err := listPersonSplitsTx(ctx, tx, mergeID)
		if err != nil {
			return err
		}
		candidates, err := listPersonMergeReviewCandidatesTx(ctx, tx, mergeID)
		if err != nil {
			return err
		}
		var blob []byte
		if err := tx.QueryRowContext(ctx, `SELECT snapshot_blob FROM person_merges WHERE id = ?`, mergeID).Scan(&blob); err != nil {
			return err
		}
		if merge.CurrentPersonID != nil {
			current, err := s.getPersonTx(ctx, tx, *merge.CurrentPersonID)
			if err != nil {
				return err
			}
			currentParticipantIDs = current.ParticipantIDs
		}
		services, err := personMergeServicesTx(ctx, tx)
		if err != nil {
			return err
		}
		detail = &PersonMergeDetail{
			Labels: personMergeRecordedLabels(blob, merge.SnapshotSHA256, services, candidates),
			Merge:  *merge, Participants: participants, Rows: rows,
			Splits: splits, ReviewCandidates: candidates,
		}
		return s.loadPersonMergeIdentities(ctx, tx, &detail.Labels, currentParticipantIDs, detail.Participants, detail.Merge)
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func listPersonMergeParticipantsTx(
	ctx context.Context, tx *loggedTx, mergeID int64,
) ([]PersonMergeParticipant, error) {
	rows, err := tx.QueryContext(ctx, `SELECT merge_id, participant_id, origin_side, split_id
		FROM person_merge_participants WHERE merge_id = ? ORDER BY participant_id`, mergeID)
	if err != nil {
		return nil, fmt.Errorf("list person merge participants: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []PersonMergeParticipant{}
	for rows.Next() {
		var item PersonMergeParticipant
		var splitID sql.NullInt64
		if err := rows.Scan(&item.MergeID, &item.ParticipantID, &item.OriginSide, &splitID); err != nil {
			return nil, fmt.Errorf("scan person merge participant: %w", err)
		}
		if splitID.Valid {
			item.SplitID = &splitID.Int64
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person merge participants: %w", err)
	}
	return result, nil
}

func listPersonMergeRowsTx(
	ctx context.Context, tx *loggedTx, mergeID int64,
) ([]PersonMergeRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT merge_id, table_name, original_row_id,
		original_row_key, current_row_id, current_row_key, origin_side,
		provenance_kind, participant_id, action, snapshot_path, split_id
		FROM person_merge_rows WHERE merge_id = ? ORDER BY table_name, original_row_key`, mergeID)
	if err != nil {
		return nil, fmt.Errorf("list person merge rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []PersonMergeRow{}
	for rows.Next() {
		var item PersonMergeRow
		var originalID, currentID, participantID, splitID sql.NullInt64
		var currentKey sql.NullString
		if err := rows.Scan(
			&item.MergeID, &item.TableName, &originalID, &item.OriginalRowKey,
			&currentID, &currentKey, &item.OriginSide, &item.ProvenanceKind,
			&participantID, &item.Action, &item.SnapshotPath, &splitID,
		); err != nil {
			return nil, fmt.Errorf("scan person merge row: %w", err)
		}
		if originalID.Valid {
			item.OriginalRowID = &originalID.Int64
		}
		if currentID.Valid {
			item.CurrentRowID = &currentID.Int64
		}
		if currentKey.Valid {
			item.CurrentRowKey = &currentKey.String
		}
		if participantID.Valid {
			item.ParticipantID = &participantID.Int64
		}
		if splitID.Valid {
			item.SplitID = &splitID.Int64
		}
		result = append(result, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person merge rows: %w", err)
	}
	return result, nil
}

func listPersonSplitsTx(
	ctx context.Context, tx *loggedTx, mergeID int64,
) ([]PersonSplit, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, merge_id, source_person_id,
		new_person_id, new_person_uid, source_revision_before,
		source_revision_after, actor, is_exact_reversal, created_at
		FROM person_splits WHERE merge_id = ? OR id IN (
			SELECT lineage.split_id FROM person_merge_participants lineage
			WHERE lineage.merge_id = ?)
		ORDER BY id`, mergeID, mergeID)
	if err != nil {
		return nil, fmt.Errorf("list person splits: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []PersonSplit{}
	for rows.Next() {
		var split PersonSplit
		if err := rows.Scan(
			&split.ID, &split.MergeID, &split.SourcePersonID, &split.NewPersonID,
			&split.NewPersonUID, &split.SourceRevisionBefore, &split.SourceRevisionAfter,
			&split.Actor, &split.ExactReversal, &split.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan person split: %w", err)
		}
		result = append(result, split)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person splits: %w", err)
	}
	return result, nil
}

func (s *Store) GetPersonMergeSnapshotContext(
	ctx context.Context, mergeID int64,
) (*PersonMergeSnapshotResponse, error) {
	if mergeID <= 0 {
		return nil, ErrPersonMergeNotFound
	}
	var blob []byte
	var version int
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT snapshot_version, snapshot_sha256,
		snapshot_blob FROM person_merges WHERE id = ?`, mergeID).Scan(&version, &hash, &blob)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrPersonMergeNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("load person merge snapshot: %w", err)
	}
	snapshot, err := personmerge.Decode(blob, hash)
	if err != nil {
		return nil, err
	}
	canonical, err := json.Marshal(snapshot, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("encode person merge snapshot response: %w", err)
	}
	return &PersonMergeSnapshotResponse{
		Version: version, SHA256: hash, JSON: jsontext.Value(canonical),
	}, nil
}

func (s *Store) DecidePersonMergeCandidateContext(
	ctx context.Context, request PersonMergeCandidateDecisionRequest,
) (*PersonMergeCandidateDecisionResult, error) {
	request.Actor = strings.TrimSpace(request.Actor)
	if request.CandidateID <= 0 || request.PersonID <= 0 ||
		request.ExpectedPersonRevision <= 0 || request.Actor == "" ||
		(request.Decision != PersonMergeCandidateAccept &&
			request.Decision != PersonMergeCandidateReject) {
		return nil, personmerge.ErrInvalid
	}
	return retryContendedWrite(ctx, s, "decide person merge candidate",
		func() (*PersonMergeCandidateDecisionResult, error) {
			return s.decidePersonMergeCandidateOnce(ctx, request)
		})
}

func (s *Store) decidePersonMergeCandidateOnce(
	ctx context.Context, request PersonMergeCandidateDecisionRequest,
) (*PersonMergeCandidateDecisionResult, error) {
	var result *PersonMergeCandidateDecisionResult
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if err := s.lockAttributeDefinitionCatalogTx(ctx, tx, false); err != nil {
			return err
		}
		var revision int64
		err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`+
			s.dialect.SelectForUpdate(), request.PersonID).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("lock merge candidate person: %w", err)
		}
		candidate, err := getPersonMergeReviewCandidateTx(
			ctx, tx, request.CandidateID, s.dialect.SelectForUpdate())
		if err != nil {
			return err
		}
		wantedState := "accepted"
		if request.Decision == PersonMergeCandidateReject {
			wantedState = "rejected"
		}
		if candidate.PersonID != request.PersonID {
			return ErrPersonMergeCandidateState
		}
		if candidate.State == wantedState {
			result = &PersonMergeCandidateDecisionResult{
				PersonMergeReviewCandidate: *candidate, PersonRevision: revision,
			}
			return nil
		}
		if candidate.State != "pending" {
			return ErrPersonMergeCandidateState
		}
		if revision != request.ExpectedPersonRevision {
			return ErrPersonRevisionConflict
		}
		var resolutionID any
		if request.Decision == PersonMergeCandidateAccept {
			insertedID, err := s.acceptPersonMergeCandidateValueTx(ctx, tx, candidate, request.Actor)
			if err != nil {
				return err
			}
			resolutionID = insertedID
		}
		decisionResult, err := tx.ExecContext(ctx, `UPDATE person_merge_review_candidates SET
			state = ?, resolution_value_id = ?, reviewed_by = ?, reviewed_at = ?
			WHERE id = ? AND state = 'pending'`, wantedState, resolutionID,
			request.Actor, time.Now().UTC(), candidate.ID)
		if err != nil {
			return fmt.Errorf("decide person merge candidate: %w", err)
		}
		if changed, err := decisionResult.RowsAffected(); err != nil {
			return fmt.Errorf("count person merge candidate decision: %w", err)
		} else if changed != 1 {
			return ErrPersonMergeCandidateState
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, request.PersonID); err != nil {
			return err
		}
		candidate, err = getPersonMergeReviewCandidateTx(ctx, tx, candidate.ID, "")
		if err != nil {
			return err
		}
		result = &PersonMergeCandidateDecisionResult{
			PersonMergeReviewCandidate: *candidate, PersonRevision: revision + 1,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func getPersonMergeReviewCandidateTx(
	ctx context.Context, tx *loggedTx, candidateID int64, lock string,
) (*PersonMergeReviewCandidate, error) {
	rows, err := listPersonMergeReviewCandidatesQueryTx(ctx, tx, `WHERE candidate.id = ?`+lock,
		candidateID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrPersonMergeCandidateNotFound
	}
	return &rows[0], nil
}

func listPersonMergeReviewCandidatesQueryTx(
	ctx context.Context, tx *loggedTx, suffix string, args ...any,
) ([]PersonMergeReviewCandidate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT candidate.id, candidate.merge_id,
		candidate.survivor_person_id, candidate.definition_id,
		candidate.survivor_value_id, candidate.absorbed_value_id, candidate.state,
		candidate.resolution_value_id, candidate.reviewed_by, candidate.reviewed_at,
		candidate.created_at FROM person_merge_review_candidates candidate `+suffix, args...)
	if err != nil {
		return nil, fmt.Errorf("load person merge review candidate: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := []PersonMergeReviewCandidate{}
	for rows.Next() {
		var candidate PersonMergeReviewCandidate
		var resolution sql.NullInt64
		var reviewedBy sql.NullString
		var reviewedAt sql.NullTime
		if err := rows.Scan(
			&candidate.ID, &candidate.MergeID, &candidate.PersonID,
			&candidate.DefinitionID, &candidate.SurvivorValueID,
			&candidate.AbsorbedValueID, &candidate.State, &resolution,
			&reviewedBy, &reviewedAt, &candidate.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan person merge review candidate: %w", err)
		}
		if resolution.Valid {
			candidate.ResolutionValueID = &resolution.Int64
		}
		if reviewedBy.Valid {
			candidate.ReviewedBy = &reviewedBy.String
		}
		if reviewedAt.Valid {
			candidate.ReviewedAt = &reviewedAt.Time
		}
		result = append(result, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person merge review candidate: %w", err)
	}
	return result, nil
}

func (s *Store) acceptPersonMergeCandidateValueTx(
	ctx context.Context, tx *loggedTx,
	candidate *PersonMergeReviewCandidate, actor string,
) (int64, error) {
	absorbed, err := scanPersonAttributeValue(tx.QueryRowContext(ctx, fmt.Sprintf(`SELECT %s
		FROM person_attribute_values v
		JOIN attribute_definitions d ON d.id = v.definition_id
		WHERE v.id = ?`, personAttributeValueColumns), candidate.AbsorbedValueID))
	if err != nil {
		return 0, fmt.Errorf("load absorbed merge candidate value: %w", err)
	}
	if absorbed.PersonID != candidate.PersonID || absorbed.DefinitionID != candidate.DefinitionID {
		return 0, ErrPersonMergeCandidateState
	}
	definition, err := s.getAttributeDefinitionBySlugTx(
		ctx, tx, AttributeObjectPerson, absorbed.DefinitionSlug)
	if err != nil {
		return 0, err
	}
	if err := writableAttributeDefinition(*definition); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrPersonMergeCandidateState, err)
	}
	current, found, err := s.currentPersonAttributeValueTx(
		ctx, tx, candidate.PersonID, candidate.DefinitionID, absorbed.Ordinal)
	if err != nil {
		return 0, err
	}
	if found && current.ID != candidate.SurvivorValueID {
		return 0, fmt.Errorf("%w: %w", ErrPersonMergeCandidateState, ErrPersonMergeCandidateCurrentChanged)
	}
	// A declared replacement can still change which inferred value supplies a
	// fallback FN, so capture the projection for every accepted value.
	inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, candidate.PersonID)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	if found {
		if _, err := s.closePersonAttributeValueTx(ctx, tx, current.ID, now, now); err != nil {
			return 0, err
		}
	}
	if err := s.verifyAttributeRecordTargetTx(ctx, tx, absorbed.Value); err != nil {
		return 0, err
	}
	if absorbed.Value.RecordType != nil && *absorbed.Value.RecordType == "person" &&
		absorbed.Value.RecordID != nil && *absorbed.Value.RecordID == candidate.PersonID {
		return 0, fmt.Errorf("%w: candidate would create a self-reference", ErrPersonMergeCandidateState)
	}
	ordinal := absorbed.Ordinal
	inserted, err := s.insertPersonAttributeValueTx(ctx, tx, *definition,
		PersonAttributeValueInput{
			PersonID: candidate.PersonID, DefinitionSlug: absorbed.DefinitionSlug,
			Ordinal: &ordinal, Value: absorbed.Value, Source: absorbed.Source,
			SourceRef: absorbed.SourceRef, Confidence: absorbed.Confidence, Actor: &actor,
		}, absorbed.Ordinal, now, now)
	if err != nil {
		return 0, err
	}
	if provenanceIsInferred(absorbed.Source) {
		if err := s.invalidateInferenceExportChangesTx(ctx, tx, inferenceBefore); err != nil {
			return 0, err
		}
	} else if err := s.invalidateInferenceFullNameExposureChangesTx(ctx, tx, inferenceBefore); err != nil {
		return 0, err
	}
	return inserted.ID, nil
}

func personMergeServicesTx(ctx context.Context, tx *loggedTx) (map[int64]*CommunicationService, error) {
	services, err := listCommunicationServicesContext(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*CommunicationService, len(services))
	for index := range services {
		byID[services[index].ID] = &services[index]
	}
	return byID, nil
}

func personMergeRecordedLabels(blob []byte, digest string, services map[int64]*CommunicationService, candidates []PersonMergeReviewCandidate) PersonMergeLabels {
	labels := PersonMergeLabels{Profiles: []PersonMergeRecordedProfile{}, Participants: []PersonMergeParticipant{}, ParticipantIDs: []int64{}, Addresses: []ParticipantAddress{}}
	snapshot, err := personmerge.Decode(blob, digest)
	if err != nil {
		labels.Incomplete = true
		return labels
	}
	if len(candidates) > 0 {
		values := make(map[int64]string)
		for _, row := range snapshot.Rows {
			if row.TableName == personmerge.PersonAttributeValuesTableName {
				values[personSplitSnapshotRowInteger(row, "id")] = recordedAttributeValue(row)
			}
		}
		for i, candidate := range candidates {
			candidates[i].SurvivorValue = values[candidate.SurvivorValueID]
			candidates[i].AbsorbedValue = values[candidate.AbsorbedValueID]
		}
	}
	for _, profile := range snapshot.Persons {
		labels.Profiles = append(labels.Profiles, PersonMergeRecordedProfile{ID: profile.ID, DisplayName: profile.DisplayName, ParticipantIDs: profile.ParticipantIDs, ContactPoints: personMergeRecordedContactPoints(snapshot.Rows, profile.ID, services)})
	}
	return labels
}

func recordedAttributeValue(row personmerge.Row) string {
	for _, column := range row.Columns {
		if column.Value.Kind == personmerge.Null {
			continue
		}
		switch column.Name {
		case "value_text", "value_integer", "value_real", "value_boolean", "value_date", "value_timestamp", "value_json":
			return fmt.Sprint(personmerge.SQLValue(column.Value))
		case "value_record_type":
			return fmt.Sprintf("%s:%d", personmerge.SQLValue(column.Value), personSplitSnapshotRowInteger(row, "value_record_id"))
		}
	}
	return ""
}

// personMergeRecordedContactPoints reads the profile's current saved contact rows from the immutable snapshot.
func personMergeRecordedContactPoints(rows []personmerge.Row, personID int64, services map[int64]*CommunicationService) []PersonMergeRecordedContactPoint {
	var points []PersonMergeRecordedContactPoint
	for _, row := range rows {
		owner, _ := personmerge.RowInteger(row, personmerge.PersonIDColumn)
		kind := ContactAddressKind(personmerge.RowText(row, "address_kind"))
		if row.TableName != personmerge.PersonContactPointsTableName || owner != personID ||
			personmerge.RowText(row, "active_until") != "" || personmerge.RowText(row, "superseded_at") != "" {
			continue
		}
		point := PersonMergeRecordedContactPoint{AddressKind: kind,
			OriginalValue: personmerge.RowText(row, "original_value"), NormalizedValue: personmerge.RowText(row, "normalized_value"),
			ScopeKind: trimmedOrNil(new(personmerge.RowText(row, "scope_kind"))), ScopeValue: trimmedOrNil(new(personmerge.RowText(row, "scope_value")))}
		serviceID, _ := personmerge.RowInteger(row, "service_id")
		if service := services[serviceID]; service != nil {
			point.ServiceSlug, point.ServiceLabel = new(service.Slug), new(service.DisplayLabel)
		}
		point.IdentityKey = contactPointIdentityKey(point.AddressKind, point.ServiceSlug, point.ScopeKind, point.ScopeValue, point.NormalizedValue)
		points = append(points, point)
	}
	return points
}

func (s *Store) loadPersonMergeIdentities(ctx context.Context, tx *loggedTx, label *PersonMergeLabels, currentIDs []int64, participants []PersonMergeParticipant, merge PersonMerge) error {
	ids := append([]int64{}, currentIDs...)
	for _, participant := range participants {
		ids = append(ids, participant.ParticipantID)
	}
	addresses, known, err := s.personMergeAddresses(ctx, tx, ids)
	if err != nil {
		label.Incomplete = true
	} else {
		label.Addresses, label.ParticipantIDs = addresses, known
	}
	label.AbsorbedAddressCount = absorbedAddressCount(*label, participants, merge)
	return nil
}

// loadPersonMergePageIdentities labels a page's lineage with one identity read.
func (s *Store) loadPersonMergePageIdentities(ctx context.Context, tx *loggedTx, page []PersonMergeSummary, participantIDs []int64) error {
	addresses, known, err := s.personMergeAddresses(ctx, tx, participantIDs)
	for index := range page {
		labels := &page[index].Labels
		labels.Incomplete = labels.Incomplete || err != nil
		bound := map[int64]bool{}
		for _, participant := range labels.Participants {
			bound[participant.ParticipantID] = true
		}
		for _, id := range known {
			if bound[id] {
				labels.ParticipantIDs = append(labels.ParticipantIDs, id)
			}
		}
		for _, address := range addresses {
			if bound[address.ParticipantID] {
				labels.Addresses = append(labels.Addresses, address)
			}
		}
		labels.AbsorbedAddressCount = absorbedAddressCount(*labels, labels.Participants, page[index].Merge)
	}
	return nil
}

func (s *Store) personMergeAddresses(ctx context.Context, tx *loggedTx, ids []int64) ([]ParticipantAddress, []int64, error) {
	identities, err := s.getParticipantIdentityContext(ctx, tx.Tx, ids, false, false)
	if err != nil {
		return nil, nil, err
	}
	observations, err := currentParticipantObservationsTx(ctx, tx, ids)
	if err != nil {
		return nil, nil, err
	}
	addresses, known := participantAddresses(identities, observations)
	return addresses, known, nil
}

func absorbedAddressCount(labels PersonMergeLabels, participants []PersonMergeParticipant, merge PersonMerge) int {
	absorbed, survivorIDs := map[int64]bool{}, map[int64]bool{}
	seen, survivor := map[string]bool{}, map[string]bool{}
	for _, participant := range participants {
		if participant.OriginSide == "absorbed" {
			absorbed[participant.ParticipantID] = true
		}
	}
	for _, profile := range labels.Profiles {
		var keys map[string]bool
		switch profile.ID {
		case merge.SurvivorPersonID:
			keys = survivor
			for _, id := range profile.ParticipantIDs {
				survivorIDs[id] = true
			}
		case merge.AbsorbedPersonID:
			keys = seen
		default:
			continue
		}
		for _, point := range profile.ContactPoints {
			if point.AddressKind != ContactAddressLanguage {
				keys[point.IdentityKey] = true
			}
		}
	}
	for _, address := range labels.Addresses {
		if absorbed[address.ParticipantID] {
			seen[address.IdentityKey] = true
		}
		if survivorIDs[address.ParticipantID] {
			survivor[address.IdentityKey] = true
		}
	}
	for key := range survivor {
		delete(seen, key)
	}
	return len(seen)
}
