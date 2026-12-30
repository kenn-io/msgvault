package repaircmd

import (
	"bytes"
	"database/sql"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// TestRunRepairListIDsLocalDryRunApplyAndNoop catches a repair command that
// mutates without --apply, omits an operator-useful summary, or advances the
// cache revision for an already-current archive. The fixture uses the archive's
// real zlib MIME rows rather than a repair stub.
func TestRunRepairListIDsLocalDryRunApplyAndNoop(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}

	messageIDs := newListIDRepairArchive(t, cfg)
	_, err := cachebuild.Build(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.NoError(err)
	const pendingMigration = "person_sweep_change_triggers_v5"
	markListIDRepairMigrationPending(t, pendingMigration, cfg)
	assert.False(listIDRepairMigrationApplied(t, pendingMigration, cfg))
	beforeRevision := listIDRepairArchiveRevision(t, cfg)
	beforeCacheState, err := cachepub.ReadCacheSyncState(cfg.AnalyticsDir())
	require.NoError(err)
	assert.Equal(beforeRevision, beforeCacheState.DerivedDataRevision)

	var dryRunOut bytes.Buffer
	dryRunCmd := localCommands(t, cfg).ListIDs()
	dryRunCmd.SetArgs([]string{})
	dryRunCmd.SetOut(&dryRunOut)
	require.NoError(dryRunCmd.ExecuteContext(t.Context()))
	assert.Equal(
		"List-Id repair dry run: scanned=3 found=1 changed=2 undecodable=1\n"+
			"Dry run: no rows were modified. Re-run with --apply to write repairs.\n",
		dryRunOut.String())
	assert.Equal(sql.NullString{}, listIDRepairArchiveValue(t, messageIDs.missing, cfg))
	assert.Equal(
		sql.NullString{String: "<stale.example.test>", Valid: true},
		listIDRepairArchiveValue(t, messageIDs.stale, cfg))
	assert.Equal(beforeRevision, listIDRepairArchiveRevision(t, cfg))
	assert.False(listIDRepairMigrationApplied(t, pendingMigration, cfg),
		"dry run must not initialize schema or apply pending migrations")

	var applyOut bytes.Buffer
	applyCmd := localCommands(t, cfg).ListIDs()
	applyCmd.SetArgs([]string{"--apply"})
	applyCmd.SetOut(&applyOut)
	require.NoError(applyCmd.ExecuteContext(t.Context()))
	assert.Equal(
		"List-Id repair applied: scanned=3 found=1 changed=2 undecodable=1\n",
		applyOut.String())
	assert.Equal(
		sql.NullString{String: "<announce.example.test>", Valid: true},
		listIDRepairArchiveValue(t, messageIDs.missing, cfg))
	assert.Equal(sql.NullString{}, listIDRepairArchiveValue(t, messageIDs.stale, cfg))
	assert.Equal(beforeRevision+1, listIDRepairArchiveRevision(t, cfg))
	afterCacheState, err := cachepub.ReadCacheSyncState(cfg.AnalyticsDir())
	require.NoError(err)
	assert.Equal(beforeRevision+1, afterCacheState.DerivedDataRevision)

	var noChangeOut bytes.Buffer
	noChangeCmd := localCommands(t, cfg).ListIDs()
	noChangeCmd.SetArgs([]string{"--apply"})
	noChangeCmd.SetOut(&noChangeOut)
	require.NoError(noChangeCmd.ExecuteContext(t.Context()))
	assert.Equal(
		"List-Id repair applied: scanned=3 found=1 changed=0 undecodable=1\n",
		noChangeOut.String())
	assert.Equal(beforeRevision+1, listIDRepairArchiveRevision(t, cfg))
}

func TestRunRepairListIDsLocalApplySurfacesCacheRefreshFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}

	messageIDs := newListIDRepairArchive(t, cfg)
	require.NoError(os.WriteFile(cfg.AnalyticsDir(), []byte("not a directory"), 0o600))

	cmd := localCommands(t, cfg).ListIDs()
	cmd.SetArgs([]string{"--apply"})
	cmd.SetOut(&bytes.Buffer{})
	err := cmd.ExecuteContext(t.Context())
	require.Error(err)
	require.ErrorContains(err, "refresh analytics cache")
	assert.Equal(
		sql.NullString{String: "<announce.example.test>", Valid: true},
		listIDRepairArchiveValue(t, messageIDs.missing, cfg))
}

func markListIDRepairMigrationPending(t *testing.T, migration string, cfg *config.Config) {
	t.Helper()

	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM applied_migrations WHERE name = ?`), migration)
	require.NoError(t, err)
	require.NoError(t, st.Close())
}

func listIDRepairMigrationApplied(t *testing.T, migration string, cfg *config.Config) bool {
	t.Helper()

	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	applied, err := st.IsMigrationApplied(migration)
	require.NoError(t, err)
	require.NoError(t, st.Close())
	return applied
}

type listIDRepairArchiveMessageIDs struct {
	missing int64
	stale   int64
}

func newListIDRepairArchive(t *testing.T, cfg *config.Config) listIDRepairArchiveMessageIDs {
	t.Helper()

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := st.GetOrCreateSource("gmail", "archive@example.test")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "list-id-repair-thread", "List-Id repair")
	require.NoError(t, err)

	newMessage := func(sourceMessageID string, listID sql.NullString) int64 {
		messageID, err := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: sourceMessageID,
			MessageType:     "email",
			ListID:          listID,
		})
		require.NoError(t, err)
		return messageID
	}

	missing := newMessage("list-id-missing", sql.NullString{})
	require.NoError(t, st.UpsertMessageRaw(missing,
		[]byte("List-Id: Announcements <announce.example.test>\r\n\r\nbody")))
	stale := newMessage("list-id-stale", sql.NullString{String: "<stale.example.test>", Valid: true})
	require.NoError(t, st.UpsertMessageRaw(stale, []byte("Subject: no list\r\n\r\nbody")))
	undecodable := newMessage("list-id-undecodable", sql.NullString{})
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
		VALUES (?, ?, 'mime', 'zlib')`), undecodable, []byte("not a zlib stream"))
	require.NoError(t, err)
	require.NoError(t, st.Close())

	return listIDRepairArchiveMessageIDs{missing: missing, stale: stale}
}

func listIDRepairArchiveValue(t *testing.T, messageID int64, cfg *config.Config) sql.NullString {
	t.Helper()

	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	var value sql.NullString
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT list_id FROM messages WHERE id = ?`), messageID).Scan(&value))
	return value
}

func listIDRepairArchiveRevision(t *testing.T, cfg *config.Config) int64 {
	t.Helper()

	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	revision, err := st.DerivedDataRevision()
	require.NoError(t, err)
	return revision
}
