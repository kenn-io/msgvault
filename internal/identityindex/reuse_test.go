package identityindex

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/duckdbutil"
)

func TestRefreshRelationshipActivity(t *testing.T) {
	start := time.Date(2026, 7, 20, 9, 0, 0, 0, time.UTC)
	settled := start.AddDate(2, 0, 0)
	// Scenarios with the same starting archive share its committed build. Each
	// scenario edits its own copy of the base tables.
	for _, archive := range []struct {
		name          string
		before, after time.Time
		scenarios     []string
	}{
		{"email history", settled, settled, []string{
			"unchanged", "unsent", "move year", "delete year", "roster", "canonical", "owner",
			"directory edit", "email invitation", "cold conversation", "empty activity year",
		}},
		{"before cutoff", start, start.Add(2 * time.Hour), []string{"cutoff advances"}},
		{"after cutoff", start.Add(2 * time.Hour), start, []string{"cutoff retreats"}},
		{"owner sender", settled, settled, []string{"attendee removed"}},
		{"chat history", settled, settled, []string{"cross-year chat"}},
		{"one day", settled, settled, []string{"same-day edits"}},
		{"meetings", settled, settled, []string{"meeting regroup", "meeting owner removed"}},
	} {
		t.Run(archive.name, func(t *testing.T) {
			t.Parallel()
			groups := ""
			if archive.name == "meetings" {
				groups = "(SELECT * FROM (VALUES (99::BIGINT,99::BIGINT),(100::BIGINT,99::BIGINT)) AS links(message_id,group_id))"
			}
			committed, db := writeRelationshipBaseFixture(t, false)
			if archive.name == "chat history" {
				setChatRelationshipFixture(t, db, committed, 100, 2026, false)
			} else if archive.name != "owner sender" {
				// A received email from the non-owner contributes to temperature.
				rewriteRelationshipBase(t, db, committed, "messages", "SELECT * REPLACE (2::BIGINT AS sender_id) FROM src")
			}
			addRelationshipHistory(t, db, committed)
			switch archive.name {
			case "meetings":
				rewriteRelationshipBase(t, db, committed, "messages", "SELECT * REPLACE ('meeting_transcript' AS message_type) FROM src")
				// The earlier transcript relies on the other copy for owner evidence.
				rewriteRelationshipBase(t, db, committed, "message_recipients", "SELECT * FROM src WHERE message_id=100 OR participant_id<>1")
			case "one day":
				rewriteRelationshipBase(t, db, committed, "messages", `SELECT * FROM src
					UNION ALL SELECT * EXCLUDE(n) REPLACE (n AS id, sent_at + INTERVAL '1 hour' AS sent_at)
					FROM src, range(101,103) r(n) WHERE id=100`)
				rewriteRelationshipBase(t, db, committed, "message_recipients", `SELECT * FROM src
					UNION ALL SELECT * EXCLUDE(n) REPLACE (n AS message_id) FROM src, range(101,103) r(n) WHERE message_id=100`)
			}
			base := filepath.Join(t.TempDir(), "base")
			require.NoError(t, os.CopyFS(base, os.DirFS(committed)))
			_, err := Build(t.Context(), db, BuildOptions{StagedBaseRoot: committed, OutputRoot: committed, EffectiveAt: archive.before, MeetingGroups: groups})
			require.NoError(t, err)
			for _, scenario := range archive.scenarios {
				t.Run(scenario, func(t *testing.T) {
					t.Parallel()
					testRefreshRelationshipActivity(t, scenario, base, committed, groups, archive.after)
				})
			}
		})
	}
}

// testRefreshRelationshipActivity edits a copy of the base tables, refreshes the
// committed activity, and compares the result with a full build.
func testRefreshRelationshipActivity(t *testing.T, scenario, base, committed, groups string, after time.Time) {
	t.Helper()
	require := require.New(t)
	assert := assert.New(t)
	staged := filepath.Join(t.TempDir(), "staged")
	require.NoError(os.CopyFS(staged, os.DirFS(base)))
	opened, err := duckdbutil.Open(t.Context(), duckdbutil.BuilderPolicy(filepath.Join(t.TempDir(), "duckdb-tmp")))
	require.NoError(err)
	db := duckdbutil.DB{DB: opened}
	t.Cleanup(func() { require.NoError(db.Close()) })
	opts := BuildOptions{CommittedRoot: committed, StagedBaseRoot: staged, OutputRoot: staged, EffectiveAt: after, ReuseUnchanged: true, MeetingGroups: groups}
	switch scenario {
	case "meeting regroup":
		opts.MeetingGroups = "(SELECT * FROM (VALUES (99::BIGINT,99::BIGINT),(100::BIGINT,100::BIGINT)) AS links(message_id,group_id))"
	case "meeting owner removed":
		rewriteRelationshipBase(t, db, staged, "message_recipients", "SELECT * FROM src WHERE participant_id <> 1")
	case "email invitation":
		rewriteRelationshipBase(t, db, staged, "messages", `SELECT * REPLACE (
			IF(id=100, 'calendar_event', message_type) AS message_type, id=100 AS archive_only) FROM src`)
	case "empty activity year":
		// The year is present in messages, but its only row has no source
		// for the activity projection. Neither generation has a shard.
		rewriteRelationshipBase(t, db, staged, "messages", `SELECT * FROM src UNION ALL
			SELECT * REPLACE (101 AS id, 3 AS source_id, TIMESTAMP '2027-01-01' AS sent_at, 2027 AS year)
			FROM src WHERE id=100`)
	case "cold conversation":
		rewriteRelationshipBase(t, db, staged, "messages", "SELECT *, IF(id=100,'cold','full') AS conversation_tier FROM src")
	case "same-day edits":
		rewriteRelationshipBase(t, db, staged, "messages", "SELECT * REPLACE (IF(id=101,4,sender_id) AS sender_id) FROM src WHERE id<>100")
		rewriteRelationshipBase(t, db, staged, "message_recipients", "SELECT * FROM src WHERE message_id<>100 AND NOT (message_id=101 AND recipient_type='cc')")
	case "directory edit":
		replaceRelationshipParquet(t, db, staged, "participant_identifiers", `SELECT 2::BIGINT AS participant_id,
			'email' AS identifier_type, 'new@example.org' AS identifier_value, 'New Name' AS display_value, true AS is_primary`)
		rewriteRelationshipBase(t, db, staged, "participants", "SELECT * REPLACE ('' AS display_name) FROM src")
	case "attendee removed":
		rewriteRelationshipBase(t, db, staged, "message_recipients", "SELECT * FROM src WHERE message_id <> 100 OR participant_id <> 2")
	case "unsent":
		opts.UnsentMessages = "(SELECT 100::BIGINT AS message_id)"
	case "move year":
		rewriteRelationshipBase(t, db, staged, "messages", "SELECT * REPLACE (IF(id=100, TIMESTAMP '2027-06-03', sent_at) AS sent_at) FROM src")
	case "delete year", "cross-year chat":
		rewriteRelationshipBase(t, db, staged, "messages", "SELECT * FROM src WHERE id <> 100")
	case "roster":
		replaceRelationshipParquet(t, db, staged, "conversation_participants", "SELECT 10::BIGINT AS conversation_id, 3::BIGINT AS participant_id")
	case "canonical":
		replaceRelationshipParquet(t, db, staged, "participant_clusters", "SELECT 4::BIGINT AS participant_id, 2::BIGINT AS canonical_id")
	case "owner":
		replaceRelationshipParquet(t, db, staged, "owner_participants", "SELECT 1::BIGINT AS source_id, 2::BIGINT AS participant_id")
	}
	progress := map[string]bool{}
	opts.Progress = func(dataset string, _ time.Duration) { progress[dataset] = true }
	actual, err := Build(t.Context(), db, opts)
	require.NoError(err)
	if scenario != "owner" && scenario != "roster" && scenario != "canonical" {
		assertSharedShards(t, committed, staged, filepath.Join(DatasetActivity, "occurred_year=2025"))
		if groups == "" {
			assert.False(progress["relationship_activity_edges"], "reduced the entire archive")
		}
	}
	if scenario == "cutoff advances" || scenario == "cutoff retreats" {
		assert.NotEqual(relationshipParquetCount(t, db, committed, DatasetTemperatureContributions),
			relationshipParquetCount(t, db, staged, DatasetTemperatureContributions))
	}
	if scenario == "unchanged" || scenario == "directory edit" || scenario == "cutoff advances" || scenario == "cutoff retreats" {
		for _, dataset := range []string{DatasetLogicalContributions, DatasetDomains, DatasetRelationshipDaily, DatasetMeetingGroups} {
			assertSharedShards(t, committed, staged, dataset)
		}
		if scenario == "unchanged" {
			assertSharedShards(t, committed, staged, DatasetTemperatureContributions)
		}
	}
	opts.ReuseUnchanged = false
	opts.OutputRoot = t.TempDir()
	expected, err := Build(t.Context(), db, opts)
	require.NoError(err)
	assert.Equal(expected.Stats, actual.Stats)
	assert.Equal(expected.ConversationParticipantsFingerprint, actual.ConversationParticipantsFingerprint)
	for _, dataset := range RequiredDatasets {
		current := readParquetRelation([]string{parquetDatasetGlob(staged, dataset)}, dataset == DatasetActivity)
		reference := readParquetRelation([]string{parquetDatasetGlob(opts.OutputRoot, dataset)}, dataset == DatasetActivity)
		var differences int64
		err := db.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT count(*) FROM (
			(SELECT * FROM %[1]s EXCEPT ALL SELECT * FROM %[2]s)
			UNION ALL (SELECT * FROM %[2]s EXCEPT ALL SELECT * FROM %[1]s))`, current, reference)).Scan(&differences)
		require.NoError(err)
		assert.Zero(differences, dataset)
	}
}

func rewriteRelationshipBase(t *testing.T, db duckdbutil.DB, root, dataset, query string) {
	t.Helper()
	old := moveRelationshipDatasetAside(t, root, dataset)
	output := filepath.Join(root, dataset, "data.parquet")
	require.NoError(t, os.MkdirAll(filepath.Dir(output), 0o755))
	_, err := db.ExecContext(t.Context(), "COPY (WITH src AS (SELECT * FROM read_parquet('"+quoteSQLString(parquetDatasetGlob(old, dataset))+"')) "+query+") TO '"+quoteSQLString(output)+"' (FORMAT PARQUET)")
	require.NoError(t, err)
}

func addRelationshipHistory(t *testing.T, db duckdbutil.DB, root string) {
	t.Helper()
	rewriteRelationshipBase(t, db, root, "messages", `SELECT * FROM src
		UNION ALL SELECT * REPLACE (99::BIGINT AS id, TIMESTAMP '2025-03-01' AS sent_at, 2025 AS year) FROM src`)
	rewriteRelationshipBase(t, db, root, "message_recipients", `SELECT * FROM src
		UNION ALL SELECT * REPLACE (99::BIGINT AS message_id) FROM src`)
}

func assertSharedShards(t *testing.T, committed, staged, dataset string) {
	t.Helper()
	shards, err := filepath.Glob(filepath.Join(committed, dataset, "*.parquet"))
	require.NoError(t, err)
	require.NotEmpty(t, shards)
	for _, path := range shards {
		old, err := os.Stat(path)
		require.NoError(t, err)
		fresh, err := os.Stat(filepath.Join(staged, dataset, filepath.Base(path)))
		require.NoError(t, err)
		assert.True(t, os.SameFile(old, fresh), dataset)
	}
}
