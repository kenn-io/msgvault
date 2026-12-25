package cachebuild

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestDerivedOnlyRefusesStaleSchemaBeforeCreatingStaging(t *testing.T) {
	requirementsForTest := require.New(t)
	parent := t.TempDir()
	dbPath := filepath.Join(parent, "msgvault.db")
	analyticsDir := filepath.Join(parent, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	requirementsForTest.NoError(st.Close())
	requirementsForTest.NoError(os.MkdirAll(analyticsDir, 0o755))
	marker, err := json.Marshal(cachepub.CacheSyncState{
		LastSyncAt:    time.Now().UTC(),
		SchemaVersion: cachepub.CacheSchemaVersion - 1,
	})
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(os.WriteFile(cachepub.CacheStatePath(analyticsDir), marker, 0o600))

	_, err = BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirementsForTest.ErrorIs(err, ErrDerivedRefreshRequiresFullBuild)
	staging, globErr := filepath.Glob(filepath.Join(
		parent,
		cacheStagingPrefix(analyticsDir)+"*",
	))
	requirementsForTest.NoError(globErr)
	assert.Empty(t, staging)
}

func TestDerivedOnlyRefreshCarriesStatsAndRefreshesMembershipRollups(t *testing.T) {
	requirementsForTest := require.New(t)
	assertionsForTest := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirementsForTest.NoError(err)
	before, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirementsForTest.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirementsForTest.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO conversation_participants (conversation_id, participant_id)
		VALUES (102, 3)
	`)
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(st.Close())

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirementsForTest.NoError(err)
	assertionsForTest.True(result.IdentityOnly)

	after, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirementsForTest.NoError(err)
	assertionsForTest.Equal(before.Stats, after.Stats)
	assertionsForTest.NotEqual(
		before.ConversationParticipantsFingerprint,
		after.ConversationParticipantsFingerprint,
	)
	assertionsForTest.False(after.PublishedAt.Before(before.PublishedAt))
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	requirementsForTest.NoError(err)
	assertionsForTest.Equal(fingerprint, after.DatasetFingerprint)
	assertionsForTest.Equal(messagesBefore,
		cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir))

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "test-duckdb-tmp")),
	)
	requirementsForTest.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var membershipRows int64
	requirementsForTest.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT count(DISTINCT a.message_id)
		FROM read_parquet(?, hive_partitioning = true) a
		JOIN read_parquet(?) cp ON cp.conversation_id = a.conversation_id
		WHERE a.conversation_id = 102 AND cp.participant_id = 3
	`, filepath.Join(
		analyticsDir,
		identityindex.DatasetActivity,
		"**",
		"*.parquet",
	), filepath.Join(analyticsDir, "conversation_participants", "*.parquet")).Scan(&membershipRows))
	assertionsForTest.Positive(membershipRows)
}

func TestDerivedOnlyRefreshWithNoChangesIsANoOp(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before := cachetest.SnapshotCacheBytes(t, analyticsDir)

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.True(result.Skipped,
		"unchanged identity state must not republish derived datasets")
	assertions.Equal(before, cachetest.SnapshotCacheBytes(t, analyticsDir),
		"a no-op refresh must leave every cache byte (including the marker) intact")
}

func TestMeetingGroupingFailurePreservesCache(t *testing.T) {
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	require.NoError(t, err)
	before := cachetest.SnapshotCacheBytes(t, analyticsDir)
	groupingError := errors.New("meeting grouping failed")
	resolveCacheMeetingGroups = func(context.Context, store.SQLReader, int64) (map[int64]int64, error) {
		return nil, groupingError
	}
	t.Cleanup(func() { resolveCacheMeetingGroups = store.MeetingTranscriptGroupsSQLiteSnapshotContext })
	for _, build := range []func() error{
		func() error { _, err := Build(t.Context(), dbPath, analyticsDir, true); return err },
		func() error { _, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir); return err },
	} {
		require.ErrorIs(t, build(), groupingError)
		assert.Equal(t, before, cachetest.SnapshotCacheBytes(t, analyticsDir))
		assert.Equal(t, cachepub.CacheReady, cachetest.MustInspectCacheReadiness(t, analyticsDir))
	}
}

func TestDerivedOnlyFailurePreservesMarkerAndLeavesDetectableDrift(t *testing.T) {
	requirementsForTest := require.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirementsForTest.NoError(err)

	st, err := store.Open(dbPath)
	requirementsForTest.NoError(err)
	_, err = st.LinkParticipants(2, 3)
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(st.Close())

	beforeMarker, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirementsForTest.NoError(err)
	sentinel := errors.New("derived publication sentinel")
	derivedPublishBeforeMarkerHook = func() error { return sentinel }
	t.Cleanup(func() { derivedPublishBeforeMarkerHook = nil })

	_, err = BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirementsForTest.ErrorIs(err, sentinel)
	afterMarker, readErr := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	requirementsForTest.NoError(readErr)
	assert.Equal(t, beforeMarker, afterMarker)
	assert.Equal(t, cachepub.CacheDrifted, cachetest.MustInspectCacheReadiness(t, analyticsDir))
}

func TestConversationTypeDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	requirements.NotEmpty(before.ConversationTypesFingerprint)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	clean := NeedsBuild(dbPath, analyticsDir)
	requirements.False(clean.NeedsBuild,
		"fresh build must not report staleness (reason: %q)", clean.Reason)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(
		t.Context(),
		`UPDATE conversations SET conversation_type = 'group_chat' WHERE id = 102`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasConversationTypeDrift)
	assertions.False(staleness.FullRebuild,
		"type drift without new messages must stay repairable by the derived refresh")
	assertions.True(DerivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "conversation metadata changed")

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.ConversationTypesFingerprint, after.ConversationTypesFingerprint)
	assertions.Equal(messagesBefore,
		cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "types-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var conversationsType string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT conversation_type FROM read_parquet(?) WHERE id = 102
	`, filepath.Join(analyticsDir, TableConversations, "*.parquet")).Scan(&conversationsType))
	assertions.Equal("group_chat", conversationsType,
		"republished conversations dataset must carry the new type")
	var staleActivityRows int64
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT count(*)
		FROM read_parquet(?, hive_partitioning = true)
		WHERE conversation_id = 102 AND conversation_type <> 'group_chat'
	`, filepath.Join(
		analyticsDir, identityindex.DatasetActivity, "**", "*.parquet",
	)).Scan(&staleActivityRows))
	assertions.Zero(staleActivityRows,
		"rebuilt activity rows must embed the new conversation type")

	repaired := NeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

func TestConversationTitleDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(
		t.Context(),
		`UPDATE conversations SET title = 'Updated cache title' WHERE id = 102`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasConversationTypeDrift)
	assertions.False(staleness.FullRebuild,
		"title drift without new messages must stay repairable by the derived refresh")
	assertions.Contains(staleness.Reason, "conversation metadata changed")

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Equal(messagesBefore, cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "title-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var title string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT title FROM read_parquet(?) WHERE id = 102
	`, filepath.Join(analyticsDir, TableConversations, "*.parquet")).Scan(&title))
	assertions.Equal("Updated cache title", title)
}

func TestCSVInvalidConversationTitleKeepsIncrementalCacheFresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `UPDATE conversations SET title = CAST(X'4261642080' AS TEXT) WHERE id = 102`)
	require.NoError(err)
	require.NoError(db.Close())

	_, err = Build(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err)
	fresh := NeedsBuild(dbPath, analyticsDir)
	assert.False(fresh.NeedsBuild, "unchanged invalid title must match the published snapshot: %s", fresh.Reason)

	db, err = sql.Open("sqlite3", dbPath)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id, conversation_id, source_id, source_message_id, sent_at)
		VALUES (99, 102, 1, 'msg99', '2026-09-23 10:00:00')`)
	require.NoError(err)
	require.NoError(db.Close())
	appendState := NeedsBuild(dbPath, analyticsDir)
	assert.True(appendState.HasNew)
	assert.False(appendState.HasConversationTypeDrift, "unchanged title must not look like metadata drift")
	assert.False(appendState.FullRebuild, "new messages alone remain eligible for incremental export")

	db, err = sql.Open("sqlite3", dbPath)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `UPDATE conversations SET title = 'Changed title' WHERE id = 102`)
	require.NoError(err)
	require.NoError(db.Close())
	changed := NeedsBuild(dbPath, analyticsDir)
	assert.True(changed.NeedsBuild)
	assert.True(changed.HasConversationTypeDrift, "a real title change must still be detected")
	assert.True(changed.FullRebuild, "metadata drift with a new message requires rewriting committed rows")
}

func TestFullBuildForcedWhenTypeDriftCoincidesWithNewMessages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
		UPDATE conversations SET conversation_type = 'group_chat' WHERE id = 102;
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sent_at, subject, snippet)
			VALUES (99, 102, 1, 'msg99', '2026-07-21 10:00:00', 'Late', 'Preview');
	`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasNew)
	assertions.True(staleness.HasConversationTypeDrift)
	assertions.True(staleness.FullRebuild,
		"incremental append cannot rewrite committed activity rows under a changed type")
	assertions.False(DerivedDriftOnly(staleness))
}

// TestParticipantDisplayNameDriftDetectedAndRepairedByDerivedRefresh pins
// display-name changes to the derived-only cache path: participants.parquet
// and relationship_people must be republished, while message facts remain
// byte-identical and no full rebuild is required.
func TestParticipantDisplayNameDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	clean := NeedsBuild(dbPath, analyticsDir)
	requirements.False(clean.NeedsBuild,
		"fresh build must not report staleness (reason: %q)", clean.Reason)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	// The identifier backfill API only fills an empty name. Clear the fixture
	// value first so the mutation exercises the production write path that must
	// advance ParticipantDisplayNameRevision without changing the identifier.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE participants SET display_name = NULL WHERE id = 1`)
	requirements.NoError(err)
	updatedID, err := st.EnsureParticipantByIdentifier(
		"email", "alice@example.com", "Alice Updated",
	)
	requirements.NoError(err)
	requirements.Equal(int64(1), updatedID)
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasParticipantDisplayNameDrift)
	assertions.False(staleness.FullRebuild,
		"display-name drift must stay repairable by the derived refresh")
	assertions.True(DerivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "participant display names changed")

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(
		before.ParticipantDisplayNameRevision,
		after.ParticipantDisplayNameRevision,
	)
	assertions.Equal(messagesBefore, cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "display-names-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var participantName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = 1
	`, filepath.Join(analyticsDir, TableParticipants, "*.parquet")).Scan(&participantName))
	assertions.Equal("Alice Updated", participantName,
		"republished participants dataset must carry the new display name")

	var displayLabel string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_label FROM read_parquet(?) WHERE canonical_id = 1
	`, filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&displayLabel))
	assertions.Equal("Alice Updated", displayLabel,
		"relationship_people label must use the republished participant name")
	var searchable bool
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT list_contains(search_values, 'alice updated')
		FROM read_parquet(?) WHERE canonical_id = 1
	`, filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&searchable))
	assertions.True(searchable,
		"relationship_people search values must include the new display name")

	repaired := NeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

func TestRecipientSupportRefreshRestagesParticipantProjection(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	c, st := cachetest.PolicyFixture(t)
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO participants (id, email_address, display_name)
		VALUES (3, 'recipient@example.test', 'Synthetic Recipient');
		INSERT INTO conversation_participants (conversation_id, participant_id)
		VALUES (2, 3)
	`)
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(1, "to", []int64{3}, []string{"Synthetic Recipient"}))
	analyticsDir := c.AnalyticsDir()
	_, err = Build(t.Context(), c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "recipient-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()
	var beforeName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = 3
	`, filepath.Join(analyticsDir, TableParticipants, "*.parquet")).Scan(&beforeName))
	assertions.Equal("Synthetic Recipient", beforeName,
		"the Full recipient envelope initially supports this participant name")

	requirements.NoError(st.ReplaceMessageRecipients(1, "to", nil, nil))
	staleness := NeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasRelatedRowDrift)
	assertions.False(staleness.HasParticipantDisplayNameDrift,
		"recipient evidence changes without bumping the participant display-name revision")

	result, err := BuildAuto(t.Context(), c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Zero(result.ExportedCount,
		"a recipient-only repair must refresh derived projections without re-exporting messages")
	assertions.Equal(messagesBefore, cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"a related-row refresh must not rewrite message facts")

	var afterName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = 3
	`, filepath.Join(analyticsDir, TableParticipants, "*.parquet")).Scan(&afterName))
	assertions.Empty(afterName,
		"removing the last Full recipient name support must withdraw it from participants.parquet")
	assertions.False(NeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)
}

func TestPersonLinkRefreshRestagesParticipantProjection(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	c, st := cachetest.PolicyFixture(t)
	person, _, err := st.CreatePersonFromParticipant(1)
	requirements.NoError(err)
	_, err = st.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "cold@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)
	analyticsDir := c.AnalyticsDir()
	_, err = Build(t.Context(), c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "person-link-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()
	cachedEmail := func() string {
		var email string
		requirements.NoError(duckDB.QueryRowContext(t.Context(), `
			SELECT email_address FROM read_parquet(?) WHERE id = 2
		`, filepath.Join(analyticsDir, TableParticipants, "*.parquet")).Scan(&email))
		return email
	}
	assertions.Empty(cachedEmail(), "a cold-room email stays hidden until a saved contact backs it")

	// Linking the cold-room participant to the person whose saved contact
	// point matches makes its email eligible without a display-name change.
	_, err = st.LinkParticipants(1, 2)
	requirements.NoError(err)
	staleness := NeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.False(staleness.HasParticipantDisplayNameDrift)
	result, err := BuildAuto(t.Context(), c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Equal("cold@example.com", cachedEmail(),
		"a person link that backs the email must restage participants.parquet")
}

func TestRecipientOnlyRefreshRestagesParticipantIdentifiers(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx := t.Context()
	c, st := cachetest.PolicyFixture(t)
	participantID, err := st.EnsureParticipantByPhone(
		ctx, "+15550100991", "Synthetic Native Recipient", "whatsapp",
	)
	requirements.NoError(err)
	requirements.NoError(st.EnsureConversationParticipantContext(ctx, 2, participantID, "member"))
	nativeSource, err := st.GetOrCreateSource("whatsapp", "native-archive@example.test")
	requirements.NoError(err)
	nativeConversationID, err := st.EnsureConversation(
		t.Context(), nativeSource.ID, "native-room", "Synthetic native room",
	)
	requirements.NoError(err)
	nativeMessageID, err := st.UpsertMessageContext(ctx, &store.Message{
		SourceID: nativeSource.ID, SourceMessageID: "native-message-1",
		ConversationID: nativeConversationID, MessageType: "whatsapp",
		SentAt: sql.NullTime{Time: time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipientsContext(
		ctx, nativeMessageID, "to", []int64{participantID}, []string{"Synthetic Native Recipient"},
	))
	identifierRevision, err := st.ParticipantIdentifierRevisionContext(ctx)
	requirements.NoError(err)
	identifierWhere := store.FullParticipantIdentifierWhereSQLite("pi")
	var eligible int
	requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*)
		FROM participant_identifiers pi
		WHERE pi.participant_id=? AND pi.identifier_type='whatsapp'
		  AND pi.identifier_value='+15550100991' AND `+identifierWhere),
		participantID).Scan(&eligible))
	assertions.Equal(1, eligible,
		"the native recipient message supports the identifier while the chat room is Cold")

	analyticsDir := c.AnalyticsDir()
	_, err = Build(t.Context(), c.DatabaseDSN(), analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)
	duckDB, err := duckdbutil.Open(
		ctx,
		duckdbutil.BuilderPolicy(filepath.Join(c.Data.DataDir, "recipient-identifier-refresh-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { requirements.NoError(duckDB.Close()) }()
	identifierCount := func() int {
		var count int
		requirements.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?)
			WHERE participant_id=? AND identifier_type='whatsapp'
			  AND identifier_value='+15550100991'`,
			filepath.Join(analyticsDir, tableParticipantIdentifiers, "*.parquet"), participantID).Scan(&count))
		return count
	}
	assertions.Equal(1, identifierCount(),
		"the full cache initially publishes the natively supported identifier")
	var searchableCount int
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?)
		WHERE list_contains(search_values, '+15550100991')`,
		filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&searchableCount))
	assertions.Equal(1, searchableCount, "the identity directory initially searches the native identifier")

	requirements.NoError(st.ReplaceMessageRecipientsContext(ctx, nativeMessageID, "to", nil, nil))
	afterRevision, err := st.ParticipantIdentifierRevisionContext(ctx)
	requirements.NoError(err)
	assertions.Equal(identifierRevision, afterRevision,
		"removing the last native recipient reference does not change the identifier mapping revision")
	staleness := NeedsBuild(c.DatabaseDSN(), analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasRelatedRowDrift)
	assertions.False(staleness.HasParticipantIdentifierDrift)

	result, err := BuildAuto(t.Context(), c.DatabaseDSN(), analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.Zero(result.ExportedCount,
		"recipient-only repair must not re-export message facts")
	assertions.Equal(messagesBefore, cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"recipient-only repair leaves message facts untouched")
	assertions.Zero(identifierCount(),
		"derived refresh must withdraw identifiers that no longer pass native history eligibility")
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM read_parquet(?)
		WHERE list_contains(search_values, '+15550100991')`,
		filepath.Join(analyticsDir, identityindex.DatasetPeople, "*.parquet")).Scan(&searchableCount))
	assertions.Zero(searchableCount,
		"relationship_people search values must drop the identifier after its last Full support is removed")
	assertions.False(NeedsBuild(c.DatabaseDSN(), analyticsDir).NeedsBuild)
}

// TestParticipantIdentifierDriftDetectedAndRepairedByDerivedRefresh pins the
// staleness contract for identifier-mapping changes without message
// activity: SetParticipantIdentifier alone must surface as derived-only
// drift (never a full rebuild), and the derived refresh must republish the
// participant_identifiers dataset and rebuild relationship_people search
// values from the new mapping.
func TestParticipantIdentifierDriftDetectedAndRepairedByDerivedRefresh(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	clean := NeedsBuild(dbPath, analyticsDir)
	requirements.False(clean.NeedsBuild,
		"fresh build must not report staleness (reason: %q)", clean.Reason)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	requirements.NoError(st.SetParticipantIdentifier(3, "email", "carol.alias@example.net"))
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.FullRebuild,
		"identifier drift without new messages must stay repairable by the derived refresh")
	assertions.True(DerivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "participant identifiers changed")

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.ParticipantIdentifierRevision, after.ParticipantIdentifierRevision)
	assertions.Equal(messagesBefore,
		cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "identifiers-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var mappedParticipant int64
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT participant_id FROM read_parquet(?)
		WHERE identifier_value = 'carol.alias@example.net'
	`, filepath.Join(analyticsDir, tableParticipantIdentifiers, "*.parquet")).Scan(&mappedParticipant))
	assertions.Equal(int64(3), mappedParticipant,
		"republished participant_identifiers dataset must carry the new mapping")
	var searchable bool
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT list_contains(search_values, 'carol.alias@example.net')
		FROM read_parquet(?) WHERE canonical_id = 3
	`, filepath.Join(
		analyticsDir, identityindex.DatasetPeople, "*.parquet",
	)).Scan(&searchable))
	assertions.True(searchable,
		"rebuilt relationship_people search values must include the new identifier")

	repaired := NeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

// TestParticipantIdentifierDriftCreatingParticipantRestagesParticipants pins
// the new-participant variant of identifier drift. Creating an identifier
// without message activity still adds a participants row that the derived
// refresh must publish; the message dataset must remain untouched.
func TestParticipantIdentifierDriftCreatingParticipantRestagesParticipants(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	before, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	const newParticipantID int64 = 5
	// This cache fixture intentionally uses the legacy participant schema, so
	// seed the new row directly and let the production identifier write create
	// the drift watermark. The refresh must publish the row even though it has
	// no message activity yet.
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO participants (id, email_address, domain, display_name)
		VALUES (?, ?, ?, ?)
	`, newParticipantID, "new-cache-participant@example.test", "example.test", "New Cache Participant")
	requirements.NoError(err)
	err = st.SetParticipantIdentifier(
		newParticipantID, "slack", "new-cache-participant",
	)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.FullRebuild,
		"identifier drift that creates a participant must stay derived-only")
	assertions.True(DerivedDriftOnly(staleness))
	assertions.Contains(staleness.Reason, "participant identifiers changed")

	result, err := BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.NoError(err)
	assertions.True(result.IdentityOnly)
	assertions.False(result.Skipped)

	after, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	assertions.NotEqual(before.ParticipantIdentifierRevision, after.ParticipantIdentifierRevision)
	assertions.Equal(messagesBefore, cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir),
		"derived refresh must not rewrite message facts")

	duckDB, err := duckdbutil.Open(
		t.Context(),
		duckdbutil.BuilderPolicy(filepath.Join(tmp, "new-participant-duckdb-tmp")),
	)
	requirements.NoError(err)
	defer func() { require.NoError(t, duckDB.Close()) }()
	var exportedParticipantName string
	requirements.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT display_name FROM read_parquet(?) WHERE id = ?
	`, filepath.Join(analyticsDir, TableParticipants, "*.parquet"), newParticipantID).Scan(&exportedParticipantName))
	assertions.Empty(exportedParticipantName,
		"the participant name remains hidden while its only evidence is in a cold chat room")

	repaired := NeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"repaired cache must be clean (reason: %q)", repaired.Reason)
}

// TestIncrementalBuildRepairsParticipantIdentifierDriftWithNewMessages pins
// that identifier drift coinciding with new messages does NOT escalate to a
// full rebuild the way link/membership/type drift does: identifiers are not
// baked into per-row activity facts, and incremental builds re-stage the
// participant_identifiers dataset in full anyway.
func TestIncrementalBuildRepairsParticipantIdentifierDriftWithNewMessages(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	messagesBefore := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)

	st, err := store.Open(dbPath)
	requirements.NoError(err)
	requirements.NoError(st.SetParticipantIdentifier(3, "email", "carol.alias@example.net"))
	_, err = st.DB().ExecContext(t.Context(), `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sent_at, subject, snippet)
			VALUES (99, 102, 1, 'msg99', '2026-07-21 10:00:00', 'Late', 'Preview');
	`)
	requirements.NoError(err)
	requirements.NoError(st.Close())

	staleness := NeedsBuild(dbPath, analyticsDir)
	requirements.True(staleness.NeedsBuild)
	assertions.True(staleness.HasNew)
	assertions.True(staleness.HasParticipantIdentifierDrift)
	assertions.False(staleness.FullRebuild,
		"identifier drift with new messages must stay incremental")
	assertions.False(DerivedDriftOnly(staleness))

	result, err := Build(t.Context(), dbPath, analyticsDir, false)
	requirements.NoError(err)
	assertions.False(result.Skipped)
	messagesAfter := cachetest.SnapshotMessagesDatasetBytes(t, analyticsDir)
	for path, contents := range messagesBefore {
		assertions.Equal(contents, messagesAfter[path],
			"incremental build must leave committed shard %s untouched", path)
	}
	assertions.Greater(len(messagesAfter), len(messagesBefore),
		"incremental build must append a shard for the new message")

	repaired := NeedsBuild(dbPath, analyticsDir)
	assertions.False(repaired.NeedsBuild,
		"incremental build must clear identifier drift (reason: %q)", repaired.Reason)
}

func TestDerivedOnlyStaleSchemaRequiresAndCompletesFullRebuild(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	tmp := cachetest.SetupSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	_, err := Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	requirements.NoError(err)
	state.SchemaVersion = 26
	data, err := json.Marshal(state)
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600))
	stale := NeedsBuild(dbPath, analyticsDir)
	assertions.True(stale.NeedsBuild)
	assertions.True(stale.FullRebuild)
	_, err = BuildDerivedOnly(t.Context(), dbPath, analyticsDir)
	requirements.ErrorIs(err, ErrDerivedRefreshRequiresFullBuild)
	_, err = Build(t.Context(), dbPath, analyticsDir, stale.FullRebuild)
	requirements.NoError(err)
	readiness, err := cachepub.InspectCacheReadiness(analyticsDir)
	requirements.NoError(err)
	assertions.Equal(cachepub.CacheReady, readiness)
}

func TestScheduledCacheBuildDelay(t *testing.T) {
	now := time.Date(2026, 8, 12, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		staleness    Staleness
		interval     time.Duration
		wantDelay    time.Duration
		wantThrottle bool
	}{
		{
			name: "disabled interval",
			staleness: Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-time.Minute),
			},
		},
		{
			name: "unusable publication",
			staleness: Staleness{
				PublishedAt: now.Add(-time.Minute),
			},
			interval: 6 * time.Hour,
		},
		{
			name: "recent publication",
			staleness: Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    5 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "elapsed interval",
			staleness: Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(-6 * time.Hour),
			},
			interval: 6 * time.Hour,
		},
		{
			name: "small future skew",
			staleness: Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    7 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "maximum future skew",
			staleness: Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(6 * time.Hour),
			},
			interval:     6 * time.Hour,
			wantDelay:    12 * time.Hour,
			wantThrottle: true,
		},
		{
			name: "large future skew",
			staleness: Staleness{
				HasUsablePublication: true,
				PublishedAt:          now.Add(6*time.Hour + time.Nanosecond),
			},
			interval: 6 * time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delay, throttle := ScheduledCacheBuildDelay(tt.staleness, tt.interval, now)
			assert.Equal(t, tt.wantThrottle, throttle)
			assert.Equal(t, tt.wantDelay, delay)
		})
	}
}

func TestDaemonDuckDBEnginesUseIsolatedSpillDirectories(t *testing.T) {
	requirements := require.New(t)
	c, s := cachetest.OpenAnalyticsStore(t)
	_, err := Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	longLived, err := OpenDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	defer func() { _ = longLived.Close() }()
	temporary, err := OpenDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)

	spillParent := filepath.Join(c.HomeDir, "tmp",
		fmt.Sprintf("duckdb-query-%d", os.Getpid()))
	entries, err := os.ReadDir(spillParent)
	requirements.NoError(err)
	requirements.Len(entries, 2, "each engine owns its own spill subdirectory")

	requirements.NoError(temporary.Close())
	_, err = longLived.QuerySQL(t.Context(), "SELECT 1")
	requirements.NoError(err,
		"closing a temporary engine must not disturb the live engine")
	entries, err = os.ReadDir(spillParent)
	requirements.NoError(err)
	assert.Len(t, entries, 1,
		"a closing engine removes only its own spill subdirectory")
	requirements.NoError(longLived.Close())
}
