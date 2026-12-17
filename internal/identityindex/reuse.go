package identityindex

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"time"

	"go.kenn.io/msgvault/internal/duckdbutil"
)

const (
	repairSparseTable     = "relationship_build_repair_sparse"
	activityYearTable     = "relationship_build_year"
	activityChangesTable  = "relationship_build_changes"
	repairDaysTable       = "relationship_build_days"
	repairKeysTable       = "relationship_build_keys"
	createActivityChanges = "CREATE TEMP TABLE " + activityChangesTable + " (entry_key VARCHAR, event_date DATE)"
	// Use a full reduction for broad edits. These are planning bounds, never
	// limits on the rows published or on how far back edits are recognized.
	maxRepairKeys = 4096
	maxRepairRows = 100000
)

// A chat can span multiple years. Both old and new keys must be considered,
// even if the new export no longer has a row for an old key or day.
const activityKey = `CASE WHEN is_chat THEN 'conversation:' || source_id || ':' || conversation_id
	ELSE 'message:' || message_id END`

func (b builder) compareActivityYear(ctx context.Context, query string, year int64) (bool, error) {
	if _, err := b.db.ExecContext(ctx, "CREATE OR REPLACE TEMP TABLE "+activityYearTable+" AS "+query); err != nil {
		return false, fmt.Errorf("stage activity year %d: %w", year, err)
	}
	prior := readParquetRelation([]string{b.committed(DatasetActivity)}, true)
	diff := duckdbutil.ParquetDifferenceSQL("SELECT * FROM "+activityYearTable,
		fmt.Sprintf("SELECT * FROM %s WHERE occurred_year = %d", prior, year))
	changes, err := b.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s
		SELECT DISTINCT %s, occurred_at::DATE FROM (%s) LIMIT %d`,
		activityChangesTable, activityKey, diff, maxRepairKeys+1))
	if err != nil {
		return false, fmt.Errorf("compare activity year %d: %w", year, err)
	}
	n, err := changes.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count changes for activity year %d: %w", year, err)
	}
	if n != 0 {
		return false, nil
	}
	// A message year can project to no activity. With no rows on either
	// side there is no partition to link. The caller handles empty archives.
	var populated bool
	if err := b.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+activityYearTable+")").Scan(&populated); err != nil {
		return false, fmt.Errorf("inspect activity year %d: %w", year, err)
	}
	if !populated {
		return true, nil
	}
	yearDir := filepath.Join(DatasetActivity, fmt.Sprintf("occurred_year=%d", year))
	return true, b.linkDataset(yearDir)
}

func (b builder) linkDataset(dataset string) error {
	return duckdbutil.LinkParquetFiles(filepath.Join(b.opts.CommittedRoot, dataset),
		filepath.Join(b.opts.OutputRoot, dataset))
}

// Direct edges are compared in the sparse rows. Check the other input to
// expansion, the current roster resolved through canonical people and owners.
// A directory edit not affecting the roster still updates the people dataset.
func (b builder) rosterChanged(ctx context.Context) (bool, error) {
	roster := func(path func(string) string) string {
		relation := func(name string) string { return readParquetRelation([]string{path(name)}, false) }
		return fmt.Sprintf(`WITH canon AS (%s), owners AS (%s)
			SELECT cp.conversation_id, c.canonical_id, c.participant_domain, o.canonical_id IS NOT NULL AS is_owner
			FROM %s cp LEFT JOIN canon c USING (participant_id) LEFT JOIN owners o USING (canonical_id) GROUP BY ALL`,
			CanonicalParticipantsSQL(relation("participants"), relation("participant_clusters")),
			OwnerCanonicalsSQL(relation("owner_participants"), "canon"), relation("conversation_participants"))
	}
	var changed bool
	diff := duckdbutil.ParquetDifferenceSQL(roster(b.base), roster(b.committed))
	if err := b.db.QueryRowContext(ctx, "SELECT EXISTS ("+diff+")").Scan(&changed); err != nil {
		return false, fmt.Errorf("compare resolved relationship roster: %w", err)
	}
	return changed, nil
}

func (b builder) meetingGroupProjection() string {
	return "SELECT message_id::BIGINT AS message_id, group_id::BIGINT AS group_id FROM " + b.meetingGroups()
}

// A transcript can supply the owner or the representative copy for a
// different day. Recompute the entire reduction if group membership changed
// or a repaired day includes any linked copy, including one no longer visible.
func (b builder) needsFullMeetingReduction(ctx context.Context) (bool, error) {
	previous := readParquetRelation([]string{b.committed(DatasetMeetingGroups)}, false)
	diff := duckdbutil.ParquetDifferenceSQL(b.meetingGroupProjection(), "SELECT * FROM "+previous)
	var changed bool
	if err := b.db.QueryRowContext(ctx, "SELECT EXISTS ("+diff+")").Scan(&changed); err != nil {
		return false, fmt.Errorf("compare meeting groups: %w", err)
	}
	if changed {
		return true, nil
	}
	activity := readParquetRelation([]string{b.committed(DatasetActivity), b.outputActivity()}, true)
	query := fmt.Sprintf(`WITH linked AS (
		SELECT message_id FROM %[1]s WHERE group_id IN (
			SELECT group_id FROM %[1]s GROUP BY group_id HAVING count(*) > 1
		)
	)
	SELECT EXISTS (SELECT 1 FROM %[2]s
		WHERE message_id IN (SELECT message_id FROM linked)
		  AND occurred_at::DATE IN (SELECT event_date FROM %[3]s))`, previous, activity, repairDaysTable)
	if err := b.db.QueryRowContext(ctx, query).Scan(&changed); err != nil {
		return false, fmt.Errorf("inspect linked meeting dates: %w", err)
	}
	return changed, nil
}

type contributionRepair struct {
	enabled     bool
	logical     bool
	temperature bool
}

// planContributionRepair defaults to a full reduction. A narrower build
// expands whole changed entries and entire days. Every chat it reads includes
// all years, so it retains the same anchor and roster as a full expansion.
func (b builder) planContributionRepair(ctx context.Context) (contributionRepair, error) {
	if !b.opts.ReuseUnchanged || b.opts.EffectiveAt.IsZero() {
		return contributionRepair{}, nil
	}
	var changes int64
	var invalid bool
	if err := b.db.QueryRowContext(ctx, "SELECT count(*), count(*) <> count(entry_key) FROM "+activityChangesTable).Scan(&changes, &invalid); err != nil {
		return contributionRepair{}, fmt.Errorf("inspect relationship changes: %w", err)
	}
	if invalid || changes > maxRepairKeys {
		return contributionRepair{}, nil
	}
	changed, err := b.rosterChanged(ctx)
	if err != nil || changed {
		return contributionRepair{}, err
	}

	var cutoff sql.NullTime
	people := readParquetRelation([]string{b.committed(DatasetPeople)}, false)
	if err := b.db.QueryRowContext(ctx, "SELECT max(temperature_effective_at) FROM "+people).Scan(&cutoff); err != nil {
		return contributionRepair{}, fmt.Errorf("read prior relationship cutoff: %w", err)
	}
	if !cutoff.Valid {
		return contributionRepair{}, nil
	}
	earlier, later := cutoff.Time.UTC(), b.opts.EffectiveAt.UTC()
	if earlier.After(later) {
		earlier, later = later, earlier
	}
	sparse := readParquetRelation([]string{b.outputActivity()}, true)
	// Include dates crossing the score cutoff even when no message changed.
	// The previous day for deleted and moved messages comes from the diff.
	days := fmt.Sprintf(`CREATE TEMP TABLE %s AS
		SELECT event_date FROM %s UNION
		SELECT occurred_at::DATE FROM %s
		WHERE (occurred_at > ? AND occurred_at <= ?)
		   OR (is_chat AND (%s) IN (SELECT entry_key FROM %s))
		LIMIT %d`, repairDaysTable, activityChangesTable, sparse, activityKey, activityChangesTable, maxRepairKeys+1)
	if _, err := b.db.ExecContext(ctx, days, earlier, later); err != nil {
		return contributionRepair{}, fmt.Errorf("stage changed relationship dates: %w", err)
	}
	var dates int
	if err := b.db.QueryRowContext(ctx, "SELECT count(*) FROM "+repairDaysTable).Scan(&dates); err != nil {
		return contributionRepair{}, fmt.Errorf("count changed relationship dates: %w", err)
	}
	if dates > maxRepairKeys {
		return contributionRepair{}, nil
	}
	fullMeetings, err := b.needsFullMeetingReduction(ctx)
	if err != nil || fullMeetings {
		return contributionRepair{}, err
	}
	keys := fmt.Sprintf(`CREATE TEMP TABLE %s AS
		SELECT entry_key FROM %s UNION
		SELECT %s FROM %s WHERE is_chat AND occurred_at::DATE IN (SELECT event_date FROM %s)`,
		repairKeysTable, activityChangesTable, activityKey, sparse, repairDaysTable)
	if _, err := b.db.ExecContext(ctx, keys); err != nil {
		return contributionRepair{}, fmt.Errorf("stage changed relationship entries: %w", err)
	}
	subset := fmt.Sprintf(`(SELECT * FROM %s WHERE occurred_at::DATE IN (SELECT event_date FROM %s)
		OR (%s) IN (SELECT entry_key FROM %s))`, sparse, repairDaysTable, activityKey, repairKeysTable)
	// Expansion reads sparse activity several times. Keep just the bounded
	// working set, so those reads never rescan the entire committed archive.
	scope := fmt.Sprintf("SELECT * FROM %s LIMIT %d", subset, maxRepairRows+1)
	if dates == 0 {
		scope = "SELECT * FROM " + sparse + " WHERE false"
	}
	if err := b.materializeBuildTable(ctx, repairSparseTable, scope, "relationship_affected_rows"); err != nil {
		return contributionRepair{}, err
	}
	var n int64
	if err := b.db.QueryRowContext(ctx, "SELECT count(*) FROM "+repairSparseTable).Scan(&n); err != nil {
		return contributionRepair{}, fmt.Errorf("count affected relationship rows: %w", err)
	}
	if n > maxRepairRows {
		return contributionRepair{}, nil
	}
	if err := b.materializeBuildTable(ctx, deltaActivityBuildRelation, b.expandSparseActivity(repairSparseTable), "relationship_activity_delta"); err != nil {
		return contributionRepair{}, err
	}
	return contributionRepair{enabled: true, logical: changes > 0, temperature: dates > 0}, nil
}

// Replace complete grains. Adding a delta to prior counts would retain
// removed recipients, deleted messages and displaced chat anchors.
func (b builder) repairSummaries(ctx context.Context, activity string, effectiveAt time.Time, repair contributionRepair) error {
	link := func(dataset string) error {
		start := time.Now()
		if err := b.linkDataset(dataset); err != nil {
			return err
		}
		if b.opts.Progress != nil {
			b.opts.Progress(dataset, time.Since(start))
		}
		return nil
	}
	if repair.logical {
		touched := "(SELECT entry_key FROM " + activityChangesTable + ")"
		updates := buildLogicalActivityMaterializationSQL("(SELECT * FROM " + activity + " WHERE (" + activityKey + ") IN " + touched + ")")
		query := "SELECT * FROM " + readParquetRelation([]string{b.committed(DatasetLogicalContributions)}, false) +
			" WHERE entry_key IS NULL OR entry_key NOT IN " + touched + " UNION ALL SELECT * FROM (" + updates + ")"
		if err := b.copyDataset(ctx, DatasetLogicalContributions, query); err != nil {
			return err
		}
	} else if err := link(DatasetLogicalContributions); err != nil {
		return err
	}
	if repair.temperature {
		touched := "(SELECT event_date FROM " + repairDaysTable + ")"
		updates := buildRelationshipTemperatureDailySQL("(SELECT * FROM "+activity+" WHERE occurred_at::DATE IN "+touched+")", b.meetingGroups(), effectiveAt)
		query := "SELECT * FROM " + readParquetRelation([]string{b.committed(DatasetTemperatureContributions)}, false) +
			" WHERE event_date NOT IN " + touched + " UNION ALL SELECT * FROM (" + updates + ") ORDER BY canonical_id,event_date"
		if err := b.copyDataset(ctx, DatasetTemperatureContributions, query); err != nil {
			return err
		}
	} else if err := link(DatasetTemperatureContributions); err != nil {
		return err
	}

	// Read compact results directly from staging. No need for full temporary
	// copies of the old or merged contribution tables.
	source := func(dataset string) string {
		return readParquetRelation([]string{parquetDatasetGlob(b.opts.OutputRoot, dataset)}, false)
	}
	summary := func(dataset, query string) error {
		return b.copyDataset(ctx, dataset, fmt.Sprintf(`WITH %s AS NOT MATERIALIZED (SELECT * FROM %s),
			%s AS NOT MATERIALIZED (SELECT * FROM %s) SELECT * FROM (%s)`,
			logicalBuildRelation, source(DatasetLogicalContributions), temperatureBuildRelation, source(DatasetTemperatureContributions), query))
	}
	if err := link(DatasetMeetingGroups); err != nil {
		return err
	}
	if err := summary(DatasetPeople, buildRelationshipPeopleSQL(effectiveAt, b.meetingGroups())); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetExploreGroupTotals, b.buildExploreGroupTotalsSQL()); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetDomainMembers, b.buildDomainMembersSQL()); err != nil {
		return err
	}
	if !repair.logical {
		if err := link(DatasetDomains); err != nil {
			return err
		}
		return link(DatasetRelationshipDaily)
	}
	if err := summary(DatasetDomains, buildRelationshipDomainsSQL()); err != nil {
		return err
	}
	return summary(DatasetRelationshipDaily, buildRelationshipDailySQL(b.meetingGroups()))
}
