package identityindex

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strconv"
)

// ValidationOptions describes the staged datasets that must form a complete
// relationship index generation. ActivityRelation supplies the expanded
// activity rows used to validate a normalized build.
type ValidationOptions struct {
	OutputRoot             string
	RequiredOutputDatasets []string
	ActivityRelation       string
}

// Validate rejects malformed or internally inconsistent relationship indexes
// before the cache marker makes them visible to readers.
func Validate(
	ctx context.Context,
	db sqlExecutor,
	opts ValidationOptions,
) error {
	for _, dataset := range opts.RequiredOutputDatasets {
		if err := requireParquetDataset(opts.OutputRoot, dataset); err != nil {
			return fmt.Errorf("validate %s: %w", dataset, err)
		}
	}

	relations := map[string]string{
		DatasetActivity: activityRelation(parquetDatasetGlob(opts.OutputRoot, DatasetActivity), true),
		DatasetPeople: activityRelation(
			filepath.Join(opts.OutputRoot, DatasetPeople, "*.parquet"),
			false,
		),
		DatasetDomains: activityRelation(
			filepath.Join(opts.OutputRoot, DatasetDomains, "*.parquet"),
			false,
		),
		DatasetDomainMembers:      activityRelation(filepath.Join(opts.OutputRoot, DatasetDomainMembers, "*.parquet"), false),
		DatasetExploreGroupTotals: activityRelation(filepath.Join(opts.OutputRoot, DatasetExploreGroupTotals, "*.parquet"), false),
		DatasetRelationshipDaily: activityRelation(
			filepath.Join(opts.OutputRoot, DatasetRelationshipDaily, "*.parquet"),
			false,
		),
		DatasetLogicalContributions: activityRelation(
			filepath.Join(opts.OutputRoot, DatasetLogicalContributions, "*.parquet"), false,
		),
		DatasetTemperatureContributions: activityRelation(
			filepath.Join(opts.OutputRoot, DatasetTemperatureContributions, "*.parquet"), false,
		),
		DatasetMeetingGroups: activityRelation(filepath.Join(opts.OutputRoot, DatasetMeetingGroups, "*.parquet"), false),
	}
	if opts.ActivityRelation != "" {
		relations[DatasetActivity] = opts.ActivityRelation
	}
	for _, dataset := range opts.RequiredOutputDatasets {
		relation, ok := relations[dataset]
		if !ok {
			return fmt.Errorf("validate %s schema: dataset is not part of the relationship index", dataset)
		}
		if err := validateDatasetSchema(ctx, db, dataset, relation); err != nil {
			return err
		}
	}

	activity := relations[DatasetActivity]
	people := relations[DatasetPeople]
	domains := relations[DatasetDomains]
	daily := relations[DatasetRelationshipDaily]
	logicalContributions := relations[DatasetLogicalContributions]
	temperatureContributions := relations[DatasetTemperatureContributions]
	checks := []struct {
		dataset   string
		invariant string
		query     string
	}{
		{
			DatasetDomainMembers,
			"invalid membership rows",
			`SELECT count(*) FROM ` + relations[DatasetDomainMembers] + ` WHERE domain IS NULL OR domain = '' OR kind IS NULL OR kind > 1 OR id IS NULL`,
		},
		{
			DatasetLogicalContributions,
			"duplicate logical contribution keys",
			`SELECT count(*) FROM (
				SELECT relation_kind, entry_key, canonical_id, domain
				FROM ` + logicalContributions + `
				GROUP BY ALL HAVING count(*) > 1
			)`,
		},
		{
			DatasetTemperatureContributions,
			"duplicate daily temperature contribution keys",
			`SELECT count(*) FROM (
				SELECT canonical_id, event_date
				FROM ` + temperatureContributions + `
				GROUP BY ALL HAVING count(*) > 1
			)`,
		},
		{
			DatasetActivity,
			"duplicate message/canonical/domain keys",
			`SELECT count(*) FROM (
				SELECT message_id, canonical_id, participant_domain
				FROM ` + activity + `
				GROUP BY ALL HAVING count(*) > 1
			)`,
		},
		{
			DatasetActivity,
			"rows have no edge origin",
			`SELECT count(*) FROM ` + activity + `
			 WHERE canonical_id IS NOT NULL
			   AND NOT is_direct AND NOT is_conversation_member`,
		},
		{
			DatasetActivity,
			"invalid participantless message sentinels",
			`SELECT count(*) FROM ` + activity + `
			 WHERE canonical_id IS NULL
			   AND (participant_domain IS NOT NULL
			        OR is_direct OR is_conversation_member
			        OR is_sender OR is_author OR is_owner)`,
		},
		{
			DatasetPeople,
			"duplicate canonical IDs",
			`SELECT count(*) FROM (
				SELECT canonical_id FROM ` + people + `
				GROUP BY canonical_id HAVING count(*) > 1
			)`,
		},
		{
			DatasetPeople,
			"source rollups do not decompose identity totals",
			`SELECT count(*)
			 FROM ` + people + ` p
			 WHERE len(p.source_rollups) = 0
			    OR (SELECT sum(item.activity_count)::BIGINT
			        FROM unnest(p.source_rollups) AS source(item))
			       IS DISTINCT FROM p.activity_count
			    OR (SELECT sum(item.file_count)::BIGINT
			        FROM unnest(p.source_rollups) AS source(item))
			       IS DISTINCT FROM p.file_count
			    OR (SELECT count(DISTINCT group_id)::BIGINT
			        FROM unnest(p.source_rollups) AS source(item), unnest(item.meeting_groups) AS groups(group_id))
			       IS DISTINCT FROM p.meeting_count
			    OR (SELECT min(item.first_at)::TIMESTAMP
			        FROM unnest(p.source_rollups) AS source(item))
			       IS DISTINCT FROM p.first_at
			    OR (SELECT max(item.last_at)::TIMESTAMP
			        FROM unnest(p.source_rollups) AS source(item))
			       IS DISTINCT FROM p.last_at
			    OR (SELECT sum(item.count)::BIGINT
			        FROM unnest(p.source_counts) AS source(item))
			       IS DISTINCT FROM p.activity_count`,
		},
		{
			DatasetPeople,
			"invalid relationship temperature summary",
			`SELECT count(*)
			 FROM ` + people + ` p
			 WHERE p.current_temperature NOT BETWEEN 0 AND 100
			    OR p.current_temperature_rank < 0
			    OR p.current_temperature_population < 0
			    OR (p.current_temperature_population = 0
			        AND (p.current_temperature_rank != 0 OR p.current_temperature != 0))
			    OR (p.current_temperature_population > 0
			        AND (p.current_temperature_rank < 1
			             OR p.current_temperature_rank > p.current_temperature_population))
			    OR NOT isfinite(p.current_raw_score) OR p.current_raw_score < 0
			    OR NOT isfinite(p.current_sent_signal) OR p.current_sent_signal < 0
			    OR NOT isfinite(p.current_received_volume) OR p.current_received_volume < 0
			    OR NOT isfinite(p.current_meeting_signal) OR p.current_meeting_signal < 0
			    OR p.current_modalities NOT BETWEEN 0 AND 3
			    OR p.temperature_effective_date IS NULL
			    OR p.temperature_effective_at IS NULL
			    OR p.temperature_effective_at::DATE != p.temperature_effective_date
			    OR p.temperature_score_version != ` + strconv.Itoa(RelationshipScoreVersion) + `
			    OR p.peak_temperature NOT BETWEEN 0 AND 100
			    OR p.peak_year < 0
			    OR EXISTS (
			        SELECT 1 FROM unnest(p.annual_temperatures) AS annual(item)
			        WHERE annual.item.year < ` + strconv.Itoa(relationshipTemperatureFirstYear) + `
			           OR annual.item.temperature NOT BETWEEN 0 AND 100
			           OR annual.item.rank < 1
			           OR annual.item.population < annual.item.rank
			           OR NOT isfinite(annual.item.raw_score) OR annual.item.raw_score < 0
			           OR NOT isfinite(annual.item.sent_signal) OR annual.item.sent_signal < 0
			           OR NOT isfinite(annual.item.received_volume) OR annual.item.received_volume < 0
			           OR NOT isfinite(annual.item.meeting_signal) OR annual.item.meeting_signal < 0
			           OR annual.item.modalities NOT BETWEEN 1 AND 3
			    )`,
		},
		{
			DatasetDomains,
			"duplicate domain keys",
			`SELECT count(*) FROM (
				SELECT domain FROM ` + domains + `
				GROUP BY domain HAVING count(*) > 1
			)`,
		},
		{
			DatasetRelationshipDaily,
			"duplicate canonical/date keys",
			`SELECT count(*) FROM (
				SELECT canonical_id, event_date FROM ` + daily + `
				GROUP BY canonical_id, event_date HAVING count(*) > 1
			)`,
		},
		{
			DatasetRelationshipDaily,
			"canonical IDs absent from relationship_people",
			`SELECT count(*) FROM (
				SELECT DISTINCT d.canonical_id
				FROM ` + daily + ` d
				LEFT JOIN ` + people + ` p USING (canonical_id)
				WHERE p.canonical_id IS NULL
			)`,
		},
		{
			DatasetRelationshipDaily,
			"owner canonical IDs are present",
			`SELECT count(*) FROM ` + daily + ` d
			 JOIN ` + people + ` p USING (canonical_id)
			 WHERE p.is_owner`,
		},
		{
			DatasetRelationshipDaily,
			"invalid components or modality mask",
			`SELECT count(*) FROM ` + daily + `
			 WHERE canonical_id IS NULL OR event_date IS NULL
			    OR sent_units IS NULL OR sent_units < 0
			    OR received_units IS NULL OR received_units < 0
			    OR meeting_units IS NULL OR meeting_units < 0
			    OR modality_mask IS NULL
			    OR (modality_mask & 7::UTINYINT) IS DISTINCT FROM modality_mask
			    OR last_at IS NULL OR last_at::DATE IS DISTINCT FROM event_date`,
		},
	}
	for _, check := range checks {
		var count int64
		if err := db.QueryRowContext(ctx, check.query).Scan(&count); err != nil {
			return fmt.Errorf("validate %s %s: %w", check.dataset, check.invariant, err)
		}
		if count != 0 {
			return fmt.Errorf("validate %s: %d %s", check.dataset, count, check.invariant)
		}
	}
	return nil
}

type schemaColumn struct {
	name string
	typ  string
}

const duckDBTypeBigInt = "BIGINT"
const duckDBTypeBoolean = "BOOLEAN"
const duckDBTypeVarchar = "VARCHAR"
const duckDBTypeTimestamp = "TIMESTAMP"

var datasetSchemas = map[string][]schemaColumn{
	DatasetMeetingGroups: {{"message_id", duckDBTypeBigInt}, {"group_id", duckDBTypeBigInt}},
	DatasetActivity: {
		{"message_id", duckDBTypeBigInt},
		{"conversation_id", duckDBTypeBigInt},
		{"source_id", duckDBTypeBigInt},
		{"source_type", duckDBTypeVarchar},
		{"occurred_at", duckDBTypeTimestamp},
		{"message_type", duckDBTypeVarchar},
		{"conversation_type", duckDBTypeVarchar},
		{"entry_kind", duckDBTypeVarchar},
		{"is_chat", duckDBTypeBoolean},
		{"is_from_me", duckDBTypeBoolean},
		{"attachment_count", "INTEGER"},
		{"has_attachments", duckDBTypeBoolean},
		{"deleted_from_source", duckDBTypeBoolean},
		{"unsent", duckDBTypeBoolean},
		{"email_invite", duckDBTypeBoolean},
		{"canonical_id", duckDBTypeBigInt},
		{"participant_domain", duckDBTypeVarchar},
		{"is_direct", duckDBTypeBoolean},
		{"is_conversation_member", duckDBTypeBoolean},
		{"is_sender", duckDBTypeBoolean},
		{"is_author", duckDBTypeBoolean},
		{"is_owner", duckDBTypeBoolean},
		{"occurred_year", duckDBTypeBigInt},
	},
	DatasetPeople: {
		{"canonical_id", duckDBTypeBigInt},
		{"display_label", duckDBTypeVarchar},
		{"partial_label", duckDBTypeBoolean},
		{"member_ids", "BIGINT[]"},
		{"search_values", "VARCHAR[]"},
		{
			"search_primitives",
			"STRUCT(kind VARCHAR, match_value VARCHAR, display_value VARCHAR, \"source\" VARCHAR, participant_id BIGINT)[]",
		},
		{"is_owner", duckDBTypeBoolean},
		{"activity_count", duckDBTypeBigInt},
		{"meeting_count", duckDBTypeBigInt},
		{"file_count", duckDBTypeBigInt},
		{"first_at", duckDBTypeTimestamp},
		{"last_at", duckDBTypeTimestamp},
		{"source_counts", "STRUCT(source_type VARCHAR, count BIGINT)[]"},
		{
			"source_rollups",
			"STRUCT(source_id BIGINT, source_type VARCHAR, activity_count BIGINT, meeting_groups BIGINT[], file_count BIGINT, first_at TIMESTAMP, last_at TIMESTAMP)[]",
		},
		{"current_temperature", "INTEGER"},
		{"current_temperature_rank", duckDBTypeBigInt},
		{"current_temperature_population", duckDBTypeBigInt},
		{"current_raw_score", "DOUBLE"},
		{"current_sent_signal", "DOUBLE"},
		{"current_received_volume", "DOUBLE"},
		{"current_meeting_signal", "DOUBLE"},
		{"current_modalities", "INTEGER"},
		{"temperature_effective_date", "DATE"},
		{"temperature_effective_at", duckDBTypeTimestamp},
		{"temperature_score_version", "INTEGER"},
		{
			"annual_temperatures",
			"STRUCT(\"year\" INTEGER, temperature INTEGER, rank BIGINT, population BIGINT, raw_score DOUBLE, sent_signal DOUBLE, received_volume DOUBLE, meeting_signal DOUBLE, modalities INTEGER)[]",
		},
		{"peak_temperature", "INTEGER"},
		{"peak_year", "INTEGER"},
	},
	DatasetDomains: {
		{"domain", duckDBTypeVarchar},
		{"activity_count", duckDBTypeBigInt},
		{"person_count", duckDBTypeBigInt},
		{"file_count", duckDBTypeBigInt},
		{"first_at", duckDBTypeTimestamp},
		{"last_at", duckDBTypeTimestamp},
		{"source_counts", "STRUCT(source_type VARCHAR, count BIGINT)[]"},
	},
	DatasetDomainMembers: {
		{"domain", duckDBTypeVarchar},
		{"kind", "UTINYINT"},
		{"id", duckDBTypeBigInt},
	},
	DatasetExploreGroupTotals: {
		{"dimension", duckDBTypeVarchar},
		{"group_value", duckDBTypeVarchar},
		{"group_count", duckDBTypeBigInt},
		{"estimated_bytes", duckDBTypeBigInt},
		{"latest_at", duckDBTypeTimestamp},
	},
	DatasetRelationshipDaily: {
		{"canonical_id", duckDBTypeBigInt},
		{"event_date", "DATE"},
		{"sent_units", duckDBTypeBigInt},
		{"received_units", duckDBTypeBigInt},
		{"meeting_units", duckDBTypeBigInt},
		{"modality_mask", "UTINYINT"},
		{"last_at", duckDBTypeTimestamp},
	},
	DatasetLogicalContributions: {
		{"relation_kind", "UTINYINT"},
		{"entry_key", duckDBTypeVarchar},
		{"anchor_message_id", duckDBTypeBigInt},
		{"conversation_id", duckDBTypeBigInt},
		{"source_id", duckDBTypeBigInt},
		{"source_type", duckDBTypeVarchar},
		{"occurred_at", duckDBTypeTimestamp},
		{"message_type", duckDBTypeVarchar},
		{"entry_kind", duckDBTypeVarchar},
		{"is_from_me", duckDBTypeBoolean},
		{"attachment_count", duckDBTypeBigInt},
		{"canonical_id", duckDBTypeBigInt},
		{"is_author", duckDBTypeBoolean},
		{"is_owner", duckDBTypeBoolean},
		{"with_owner", duckDBTypeBoolean},
		{"domain", duckDBTypeVarchar},
		{"deleted_from_source", duckDBTypeBoolean},
	},
	DatasetTemperatureContributions: {
		{"canonical_id", duckDBTypeBigInt},
		{"event_date", "DATE"},
		{"sent_count", duckDBTypeBigInt},
		{"received_count", duckDBTypeBigInt},
		{"meeting_count", duckDBTypeBigInt},
		{"email_count", duckDBTypeBigInt},
		{"chat_count", duckDBTypeBigInt},
		{"total_count", duckDBTypeBigInt},
		{"modality_mask", "UTINYINT"},
		{"last_at", duckDBTypeTimestamp},
	},
}

func validateDatasetSchema(
	ctx context.Context,
	db sqlExecutor,
	dataset, relation string,
) error {
	expected, ok := datasetSchemas[dataset]
	if !ok {
		return fmt.Errorf("validate %s schema: no expected schema", dataset)
	}
	rows, err := db.QueryContext(ctx, "DESCRIBE SELECT * FROM "+relation)
	if err != nil {
		return fmt.Errorf("validate %s schema: %w", dataset, err)
	}
	defer func() { _ = rows.Close() }()

	actual := make([]schemaColumn, 0, len(expected))
	for rows.Next() {
		var name, typ string
		var nullable, key, defaultValue, extra sql.NullString
		if err := rows.Scan(
			&name,
			&typ,
			&nullable,
			&key,
			&defaultValue,
			&extra,
		); err != nil {
			return fmt.Errorf("validate %s schema: scan: %w", dataset, err)
		}
		actual = append(actual, schemaColumn{name: name, typ: typ})
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("validate %s schema: iterate: %w", dataset, err)
	}
	if len(actual) != len(expected) {
		return fmt.Errorf(
			"validate %s schema: expected %d columns, got %d",
			dataset,
			len(expected),
			len(actual),
		)
	}
	for i := range expected {
		if actual[i] != expected[i] {
			return fmt.Errorf(
				"validate %s schema: column %d expected %s %s, got %s %s",
				dataset,
				i+1,
				expected[i].name,
				expected[i].typ,
				actual[i].name,
				actual[i].typ,
			)
		}
	}
	return nil
}
