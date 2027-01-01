package identityindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/duckdbutil"
)

// Mode selects the base population used to build the relationship index.
type Mode uint8

const (
	ModeFull Mode = iota
	ModeIncremental
	ModeIndexOnly
	// ModeAppendRepair rebuilds activity after recipients, canonical links, or
	// unsent status change, reading committed and staged message shards together.
	ModeAppendRepair
)

// BuildOptions identifies committed, staged, and output cache roots.
type BuildOptions struct {
	// ReuseUnchanged compares complete staged base data with an intact prior generation.
	ReuseUnchanged bool
	// MeetingGroups names a relation with message_id and group_id columns.
	MeetingGroups string
	// UnsentMessages names a message_id relation; empty means no unsent messages.
	UnsentMessages string
	Mode           Mode
	CommittedRoot  string
	StagedBaseRoot string
	OutputRoot     string
	// ReplacedBaseDatasets identifies complete child exports during an append.
	ReplacedBaseDatasets map[string]bool
	// EffectiveAt pins recency decay and future-event exclusion to the cache
	// publication snapshot. A zero value falls back to the newest committed
	// activity timestamp, which keeps direct package callers deterministic.
	EffectiveAt time.Time
	Progress    func(dataset string, elapsed time.Duration)
}

// ActivityStats records the rows built in this run. Incremental builds
// report only their staged delta, so reporting does not rescan old activity.
// These construction metrics include unsent rows retained for Explore.
type ActivityStats struct {
	DirectRows               int64
	ConversationExpandedRows int64
	FinalRows                int64
	ExpansionRatio           float64
}

const (
	activityBuildRelation      = "relationship_build_activity"
	deltaActivityBuildRelation = "relationship_build_activity_delta"
)

// BuildResult contains marker data derived alongside the index.
type BuildResult struct {
	ConversationParticipantsFingerprint string
	Stats                               CacheStatsSummary
	Activity                            ActivityStats
}

type sqlExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (b builder) meetingGroups() string {
	if b.opts.MeetingGroups == "" {
		return "(SELECT NULL::BIGINT AS message_id, NULL::BIGINT AS group_id WHERE false)"
	}
	return b.opts.MeetingGroups
}

// Build derives the relationship datasets from schema-correct base Parquet.
// Incremental mode writes an activity delta, merges compact contributions,
// and refreshes the published summaries from those compact grains.
func Build(
	ctx context.Context,
	db sqlExecutor,
	opts BuildOptions,
) (result BuildResult, resultErr error) {
	b, err := newBuilder(db, opts)
	if err != nil {
		return BuildResult{}, err
	}
	defer func() {
		// Drop the build tables even when ctx was canceled mid-build.
		resultErr = errors.Join(resultErr, b.dropBuildTables(context.WithoutCancel(ctx)))
	}()

	b, err = b.buildActivity(ctx)
	if err != nil {
		return BuildResult{}, err
	}
	activity := b.activityRelation()
	repair, err := b.planContributionRepair(ctx)
	if err != nil {
		return BuildResult{}, err
	}
	if repair.enabled {
		activity = "(SELECT * FROM " + deltaActivityBuildRelation + ")"
	} else if opts.Mode == ModeIncremental {
		if err := b.materializeBuildTable(ctx, deltaActivityBuildRelation,
			b.deltaActivityRelation(), "relationship_activity_delta"); err != nil {
			return BuildResult{}, err
		}
	} else {
		if err := b.materializeBuildTable(ctx, activityBuildRelation,
			activity, "relationship_activity_edges"); err != nil {
			return BuildResult{}, err
		}
		activity = "(SELECT * FROM " + activityBuildRelation + ")"
	}
	effectiveAt, err := b.relationshipEffectiveAt(ctx, activity)
	if err != nil {
		return BuildResult{}, err
	}
	if err := b.materializeBuildTable(
		ctx,
		directoryBuildRelation,
		buildDirectorySQL(b.base),
		"relationship_directory",
	); err != nil {
		return BuildResult{}, err
	}
	if err := b.stageSummaries(ctx, activity, effectiveAt, repair); err != nil {
		return BuildResult{}, err
	}
	validationActivity := activity
	if opts.Mode == ModeIncremental {
		// The committed generation was validated before publication. Appends
		// use new message IDs, so only the staged edges need row validation.
		validationActivity = deltaActivityBuildRelation
	}
	if err := Validate(ctx, db, ValidationOptions{
		OutputRoot:             opts.OutputRoot,
		RequiredOutputDatasets: RequiredDatasets,
		ActivityRelation:       validationActivity,
	}); err != nil {
		return BuildResult{}, err
	}

	fingerprint, err := conversationParticipantsFingerprint(
		ctx,
		db,
		b.base("conversation_participants"),
	)
	if err != nil {
		return BuildResult{}, err
	}
	statsActivity := activity
	if opts.Mode == ModeIncremental {
		statsActivity = deltaActivityBuildRelation
	}
	activityStats, err := collectActivityStats(ctx, db, statsActivity)
	if err != nil {
		return BuildResult{}, err
	}
	var stats CacheStatsSummary
	if opts.Mode != ModeIndexOnly {
		stats, err = collectCacheStats(ctx, db, b.statsRelations())
		if err != nil {
			return BuildResult{}, err
		}
	}
	return BuildResult{
		ConversationParticipantsFingerprint: fingerprint,
		Stats:                               stats,
		Activity:                            activityStats,
	}, nil
}

// BuildActivity derives only the relationship activity dataset, the first step
// of Build. The other derived datasets are removed from the output.
func BuildActivity(ctx context.Context, db sqlExecutor, opts BuildOptions) error {
	b, err := newBuilder(db, opts)
	if err != nil {
		return err
	}
	_, err = b.buildActivity(ctx)
	return err
}

func newBuilder(db sqlExecutor, opts BuildOptions) (builder, error) {
	if db == nil {
		return builder{}, errors.New("build relationship index: nil database")
	}
	if err := validateBuildOptions(opts); err != nil {
		return builder{}, err
	}
	if opts.Mode > ModeAppendRepair {
		return builder{}, fmt.Errorf("build relationship index: unknown mode %d", opts.Mode)
	}
	return builder{db: db, opts: opts}, nil
}

// buildActivity returns the builder with what it learned about the base data.
func (b builder) buildActivity(ctx context.Context) (builder, error) {
	db, opts := b.db, b.opts
	b.baseRoots = make(map[string]string, len(baseIdentityDatasets))
	for _, dataset := range baseIdentityDatasets {
		root := opts.StagedBaseRoot
		if opts.Mode == ModeIndexOnly {
			hasStaged, err := datasetContainsParquet(opts.StagedBaseRoot, dataset)
			if err != nil {
				return b, fmt.Errorf("build relationship index in mode %d: inspect staged %s: %w", opts.Mode, dataset, err)
			}
			if !hasStaged {
				root = opts.CommittedRoot
			}
		}
		if err := requireParquetDataset(root, dataset); err != nil {
			return b, fmt.Errorf("build relationship index in mode %d: %w", opts.Mode, err)
		}
		b.baseRoots[dataset] = root
	}
	if opts.Mode == ModeIncremental {
		if err := requireParquetDataset(opts.CommittedRoot, DatasetActivity); err != nil {
			return b, fmt.Errorf("build incremental relationship index: %w", err)
		}
	}
	// Standalone legacy fixtures may omit the optional policy projection. A
	// current cache export always supplies it; inspect once before building facts.
	columns, err := func() ([]string, error) {
		rows, err := db.QueryContext(ctx, "SELECT * FROM "+b.messageRelation()+" LIMIT 0")
		if err != nil {
			return nil, fmt.Errorf("inspect message policy projection: %w", err)
		}
		defer func() { _ = rows.Close() }()
		columns, columnsErr := rows.Columns()
		rowsErr := rows.Err()
		closeErr := rows.Close()
		return columns, errors.Join(columnsErr, rowsErr, closeErr)
	}()
	if err != nil {
		return b, err
	}
	for _, column := range columns {
		if column == "conversation_tier" {
			b.hasConversationTier = true
		}
	}
	for _, dataset := range RequiredDatasets {
		if err := resetOutputDataset(opts.OutputRoot, dataset); err != nil {
			return b, err
		}
	}

	return b, b.copyRelationshipActivity(ctx)
}

var baseIdentityDatasets = []string{
	"messages",
	"sources",
	"conversations",
	"participants",
	"participant_identifiers",
	"message_recipients",
	"conversation_participants",
	"owner_participants",
	"participant_clusters",
	"person_display_names",
	"attachments",
}

type builder struct {
	hasConversationTier bool
	db                  sqlExecutor
	opts                BuildOptions
	baseRoots           map[string]string
}

func (b builder) stageSummaries(ctx context.Context, activity string, effectiveAt time.Time, repair contributionRepair) error {
	if repair.enabled {
		return b.repairSummaries(ctx, activity, effectiveAt, repair)
	}
	if err := b.materializeContributions(ctx, activity, effectiveAt); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetTemperatureContributions,
		"SELECT * FROM "+temperatureBuildRelation); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetLogicalContributions,
		"SELECT * FROM "+logicalBuildRelation); err != nil {
		return err
	}
	groups := b.meetingGroups()
	if err := b.copyDataset(ctx, DatasetMeetingGroups, b.meetingGroupProjection()); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetPeople, buildRelationshipPeopleSQL(effectiveAt, groups)); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetDomains, buildRelationshipDomainsSQL()); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetExploreGroupTotals, b.buildExploreGroupTotalsSQL()); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetDomainMembers, b.buildDomainMembersSQL()); err != nil {
		return err
	}
	if err := b.copyDataset(ctx, DatasetRelationshipDaily, buildRelationshipDailySQL(groups)); err != nil {
		return err
	}
	return nil
}

func (b builder) base(dataset string) string {
	if root, ok := b.baseRoots[dataset]; ok {
		return parquetDatasetGlob(root, dataset)
	}
	return parquetDatasetGlob(b.opts.StagedBaseRoot, dataset)
}

func (b builder) committed(dataset string) string {
	return parquetDatasetGlob(b.opts.CommittedRoot, dataset)
}

func (b builder) outputActivity() string {
	return parquetDatasetGlob(b.opts.OutputRoot, DatasetActivity)
}

func (b builder) activityRelation() string {
	paths := []string{b.outputActivity()}
	if b.opts.Mode == ModeIncremental {
		paths = append([]string{b.committed(DatasetActivity)}, paths...)
	}
	return b.expandedActivity(paths)
}

func (b builder) deltaActivityRelation() string {
	return b.expandedActivity([]string{b.outputActivity()})
}

func (b builder) expandedActivity(paths []string) string {
	return b.expandSparseActivity(readParquetRelation(paths, true))
}

func (b builder) expandSparseActivity(sparse string) string {
	return buildActivityRelation(
		sparse,
		readParquetRelation([]string{b.base("conversation_participants")}, false),
		readParquetRelation([]string{b.base("participants")}, false),
		readParquetRelation([]string{b.base("participant_clusters")}, false),
		readParquetRelation([]string{b.base("owner_participants")}, false),
	)
}

func (b builder) messageRelation() string {
	paths := []string{b.base("messages")}
	if b.opts.Mode == ModeAppendRepair {
		paths = append([]string{b.committed("messages")}, paths...)
	}
	return b.fullMessageRelation(readParquetRelation(paths, true))
}

func (b builder) fullMessageRelation(relation string) string {
	if b.hasConversationTier {
		return "(SELECT * FROM " + relation + " WHERE conversation_tier = 'full')"
	}
	return relation
}

func (b builder) recipientRelation() string {
	paths := []string{b.base("message_recipients")}
	if b.opts.Mode == ModeAppendRepair && !b.opts.ReplacedBaseDatasets["message_recipients"] {
		paths = append([]string{b.committed("message_recipients")}, paths...)
	}
	return readParquetRelation(paths, false)
}

func (b builder) statsRelations() cacheStatsRelations {
	relation := func(dataset string, hivePartitioning bool) string {
		paths := []string{b.base(dataset)}
		if (b.opts.Mode == ModeIncremental || b.opts.Mode == ModeAppendRepair) &&
			!b.opts.ReplacedBaseDatasets[dataset] {
			paths = append([]string{b.committed(dataset)}, paths...)
		}
		return readParquetRelation(paths, hivePartitioning)
	}
	return cacheStatsRelations{
		messages:     b.fullMessageRelation(relation("messages", true)),
		recipients:   relation("message_recipients", false),
		participants: readParquetRelation([]string{b.base("participants")}, false),
		attachments:  relation("attachments", false),
	}
}

func (b builder) copyDataset(ctx context.Context, dataset, query string) error {
	start := time.Now()
	output := filepath.Join(b.opts.OutputRoot, dataset, "data.parquet")
	options := "FORMAT PARQUET, COMPRESSION 'zstd'"
	if dataset == DatasetDomainMembers {
		options += ", ROW_GROUP_SIZE 16384"
	}
	statement := "COPY (" + query + ") TO '" + quoteSQLString(output) +
		"' (" + options + ")"
	if _, err := b.db.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("build %s: %w", dataset, err)
	}
	if b.opts.Progress != nil {
		b.opts.Progress(dataset, time.Since(start))
	}
	return nil
}

func (b builder) copyRelationshipActivity(ctx context.Context) error {
	start := time.Now()
	years, err := b.relationshipActivityYears(ctx)
	if err != nil {
		return err
	}

	output := filepath.Join(b.opts.OutputRoot, DatasetActivity)
	options := "FORMAT PARQUET, COMPRESSION 'zstd', PARTITION_BY (occurred_year), " +
		"WRITE_PARTITION_COLUMNS true, OVERWRITE_OR_IGNORE"
	if b.opts.ReuseUnchanged {
		if _, err := b.db.ExecContext(ctx, createActivityChanges); err != nil {
			return fmt.Errorf("prepare activity comparison: %w", err)
		}
	}
	for _, year := range years {
		query := buildSparseRelationshipActivitySQL(b.base, b.messageRelation(), b.recipientRelation(), year, b.opts.UnsentMessages)
		if b.opts.ReuseUnchanged {
			skipCopy, err := b.compareActivityYear(ctx, query, year)
			if err != nil {
				return err
			}
			if skipCopy {
				continue
			}
			query = "SELECT * FROM " + activityYearTable
		}
		statement := "COPY (" + query + ") TO '" + quoteSQLString(output) +
			"' (" + options + ")"
		if _, err := b.db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("build %s for year %d: %w", DatasetActivity, year, err)
		}
	}

	if b.opts.ReuseUnchanged {
		if _, err := b.db.ExecContext(ctx, "DROP TABLE IF EXISTS "+activityYearTable); err != nil {
			return fmt.Errorf("drop staged activity year: %w", err)
		}
	}
	hasActivity, err := datasetContainsParquet(b.opts.OutputRoot, DatasetActivity)
	if err != nil {
		return fmt.Errorf("inspect staged %s: %w", DatasetActivity, err)
	}
	if !hasActivity {
		if err := b.copyEmptyRelationshipActivity(ctx); err != nil {
			return err
		}
	}
	if b.opts.Progress != nil {
		b.opts.Progress(DatasetActivity, time.Since(start))
	}
	return nil
}

func (b builder) relationshipActivityYears(ctx context.Context) ([]int64, error) {
	query := `
		SELECT DISTINCT year(sent_at)::BIGINT AS occurred_year
		FROM ` + b.messageRelation()
	if b.opts.ReuseUnchanged {
		// Include years whose last message was removed or moved.
		query += " UNION SELECT occurred_year FROM " + readParquetRelation([]string{b.committed(DatasetActivity)}, true)
	}
	query += " ORDER BY occurred_year"
	rows, err := b.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list relationship activity years: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var years []int64
	for rows.Next() {
		var year int64
		if err := rows.Scan(&year); err != nil {
			return nil, fmt.Errorf("scan relationship activity year: %w", err)
		}
		years = append(years, year)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list relationship activity years: %w", err)
	}
	return years, nil
}

func (b builder) copyEmptyRelationshipActivity(ctx context.Context) error {
	emptyOutput := filepath.Join(
		b.opts.OutputRoot,
		DatasetActivity,
		"occurred_year=0",
		"empty.parquet",
	)
	if err := os.MkdirAll(filepath.Dir(emptyOutput), 0o755); err != nil {
		return fmt.Errorf("create empty %s partition: %w", DatasetActivity, err)
	}
	query := buildSparseRelationshipActivitySQL(b.base, b.messageRelation(), b.recipientRelation(), 0, b.opts.UnsentMessages)
	statement := "COPY (SELECT * FROM (" + query + ") WHERE false) TO '" +
		quoteSQLString(emptyOutput) + "' (FORMAT PARQUET, COMPRESSION 'zstd')"
	if _, err := b.db.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("build empty %s: %w", DatasetActivity, err)
	}
	return nil
}

func (b builder) materializeBuildTable(
	ctx context.Context,
	name, query, progressName string,
) error {
	start := time.Now()
	if _, err := b.db.ExecContext(ctx, "CREATE TEMP TABLE "+name+" AS "+query); err != nil {
		return fmt.Errorf("materialize %s: %w", progressName, err)
	}
	if b.opts.Progress != nil {
		b.opts.Progress(progressName, time.Since(start))
	}
	return nil
}

func (b builder) dropBuildTables(ctx context.Context) error {
	var result error
	for _, table := range []string{
		logicalBuildRelation, temperatureBuildRelation, directoryBuildRelation,
		activityBuildRelation, deltaActivityBuildRelation,
		activityYearTable, activityChangesTable, repairDaysTable, repairKeysTable, repairSparseTable,
	} {
		if _, err := b.db.ExecContext(
			ctx,
			"DROP TABLE IF EXISTS "+table,
		); err != nil {
			result = errors.Join(result, fmt.Errorf("drop %s: %w", table, err))
		}
	}
	return result
}

func (b builder) relationshipEffectiveAt(ctx context.Context, activity string) (time.Time, error) {
	if !b.opts.EffectiveAt.IsZero() {
		return b.opts.EffectiveAt.UTC(), nil
	}
	var newest sql.NullTime
	if err := b.db.QueryRowContext(ctx,
		"SELECT max(occurred_at) FROM "+activity+" WHERE NOT email_invite",
	).Scan(&newest); err != nil {
		return time.Time{}, fmt.Errorf("read relationship score effective time: %w", err)
	}
	if newest.Valid {
		return newest.Time.UTC(), nil
	}
	return time.Unix(0, 0).UTC(), nil
}

func validateBuildOptions(opts BuildOptions) error {
	for name, root := range map[string]string{
		"staged base": opts.StagedBaseRoot,
		"output":      opts.OutputRoot,
	} {
		if root == "" || !filepath.IsAbs(root) {
			return fmt.Errorf("build relationship index: %s root must be absolute", name)
		}
	}
	if opts.ReuseUnchanged && (opts.Mode != ModeFull || filepath.Clean(opts.CommittedRoot) == filepath.Clean(opts.OutputRoot)) {
		return errors.New("build relationship index: reuse requires a complete staged base and separate committed root")
	}
	if opts.Mode != ModeFull || opts.ReuseUnchanged {
		if opts.CommittedRoot == "" || !filepath.IsAbs(opts.CommittedRoot) {
			return errors.New("build relationship index: committed root must be absolute when reading a previous generation")
		}
	}
	return nil
}

func collectActivityStats(
	ctx context.Context,
	db sqlExecutor,
	activity string,
) (ActivityStats, error) {
	var result ActivityStats
	err := db.QueryRowContext(ctx, `
		SELECT count(*) FILTER (WHERE is_direct),
		       count(*) FILTER (WHERE is_conversation_member),
		       count(*)
		FROM `+activity).Scan(
		&result.DirectRows,
		&result.ConversationExpandedRows,
		&result.FinalRows,
	)
	if err != nil {
		return ActivityStats{}, fmt.Errorf("collect relationship activity stats: %w", err)
	}
	if result.DirectRows > 0 {
		result.ExpansionRatio = float64(result.FinalRows) / float64(result.DirectRows)
	}
	return result, nil
}

func requireParquetDataset(root, dataset string) error {
	found, err := datasetContainsParquet(root, dataset)
	if err != nil {
		return fmt.Errorf("inspect %s Parquet shards: %w", dataset, err)
	}
	if !found {
		return fmt.Errorf("%s has no Parquet shard", dataset)
	}
	return nil
}

func datasetContainsParquet(root, dataset string) (bool, error) {
	datasetRoot := filepath.Join(root, dataset)
	found := false
	err := filepath.WalkDir(datasetRoot, func(_ string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ".parquet") {
			found = true
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found, nil
}

func resetOutputDataset(root, dataset string) error {
	path := filepath.Join(root, dataset)
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("reset relationship index dataset %s: %w", dataset, err)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return fmt.Errorf("create relationship index dataset %s: %w", dataset, err)
	}
	return nil
}

func conversationParticipantsFingerprint(
	ctx context.Context,
	db sqlExecutor,
	path string,
) (string, error) {
	return FingerprintDuckDB(ctx, db, FingerprintConversationParticipants, `
		SELECT conversation_id::BIGINT, participant_id::BIGINT
		FROM read_parquet(?, hive_partitioning=false)
		ORDER BY conversation_id, participant_id
	`, path)
}

// FingerprintDuckDB streams an ordered query on the build's private DuckDB.
// With insertion order disabled, parallel ORDER BY can deliver separately
// sorted runs. Preserve order only for the hash so it matches SQLite.
func FingerprintDuckDB(
	ctx context.Context,
	db sqlExecutor,
	fingerprint func(FingerprintRows) (string, error),
	query string,
	args ...any,
) (result string, err error) {
	if _, err := db.ExecContext(ctx, "SET preserve_insertion_order = true"); err != nil {
		return "", fmt.Errorf("preserve fingerprint order: %w", err)
	}
	defer func() {
		// Restore the build policy even if the query was canceled.
		if _, restoreErr := db.ExecContext(context.WithoutCancel(ctx), "SET preserve_insertion_order = false"); restoreErr != nil {
			err = errors.Join(err, fmt.Errorf("restore DuckDB ordering: %w", restoreErr))
		}
	}()

	//nolint:rowserrcheck // The fingerprint function consumes the rows and checks rows.Err.
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", fmt.Errorf("query fingerprint rows: %w", err)
	}
	defer func() { _ = rows.Close() }()
	return fingerprint(rows)
}

func collectCacheStats(
	ctx context.Context,
	db sqlExecutor,
	inputs cacheStatsRelations,
) (CacheStatsSummary, error) {
	query := fmt.Sprintf(`
WITH messages AS (
	SELECT id::BIGINT AS id, source_id::BIGINT AS source_id,
	       sent_at::TIMESTAMP AS sent_at,
	       coalesce(try_cast(size_estimate AS BIGINT), 0) AS size_estimate
	FROM %s
), senders AS (
	SELECT %s AS email_address,
	       %s AS domain
	FROM %s mr
	JOIN %s p ON p.id = try_cast(mr.participant_id AS BIGINT)
	WHERE mr.recipient_type = 'from' AND EXISTS (SELECT 1 FROM messages m WHERE m.id=mr.message_id)
 GROUP BY 1, 2
)
SELECT
	(SELECT count(*) FROM messages),
	(SELECT count(DISTINCT source_id) FROM messages),
	(SELECT count(DISTINCT email_address) FROM senders),
	(SELECT count(DISTINCT domain) FROM senders),
	(SELECT min(year(sent_at)) FROM messages),
	(SELECT max(year(sent_at)) FROM messages),
	(SELECT `+SaturatedSumSQL("size_estimate")+` FROM messages),
	(SELECT `+SaturatedSumSQL("try_cast(a.size AS BIGINT)")+` FROM %s a WHERE EXISTS (SELECT 1 FROM messages m WHERE m.id=a.message_id))`,
		inputs.messages,
		SenderAddressExpr("mr", "p"),
		SenderDomainExpr("mr", "p"),
		inputs.recipients,
		inputs.participants,
		inputs.attachments,
	)
	var result CacheStatsSummary
	var minYear, maxYear sql.NullInt64
	err := db.QueryRowContext(ctx, query).Scan(
		&result.TotalMessages,
		&result.Sources,
		&result.UniqueSenders,
		&result.UniqueDomains,
		&minYear,
		&maxYear,
		&result.TotalSizeBytes,
		&result.AttachmentSizeBytes,
	)
	if err != nil {
		return CacheStatsSummary{}, fmt.Errorf("collect relationship cache stats: %w", err)
	}
	if minYear.Valid {
		result.MinYear = &minYear.Int64
	}
	if maxYear.Valid {
		result.MaxYear = &maxYear.Int64
	}
	return result, nil
}

type cacheStatsRelations struct {
	messages     string
	recipients   string
	participants string
	attachments  string
}

func readParquetRelation(paths []string, unionByName bool) string {
	quotedPaths := make([]string, len(paths))
	for i, path := range paths {
		quotedPaths[i] = "'" + quoteSQLString(path) + "'"
	}
	options := ", hive_partitioning=false"
	if unionByName {
		options = ", hive_partitioning=false, union_by_name=true"
	}
	return "read_parquet([" + strings.Join(quotedPaths, ",") + "]" + options + ")"
}

func parquetDatasetGlob(root, dataset string) string {
	if dataset == "messages" || dataset == DatasetActivity {
		return duckdbutil.ParquetGlob(root, dataset, "**", "*.parquet")
	}
	return duckdbutil.ParquetGlob(root, dataset, "*.parquet")
}

func quoteSQLString(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

// SenderEnvelopeDomainExpr extracts the domain after the final at sign.
func SenderEnvelopeDomainExpr(address string) string {
	return "CASE WHEN " + address + " LIKE '%@%' THEN LOWER(SUBSTR(" + address + ", LENGTH(RTRIM(" + address + ", REPLACE(" + address + ", '@', ''))) + 1)) END"
}

// RelaySenderDomainExpr resolves the sender domain using a relay address when present.
func RelaySenderDomainExpr(relay, senderDomain string) string {
	return "COALESCE(NULLIF(" + SenderEnvelopeDomainExpr(relay) + ", ''), " + senderDomain + ", '')"
}
