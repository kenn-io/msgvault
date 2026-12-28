package identityindex

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/duckdbutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildExcludesRooms(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	// Calendar rooms arrive as message recipients, outside the conversation roster.
	_, err := db.ExecContext(t.Context(), `CREATE TEMP TABLE room_participants AS
			SELECT * FROM read_parquet(?) UNION ALL
			SELECT 5, 'room@resource.calendar.google.com', 'resource.calendar.google.com', 'Room 4B', ''`, parquetDatasetGlob(root, "participants"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "participants", "SELECT * FROM room_participants")
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE room_messages AS
			SELECT * FROM read_parquet(?) UNION ALL
			SELECT * REPLACE (101 AS id, NULL::BIGINT AS sender_id, 11::BIGINT AS conversation_id) FROM read_parquet(?)`, parquetDatasetGlob(root, "messages"), parquetDatasetGlob(root, "messages"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "messages", "SELECT * FROM room_messages")
	replaceRelationshipParquet(t, db, root, "message_recipients", `SELECT 100::BIGINT AS message_id, 1::BIGINT AS participant_id, 'from' AS recipient_type, 'Alice' AS display_name UNION ALL SELECT 100, 2, 'to', '' UNION ALL SELECT 100, 5, 'to', 'Room 4B' UNION ALL SELECT 101, 5, 'to', 'Room 4B'`)
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE room_conversations AS
		SELECT * FROM read_parquet(?) UNION ALL
		SELECT 11, 'thread-11', 'Room invitation', 'email_thread'`, parquetDatasetGlob(root, "conversations"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "conversations", "SELECT * FROM room_conversations")

	_, err = Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root})
	requirements.NoError(err)
	var roomRows, aliceCount int64
	requirements.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?) WHERE list_contains(member_ids, 5)`, relationshipParquetGlob(root, DatasetPeople)).Scan(&roomRows))
	assertions.Zero(roomRows)
	requirements.NoError(db.QueryRowContext(t.Context(), `SELECT activity_count FROM read_parquet(?) WHERE canonical_id = 1`, relationshipParquetGlob(root, DatasetPeople)).Scan(&aliceCount))
	assertions.Equal(int64(1), aliceCount, "Alice's activity is preserved while the room-only message is excluded")
	requirements.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?) WHERE domain = 'resource.calendar.google.com'`, relationshipParquetGlob(root, DatasetDomains)).Scan(&roomRows))
	assertions.Zero(roomRows)
	requirements.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?, hive_partitioning=true, union_by_name=true) WHERE participant_domain = 'resource.calendar.google.com'`, relationshipParquetGlob(root, DatasetActivity)).Scan(&roomRows))
	assertions.Zero(roomRows)
	requirements.NoError(db.QueryRowContext(t.Context(), `SELECT count(*) FROM read_parquet(?, hive_partitioning=true, union_by_name=true) WHERE canonical_id = 1`, relationshipParquetGlob(root, DatasetActivity)).Scan(&aliceCount))
	assertions.Positive(aliceCount)
}

func TestBuildCountsMeetingGroupsAcrossSources(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := db.ExecContext(t.Context(), `CREATE TEMP TABLE meeting_messages AS
		SELECT * REPLACE ('meeting_transcript' AS message_type) FROM read_parquet(?)
		UNION ALL SELECT * REPLACE (101::BIGINT AS id, 2::BIGINT AS source_id, 'copy' AS source_message_id, 'meeting_transcript' AS message_type) FROM read_parquet(?)`, parquetDatasetGlob(root, "messages"), parquetDatasetGlob(root, "messages"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "messages", "SELECT * FROM meeting_messages")
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE meeting_sources AS SELECT * FROM read_parquet(?) UNION ALL SELECT * REPLACE (2::BIGINT AS id) FROM read_parquet(?)`, parquetDatasetGlob(root, "sources"), parquetDatasetGlob(root, "sources"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "sources", "SELECT * FROM meeting_sources")
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE meeting_recipients AS SELECT * FROM read_parquet(?) UNION ALL SELECT * REPLACE (101::BIGINT AS message_id) FROM read_parquet(?) UNION ALL SELECT * REPLACE (101::BIGINT AS message_id, 4::BIGINT AS participant_id) FROM read_parquet(?) WHERE participant_id = 1`, parquetDatasetGlob(root, "message_recipients"), parquetDatasetGlob(root, "message_recipients"), parquetDatasetGlob(root, "message_recipients"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "message_recipients", "SELECT * FROM meeting_recipients")
	_, err = Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root, MeetingGroups: "(SELECT 100::BIGINT AS message_id, 100::BIGINT AS group_id UNION ALL SELECT 101, 100)"})
	requirements.NoError(err)
	var activity, meetings, firstSource, secondSource int64
	err = db.QueryRowContext(t.Context(), `SELECT activity_count, meeting_count, len(source_rollups[1].meeting_groups), len(source_rollups[2].meeting_groups) FROM read_parquet(?) WHERE canonical_id = 1`, relationshipParquetGlob(root, DatasetPeople)).Scan(&activity, &meetings, &firstSource, &secondSource)
	requirements.NoError(err)
	assertions.Equal(int64(2), activity)
	assertions.Equal(int64(1), meetings)
	assertions.Equal(int64(1), firstSource)
	assertions.Equal(int64(1), secondSource)
}

func TestBuildPublishesFourRelationshipDatasets(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	root, db := writeRelationshipBaseFixture(t, false)

	result, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: root,
		OutputRoot:     root,
	})
	requirements.NoError(err)

	for _, dataset := range RequiredDatasets {
		assertions.DirExists(filepath.Join(root, dataset), dataset)
	}
	assertions.FileExists(filepath.Join(
		root,
		DatasetActivity,
		"occurred_year=2026",
		"data_0.parquet",
	))

	assertions.Equal(int64(2), result.Activity.DirectRows)
	assertions.Equal(int64(1), result.Activity.ConversationExpandedRows)
	assertions.Equal(int64(3), result.Activity.FinalRows)
	assertions.InDelta(1.5, result.Activity.ExpansionRatio, 0.0001)
	assertions.Equal(int64(1), result.Stats.TotalMessages)
	assertions.NotEmpty(result.ConversationParticipantsFingerprint)

	var direct, conversation, author, owner bool
	requirements.NoError(db.QueryRowContext(t.Context(), `
		SELECT is_direct, is_conversation_member, is_author, is_owner
		FROM `+testExpandedActivity(root, root)+`
		WHERE canonical_id = 2
	`).
		Scan(&direct, &conversation, &author, &owner))
	assertions.True(direct)
	assertions.False(conversation)
	assertions.False(author)
	assertions.False(owner)

	requirements.NoError(db.QueryRowContext(t.Context(), `
		SELECT is_direct, is_conversation_member
		FROM `+testExpandedActivity(root, root)+`
		WHERE canonical_id = 4
	`).
		Scan(&direct, &conversation))
	assertions.False(direct)
	assertions.True(conversation)

	assertions.Equal(int64(2), relationshipParquetCount(t, db, root, DatasetPeople),
		"non-chat people fan-out excludes conversation-only members")
	assertions.Equal(int64(3), relationshipParquetCount(t, db, root, DatasetDomains),
		"non-chat domain fan-out includes conversation-only domains")
}

func TestBuildChunksRelationshipActivityByOccurrenceYear(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	replaceRelationshipParquet(t, db, root, "messages", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'm-100'::VARCHAR, 10::BIGINT,
			 'Earlier'::VARCHAR, ''::VARCHAR, TIMESTAMP '2025-12-31 10:30:00',
			 50::BIGINT, true, 1::INTEGER, NULL::TIMESTAMP,
			 1::BIGINT, NULL::BIGINT, 'email'::VARCHAR, false, 2025::INTEGER, 12::INTEGER),
			(101::BIGINT, 1::BIGINT, 'm-101'::VARCHAR, 10::BIGINT,
			 'Later'::VARCHAR, ''::VARCHAR, TIMESTAMP '2026-01-01 10:30:00',
			 50::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 1::BIGINT, NULL::BIGINT, 'email'::VARCHAR, false, 2026::INTEGER, 1::INTEGER)
		) AS t(id, source_id, source_message_id, conversation_id, subject,
			snippet, sent_at, size_estimate, has_attachments, attachment_count,
			deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month)`)

	recordingDB := &relationshipActivityCopyRecorder{sqlExecutor: db}
	activityProgressCalls := 0
	_, err := Build(t.Context(), recordingDB, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: root,
		OutputRoot:     root,
		Progress: func(dataset string, _ time.Duration) {
			if dataset == DatasetActivity {
				activityProgressCalls++
			}
		},
	})
	requirements.NoError(err)

	assertions.Equal(2, recordingDB.activityCopies)
	assertions.Equal(1, activityProgressCalls)
	for _, year := range []int64{2025, 2026} {
		shard := filepath.Join(
			root,
			DatasetActivity,
			fmt.Sprintf("occurred_year=%d", year),
			"data_0.parquet",
		)
		assertions.FileExists(shard)

		var minYear, maxYear int64
		requirements.NoError(db.QueryRowContext(t.Context(), `
			SELECT min(occurred_year), max(occurred_year)
			FROM read_parquet(?, hive_partitioning=false)
		`, shard).Scan(&minYear, &maxYear))
		assertions.Equal(year, minYear)
		assertions.Equal(year, maxYear)
	}
	assertions.Equal(int64(5), relationshipParquetCount(t, db, root, DatasetActivity))
}

func TestBuildEmptyArchivePublishesSchemaCorrectActivityShard(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	root, db := writeRelationshipBaseFixture(t, true)

	_, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: root,
		OutputRoot:     root,
	})
	requirements.NoError(err)

	assertions.FileExists(filepath.Join(
		root,
		DatasetActivity,
		"occurred_year=0",
		"empty.parquet",
	))
	for _, dataset := range RequiredDatasets {
		assertions.Zero(relationshipParquetCount(t, db, root, dataset), dataset)
	}
}

func TestLogicalChatReductionKeepsParticipantlessNewestMessage(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	replaceRelationshipParquet(t, db, root, "conversations", `
		SELECT * FROM (VALUES
			(10::BIGINT, 'thread-10'::VARCHAR, 'Thread'::VARCHAR, 'group_chat'::VARCHAR)
		) AS t(id, source_conversation_id, title, conversation_type)`)
	replaceRelationshipParquet(t, db, root, "messages", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'm-100'::VARCHAR, 10::BIGINT,
			 'Earlier'::VARCHAR, ''::VARCHAR, TIMESTAMP '2026-07-20 10:30:00',
			 10::BIGINT, false, 1::INTEGER, NULL::TIMESTAMP,
			 2::BIGINT, NULL::BIGINT, 'chat'::VARCHAR, false, 2026::INTEGER, 7::INTEGER),
			(101::BIGINT, 1::BIGINT, 'm-101'::VARCHAR, 10::BIGINT,
			 'Later without participants'::VARCHAR, ''::VARCHAR,
			 TIMESTAMP '2026-07-21 10:30:00',
			 10::BIGINT, false, 2::INTEGER, NULL::TIMESTAMP,
			 NULL::BIGINT, NULL::BIGINT, 'chat'::VARCHAR, true, 2026::INTEGER, 7::INTEGER)
		) AS t(id, source_id, source_message_id, conversation_id, subject,
			snippet, sent_at, size_estimate, has_attachments, attachment_count,
			deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month)`)
	replaceRelationshipParquet(t, db, root, "message_recipients", `
		SELECT * FROM (VALUES
			(100::BIGINT, 2::BIGINT, 'from'::VARCHAR, 'Bob'::VARCHAR),
			(100::BIGINT, 1::BIGINT, 'to'::VARCHAR, 'Alice'::VARCHAR)
		) AS t(message_id, participant_id, recipient_type, display_name)`)
	replaceRelationshipParquet(t, db, root, "conversation_participants", `
		SELECT * FROM (VALUES
			(10::BIGINT, 1::BIGINT)
		) AS t(conversation_id, participant_id)
		WHERE false`)

	_, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: root,
		OutputRoot:     root,
	})
	requirements.NoError(err)

	var anchorMessageID int64
	var sentAt, receivedAt time.Time
	var attachmentCount int64
	query := logicalActivitySQL(
		testExpandedActivity(root, root),
		"true",
	) + `
		SELECT anchor_message_id, sent_at, received_at, attachment_count
		FROM logical_units`
	requirements.NoError(db.QueryRowContext(t.Context(), query).
		Scan(&anchorMessageID, &sentAt, &receivedAt, &attachmentCount))
	assertions.Equal(int64(101), anchorMessageID)
	assertions.Equal(time.Date(2026, 7, 21, 10, 30, 0, 0, time.UTC), sentAt.UTC())
	assertions.Equal(time.Date(2026, 7, 20, 10, 30, 0, 0, time.UTC), receivedAt.UTC())
	assertions.Equal(int64(3), attachmentCount)

	var sentinelRows int64
	requirements.NoError(db.QueryRowContext(t.Context(), `
		SELECT count(*)
		FROM read_parquet(?, hive_partitioning=true, union_by_name=true)
		WHERE message_id = 101 AND canonical_id IS NULL
	`, relationshipParquetGlob(root, DatasetActivity)).Scan(&sentinelRows))
	assertions.Equal(int64(1), sentinelRows)
}

func TestBuildIncrementalWritesActivityDeltaAndRebuildsCompactPopulation(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	committedRoot, db := writeRelationshipBaseFixture(t, false)
	setMeetingRelationshipFixture(t, db, committedRoot, 100)
	committedGroups := "(SELECT 100::BIGINT AS message_id, 100::BIGINT AS group_id)"
	_, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: committedRoot,
		OutputRoot:     committedRoot,
		MeetingGroups:  committedGroups,
	})
	requirements.NoError(err)

	stagedRoot, stagedDB := writeRelationshipBaseFixture(t, false)
	rewriteRelationshipFixtureIDs(t, stagedDB, stagedRoot, 200, 20)
	setMeetingRelationshipFixture(t, stagedDB, stagedRoot, 200)
	groups := "(SELECT 100::BIGINT AS message_id, 100::BIGINT AS group_id UNION ALL SELECT 200, 100)"
	// Incremental exports replace the roster with a complete snapshot. Keep
	// the older conversation in this synthetic staged base as well.
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE staged_roster AS
		SELECT * FROM read_parquet(?) UNION
		SELECT * FROM read_parquet(?)`,
		relationshipParquetGlob(committedRoot, "conversation_participants"),
		relationshipParquetGlob(stagedRoot, "conversation_participants"))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, stagedRoot, "conversation_participants",
		"SELECT * FROM staged_roster")
	result, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeIncremental,
		CommittedRoot:  committedRoot,
		StagedBaseRoot: stagedRoot,
		OutputRoot:     stagedRoot,
		MeetingGroups:  groups,
	})
	requirements.NoError(err)

	assertions.Equal(int64(3), relationshipParquetCount(t, db, stagedRoot, DatasetActivity))
	assertions.FileExists(filepath.Join(
		stagedRoot,
		DatasetActivity,
		"occurred_year=2027",
		"data_0.parquet",
	))
	assertions.Equal(int64(2), result.Stats.TotalMessages)
	var activityCount int64
	requirements.NoError(db.QueryRowContext(t.Context(), `
		SELECT activity_count FROM read_parquet(?) WHERE canonical_id = 2
	`, relationshipParquetGlob(stagedRoot, DatasetPeople)).Scan(&activityCount))
	assertions.Equal(int64(2), activityCount)
	assertIncrementalContributionsMatchFullReduction(t, db, committedRoot, stagedRoot, result,
		time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC), groups)
	assertIncrementalDatasetsMatchFullBuild(t, db, committedRoot, stagedRoot, result,
		time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC), groups)
}

func incrementalDataset(committedRoot, stagedRoot, dataset string, result BuildResult) string {
	paths := []string{relationshipParquetGlob(stagedRoot, dataset)}
	if dataset == DatasetLogicalContributions && result.AppendedLogicalContributions {
		paths = append(paths, relationshipParquetGlob(committedRoot, dataset))
	}
	return readParquetRelation(paths, false)
}

func fullBuildFromIncrementalFixture(
	t *testing.T, db duckdbutil.DB, committedRoot, stagedRoot string, effectiveAt time.Time, groups ...string,
) string {
	t.Helper()
	groupRelation := "(SELECT NULL::BIGINT AS message_id, NULL::BIGINT AS group_id WHERE false)"
	if len(groups) > 0 {
		groupRelation = groups[0]
	}
	fullRoot := t.TempDir()
	appendDatasets := map[string]string{
		"messages": "UNION ALL", "message_recipients": "UNION ALL",
		"attachments": "UNION ALL", "conversations": "UNION",
		"conversation_participants": "UNION",
	}
	for _, dataset := range baseIdentityDatasets {
		query := "SELECT * FROM read_parquet('" +
			quoteSQLString(relationshipParquetGlob(stagedRoot, dataset)) + "')"
		if union, ok := appendDatasets[dataset]; ok {
			query = "SELECT * FROM read_parquet('" +
				quoteSQLString(relationshipParquetGlob(committedRoot, dataset)) +
				"') " + union + " " + query
		}
		writeRelationshipParquet(t, db, fullRoot, dataset, query)
	}
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: fullRoot, OutputRoot: fullRoot,
		EffectiveAt: effectiveAt, MeetingGroups: groupRelation,
	})
	require.NoError(t, err)
	return fullRoot
}

func assertIncrementalDatasetsMatchFullBuild(
	t *testing.T, db duckdbutil.DB, committedRoot, stagedRoot string, result BuildResult, effectiveAt time.Time, groups ...string,
) {
	t.Helper()
	fullRoot := fullBuildFromIncrementalFixture(t, db, committedRoot, stagedRoot, effectiveAt, groups...)
	for _, dataset := range []string{
		DatasetPeople, DatasetDomains, DatasetExploreGroupTotals, DatasetDomainMembers, DatasetRelationshipDaily,
		DatasetLogicalContributions, DatasetTemperatureContributions,
	} {
		t.Run(dataset+" matches full build", func(t *testing.T) {
			incremental := incrementalDataset(committedRoot, stagedRoot, dataset, result)
			full := "read_parquet('" +
				quoteSQLString(relationshipParquetGlob(fullRoot, dataset)) + "')"
			var differences int64
			err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM (
				(SELECT * FROM `+incremental+` EXCEPT ALL SELECT * FROM `+full+`)
				UNION ALL
				(SELECT * FROM `+full+` EXCEPT ALL SELECT * FROM `+incremental+`)
			)`).Scan(&differences)
			require.NoError(t, err)
			assert.Zero(t, differences)
		})
	}
}

func assertIncrementalContributionsMatchFullReduction(
	t *testing.T, db duckdbutil.DB, committedRoot, stagedRoot string, result BuildResult, effectiveAt time.Time, groups ...string,
) {
	t.Helper()
	groupRelation := "(SELECT NULL::BIGINT AS message_id, NULL::BIGINT AS group_id WHERE false)"
	if len(groups) > 0 {
		groupRelation = groups[0]
	}
	fullActivity := testExpandedActivity(stagedRoot, committedRoot, stagedRoot)
	for _, check := range []struct {
		name     string
		dataset  string
		expected string
	}{
		{"logical", DatasetLogicalContributions,
			buildLogicalActivityMaterializationSQL(fullActivity)},
		{"temperature", DatasetTemperatureContributions,
			buildRelationshipTemperatureDailySQL(fullActivity, groupRelation, effectiveAt)},
	} {
		t.Run(check.name+" contributions match full reduction", func(t *testing.T) {
			expectedTable := "expected_" + check.name
			_, err := db.ExecContext(t.Context(), "CREATE TEMP TABLE "+expectedTable+" AS "+check.expected)
			require.NoError(t, err)
			actual := incrementalDataset(committedRoot, stagedRoot, check.dataset, result)
			var differences int64
			err = db.QueryRowContext(t.Context(), `SELECT count(*) FROM (
				(SELECT * FROM `+actual+` EXCEPT ALL SELECT * FROM `+expectedTable+`)
				UNION ALL
				(SELECT * FROM `+expectedTable+` EXCEPT ALL SELECT * FROM `+actual+`)
			)`).Scan(&differences)
			require.NoError(t, err)
			assert.Zero(t, differences)
		})
	}
}

func testExpandedActivity(baseRoot string, activityRoots ...string) string {
	paths := make([]string, len(activityRoots))
	for i, root := range activityRoots {
		paths[i] = relationshipParquetGlob(root, DatasetActivity)
	}
	base := func(dataset string) string {
		return readParquetRelation([]string{parquetDatasetGlob(baseRoot, dataset)}, false)
	}
	return ExpandedActivityRelation(readParquetRelation(paths, true),
		base("conversation_participants"), base("participants"),
		base("participant_clusters"), base("owner_participants"))
}

func TestBuildIncrementalEmailConfirmsOldChatDomain(t *testing.T) {
	committed, db := writeRelationshipBaseFixture(t, false)
	setChatRelationshipFixture(t, db, committed, 100, 2026, false)
	// The export hides the chat member's address until an email confirms it.
	old := moveRelationshipDatasetAside(t, committed, "participants")
	writeRelationshipParquet(t, db, committed, "participants", `
		SELECT * REPLACE (IF(id = 4, '', email_address) AS email_address, IF(id = 4, '', domain) AS domain)
		FROM `+readParquetRelation([]string{relationshipParquetGlob(old, "participants")}, false))
	_, err := Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: committed, OutputRoot: committed})
	require.NoError(t, err)

	staged, stagedDB := writeRelationshipBaseFixture(t, false)
	rewriteRelationshipFixtureIDs(t, stagedDB, staged, 200, 20)
	replaceRelationshipParquet(t, db, staged, "conversation_participants", `
		SELECT 10::BIGINT AS conversation_id, 4::BIGINT AS participant_id`)
	replaceRelationshipParquet(t, db, staged, "message_recipients", `
		SELECT 200::BIGINT AS message_id, 4::BIGINT AS participant_id, 'to' AS recipient_type, 'Member' AS display_name`)
	at := time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC)
	_, err = Build(t.Context(), db, BuildOptions{
		Mode: ModeIncremental, CommittedRoot: committed, StagedBaseRoot: staged, OutputRoot: staged, EffectiveAt: at,
	})
	require.NoError(t, err)
	full := fullBuildFromIncrementalFixture(t, db, committed, staged, at)
	filterRows := func(root string) string {
		var rows string
		require.NoError(t, db.QueryRowContext(t.Context(), `
			SELECT string_agg(domain || ':' || id, ',' ORDER BY domain, id)
			FROM read_parquet(?) WHERE kind = 0`, relationshipParquetGlob(root, DatasetDomainMembers)).Scan(&rows))
		return rows
	}
	want := filterRows(full)
	require.Contains(t, want, "community.test:100")
	assert.Equal(t, want, filterRows(staged))
}

func TestBuildIncrementalChatContributionsMatchFullReductionAcrossYears(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		committedYear, stagedYear int
	}{
		{"new anchor", 2026, 2027},
		{"late arrivals", 2027, 2026},
	} {
		t.Run(tc.name, func(t *testing.T) {
			committedRoot, db := writeRelationshipBaseFixture(t, false)
			setChatRelationshipFixture(t, db, committedRoot, 100, tc.committedYear, false)
			effectiveAt := time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC)
			_, err := Build(t.Context(), db, BuildOptions{
				Mode: ModeFull, StagedBaseRoot: committedRoot, OutputRoot: committedRoot,
				EffectiveAt: effectiveAt,
			})
			require.NoError(t, err)

			stagedRoot, stagedDB := writeRelationshipBaseFixture(t, false)
			rewriteRelationshipFixtureIDs(t, stagedDB, stagedRoot, 200, 10)
			setChatRelationshipFixture(t, stagedDB, stagedRoot, 200, tc.stagedYear, true)
			result, err := Build(t.Context(), db, BuildOptions{
				Mode: ModeIncremental, CommittedRoot: committedRoot,
				StagedBaseRoot: stagedRoot, OutputRoot: stagedRoot,
				EffectiveAt: effectiveAt,
			})
			require.NoError(t, err)
			assertIncrementalContributionsMatchFullReduction(t, db, committedRoot, stagedRoot, result, effectiveAt)
			assertIncrementalDatasetsMatchFullBuild(t, db, committedRoot, stagedRoot, result, effectiveAt)
		})
	}
}

func TestBuildIncrementalRecomputesNewlyEligibleOldTemperatureFacts(t *testing.T) {
	committedRoot, db := writeRelationshipBaseFixture(t, false)
	setChatRelationshipFixture(t, db, committedRoot, 100, 2026, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: committedRoot, OutputRoot: committedRoot,
		EffectiveAt: time.Date(2025, 7, 21, 10, 30, 0, 0, time.UTC),
	})
	require.NoError(t, err)

	stagedRoot, stagedDB := writeRelationshipBaseFixture(t, false)
	rewriteRelationshipFixtureIDs(t, stagedDB, stagedRoot, 201, 10)
	setChatRelationshipFixture(t, stagedDB, stagedRoot, 201, 2027, false)
	effectiveAt := time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC)
	result, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeIncremental, CommittedRoot: committedRoot,
		StagedBaseRoot: stagedRoot, OutputRoot: stagedRoot,
		EffectiveAt: effectiveAt,
	})
	require.NoError(t, err)
	assertIncrementalContributionsMatchFullReduction(t, db, committedRoot, stagedRoot, result, effectiveAt)
}

func TestBuildIncrementalChatInheritsParticipantlessHistory(t *testing.T) {
	committedRoot, db := writeRelationshipBaseFixture(t, false)
	setChatRelationshipFixture(t, db, committedRoot, 100, 2026, false)
	replaceRelationshipParquet(t, db, committedRoot, "message_recipients", `
		SELECT 0::BIGINT AS message_id, 0::BIGINT AS participant_id,
		       ''::VARCHAR AS recipient_type, ''::VARCHAR AS display_name WHERE false`)
	replaceRelationshipParquet(t, db, committedRoot, "conversation_participants", `
		SELECT 0::BIGINT AS conversation_id, 0::BIGINT AS participant_id WHERE false`)
	replaceRelationshipParquet(t, db, committedRoot, "messages", `
		SELECT 100::BIGINT AS id, 1::BIGINT AS source_id, 'm-100'::VARCHAR AS source_message_id,
		       10::BIGINT AS conversation_id, 'Subject'::VARCHAR AS subject,
		       'Preview'::VARCHAR AS snippet, TIMESTAMP '2026-07-21 10:30:00' AS sent_at,
		       50::BIGINT AS size_estimate, true AS has_attachments,
		       1::INTEGER AS attachment_count, NULL::TIMESTAMP AS deleted_from_source_at,
		       NULL::BIGINT AS sender_id, NULL::BIGINT AS owner_participant_id,
		       'chat'::VARCHAR AS message_type, false AS is_from_me,
		       2026::INTEGER AS year, 7::INTEGER AS month`)
	effectiveAt := time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: committedRoot, OutputRoot: committedRoot,
		EffectiveAt: effectiveAt,
	})
	require.NoError(t, err)

	stagedRoot, stagedDB := writeRelationshipBaseFixture(t, false)
	rewriteRelationshipFixtureIDs(t, stagedDB, stagedRoot, 200, 10)
	setChatRelationshipFixture(t, stagedDB, stagedRoot, 200, 2027, false)
	replaceRelationshipParquet(t, stagedDB, stagedRoot, "conversation_participants", `
		SELECT 0::BIGINT AS conversation_id, 0::BIGINT AS participant_id WHERE false`)
	result, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeIncremental, CommittedRoot: committedRoot,
		StagedBaseRoot: stagedRoot, OutputRoot: stagedRoot,
		EffectiveAt: effectiveAt,
	})
	require.NoError(t, err)
	assertIncrementalContributionsMatchFullReduction(t, db, committedRoot, stagedRoot, result, effectiveAt)
}

func setChatRelationshipFixture(t *testing.T, db duckdbutil.DB, root string, messageID int64, year int, fromMe bool) {
	t.Helper()
	senderID, aliceRole, bobRole := 2, "to", "from"
	if fromMe {
		senderID, aliceRole, bobRole = 1, "from", "to"
	}
	replaceRelationshipParquet(t, db, root, "conversations", `
		SELECT 10::BIGINT AS id, 'thread-10'::VARCHAR AS source_conversation_id,
		       'Thread'::VARCHAR AS title, 'group_chat'::VARCHAR AS conversation_type`)
	replaceRelationshipParquet(t, db, root, "messages", fmt.Sprintf(`
		SELECT %d::BIGINT AS id, 1::BIGINT AS source_id, 'm-%d'::VARCHAR AS source_message_id,
		       10::BIGINT AS conversation_id, 'Subject'::VARCHAR AS subject,
		       'Preview'::VARCHAR AS snippet, TIMESTAMP '%d-07-21 10:30:00' AS sent_at,
		       50::BIGINT AS size_estimate, true AS has_attachments,
		       1::INTEGER AS attachment_count, NULL::TIMESTAMP AS deleted_from_source_at,
		       %d::BIGINT AS sender_id, 1::BIGINT AS owner_participant_id,
		       'chat'::VARCHAR AS message_type, %t AS is_from_me,
		       %d::INTEGER AS year, 7::INTEGER AS month`, messageID, messageID, year, senderID, fromMe, year))
	replaceRelationshipParquet(t, db, root, "message_recipients", fmt.Sprintf(`
		SELECT * FROM (VALUES
			(%d::BIGINT, 2::BIGINT, '%s'::VARCHAR, 'Bob'::VARCHAR),
			(%d::BIGINT, 1::BIGINT, '%s'::VARCHAR, 'Alice'::VARCHAR)
		) AS t(message_id, participant_id, recipient_type, display_name)`, messageID, bobRole, messageID, aliceRole))
}

func setMeetingRelationshipFixture(t *testing.T, db duckdbutil.DB, root string, messageID int64) {
	t.Helper()
	messageTable := fmt.Sprintf("meeting_fixture_messages_%d", messageID)
	_, err := db.ExecContext(t.Context(), `CREATE TEMP TABLE `+messageTable+`
		AS SELECT * REPLACE ('meeting_transcript'::VARCHAR AS message_type)
		FROM read_parquet(?) WHERE id = ?`, parquetDatasetGlob(root, "messages"), messageID)
	require.NoError(t, err)
	replaceRelationshipParquet(t, db, root, "messages", "SELECT * FROM "+messageTable)
	conversationTable := fmt.Sprintf("meeting_fixture_conversations_%d", messageID)
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE `+conversationTable+`
		AS SELECT * REPLACE ('meeting'::VARCHAR AS conversation_type)
		FROM read_parquet(?)`, parquetDatasetGlob(root, "conversations"))
	require.NoError(t, err)
	replaceRelationshipParquet(t, db, root, "conversations", "SELECT * FROM "+conversationTable)
}

func TestBuildIndexOnlyUsesCommittedBaseWithStagedIdentityDimensions(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	committedRoot, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: committedRoot,
		OutputRoot:     committedRoot,
	})
	requirements.NoError(err)

	stagedRoot := t.TempDir()
	writeRelationshipParquet(t, db, stagedRoot, "participant_clusters", `
		SELECT * FROM (VALUES
			(2::BIGINT, 2::BIGINT),
			(3::BIGINT, 2::BIGINT),
			(4::BIGINT, 2::BIGINT)
		) AS t(participant_id, canonical_id)`)
	result, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeIndexOnly,
		CommittedRoot:  committedRoot,
		StagedBaseRoot: stagedRoot,
		OutputRoot:     stagedRoot,
	})
	requirements.NoError(err)

	var memberIDs string
	requirements.NoError(db.QueryRowContext(t.Context(), `
		SELECT CAST(to_json(member_ids) AS VARCHAR)
		FROM read_parquet(?) WHERE canonical_id = 2
	`, relationshipParquetGlob(stagedRoot, DatasetPeople)).Scan(&memberIDs))
	assertions.JSONEq(`[2,3,4]`, memberIDs)
	assertions.Equal(CacheStatsSummary{}, result.Stats)
	assertions.Equal(int64(3), relationshipParquetCount(t, db, stagedRoot, DatasetActivity))
}

func TestBuildPeopleDirectoryPublishesTypedCompletionPrimitives(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root,
	})
	require.NoError(t, err)

	var primitivesJSON string
	err = db.QueryRowContext(t.Context(), `
		SELECT CAST(to_json(search_primitives) AS VARCHAR)
		FROM read_parquet(?) WHERE canonical_id = 2
	`, relationshipParquetGlob(root, DatasetPeople)).Scan(&primitivesJSON)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"kind":"email","match_value":"bob@example.net","display_value":"bob@example.net","source":"observed","participant_id":2},
		{"kind":"email","match_value":"bob@example.net","display_value":"Bob Home","source":"email","participant_id":2},
		{"kind":"name","match_value":"bob alias","display_value":"Bob Alias","source":"observed","participant_id":3},
		{"kind":"email","match_value":"alias@example.net","display_value":"alias@example.net","source":"observed","participant_id":3},
		{"kind":"username","match_value":"bob-chat","display_value":"Bob Chat","source":"chat","participant_id":3}
	]`, primitivesJSON)
}

func TestBuildPeoplePublishesMessageGrainRelationshipTemperatures(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	replaceRelationshipParquet(t, db, root, "messages", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'm-100'::VARCHAR, 10::BIGINT,
			 'Sent'::VARCHAR, ''::VARCHAR, TIMESTAMP '2026-07-20 10:30:00',
			 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 1::BIGINT, 1::BIGINT, 'email'::VARCHAR, true, 2026::INTEGER, 7::INTEGER),
			(101::BIGINT, 1::BIGINT, 'm-101'::VARCHAR, 10::BIGINT,
			 'Received'::VARCHAR, ''::VARCHAR, TIMESTAMP '2026-07-21 10:30:00',
			 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 2::BIGINT, 1::BIGINT, 'email'::VARCHAR, false, 2026::INTEGER, 7::INTEGER)
		) AS t(id, source_id, source_message_id, conversation_id, subject,
			snippet, sent_at, size_estimate, has_attachments, attachment_count,
			deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month)`)
	replaceRelationshipParquet(t, db, root, "message_recipients", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'from'::VARCHAR, 'Owner'::VARCHAR),
			(100::BIGINT, 2::BIGINT, 'to'::VARCHAR, 'Bob'::VARCHAR),
			(100::BIGINT, 3::BIGINT, 'cc'::VARCHAR, 'Bob Alias'::VARCHAR),
			(101::BIGINT, 2::BIGINT, 'from'::VARCHAR, 'Bob'::VARCHAR),
			(101::BIGINT, 1::BIGINT, 'to'::VARCHAR, 'Owner'::VARCHAR)
		) AS t(message_id, participant_id, recipient_type, display_name)`)

	effectiveAt := time.Date(2026, time.July, 22, 12, 34, 56, 0, time.UTC)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root,
		EffectiveAt: effectiveAt,
	})
	require.NoError(err)

	var current, peak, peakYear, scoreVersion, annualTemperature int
	var rank, population, annualRank, annualPopulation int64
	var rawScore, annualRaw, sentSignal, receivedVolume float64
	var effectiveDate, effectiveTimestamp time.Time
	err = db.QueryRowContext(t.Context(), `
		SELECT p.current_temperature, p.current_temperature_rank,
		       p.current_temperature_population, p.current_raw_score,
		       p.temperature_effective_date, p.temperature_effective_at,
		       p.temperature_score_version,
		       p.peak_temperature, p.peak_year,
		       annual.item.temperature, annual.item.rank, annual.item.population,
		       annual.item.raw_score, annual.item.sent_signal,
		       annual.item.received_volume
		FROM read_parquet(?) p,
		     unnest(p.annual_temperatures) AS annual(item)
		WHERE p.canonical_id = 2 AND annual.item.year = 2026
	`, relationshipParquetGlob(root, DatasetPeople)).Scan(
		&current, &rank, &population, &rawScore, &effectiveDate, &effectiveTimestamp, &scoreVersion,
		&peak, &peakYear, &annualTemperature, &annualRank, &annualPopulation,
		&annualRaw, &sentSignal, &receivedVolume,
	)
	require.NoError(err)
	assert.Equal(100, current)
	assert.Equal(int64(1), rank)
	assert.Equal(int64(1), population)
	currentSent := RelationshipDayWeight(2) * math.Log(2)
	currentReceived := RelationshipDayWeight(1)
	assert.InDelta(2*currentSent+math.Log1p(currentReceived), rawScore, 1e-9)
	assert.Equal(effectiveAt.Truncate(24*time.Hour), effectiveDate)
	assert.Equal(effectiveAt, effectiveTimestamp)
	assert.Equal(RelationshipScoreVersion, scoreVersion)
	assert.Equal(100, peak)
	assert.Equal(2026, peakYear)
	assert.Equal(100, annualTemperature)
	assert.Equal(int64(1), annualRank)
	assert.Equal(int64(1), annualPopulation)
	assert.InDelta(3*math.Log(2), annualRaw, 1e-9)
	assert.InDelta(math.Log(2), sentSignal, 1e-9,
		"linked aliases on one message must count once")
	assert.InDelta(1.0, receivedVolume, 0)
}

func TestBuildPeopleSkipsPreEpochYearsInAnnualTemperatures(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	replaceRelationshipParquet(t, db, root, "messages", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'm-100'::VARCHAR, 10::BIGINT,
			 'Sent'::VARCHAR, ''::VARCHAR, TIMESTAMP '2026-07-20 10:30:00',
			 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 1::BIGINT, 1::BIGINT, 'email'::VARCHAR, true, 2026::INTEGER, 7::INTEGER),
			(101::BIGINT, 1::BIGINT, 'm-101'::VARCHAR, 10::BIGINT,
			 'Received'::VARCHAR, ''::VARCHAR, TIMESTAMP '2026-07-21 10:30:00',
			 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 2::BIGINT, 1::BIGINT, 'email'::VARCHAR, false, 2026::INTEGER, 7::INTEGER),
			(102::BIGINT, 1::BIGINT, 'm-102'::VARCHAR, 10::BIGINT,
			 'Pre-epoch 1899'::VARCHAR, ''::VARCHAR, TIMESTAMP '1899-12-29 13:00:00',
			 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 2::BIGINT, 1::BIGINT, 'email'::VARCHAR, false, 1899::INTEGER, 12::INTEGER),
			(103::BIGINT, 1::BIGINT, 'm-103'::VARCHAR, 10::BIGINT,
			 'Pre-epoch 1904'::VARCHAR, ''::VARCHAR, TIMESTAMP '1904-01-04 09:00:00',
			 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP,
			 4::BIGINT, 1::BIGINT, 'email'::VARCHAR, false, 1904::INTEGER, 1::INTEGER)
		) AS t(id, source_id, source_message_id, conversation_id, subject,
			snippet, sent_at, size_estimate, has_attachments, attachment_count,
			deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month)`)
	replaceRelationshipParquet(t, db, root, "message_recipients", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'from'::VARCHAR, 'Owner'::VARCHAR),
			(100::BIGINT, 2::BIGINT, 'to'::VARCHAR, 'Bob'::VARCHAR),
			(100::BIGINT, 3::BIGINT, 'cc'::VARCHAR, 'Bob Alias'::VARCHAR),
			(101::BIGINT, 2::BIGINT, 'from'::VARCHAR, 'Bob'::VARCHAR),
			(101::BIGINT, 1::BIGINT, 'to'::VARCHAR, 'Owner'::VARCHAR),
			(102::BIGINT, 2::BIGINT, 'from'::VARCHAR, 'Bob'::VARCHAR),
			(102::BIGINT, 1::BIGINT, 'to'::VARCHAR, 'Owner'::VARCHAR),
			(103::BIGINT, 4::BIGINT, 'from'::VARCHAR, 'Member'::VARCHAR),
			(103::BIGINT, 1::BIGINT, 'to'::VARCHAR, 'Owner'::VARCHAR)
		) AS t(message_id, participant_id, recipient_type, display_name)`)

	effectiveAt := time.Date(2026, time.July, 22, 12, 34, 56, 0, time.UTC)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root,
		EffectiveAt: effectiveAt,
	})
	require.NoError(err)

	var annualYears string
	var current, currentPopulation, peakYear int
	require.NoError(db.QueryRowContext(t.Context(), `
		SELECT CAST(to_json(list_transform(annual_temperatures, lambda x: x.year)) AS VARCHAR),
		       current_temperature, current_temperature_population, peak_year
		FROM read_parquet(?) WHERE canonical_id = 2
	`, relationshipParquetGlob(root, DatasetPeople)).Scan(
		&annualYears, &current, &currentPopulation, &peakYear,
	))
	assert.JSONEq(`[2026]`, annualYears)
	assert.Equal(100, current)
	assert.Equal(2, currentPopulation)
	assert.Equal(2026, peakYear)

	var annualTemperature int
	var annualRank, annualPopulation int64
	var annualRaw, sentSignal, receivedVolume float64
	require.NoError(db.QueryRowContext(t.Context(), `
		SELECT annual.item.temperature, annual.item.rank, annual.item.population,
		       annual.item.raw_score, annual.item.sent_signal,
		       annual.item.received_volume
		FROM read_parquet(?) p,
		     unnest(p.annual_temperatures) AS annual(item)
		WHERE p.canonical_id = 2 AND annual.item.year = 2026
	`, relationshipParquetGlob(root, DatasetPeople)).Scan(
		&annualTemperature, &annualRank, &annualPopulation,
		&annualRaw, &sentSignal, &receivedVolume,
	))
	assert.Equal(100, annualTemperature)
	assert.Equal(int64(1), annualRank)
	assert.Equal(int64(1), annualPopulation)
	assert.InDelta(3*math.Log(2), annualRaw, 1e-9)
	assert.InDelta(math.Log(2), sentSignal, 1e-9)
	assert.InDelta(1.0, receivedVolume, 0)

	var annualCount, canonical4Population, canonical4Peak, canonical4PeakYear, firstYear int
	require.NoError(db.QueryRowContext(t.Context(), `
		SELECT len(annual_temperatures), current_temperature_population,
		       peak_temperature, peak_year, year(first_at)
		FROM read_parquet(?) WHERE canonical_id = 4
	`, relationshipParquetGlob(root, DatasetPeople)).Scan(
		&annualCount, &canonical4Population, &canonical4Peak,
		&canonical4PeakYear, &firstYear,
	))
	assert.Equal(0, annualCount)
	assert.Equal(2, canonical4Population)
	assert.Equal(0, canonical4Peak)
	assert.Equal(0, canonical4PeakYear)
	assert.Equal(1904, firstYear)

	var dailyCount int
	require.NoError(db.QueryRowContext(t.Context(), `
		SELECT count(*)
		FROM read_parquet(?)
		WHERE canonical_id = 2 AND event_date = DATE '1899-12-29'
	`, relationshipParquetGlob(root, DatasetRelationshipDaily)).Scan(&dailyCount))
	assert.Equal(1, dailyCount)
}

func TestValidateRejectsDuplicateActivityGrain(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode:           ModeFull,
		StagedBaseRoot: root,
		OutputRoot:     root,
	})
	require.NoError(t, err)

	oldRoot := moveRelationshipDatasetAside(t, root, DatasetActivity)
	source := quoteSQLString(relationshipParquetGlob(oldRoot, DatasetActivity))
	writeRelationshipParquet(t, db, root, DatasetActivity, `
		SELECT * EXCLUDE (occurred_year), occurred_year
		FROM read_parquet('`+source+`', hive_partitioning=true, union_by_name=true)
		UNION ALL
		SELECT * EXCLUDE (occurred_year), occurred_year
		FROM read_parquet('`+source+`', hive_partitioning=true, union_by_name=true)`)

	err = Validate(t.Context(), db, ValidationOptions{
		OutputRoot:             root,
		RequiredOutputDatasets: RequiredDatasets,
	})
	require.ErrorContains(t, err, "duplicate message/canonical/domain keys")
}

func TestValidateRejectsIncorrectSourceTotals(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root,
	})
	require.NoError(t, err)

	oldRoot := moveRelationshipDatasetAside(t, root, DatasetPeople)
	source := quoteSQLString(relationshipParquetGlob(oldRoot, DatasetPeople))
	writeRelationshipParquet(t, db, root, DatasetPeople, `
		SELECT * REPLACE (activity_count + 1 AS activity_count)
		FROM read_parquet('`+source+`')`)

	err = Validate(t.Context(), db, ValidationOptions{
		OutputRoot:             root,
		RequiredOutputDatasets: RequiredDatasets,
	})
	require.ErrorContains(t, err, "source rollups do not decompose identity totals")
}

func TestValidateRejectsInvalidRelationshipTemperatureSummary(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root,
	})
	require.NoError(t, err)

	oldRoot := moveRelationshipDatasetAside(t, root, DatasetPeople)
	source := quoteSQLString(relationshipParquetGlob(oldRoot, DatasetPeople))
	writeRelationshipParquet(t, db, root, DatasetPeople, `
		SELECT * REPLACE (101::INTEGER AS current_temperature)
		FROM read_parquet('`+source+`')`)

	err = Validate(t.Context(), db, ValidationOptions{
		OutputRoot:             root,
		RequiredOutputDatasets: RequiredDatasets,
	})
	require.ErrorContains(t, err, "invalid relationship temperature summary")
}

func TestValidateRejectsPreEpochAnnualTemperature(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{
		Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root,
	})
	require.NoError(t, err)

	oldRoot := moveRelationshipDatasetAside(t, root, DatasetPeople)
	source := quoteSQLString(relationshipParquetGlob(oldRoot, DatasetPeople))
	writeRelationshipParquet(t, db, root, DatasetPeople, `
		SELECT * REPLACE ([struct_pack(
			year := 1969,
			temperature := 100,
			rank := 1::BIGINT,
			population := 1::BIGINT,
			raw_score := 1.0::DOUBLE,
			sent_signal := 0.0::DOUBLE,
			received_volume := 1.0::DOUBLE,
			meeting_signal := 0.0::DOUBLE,
			modalities := 1
		)]::STRUCT(
			year INTEGER,
			temperature INTEGER,
			rank BIGINT,
			population BIGINT,
			raw_score DOUBLE,
			sent_signal DOUBLE,
			received_volume DOUBLE,
			meeting_signal DOUBLE,
			modalities INTEGER
		)[] AS annual_temperatures)
		FROM read_parquet('`+source+`')
	`)

	err = Validate(t.Context(), db, ValidationOptions{
		OutputRoot:             root,
		RequiredOutputDatasets: RequiredDatasets,
	})
	require.ErrorContains(t, err, "invalid relationship temperature summary")
}

func writeRelationshipBaseFixture(tb testing.TB, empty bool) (string, duckdbutil.DB) {
	tb.Helper()
	root := tb.TempDir()
	opened, err := duckdbutil.Open(
		tb.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(root, "duckdb-tmp")),
	)
	require.NoError(tb, err)
	// Plan each statement once. Planning takes most of the time of these small
	// builds.
	db := duckdbutil.DB{DB: opened}
	tb.Cleanup(func() { require.NoError(tb, db.Close()) })

	where := ""
	if empty {
		where = " WHERE false"
	}
	writeRelationshipParquet(tb, db, root, "messages", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'm-100'::VARCHAR, 10::BIGINT,
			 'Subject'::VARCHAR, 'Preview'::VARCHAR,
			 TIMESTAMP '2026-07-20 10:30:00', 50::BIGINT, true,
			 1::INTEGER, NULL::TIMESTAMP, 1::BIGINT, NULL::BIGINT, 'email'::VARCHAR,
			 false, 2026::INTEGER, 7::INTEGER)
		) AS t(id, source_id, source_message_id, conversation_id, subject,
			snippet, sent_at, size_estimate, has_attachments, attachment_count,
			deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month)`+where)
	writeRelationshipParquet(tb, db, root, "sources", `
		SELECT * FROM (VALUES
			(1::BIGINT, 'owner@example.com'::VARCHAR, 'gmail'::VARCHAR)
		) AS t(id, account_email, source_type)`+where)
	writeRelationshipParquet(tb, db, root, "conversations", `
		SELECT * FROM (VALUES
			(10::BIGINT, 'thread-10'::VARCHAR, 'Thread'::VARCHAR, 'email_thread'::VARCHAR)
		) AS t(id, source_conversation_id, title, conversation_type)`+where)
	writeRelationshipParquet(tb, db, root, "participants", `
		SELECT * FROM (VALUES
			(1::BIGINT, 'alice@example.com'::VARCHAR, 'example.com'::VARCHAR, 'Alice'::VARCHAR, ''::VARCHAR),
			(2::BIGINT, 'bob@example.net'::VARCHAR, 'example.net'::VARCHAR, ''::VARCHAR, ''::VARCHAR),
			(3::BIGINT, 'alias@example.net'::VARCHAR, 'example.net'::VARCHAR, 'Bob Alias'::VARCHAR, ''::VARCHAR),
			(4::BIGINT, 'member@community.test'::VARCHAR, 'community.test'::VARCHAR, 'Member'::VARCHAR, ''::VARCHAR)
		) AS t(id, email_address, domain, display_name, phone_number)`+where)
	writeRelationshipParquet(tb, db, root, "participant_identifiers", `
		SELECT * FROM (VALUES
			(2::BIGINT, 'email'::VARCHAR, 'bob@example.net'::VARCHAR, 'Bob Home'::VARCHAR, true),
			(3::BIGINT, 'chat'::VARCHAR, 'bob-chat'::VARCHAR, 'Bob Chat'::VARCHAR, true)
		) AS t(participant_id, identifier_type, identifier_value, display_value, is_primary)`+where)
	writeRelationshipParquet(tb, db, root, "message_recipients", `
		SELECT * FROM (VALUES
			(100::BIGINT, 1::BIGINT, 'from'::VARCHAR, 'Alice'::VARCHAR),
			(100::BIGINT, 2::BIGINT, 'to'::VARCHAR, ''::VARCHAR),
			(100::BIGINT, 2::BIGINT, 'cc'::VARCHAR, ''::VARCHAR)
		) AS t(message_id, participant_id, recipient_type, display_name)`+where)
	writeRelationshipParquet(tb, db, root, "conversation_participants", `
		SELECT * FROM (VALUES
			(10::BIGINT, 4::BIGINT)
		) AS t(conversation_id, participant_id)`+where)
	writeRelationshipParquet(tb, db, root, "owner_participants", `
		SELECT * FROM (VALUES
			(1::BIGINT, 1::BIGINT)
		) AS t(source_id, participant_id)`+where)
	writeRelationshipParquet(tb, db, root, "person_display_names", `SELECT 0::BIGINT AS participant_id, 0::BIGINT AS person_id, NULL::VARCHAR AS display_name WHERE false`)
	writeRelationshipParquet(tb, db, root, "participant_clusters", `
		SELECT * FROM (VALUES
			(2::BIGINT, 2::BIGINT),
			(3::BIGINT, 2::BIGINT)
		) AS t(participant_id, canonical_id)`+where)
	writeRelationshipParquet(tb, db, root, "attachments", `
		SELECT * FROM (VALUES
			(1::BIGINT, 100::BIGINT, 12::BIGINT, 'file.txt'::VARCHAR, 'text/plain'::VARCHAR)
		) AS t(attachment_id, message_id, size, filename, mime_type)`+where)
	return root, db
}

func rewriteRelationshipFixtureIDs(
	t *testing.T,
	db duckdbutil.DB,
	root string,
	messageID, conversationID int64,
) {
	t.Helper()
	replaceRelationshipParquet(t, db, root, "messages", fmt.Sprintf(`
		SELECT * FROM (VALUES
			(%d::BIGINT, 1::BIGINT, 'm-%d'::VARCHAR, %d::BIGINT,
			 'Subject'::VARCHAR, 'Preview'::VARCHAR,
			 TIMESTAMP '2027-07-21 10:30:00', 50::BIGINT, true,
			 1::INTEGER, NULL::TIMESTAMP, 1::BIGINT, NULL::BIGINT, 'email'::VARCHAR,
			 false, 2027::INTEGER, 7::INTEGER)
		) AS t(id, source_id, source_message_id, conversation_id, subject,
			snippet, sent_at, size_estimate, has_attachments, attachment_count,
			deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month)`,
		messageID, messageID, conversationID))
	replaceRelationshipParquet(t, db, root, "conversations", fmt.Sprintf(`
		SELECT * FROM (VALUES
			(%d::BIGINT, 'thread-%d'::VARCHAR, 'Thread'::VARCHAR, 'email_thread'::VARCHAR)
		) AS t(id, source_conversation_id, title, conversation_type)`,
		conversationID, conversationID))
	replaceRelationshipParquet(t, db, root, "message_recipients", fmt.Sprintf(`
		SELECT * FROM (VALUES
			(%d::BIGINT, 1::BIGINT, 'from'::VARCHAR, 'Alice'::VARCHAR),
			(%d::BIGINT, 2::BIGINT, 'to'::VARCHAR, ''::VARCHAR),
			(%d::BIGINT, 2::BIGINT, 'cc'::VARCHAR, ''::VARCHAR)
		) AS t(message_id, participant_id, recipient_type, display_name)`,
		messageID, messageID, messageID))
	replaceRelationshipParquet(t, db, root, "conversation_participants", fmt.Sprintf(`
		SELECT * FROM (VALUES
			(%d::BIGINT, 4::BIGINT)
		) AS t(conversation_id, participant_id)`,
		conversationID))
	replaceRelationshipParquet(t, db, root, "attachments", fmt.Sprintf(`
		SELECT * FROM (VALUES
			(2::BIGINT, %d::BIGINT, 12::BIGINT, 'file.txt'::VARCHAR, 'text/plain'::VARCHAR)
		) AS t(attachment_id, message_id, size, filename, mime_type)`,
		messageID))
}

type relationshipActivityCopyRecorder struct {
	sqlExecutor

	activityCopies int
}

func (r *relationshipActivityCopyRecorder) ExecContext(
	ctx context.Context,
	query string,
	args ...any,
) (sql.Result, error) {
	if strings.Contains(query, "PARTITION_BY (occurred_year)") {
		r.activityCopies++
	}
	return r.sqlExecutor.ExecContext(ctx, query, args...)
}

func replaceRelationshipParquet(
	tb testing.TB,
	db duckdbutil.DB,
	root, dataset, query string,
) {
	tb.Helper()
	require.NoError(tb, os.RemoveAll(filepath.Join(root, dataset)))
	writeRelationshipParquet(tb, db, root, dataset, query)
}

func writeRelationshipParquet(
	tb testing.TB,
	db duckdbutil.DB,
	root, dataset, query string,
) {
	tb.Helper()
	if dataset == "messages" && !strings.Contains(query, "archive_only") {
		query = "SELECT *, false AS archive_only FROM (" + query + ")"
	}
	if dataset == "message_recipients" {
		query = "SELECT *, NULL::VARCHAR AS email_address, FALSE AS is_relayed FROM (" + query + ")"
	}
	directory := filepath.Join(root, dataset)
	require.NoError(tb, os.MkdirAll(directory, 0o755))
	path := filepath.Join(directory, dataset+".parquet")
	_, err := db.ExecContext(tb.Context(), fmt.Sprintf(
		"COPY (%s) TO '%s' (FORMAT PARQUET, COMPRESSION 'zstd')",
		query,
		strings.ReplaceAll(path, "'", "''"),
	))
	require.NoError(tb, err, dataset)
}

func relationshipParquetCount(
	t *testing.T,
	db duckdbutil.DB,
	root, dataset string,
) int64 {
	t.Helper()
	query := "SELECT count(*) FROM read_parquet(?)"
	if dataset == DatasetActivity {
		query = "SELECT count(*) FROM read_parquet(?, hive_partitioning=true, union_by_name=true)"
	}
	var count int64
	require.NoError(t, db.QueryRowContext(t.Context(), query, relationshipParquetGlob(root, dataset)).
		Scan(&count), dataset)
	return count
}

func relationshipParquetGlob(root, dataset string) string {
	if dataset == DatasetActivity {
		return filepath.Join(root, dataset, "**", "*.parquet")
	}
	return filepath.Join(root, dataset, "*.parquet")
}

func moveRelationshipDatasetAside(t *testing.T, root, dataset string) string {
	t.Helper()
	oldRoot := t.TempDir()
	require.NoError(t, os.Rename(
		filepath.Join(root, dataset),
		filepath.Join(oldRoot, dataset),
	))
	return oldRoot
}

func TestBuildPeopleCuratedNamePreservesObservedPrimitives(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	root, db := writeRelationshipBaseFixture(t, false)
	ctx := t.Context()
	opts := BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root}
	_, err := Build(ctx, db, opts)
	requirements.NoError(err)
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE observed_directory AS SELECT * FROM read_parquet(?)`, relationshipParquetGlob(root, DatasetPeople))
	requirements.NoError(err)
	replaceRelationshipParquet(t, db, root, "person_display_names", `SELECT 3::BIGINT AS participant_id, 10::BIGINT AS person_id, 'Alice Curated'::VARCHAR AS display_name`)
	_, err = Build(ctx, db, opts)
	requirements.NoError(err)
	var retained, curated bool
	requirements.NoError(db.QueryRowContext(t.Context(), `
  SELECT list_has_all(current.search_values, observed.search_values)
         AND list_has_all(current.search_primitives, observed.search_primitives),
         list_contains(current.search_values, 'alice curated')
  FROM read_parquet(?) current JOIN observed_directory observed USING (canonical_id)
  WHERE canonical_id = 2
 `, relationshipParquetGlob(root, DatasetPeople)).Scan(&retained, &curated))
	assertions.True(retained)
	assertions.True(curated)
	var participantID int64
	var source, name string
	requirements.NoError(db.QueryRowContext(t.Context(), `
  SELECT primitive.participant_id, primitive.source, primitive.display_value
  FROM (SELECT unnest(search_primitives) AS primitive FROM read_parquet(?) WHERE canonical_id = 2)
  WHERE primitive.source = 'person'
 `, relationshipParquetGlob(root, DatasetPeople)).Scan(&participantID, &source, &name))
	assertions.Equal(int64(3), participantID)
	assertions.Equal("person", source)
	assertions.Equal("Alice Curated", name)
	t.Log("all observed search values and primitives retained; curated primitive source=person participant_id=3")
}

func TestCollectCacheStatsRelayedSenderEnvelope(t *testing.T) {
	_, db := writeRelationshipBaseFixture(t, true)
	inputs := cacheStatsRelations{
		messages:     "(SELECT 1 AS id, 1 AS source_id, TIMESTAMP '2026-01-01' AS sent_at, 0 AS size_estimate)",
		recipients:   `(SELECT * FROM (VALUES (1, 1, 'from', 'relay@service.test', TRUE), (1, 2, 'from', 'relay@service.test', TRUE), (1, 3, 'from', NULL, FALSE), (1, 4, 'from', '"odd@name"@elsewhere.test', TRUE), (1, 5, 'from', 'old@old.test', FALSE)) AS t(message_id, participant_id, recipient_type, email_address, is_relayed))`,
		participants: `(SELECT * FROM (VALUES (1, NULL, NULL), (2, NULL, NULL), (3, 'fallback@example.test', 'example.test'), (4, NULL, NULL), (5, 'fallback@example.test', 'example.test')) AS t(id, email_address, domain))`,
		attachments:  "(SELECT 1 AS message_id, 0 AS size)",
	}
	stats, err := collectCacheStats(t.Context(), db, inputs)
	require.NoError(t, err)
	assert.EqualValues(t, 3, stats.UniqueSenders)
	assert.EqualValues(t, 3, stats.UniqueDomains)
}

func TestValidateRejectsDomainMembersMissingColumn(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root})
	require.NoError(t, err)
	oldRoot := moveRelationshipDatasetAside(t, root, DatasetDomainMembers)
	source := quoteSQLString(relationshipParquetGlob(oldRoot, DatasetDomainMembers))
	writeRelationshipParquet(t, db, root, DatasetDomainMembers, "SELECT domain, kind, id AS missing_id FROM read_parquet('"+source+"')")
	err = Validate(t.Context(), db, ValidationOptions{OutputRoot: root, RequiredOutputDatasets: RequiredDatasets})
	require.ErrorContains(t, err, "validate explore_domain_members schema: column 3 expected id BIGINT, got missing_id BIGINT")
}

func TestBuildDomainMembersDistinctRows(t *testing.T) {
	root, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root})
	require.NoError(t, err)
	rows, err := db.QueryContext(t.Context(), "SELECT domain, kind, id FROM read_parquet(?) ORDER BY domain, kind, id", relationshipParquetGlob(root, DatasetDomainMembers))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	type member struct {
		domain string
		kind   int
		id     int64
	}
	var got []member
	for rows.Next() {
		var row member
		require.NoError(t, rows.Scan(&row.domain, &row.kind, &row.id))
		got = append(got, row)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []member{
		{"community.test", 0, 100}, {"community.test", 1, 100},
		{"example.com", 0, 100}, {"example.com", 1, 100},
		{"example.net", 0, 100}, {"example.net", 1, 100},
	}, got)
}

func TestLargeConversationsStoreEachDomainOnce(t *testing.T) {
	previous := maxExpandedDomainRows
	t.Cleanup(func() { maxExpandedDomainRows = previous })
	root, db := writeRelationshipBaseFixture(t, false)
	// Three messages of one thread, and one member that wrote none of them.
	old := moveRelationshipDatasetAside(t, root, "messages")
	writeRelationshipParquet(t, db, root, "messages", `SELECT * REPLACE (i AS id, 'thread-' || i AS source_message_id)
		FROM (SELECT * FROM read_parquet('`+quoteSQLString(relationshipParquetGlob(old, "messages"))+`') WHERE id = 100) CROSS JOIN range(101, 104) t(i)`)
	messageIDs := func(query string, args ...any) (ids []int64) {
		rows, err := db.QueryContext(t.Context(), query, args...)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}
	build := func(limit int) (rows int, selected map[string][]int64) {
		maxExpandedDomainRows = limit
		output := t.TempDir()
		_, err := Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: output})
		require.NoError(t, err)
		members := "read_parquet('" + quoteSQLString(relationshipParquetGlob(output, DatasetDomainMembers)) + "')"
		messages := "read_parquet('" + quoteSQLString(relationshipParquetGlob(root, "messages")) + "', hive_partitioning = true)"
		require.NoError(t, db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+members).Scan(&rows))
		selected = make(map[string][]int64)
		for _, domain := range []string{"community.test", "example.com", "example.net", "missing.test"} {
			for _, query := range []DomainQuery{DomainFilter, DomainOverview} {
				selected[fmt.Sprintf("%s %d", domain, query)] = messageIDs("SELECT DISTINCT id FROM ("+DomainMessagesSQL(query, members, messages, "?")+") ORDER BY id", domain, domain)
			}
		}
		return rows, selected
	}
	expandedRows, expanded := build(1000)
	compactRows, compact := build(0)
	assert.Equal(t, expanded, compact)
	assert.Equal(t, []int64{101, 102, 103}, compact["community.test 0"])
	assert.Equal(t, []int64{101, 102, 103}, compact["community.test 1"])
	assert.Empty(t, compact["missing.test 0"])
	assert.Less(t, compactRows, expandedRows)
}

func TestBuildAppendRepairDatasetsMatchFullBuild(t *testing.T) {
	committedRoot, db := writeRelationshipBaseFixture(t, false)
	_, err := Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: committedRoot, OutputRoot: committedRoot})
	require.NoError(t, err)
	stagedRoot, stagedDB := writeRelationshipBaseFixture(t, false)
	rewriteRelationshipFixtureIDs(t, stagedDB, stagedRoot, 200, 20)
	_, err = db.ExecContext(t.Context(), `CREATE TEMP TABLE repair_roster AS SELECT * FROM read_parquet(?) UNION SELECT * FROM read_parquet(?)`, relationshipParquetGlob(committedRoot, "conversation_participants"), relationshipParquetGlob(stagedRoot, "conversation_participants"))
	require.NoError(t, err)
	replaceRelationshipParquet(t, db, stagedRoot, "conversation_participants", "SELECT * FROM repair_roster")
	result, err := Build(t.Context(), db, BuildOptions{Mode: ModeAppendRepair, CommittedRoot: committedRoot, StagedBaseRoot: stagedRoot, OutputRoot: stagedRoot})
	require.NoError(t, err)
	assertIncrementalDatasetsMatchFullBuild(t, db, committedRoot, stagedRoot, result, time.Date(2027, 7, 21, 10, 30, 0, 0, time.UTC))
}

func TestBuildAcceptsValuesFarOutsideTheOrdinaryRange(t *testing.T) {
	for _, messageType := range []string{"email", "matrix"} {
		t.Run(messageType, func(t *testing.T) {
			requirements := require.New(t)
			root, db := writeRelationshipBaseFixture(t, false)
			_, err := db.ExecContext(t.Context(), `CREATE TEMP TABLE far_messages AS
				SELECT * FROM read_parquet(?) UNION ALL
				SELECT * REPLACE (101::BIGINT AS id, 'far' AS source_message_id, ? AS message_type,
					TIMESTAMP '40000-01-01 00:00:00' AS sent_at, 40000::INTEGER AS year) FROM read_parquet(?)`,
				parquetDatasetGlob(root, "messages"), messageType, parquetDatasetGlob(root, "messages"))
			requirements.NoError(err)
			replaceRelationshipParquet(t, db, root, "messages", "SELECT * FROM far_messages")
			replaceRelationshipParquet(t, db, root, "attachments", `
				SELECT * FROM (VALUES
					(1::BIGINT, 101::BIGINT, 9223372036854775807::BIGINT, 'a'::VARCHAR, ''::VARCHAR),
					(2::BIGINT, 101::BIGINT, 9223372036854775807::BIGINT, 'b'::VARCHAR, ''::VARCHAR)
				) AS t(attachment_id, message_id, size, filename, mime_type)`)

			result, err := Build(t.Context(), db, BuildOptions{Mode: ModeFull, StagedBaseRoot: root, OutputRoot: root})
			requirements.NoError(err)
			assert.Equal(t, int64(math.MaxInt64), result.Stats.AttachmentSizeBytes)
			assert.FileExists(t, filepath.Join(root, DatasetActivity, "occurred_year=40000", "data_0.parquet"))
		})
	}
}
