// Package subsetcopy copies and validates data selected for a SQLite archive subset.
package subsetcopy

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"go.kenn.io/msgvault/internal/store/dbschema"
	"go.kenn.io/msgvault/internal/store/personmerge"
)

// copyPersonMergePackets copies an audit packet only when the scoped archive
// contains every live person and participant needed to interpret it. The
// snapshot can contain all profile and native-card fields from both original
// people, so packets are limited to the strongest profile-data opt-in; an
// incomplete packet is less useful than no packet because it falsely promises
// that the historical merge can still be reversed.
func copyPersonMergePackets(
	ctx context.Context,
	tx *sql.Tx, options Options, result *Result,
) error {
	hasMerges, err := SourceTableExists(ctx, tx, "person_merges")
	if err != nil {
		return fmt.Errorf("check person merge schema: %w", err)
	}
	if !hasMerges {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE selected_person_merges (
		id INTEGER PRIMARY KEY
	)`); err != nil {
		return fmt.Errorf("create selected person merges: %w", err)
	}
	if options.IncludeProfiles && options.IncludeVCardResources {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM src.person_merges merge_record
			WHERE merge_record.current_person_id IN (SELECT id FROM persons)
			   OR EXISTS (SELECT 1 FROM src.person_splits split_record
				WHERE split_record.merge_id = merge_record.id
				  AND (split_record.source_person_id IN (SELECT id FROM persons)
					OR split_record.new_person_id IN (SELECT id FROM persons)))
			   OR EXISTS (SELECT 1 FROM src.person_merge_participants lineage
				JOIN person_participants binding
				  ON binding.participant_id = lineage.participant_id
				WHERE lineage.merge_id = merge_record.id)`,
		).Scan(&result.PersonMergePackets); err != nil {
			return fmt.Errorf("count scoped person merge packets: %w", err)
		}
	}
	if options.IncludeProfiles && options.IncludeAttributes && options.IncludeVCardResources {
		if _, err := tx.ExecContext(ctx, `INSERT INTO selected_person_merges (id)
			SELECT merge_record.id FROM src.person_merges merge_record
			WHERE (
				merge_record.current_person_id IN (SELECT id FROM persons)
				OR EXISTS (SELECT 1 FROM src.person_splits split_record
					WHERE split_record.merge_id = merge_record.id
					  AND (split_record.source_person_id IN (SELECT id FROM persons)
						OR split_record.new_person_id IN (SELECT id FROM persons)))
				OR EXISTS (SELECT 1 FROM src.person_merge_participants lineage
					JOIN person_participants binding
					  ON binding.participant_id = lineage.participant_id
					WHERE lineage.merge_id = merge_record.id)
			)
			  AND NOT EXISTS (
				SELECT 1 FROM src.person_merge_participants lineage
				WHERE lineage.merge_id = merge_record.id
				  AND lineage.participant_id NOT IN (SELECT id FROM participants)
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM src.person_splits split_record
				WHERE split_record.merge_id = merge_record.id
				  AND split_record.source_person_id NOT IN (SELECT id FROM persons)
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM src.person_splits split_record
				WHERE split_record.merge_id = merge_record.id
				  AND split_record.new_person_id NOT IN (SELECT id FROM persons)
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM src.person_merge_review_candidates candidate
				WHERE candidate.merge_id = merge_record.id
				  AND (
					candidate.survivor_person_id NOT IN (SELECT id FROM persons)
					OR candidate.definition_id NOT IN (
						SELECT destination_definition.id
						FROM src.attribute_definitions source_definition
						JOIN attribute_definitions destination_definition
						  ON destination_definition.universal_id = source_definition.universal_id
						WHERE source_definition.id = candidate.definition_id
					)
					OR candidate.survivor_value_id NOT IN (
						SELECT id FROM person_attribute_values
					)
					OR candidate.absorbed_value_id NOT IN (
						SELECT id FROM person_attribute_values
					)
					OR (candidate.resolution_value_id IS NOT NULL
						AND candidate.resolution_value_id NOT IN (
							SELECT id FROM person_attribute_values
						))
				  )
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM src.person_merge_rows journal
				JOIN src.person_attribute_values value
				  ON value.id = journal.original_row_id
				JOIN src.attribute_definitions source_definition
				  ON source_definition.id = value.definition_id
				JOIN attribute_definitions destination_definition
				  ON destination_definition.universal_id = source_definition.universal_id
				WHERE journal.merge_id = merge_record.id
				  AND journal.table_name = 'person_attribute_values'
				  AND source_definition.id <> destination_definition.id
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM src.person_merge_rows journal
				WHERE journal.merge_id = merge_record.id
				  AND journal.table_name = 'daily_note_entry_persons'
			  )`); err != nil {
			return fmt.Errorf("select complete person merge packets: %w", err)
		}
	}
	if options.IncludeProfiles && options.IncludeVCardResources {
		if err := pruneMergePackets(ctx, tx); err != nil {
			return err
		}
	}
	var selectedPackets int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM selected_person_merges`).Scan(&selectedPackets); err != nil {
		return fmt.Errorf("count copied person merge packets: %w", err)
	}
	result.OmittedPersonMergePackets = result.PersonMergePackets - selectedPackets
	result.PersonMergePackets = selectedPackets
	// Operation results retain the identity revision committed in the source
	// archive. Preserve that archive's current revision whenever a complete
	// packet crosses the subset boundary, so replayed results never claim a
	// revision ahead of the destination's cache authority. Keep the larger
	// value if a future caller ever copies into a pre-populated destination.
	if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value)
		SELECT 'identity_revision', source_revision.value
		FROM src.archive_metadata source_revision
		WHERE source_revision.key = 'identity_revision'
		  AND EXISTS (SELECT 1 FROM selected_person_merges)
		ON CONFLICT(key) DO UPDATE SET value = CASE
			WHEN CAST(excluded.value AS INTEGER) > CAST(archive_metadata.value AS INTEGER)
			THEN excluded.value ELSE archive_metadata.value END`); err != nil {
		return fmt.Errorf("preserve person merge identity revision: %w", err)
	}
	if _, err := ByName(ctx, tx, "person_merges",
		`id IN (SELECT id FROM selected_person_merges)`); err != nil {
		return fmt.Errorf("copy person merges: %w", err)
	}
	if _, err := ByName(ctx, tx, "person_splits",
		`merge_id IN (SELECT id FROM selected_person_merges)`); err != nil {
		return fmt.Errorf("copy person splits: %w", err)
	}
	if _, err := ByName(ctx, tx, "person_merge_participants",
		`merge_id IN (SELECT id FROM selected_person_merges)`); err != nil {
		return fmt.Errorf("copy person merge participants: %w", err)
	}
	if _, err := ByName(ctx, tx, "person_merge_rows",
		`merge_id IN (SELECT id FROM selected_person_merges)`); err != nil {
		return fmt.Errorf("copy person merge rows: %w", err)
	}
	if _, err := ByName(ctx, tx, "person_merge_row_person_refs",
		`merge_id IN (SELECT id FROM selected_person_merges)`); err != nil {
		return fmt.Errorf("copy person merge row person references: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_merge_review_candidates (
		id, merge_id, survivor_person_id, definition_id,
		survivor_value_id, absorbed_value_id, state, resolution_value_id,
		reviewed_by, reviewed_at, created_at
	) SELECT
		candidate.id, candidate.merge_id, candidate.survivor_person_id,
		destination_definition.id, candidate.survivor_value_id,
		candidate.absorbed_value_id, candidate.state, candidate.resolution_value_id,
		candidate.reviewed_by, candidate.reviewed_at, candidate.created_at
	FROM src.person_merge_review_candidates candidate
	JOIN src.attribute_definitions source_definition
	  ON source_definition.id = candidate.definition_id
	JOIN attribute_definitions destination_definition
	  ON destination_definition.universal_id = source_definition.universal_id
	WHERE candidate.merge_id IN (SELECT id FROM selected_person_merges)`); err != nil {
		return fmt.Errorf("copy person merge review candidates: %w", err)
	}
	if selectedPackets > 0 {
		if err := reservePersonMergePacketIDs(ctx, tx); err != nil {
			return err
		}
	}
	return nil
}

func reservePersonMergePacketIDs(ctx context.Context, tx *sql.Tx) error {
	autoincrementTables := map[string]struct{}{}
	tableRows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master
		WHERE type = 'table' AND instr(upper(sql), 'AUTOINCREMENT') > 0
		ORDER BY name`)
	if err != nil {
		return fmt.Errorf("load subset AUTOINCREMENT tables: %w", err)
	}
	defer func() { _ = tableRows.Close() }()
	for tableRows.Next() {
		var table string
		if err := tableRows.Scan(&table); err != nil {
			return fmt.Errorf("scan subset AUTOINCREMENT table: %w", err)
		}
		autoincrementTables[table] = struct{}{}
	}
	if err := tableRows.Err(); err != nil {
		return fmt.Errorf("iterate subset AUTOINCREMENT tables: %w", err)
	}
	if err := tableRows.Close(); err != nil {
		return fmt.Errorf("close subset AUTOINCREMENT tables: %w", err)
	}

	ceilings := map[string]int64{}
	var historicalPersonID int64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(person_id) FROM (
		SELECT survivor_person_id_at_merge AS person_id FROM person_merges
		UNION ALL SELECT absorbed_person_id FROM person_merges
		UNION ALL SELECT source_person_id FROM person_splits
		UNION ALL SELECT new_person_id FROM person_splits
	)`).Scan(&historicalPersonID); err != nil {
		return fmt.Errorf("read historical person ID ceiling: %w", err)
	}
	ceilings["persons"] = historicalPersonID

	snapshotRows, err := tx.QueryContext(ctx, `SELECT snapshot_blob, snapshot_sha256
		FROM person_merges ORDER BY id`)
	if err != nil {
		return fmt.Errorf("load copied person merge snapshots: %w", err)
	}
	defer func() { _ = snapshotRows.Close() }()
	for snapshotRows.Next() {
		var blob []byte
		var sha256 string
		if err := snapshotRows.Scan(&blob, &sha256); err != nil {
			return fmt.Errorf("scan copied person merge snapshot: %w", err)
		}
		snapshot, err := personmerge.Decode(blob, sha256)
		if err != nil {
			return fmt.Errorf("reserve copied person merge snapshot IDs: %w", err)
		}
		for _, person := range snapshot.Persons {
			ceilings["persons"] = max(ceilings["persons"], person.ID)
		}
		for _, row := range snapshot.Rows {
			if _, ok := autoincrementTables[row.TableName]; ok && row.RowID > 0 {
				ceilings[row.TableName] = max(ceilings[row.TableName], row.RowID)
			}
		}
	}
	if err := snapshotRows.Err(); err != nil {
		return fmt.Errorf("iterate copied person merge snapshots: %w", err)
	}
	if err := snapshotRows.Close(); err != nil {
		return fmt.Errorf("close copied person merge snapshots: %w", err)
	}

	tables := make([]string, 0, len(ceilings))
	for table := range ceilings {
		if _, ok := autoincrementTables[table]; ok {
			tables = append(tables, table)
		}
	}
	sort.Strings(tables)
	for _, table := range tables {
		if err := dbschema.AdvanceSQLiteSequence(ctx, tx, table, ceilings[table]); err != nil {
			return err
		}
	}
	return nil
}

// pruneMergePackets removes merges and aliases until every remaining packet
// can be restored using only the rows selected for the destination archive.
func pruneMergePackets(ctx context.Context, tx *sql.Tx) error {
	for {
		var selectedBefore int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM selected_person_merges`).Scan(
			&selectedBefore,
		); err != nil {
			return fmt.Errorf("count selected person merge packets: %w", err)
		}
		if err := pruneIncompletePersonMergePackets(ctx, tx); err != nil {
			return err
		}
		aliasResult, err := tx.ExecContext(ctx, `DELETE FROM person_uid_aliases
			WHERE retired_uid IN (
				SELECT omitted.absorbed_uid FROM src.person_merges omitted
				WHERE omitted.id NOT IN (SELECT id FROM selected_person_merges)
			)
			AND retired_uid NOT IN (
				SELECT selected.absorbed_uid FROM src.person_merges selected
				WHERE selected.id IN (SELECT id FROM selected_person_merges)
			)`)
		if err != nil {
			return fmt.Errorf("remove incomplete person merge aliases: %w", err)
		}
		aliasesRemoved, err := aliasResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("count removed incomplete person merge aliases: %w", err)
		}
		var selectedAfter int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM selected_person_merges`).Scan(
			&selectedAfter,
		); err != nil {
			return fmt.Errorf("recount selected person merge packets: %w", err)
		}
		if selectedBefore == selectedAfter && aliasesRemoved == 0 {
			return nil
		}
	}
}

func pruneIncompletePersonMergePackets(ctx context.Context, tx *sql.Tx) error {
	mergeRows, err := tx.QueryContext(ctx, `SELECT id FROM selected_person_merges ORDER BY id`)
	if err != nil {
		return fmt.Errorf("load selected person merge packets: %w", err)
	}
	defer func() { _ = mergeRows.Close() }()
	mergeIDs := []int64{}
	for mergeRows.Next() {
		var mergeID int64
		if err := mergeRows.Scan(&mergeID); err != nil {
			_ = mergeRows.Close()
			return fmt.Errorf("scan selected person merge packet: %w", err)
		}
		mergeIDs = append(mergeIDs, mergeID)
	}
	if err := mergeRows.Err(); err != nil {
		_ = mergeRows.Close()
		return fmt.Errorf("iterate selected person merge packets: %w", err)
	}
	if err := mergeRows.Close(); err != nil {
		return fmt.Errorf("close selected person merge packets: %w", err)
	}

	for _, mergeID := range mergeIDs {
		complete, err := personMergePacketRowsComplete(ctx, tx, mergeID)
		if err != nil {
			return err
		}
		if complete {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM selected_person_merges WHERE id = ?`, mergeID); err != nil {
			return fmt.Errorf("omit incomplete person merge packet: %w", err)
		}
	}
	return nil
}

func personMergePacketRowsComplete(ctx context.Context, tx *sql.Tx, mergeID int64) (bool, error) {
	var omittedSplitOwner int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM src.person_merge_participants lineage
		JOIN src.person_splits split_record ON split_record.id = lineage.split_id
		WHERE lineage.merge_id = ?
		  AND split_record.merge_id NOT IN (SELECT id FROM selected_person_merges)
	)`, mergeID).Scan(&omittedSplitOwner); err != nil {
		return false, fmt.Errorf("validate person merge split dependencies: %w", err)
	}
	if omittedSplitOwner != 0 {
		return false, nil
	}
	var snapshotBlob []byte
	var snapshotSHA256 string
	if err := tx.QueryRowContext(ctx, `SELECT snapshot_blob, snapshot_sha256
		FROM src.person_merges WHERE id = ?`, mergeID).Scan(
		&snapshotBlob, &snapshotSHA256,
	); err != nil {
		return false, fmt.Errorf("load person merge packet snapshot: %w", err)
	}
	snapshot, err := personmerge.Decode(snapshotBlob, snapshotSHA256)
	if err != nil {
		return false, fmt.Errorf("verify person merge packet %d snapshot: %w", mergeID, err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT table_name, current_row_id, current_row_key,
		action, provenance_kind, split_id, snapshot_path
		FROM src.person_merge_rows WHERE merge_id = ?
		ORDER BY table_name, original_row_key`, mergeID)
	if err != nil {
		return false, fmt.Errorf("load person merge packet rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	packetRows := []personMergePacketRow{}
	for rows.Next() {
		var row personMergePacketRow
		if err := rows.Scan(
			&row.table, &row.currentID, &row.currentKey,
			&row.action, &row.provenance, &row.splitID, &row.snapshotPath,
		); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("scan person merge packet row: %w", err)
		}
		packetRows = append(packetRows, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate person merge packet rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close person merge packet rows: %w", err)
	}
	complete, err := personMergeSnapshotRowsComplete(ctx, tx, snapshot, packetRows)
	if err != nil || !complete {
		return complete, err
	}
	for _, row := range packetRows {
		if row.table == "daily_note_entry_persons" {
			return false, nil
		}
		if row.table == "person_merges" {
			if !row.currentID.Valid {
				return false, nil
			}
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM selected_person_merges WHERE id = ?`,
				row.currentID.Int64).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("validate referenced person merge packet: %w", err)
			}
			continue
		}
		if row.table == personmerge.ReviewCandidatesTableName {
			if !row.currentID.Valid {
				return false, nil
			}
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM src.person_merge_review_candidates candidate
				WHERE candidate.id = ? AND candidate.merge_id IN (
					SELECT id FROM selected_person_merges
				)`, row.currentID.Int64).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf("validate referenced merge candidate packet: %w", err)
			}
			continue
		}
		if row.table == personmerge.PersonRelationshipReviewsTableName && row.currentID.Valid {
			var dependenciesComplete int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM src.person_relationship_reviews review
				WHERE review.id = ?
				  AND (
					review.matched_person_id IS NULL
					OR review.matched_person_id IN (SELECT id FROM persons)
				  )
				  AND (
					review.accepted_relationship_id IS NULL
					OR review.accepted_relationship_id IN (SELECT id FROM person_relationships)
				  )`, row.currentID.Int64).Scan(&dependenciesComplete)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, fmt.Errorf(
					"validate person relationship review packet dependencies: %w", err)
			}
		}
		if row.splitID.Valid || row.action == "deleted_snapshot" || row.action == "recomputed" ||
			row.provenance == string(personmerge.Derived) {
			continue
		}
		spec, ok := personmerge.Lookup(row.table)
		if !ok {
			return false, fmt.Errorf("validate person merge packet: unregistered table %q", row.table)
		}
		where, args, err := personmerge.CurrentRowWhere(spec, row.currentID, row.currentKey)
		if err != nil {
			return false, err
		}
		var exists int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM `+dbschema.QuoteIdentifier(row.table)+
			` WHERE `+where+` LIMIT 1`, args...).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("validate person merge packet %s row: %w", row.table, err)
		}
	}
	return true, nil
}

type personMergePacketRow struct {
	table, action, provenance, snapshotPath string
	currentID                               sql.NullInt64
	currentKey                              sql.NullString
	splitID                                 sql.NullInt64
}

// personMergeSnapshotRowsComplete proves that every immutable snapshot row is
// inside the destination's selected-data closure. Journal rows alone are not
// sufficient: unchanged survivor-side rows are deliberately pruned from the
// journal, but remain in snapshot_blob with their full historical contents.
func personMergeSnapshotRowsComplete(
	ctx context.Context,
	tx *sql.Tx, snapshot personmerge.Snapshot, packetRows []personMergePacketRow,
) (bool, error) {
	lineagePeople := make(map[int64]struct{}, len(snapshot.Persons))
	for _, person := range snapshot.Persons {
		lineagePeople[person.ID] = struct{}{}
		for _, participantID := range person.ParticipantIDs {
			present, err := subsetRowIDExists(ctx, tx, "participants", participantID)
			if err != nil || !present {
				return present, err
			}
		}
	}
	journalByPath := make(map[string]personMergePacketRow, len(packetRows))
	for _, row := range packetRows {
		journalByPath[row.snapshotPath] = row
	}
	for index, row := range snapshot.Rows {
		if row.TableName == "daily_note_entry_persons" {
			// These rows can embed message, owner, or note data outside the
			// selected archive. The immutable snapshot cannot be redacted.
			return false, nil
		}
		journal, hasJournal := journalByPath["rows/"+strconv.Itoa(index)]
		present, err := personMergeSnapshotRowPresent(ctx, tx, row, journal, hasJournal)
		if err != nil || !present {
			return present, err
		}
		complete, err := personMergeSnapshotDependenciesComplete(ctx, tx, row, lineagePeople)
		if err != nil || !complete {
			return complete, err
		}
	}
	return true, nil
}

func personMergeSnapshotRowPresent(
	ctx context.Context,
	tx *sql.Tx, row personmerge.Row, journal personMergePacketRow, hasJournal bool,
) (bool, error) {
	if hasJournal && journal.action == "deleted_snapshot" {
		return true, nil
	}
	keys := []string{row.RowKey}
	if hasJournal && journal.currentKey.Valid && !journal.splitID.Valid {
		keys = append(keys, journal.currentKey.String)
	}
	seen := map[string]struct{}{}
	for _, key := range keys {
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		switch row.TableName {
		case "person_merges":
			id, ok, err := personMergeSnapshotSingleIntegerKey(key, "id")
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
			var present int
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM selected_person_merges WHERE id = ?`, id).Scan(&present)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("validate snapshot person merge dependency: %w", err)
			}
		case personmerge.ReviewCandidatesTableName:
			id, ok, err := personMergeSnapshotSingleIntegerKey(key, "id")
			if err != nil {
				return false, err
			}
			if !ok {
				continue
			}
			var present int
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM src.person_merge_review_candidates candidate
				WHERE candidate.id = ?
				  AND candidate.merge_id IN (SELECT id FROM selected_person_merges)`, id).Scan(&present)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("validate snapshot review candidate dependency: %w", err)
			}
		default:
			spec, ok := personmerge.Lookup(row.TableName)
			if !ok {
				return false, fmt.Errorf("validate person merge snapshot: unregistered table %q", row.TableName)
			}
			where, args, err := personmerge.RowKeyWhere(spec, key)
			if err != nil {
				return false, err
			}
			var present int
			err = tx.QueryRowContext(ctx, `SELECT 1 FROM `+dbschema.QuoteIdentifier(row.TableName)+
				` WHERE `+where+` LIMIT 1`, args...).Scan(&present)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("validate snapshot %s row: %w", row.TableName, err)
			}
		}
	}
	return false, nil
}

func personMergeSnapshotDependenciesComplete(
	ctx context.Context,
	tx *sql.Tx, row personmerge.Row, lineagePeople map[int64]struct{},
) (bool, error) {
	spec, ok := personmerge.Lookup(row.TableName)
	if !ok {
		return false, fmt.Errorf("validate person merge snapshot dependencies: unregistered table %q", row.TableName)
	}
	for _, reference := range spec.PersonReferences {
		if reference.Kind == personmerge.Polymorphic &&
			personmerge.RowText(row, reference.KindColumn) != reference.KindValue {
			continue
		}
		personID, present := personmerge.RowInteger(row, reference.IDColumn)
		if !present {
			continue
		}
		if _, lineage := lineagePeople[personID]; lineage {
			continue
		}
		included, err := subsetRowIDExists(ctx, tx, "persons", personID)
		if err != nil || !included {
			return included, err
		}
	}
	for _, catalog := range []struct {
		table, column string
	}{
		{table: "relationship_types", column: "relationship_type_id"},
		{table: "attribute_definitions", column: "definition_id"},
	} {
		usesCatalog := (row.TableName == personmerge.PersonRelationshipsTableName &&
			catalog.table == "relationship_types") ||
			((row.TableName == personmerge.PersonAttributeValuesTableName ||
				row.TableName == "organization_attribute_values" ||
				row.TableName == personmerge.ReviewCandidatesTableName) &&
				catalog.table == "attribute_definitions")
		if !usesCatalog {
			continue
		}
		sourceID, present := personmerge.RowInteger(row, catalog.column)
		if !present {
			continue
		}
		preserved, err := personMergeSnapshotCatalogIDPreserved(ctx, tx, catalog.table, sourceID)
		if err != nil || !preserved {
			return preserved, err
		}
	}

	dependencies := map[string][]struct {
		column, table string
	}{
		personmerge.PersonRelationshipsTableName:       {{"relationship_type_id", "relationship_types"}},
		personmerge.PersonRelationshipReviewsTableName: {{"accepted_relationship_id", personmerge.PersonRelationshipsTableName}},
		personmerge.PersonAttributeValuesTableName:     {{"definition_id", "attribute_definitions"}},
		"organization_attribute_values": {
			{"organization_id", "organizations"}, {"definition_id", "attribute_definitions"},
		},
		personmerge.ReviewCandidatesTableName: {
			{"merge_id", "selected_person_merges"},
			{"definition_id", "attribute_definitions"},
			{"survivor_value_id", personmerge.PersonAttributeValuesTableName},
			{"absorbed_value_id", personmerge.PersonAttributeValuesTableName},
			{"resolution_value_id", personmerge.PersonAttributeValuesTableName},
		},
		"identity_match_candidate_redirects": {
			{"retired_candidate_id", personmerge.IdentityMatchCandidatesTableName},
			{"surviving_candidate_id", personmerge.IdentityMatchCandidatesTableName},
		},
		personmerge.IdentityMatchCandidateSourcesTableName: {
			{"candidate_id", personmerge.IdentityMatchCandidatesTableName}, {"source_id", "sources"},
		},
		personmerge.IdentityMatchEvidenceTableName: {
			{"candidate_id", personmerge.IdentityMatchCandidatesTableName},
		},
		personmerge.IdentityMatchEvidenceSourcesTableName: {
			{"evidence_id", personmerge.IdentityMatchEvidenceTableName}, {"source_id", "sources"},
		},
		"employments": {
			{"organization_id", "organizations"}, {"address_id", "organization_addresses"},
		},
	}
	for _, dependency := range dependencies[row.TableName] {
		id, present := personmerge.RowInteger(row, dependency.column)
		if !present {
			continue
		}
		included, err := subsetRowIDExists(ctx, tx, dependency.table, id)
		if err != nil || !included {
			return included, err
		}
	}

	if row.TableName == personmerge.IdentityMatchCandidatesTableName {
		for _, side := range []string{"left", "right"} {
			kind := personmerge.RowText(row, side+"_kind")
			id, present := personmerge.RowInteger(row, side+"_id")
			if !present {
				return false, nil
			}
			table := map[string]string{
				"person": "persons", "participant": "participants",
				"observation":   "participant_contact_observations",
				"contact_point": personmerge.PersonContactPointsTableName,
			}[kind]
			if table == "" {
				return false, nil
			}
			if kind == "person" {
				if _, lineage := lineagePeople[id]; lineage {
					continue
				}
			}
			included, err := subsetRowIDExists(ctx, tx, table, id)
			if err != nil || !included {
				return included, err
			}
		}
	}
	for _, table := range []string{personmerge.PersonContactPointsTableName, personmerge.IdentityMatchCandidatesTableName} {
		if row.TableName != table {
			continue
		}
		serviceID, present := personmerge.RowInteger(row, "service_id")
		if present {
			preserved, err := personMergeSnapshotServiceIDPreserved(ctx, tx, serviceID)
			if err != nil || !preserved {
				return preserved, err
			}
		}
	}
	return true, nil
}

func personMergeSnapshotServiceIDPreserved(ctx context.Context, tx *sql.Tx, sourceID int64) (bool, error) {
	var destinationID int64
	err := tx.QueryRowContext(ctx, `SELECT destination_id FROM selected_profile_service_map
		WHERE source_id = ?`, sourceID).Scan(&destinationID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("validate snapshot communication service mapping: %w", err)
	}
	// Snapshot blobs are immutable audit records. If the database-local ID was
	// remapped, copying the blob would make a later split restore the wrong
	// service; omit the packet rather than rewriting and re-signing history.
	return destinationID == sourceID, nil
}

func personMergeSnapshotCatalogIDPreserved(
	ctx context.Context,
	tx *sql.Tx, table string, sourceID int64,
) (bool, error) {
	identifier := dbschema.QuoteIdentifier(table)
	var destinationID int64
	err := tx.QueryRowContext(ctx, `SELECT destination.id
		FROM src.`+identifier+` source
		JOIN `+identifier+` destination
		  ON destination.universal_id = source.universal_id
		WHERE source.id = ?`, sourceID).Scan(&destinationID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("validate snapshot %s mapping: %w", table, err)
	}
	return destinationID == sourceID, nil
}

func personMergeSnapshotSingleIntegerKey(encoded, name string) (int64, bool, error) {
	var key []personmerge.Column
	if err := json.Unmarshal([]byte(encoded), &key); err != nil {
		return 0, false, fmt.Errorf("decode person merge snapshot row key: %w", err)
	}
	if len(key) != 1 || key[0].Name != name || key[0].Value.Integer == nil {
		return 0, false, nil
	}
	return *key[0].Value.Integer, true, nil
}

func subsetRowIDExists(ctx context.Context, tx *sql.Tx, table string, id int64) (bool, error) {
	var present int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM `+dbschema.QuoteIdentifier(table)+` WHERE id = ? LIMIT 1`, id).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("validate subset %s dependency: %w", table, err)
	}
	return true, nil
}
