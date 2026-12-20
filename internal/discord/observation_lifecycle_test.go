package discord

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"testing"
)

func TestSDDDLE019ObservedHistoryReplay(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	importer := NewImporter(st, nil)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	for _, body := range []string{"first revision", "edited revision", "edited revision"} {
		message := observedMessage("900", channel.ID, channel.GuildID, body)
		importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message}))
	}
	var exists int
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='discord_local_versions'").Scan(&exists))
	require.Equal(1, exists, "SDD-DLE-019 observed edit history is missing")
	var count int
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM discord_local_versions WHERE source_message_id='900'").Scan(&count))
	assert.Equal(2, count, "unchanged replay must not duplicate versions")
	var body string
	require.NoError(st.DB().QueryRow("SELECT body_text FROM discord_local_versions WHERE source_message_id='900' ORDER BY observed_at, rowid LIMIT 1").Scan(&body))
	assert.Equal("first revision", body)
}

func TestSDDDLE020DeleteScrubsBodyAndTerminalReplay(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	importer := NewImporter(st, nil)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	message := observedMessage("900", channel.ID, channel.GuildID, "deleted private canary")
	input := observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message})
	importObservationsForTest(t, importer, "700", input)
	importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindDelete, MessageID: "900"}))
	var bodyCount, rawCount, historyCount int
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM message_bodies WHERE COALESCE(body_text,'')<>''").Scan(&bodyCount))
	assert.Zero(bodyCount, "deleted body must not be retained")
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM message_raw").Scan(&rawCount))
	assert.Zero(rawCount, "raw body must be removed")
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM discord_local_versions").Scan(&historyCount))
	assert.Zero(historyCount, "prior bodies must be removed")
	importObservationsForTest(t, importer, "700", input)
	var resurrected int
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM messages WHERE deleted_from_source_at IS NULL").Scan(&resurrected))
	assert.Zero(resurrected, "stale replay must not resurrect")
}

func TestSDDDLE020DerivedSearchInvalidation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, nil)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	message := observedMessage("900", channel.ID, channel.GuildID, "terminalcanary")
	input := observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message})
	importObservationsForTest(t, importer, "700", input)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages WHERE source_message_id='900'").Scan(&id))
	require.NoError(st.EnableEmbeddingChangeJournal(t.Context()))
	before, err := st.LatestEmbeddingChangeSequence(t.Context())
	require.NoError(err)
	revision, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindDelete, MessageID: "900"}))
	after, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	assert.Greater(after, revision, "older analytics publications must become stale")
	changes, err := st.ScanEmbeddingChanges(t.Context(), before, 100)
	require.NoError(err)
	found := false
	for _, change := range changes {
		if change.MessageID.Valid && change.MessageID.Int64 == id && change.OldMessageType.Valid && !change.NewMessageType.Valid {
			found = true
		}
	}
	assert.True(found, "terminal delete must invalidate vector input")
	var count int
	if st.IsPostgreSQL() {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT count(*) FROM messages WHERE id=? AND (search_fts IS NOT NULL OR search_fts_fields IS NOT NULL)"), id).Scan(&count))
	} else if st.FTS5Available() {
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages_fts WHERE rowid=?", id).Scan(&count))
	}
	assert.Zero(count, "terminal delete must remove stale full-text rows")
	importObservationsForTest(t, importer, "700", input)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT count(*) FROM message_bodies WHERE message_id=?"), id).Scan(&count))
	assert.Zero(count, "stale replay cannot restore searchable body")
}

func TestSDDDLE020LegacyLocalDeleteClockMigration(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	importer := NewImporter(st, nil)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	message := observedMessage("900", channel.ID, channel.GuildID, "legacy clock")
	importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message}))
	importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindDelete, MessageID: "900"}))
	var ledgerBefore string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT deleted_at FROM discord_local_deletions").Scan(&ledgerBefore))
	_, err := st.DB().ExecContext(t.Context(), "UPDATE messages SET deleted_from_source_at='2026-10-01T10:11:12.123Z'; DELETE FROM applied_migrations WHERE name='discord_local_delete_clock_v1'")
	require.NoError(err)
	revision, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	require.NoError(st.InitSchemaContext(t.Context()))
	var normalized, ledgerAfter string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT CAST(deleted_from_source_at AS TEXT) FROM messages").Scan(&normalized))
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT deleted_at FROM discord_local_deletions").Scan(&ledgerAfter))
	assert.Equal("2026-10-01 10:11:12", normalized)
	assert.Equal(ledgerBefore, ledgerAfter)
	after, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	assert.Greater(after, revision)
	require.NoError(st.InitSchemaContext(t.Context()))
	repeat, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(err)
	assert.Equal(after, repeat)
}

func TestSDDDLE020UnknownDeleteAndSourceIsolation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	importer := NewImporter(st, nil)
	deletion := observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindDelete, MessageID: "900"})
	importObservationsForTest(t, importer, "700", deletion)
	importObservationsForTest(t, importer, "700", deletion)
	var count int
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM discord_local_deletions").Scan(&count))
	assert.Equal(1, count)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	message := observedMessage("900", channel.ID, channel.GuildID, "stale")
	importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message}))
	channel.GuildID = "701"
	message.GuildID = "701"
	importObservationsForTest(t, importer, "701", observationJSONL(t, "701", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message}))
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM messages").Scan(&count))
	assert.Equal(1, count, "another source must remain independent")
}

func TestSDDDLE020ScrubFailureRollsBack(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	importer := NewImporter(st, nil)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	message := observedMessage("900", channel.ID, channel.GuildID, "preserve on failed scrub")
	importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message}))
	_, err := st.DB().Exec("CREATE TRIGGER fail_delete BEFORE DELETE ON message_raw BEGIN SELECT RAISE(ABORT,'synthetic_failure'); END")
	require.NoError(err)
	_, err = importer.ImportObservations(t.Context(), ObservationImportOptions{SourceIdentifier: "700", Reader: observationReader(t, "700", Observation{Version: 1, Kind: ObservationKindDelete, MessageID: "900"})})
	require.Error(err)
	var count int
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM discord_local_deletions").Scan(&count))
	assert.Zero(count)
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM messages WHERE deleted_from_source_at IS NULL").Scan(&count))
	assert.Equal(1, count)
	require.NoError(st.DB().QueryRow("SELECT COUNT(*) FROM discord_local_versions").Scan(&count))
	assert.Equal(1, count)
	var body string
	require.NoError(st.DB().QueryRow("SELECT body_text FROM message_bodies").Scan(&body))
	assert.Equal(message.Content, body)
}

func TestSDDDLE019ReadOnlyHistoryAndMiss(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	message := observedMessage("900", channel.ID, channel.GuildID, "readable version")
	summary := importObservationsForTest(t, NewImporter(st, nil), "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &message}))
	versions, err := st.DiscordLocalVersions(summary.SourceID, "900")
	require.NoError(err)
	require.Len(versions, 1)
	assert.Equal(message.Content, versions[0].BodyText)
	versions, err = st.DiscordLocalVersions(summary.SourceID, "901")
	require.NoError(err)
	assert.Empty(versions)
}

func TestSDDDLE017019OldVersionReplayKeepsCurrent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	channel := Channel{ID: "800", GuildID: "700", Type: channelTypeGuildText, Name: "synthetic"}
	importer := NewImporter(st, nil)
	first := observedMessage("900", channel.ID, channel.GuildID, "first")
	latest := first
	latest.Content = "latest"
	for _, message := range []Message{first, latest, first} {
		m := message
		importObservationsForTest(t, importer, "700", observationJSONL(t, "700", Observation{Version: 1, Kind: ObservationKindMessage, Channel: &channel, Message: &m}))
	}
	var body string
	require.NoError(st.DB().QueryRow("SELECT body_text FROM message_bodies").Scan(&body))
	assert.Equal("latest", body, "old observed replay must not roll back current content")
}
