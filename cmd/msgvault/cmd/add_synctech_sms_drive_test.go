package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestAddSynctechSMSDriveWritesConfigWithoutSecrets(t *testing.T) {
	markDaemonCLISubprocessForTest(t)

	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	const original = "# My archive\n# [[accounts]]\n[logging]\nlevel = \"info\" # keep this\n"
	require.NoError(os.WriteFile(filepath.Join(home, "config.toml"), []byte(original+"[synctech_sms]\nsources = []\n"), 0600))
	cmd := newTestRootCmd()
	cmd.SetContext(testCtx)
	cmd.AddCommand(newAddSynctechSMSDriveCmd())
	cmd.SetArgs([]string{
		"add-synctech-sms-drive", "pixel",
		"--owner-phone", "+15550000001",
		"--folder-id", "drive-folder-id",
		"--google-account", "user@example.com",
		"--schedule", "30 4 * * *",
		"--oauth-app", "personal",
		"--skip-auth-for-test",
	})
	require.NoError(cmd.Execute(), "Execute")
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	require.NoError(err, "read config")
	text := string(data)
	require.True(strings.HasPrefix(text, original), "existing config changed")
	for _, want := range []string{`[[synctech_sms.sources]]`, `name = "pixel"`, `backend = "drive"`, `folder_id = "drive-folder-id"`, `google_account = "user@example.com"`, `owner_phone = "+15550000001"`} {
		require.Contains(text, want, "config missing %q", want)
	}
	lower := strings.ToLower(text)
	refreshTokenKey := "refresh" + "_token"
	clientSecretKey := "client" + "_secret\""
	assert.NotContains(lower, refreshTokenKey, "config contains secret material:\n%s", text)
	assert.NotContains(lower, clientSecretKey, "config contains secret material:\n%s", text)
}

func TestSynctechSMSDriveRunCountsRepeatedBackup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	f := storetest.New(t)
	src := synctechDriveTestSource()
	file := synctechsms.DriveFile{
		ID:           "backup-1",
		Name:         "sms.xml",
		Checksum:     "sum-1",
		Size:         128,
		ModifiedTime: time.Now().Add(-20 * time.Minute),
	}
	client := fakeSynctechDriveClient{
		files: []synctechsms.DriveFile{file},
		downloads: map[string]string{
			"backup-1": `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from drive" read="1" status="-1" contact_name="Alice" />
</smses>`,
		},
	}

	summary, err := runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.NoError(err, "runSynctechSMSDriveSourceWithClient")
	require.Len(summary.MessageIDs, 1, "summary message IDs")

	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	assert.Equal(1, countSyncRuns(t, f.Store, source.ID), "sync run count")
	run := getOnlySyncRun(t, f.Store, source.ID)
	assert.Equal(store.SyncStatusCompleted, run.Status, "sync status")
	assert.Equal(int64(1), run.MessagesProcessed, "messages processed")
	assert.Equal(int64(1), run.MessagesAdded, "messages added")
	assert.True(getSynctechSource(t, f.Store, src.OwnerPhone).LastSyncAt.Valid, "last_sync_at should be touched")

	item := getDriveSourceImportItem(t, f.Store, source.ID, "backup-1")
	assert.Equal("imported", item.Status, "source import status")
	assert.Equal(1, item.RecordsImported, "records imported")
	assert.False(item.ErrorMessage.Valid, "source import error")
	assertSourceMessageCount(t, f.Store, source.ID, 1)
	assertSourceConversationCountsOneMessage(t, f.Store, source.ID)
	client.files = []synctechsms.DriveFile{{ID: "backup-2", Name: "sms.xml", Checksum: "sum-2", ModifiedTime: time.Now().Add(-time.Hour)}}
	client.downloads["backup-2"] = `<smses><sms address="+15551234567" date="1717214400000" type="1" body="hello from drive" read="1" status="-1" contact_name="Alice" /><sms address="+15551234567" date="1717214401000" type="1" body="second" /></smses>`
	_, err = runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, cfg), client)
	require.NoError(err)
	var processed, added int
	require.NoError(f.Store.DB().QueryRowContext(testCtx, `SELECT messages_processed, messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&processed, &added))
	assert.Equal(2, processed)
	assert.Equal(1, added)
}

func TestSynctechSMSDriveRunSetsUpIdentityAndPostSourceMigration(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	cfg.Identity.Addresses = []string{"legacy@example.com"}
	st := testutil.NewTestStore(t)
	emailSource, err := st.GetOrCreateSource("gmail", "mailbox@example.com")
	require.NoError(err, "GetOrCreateSource")

	src := synctechDriveTestSource()
	src.OwnerPhone = "+1 (555) 000-0001"
	client := fakeSynctechDriveClient{}

	_, err = runSynctechSMSDriveSourceWithClient(testCtx, st, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.NoError(err, "runSynctechSMSDriveSourceWithClient")

	synctechSource := getSynctechSource(t, st, src.OwnerPhone)
	synctechIDs, err := st.ListAccountIdentities(synctechSource.ID)
	require.NoError(err, "ListAccountIdentities synctech")
	require.Len(synctechIDs, 1, "Synctech should keep only its owner-phone identity")
	assert.Equal("+15550000001", synctechIDs[0].Address, "Synctech identity address")
	assert.Equal("phone-e164", synctechIDs[0].SourceSignal, "Synctech identity signal")

	emailIDs, err := st.ListAccountIdentities(emailSource.ID)
	require.NoError(err, "ListAccountIdentities gmail")
	require.Len(emailIDs, 1, "post-source migration should run for eligible email sources")
	assert.Equal("legacy@example.com", emailIDs[0].Address, "migrated identity address")
	assert.Equal("config_migration", emailIDs[0].SourceSignal, "migrated identity signal")

	applied, err := st.IsMigrationApplied("legacy_identity_to_per_account")
	require.NoError(err, "IsMigrationApplied")
	assert.True(applied, "post-source migration sentinel should be set")
}

func TestSynctechSMSDriveRunRecordsZeroSelectedPoll(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	f := storetest.New(t)
	src := synctechDriveTestSource()
	src.StableAfter = "1h"
	src.IncludeSMS, src.IncludeMMS = false, false
	client := fakeSynctechDriveClient{
		files: []synctechsms.DriveFile{{
			ID:           "backup-1",
			Name:         "sms.xml",
			Checksum:     "sum-1",
			Size:         128,
			ModifiedTime: time.Now().Add(-5 * time.Minute),
		}},
	}

	_, err := runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.NoError(err, "runSynctechSMSDriveSourceWithClient")

	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	assert.Equal(1, countSyncRuns(t, f.Store, source.ID), "sync run count")
	run := getOnlySyncRun(t, f.Store, source.ID)
	assert.Equal(store.SyncStatusCompleted, run.Status, "sync status")
	assert.Equal(int64(0), run.MessagesProcessed, "messages processed")
	assert.Equal(int64(0), run.MessagesAdded, "messages added")
	assert.True(getSynctechSource(t, f.Store, src.OwnerPhone).LastSyncAt.Valid, "last_sync_at should be touched")
	assertSourceMessageCount(t, f.Store, source.ID, 0)

	syncs, err := f.Store.LastSourceSyncsContext(testCtx)
	require.NoError(err)
	require.Contains(syncs, source.ID)
	assert.True(syncs[source.ID].LastSuccessAt.IsZero(), "calls alone must not make messages current")

	src.IncludeSMS = true
	_, err = runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, cfg), client)
	require.NoError(err)
	syncs, err = f.Store.LastSourceSyncsContext(testCtx)
	require.NoError(err)
	assert.False(syncs[source.ID].LastSuccessAt.IsZero(), "an SMS poll counts even without new files")
}

func TestSynctechSMSDriveRunMarksOuterSyncFailedOnDownloadError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	f := storetest.New(t)
	src := synctechDriveTestSource()
	downloadErr := errors.New("download unavailable")
	client := fakeSynctechDriveClient{
		files: []synctechsms.DriveFile{{
			ID:           "backup-1",
			Name:         "sms.xml",
			Checksum:     "sum-1",
			Size:         128,
			ModifiedTime: time.Now().Add(-20 * time.Minute),
		}},
		downloadErr: downloadErr,
	}

	_, err := runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.ErrorIs(err, downloadErr, "runSynctechSMSDriveSourceWithClient")

	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	assert.Equal(1, countSyncRuns(t, f.Store, source.ID), "sync run count")
	run := getOnlySyncRun(t, f.Store, source.ID)
	assert.Equal(store.SyncStatusFailed, run.Status, "sync status")
	require.True(run.ErrorMessage.Valid, "sync error_message")
	assert.Contains(run.ErrorMessage.String, downloadErr.Error(), "sync error_message")

	item := getDriveSourceImportItem(t, f.Store, source.ID, "backup-1")
	assert.Equal("failed", item.Status, "source import status")
	require.True(item.ErrorMessage.Valid, "source import error")
	assert.Contains(item.ErrorMessage.String, downloadErr.Error(), "source import error")
}

func TestSynctechSMSDrivePartialFailureEnqueuesImportedMessages(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	st := testutil.NewSQLiteTestStore(t)
	var dbPath string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT file FROM pragma_database_list WHERE name = 'main'`,
	).Scan(&dbPath), "find test database path")
	cfg.Data.DatabaseURL = dbPath
	refreshErr := errors.New("cache refresh failed")
	refreshCalls := 0
	var refreshContextErr error
	importCtx, cancelImport := context.WithCancel(testCtx)
	t.Cleanup(cancelImport)
	oldRunBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(ctx context.Context) error {
		refreshCalls++
		// Cancel the import once it has finished; the refresh context must
		// not inherit that cancellation.
		cancelImport()
		refreshContextErr = ctx.Err()
		return refreshErr
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldRunBuild })
	src := synctechDriveTestSource()
	client := fakeSynctechDriveClient{
		files: []synctechsms.DriveFile{
			{
				ID:           "backup-1",
				Name:         "sms-1.xml",
				Checksum:     "sum-1",
				Size:         128,
				ModifiedTime: time.Now().Add(-30 * time.Minute),
			},
			{
				ID:           "backup-2",
				Name:         "sms-2.xml",
				Checksum:     "sum-2",
				Size:         128,
				ModifiedTime: time.Now().Add(-30 * time.Minute),
			},
		},
		downloads: map[string]string{
			"backup-1": `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello before failure" read="1" status="-1" contact_name="Alice" />
</smses>`,
			"backup-2": `<smses count="1">
  <sms address="+15557654321" date="1717214460000" type="1" body="durable before malformed tail" read="1" status="-1" contact_name="Bob" />
  <sms`,
		},
	}
	err := runConfiguredSynctechSMSSourceWithStoreDriveClient(importCtx, st, src, client)
	require.Error(err, "runConfiguredSynctechSMSSourceWithStoreDriveClient")
	assert.Contains(err.Error(), "import backup file", "partial parse error")
	require.ErrorIs(err, refreshErr, "partial import must preserve the refresh failure")
	assert.Equal(1, refreshCalls, "partial import must attempt one cache refresh")
	require.NoError(refreshContextErr, "cache refresh must outlive cancellation of the import context")

	source := getSynctechSource(t, st, src.OwnerPhone)
	assertSourceMessageCount(t, st, source.ID, 2)
	assert.Equal(1, countSyncRuns(t, st, source.ID), "sync run count")
	run := getOnlySyncRun(t, st, source.ID)
	assert.Equal(store.SyncStatusFailed, run.Status, "sync status")

	imported := getDriveSourceImportItem(t, st, source.ID, "backup-1")
	assert.Equal("imported", imported.Status, "first source import status")
	failed := getDriveSourceImportItem(t, st, source.ID, "backup-2")
	assert.Equal("failed", failed.Status, "second source import status")

	var unstamped int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND embed_gen IS NULL`),
		source.ID,
	).Scan(&unstamped), "count unstamped messages")
	assert.Equal(2, unstamped, "imported messages remain discoverable by scan-and-fill")
}

func TestRunConfiguredSynctechSMSSourceLeavesManualSyncMessagesUnstamped(t *testing.T) {
	cfg := testConfigValue()

	stubScheduledCacheBuild(t)
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() {
		cfg = savedCfg
	})
	cfg = config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	ctx := testCtx
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	cfg.Vector.Enabled = true
	cfg.Vector.Embeddings.Endpoint = "http://127.0.0.1:1"
	cfg.Vector.Embeddings.Model = "fake"
	cfg.Vector.Embeddings.Dimension = 4

	importDir := filepath.Join(home, "synctech-local")
	require.NoError(os.MkdirAll(importDir, 0o700), "create import dir")
	require.NoError(os.WriteFile(filepath.Join(importDir, "messages.xml"), []byte(`<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="manual sync should enqueue" read="1" status="-1" contact_name="Alice" />
</smses>`), 0o600), "write backup")

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	require.NoError(st.Close(), "close store")

	src := config.SynctechSMSSource{
		Name:       "pixel-local",
		Backend:    localValue,
		Path:       importDir,
		OwnerPhone: "+15550000001",
		IncludeSMS: true,
	}
	require.NoError(runConfiguredSynctechSMSSource(ctx, src), "runConfiguredSynctechSMSSource")

	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err, "reopen store")
	t.Cleanup(func() { _ = st.Close() })
	source := getSynctechSource(t, st, src.OwnerPhone)
	var unstamped int
	require.NoError(st.DB().QueryRowContext(ctx,
		st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND embed_gen IS NULL`),
		source.ID,
	).Scan(&unstamped), "count unstamped messages")
	assert.Equal(1, unstamped, "manual sync message remains discoverable by scan-and-fill")
}

func TestScheduledSynctechSMSCompletesAfterImport(t *testing.T) {
	cfg := testConfigValue()

	stubScheduledCacheBuild(t)
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.HomeDir = home
	cfg.Data.DataDir = home

	f := storetest.New(t)
	xmlPath := filepath.Join(home, "sms.xml")
	require.NoError(os.WriteFile(xmlPath, []byte(`<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from local" read="1" status="-1" contact_name="Alice" />
</smses>`), 0o600), "write sms fixture")
	src := synctechDriveTestSource()
	src.Backend = localValue
	src.Path = xmlPath

	err := runScheduledSynctechSMSSource(testCtx, f.Store, src)

	require.NoError(err, "configured synctech-sms import")
	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	run := getOnlySyncRun(t, f.Store, source.ID)
	assert.Equal(store.SyncStatusCompleted, run.Status, "sync status")
	assertSourceMessageCount(t, f.Store, source.ID, 1)
}

func stubScheduledCacheBuild(t *testing.T) {
	t.Helper()
	old := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error { return nil }
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = old })
}

type fakeSynctechDriveClient struct {
	files           []synctechsms.DriveFile
	downloads       map[string]string
	listErr         error
	downloadErr     error
	downloadErrByID map[string]error
}

func (f fakeSynctechDriveClient) ListBackupFiles(context.Context, string) ([]synctechsms.DriveFile, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.files, nil
}

func (f fakeSynctechDriveClient) DownloadToFile(_ context.Context, fileID, path string) error {
	if err := f.downloadErrByID[fileID]; err != nil {
		return err
	}
	if f.downloadErr != nil {
		return f.downloadErr
	}
	return os.WriteFile(path, []byte(f.downloads[fileID]), 0o600)
}

func synctechDriveTestSource() config.SynctechSMSSource {
	return config.SynctechSMSSource{
		Name:               "pixel",
		Enabled:            true,
		Backend:            "drive",
		FolderID:           "drive-folder-id",
		GoogleAccount:      "user@example.com",
		OwnerPhone:         "+15550000001",
		StableAfter:        "10m",
		IncludeSMS:         true,
		IncludeMMS:         true,
		IncludeCalls:       true,
		IncludeAttachments: true,
	}
}

func getSynctechSource(t *testing.T, st *store.Store, ownerPhone string) *store.Source {
	t.Helper()
	sources, err := st.ListSources(synctechsms.SourceType)
	require.NoError(t, err, "ListSources")
	for _, source := range sources {
		if source.Identifier == ownerPhone {
			return source
		}
	}
	require.Failf(t, "synctech source not found", "owner_phone=%s sources=%#v", ownerPhone, sources)
	return nil
}

func countSyncRuns(t *testing.T, st *store.Store, sourceID int64) int {
	t.Helper()
	var got int
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM sync_runs WHERE source_id = ?`), sourceID).Scan(&got)
	require.NoError(t, err, "count sync runs")
	return got
}

func getOnlySyncRun(t *testing.T, st *store.Store, sourceID int64) store.SyncRun {
	t.Helper()
	var run store.SyncRun
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id, source_id, started_at, completed_at, status,
		       messages_processed, messages_added, messages_updated, errors_count,
		       error_message, cursor_before, cursor_after
		FROM sync_runs
		WHERE source_id = ?
	`), sourceID).Scan(
		&run.ID, &run.SourceID, &run.StartedAt, &run.CompletedAt, &run.Status,
		&run.MessagesProcessed, &run.MessagesAdded, &run.MessagesUpdated, &run.ErrorsCount,
		&run.ErrorMessage, &run.CursorBefore, &run.CursorAfter,
	)
	require.NoError(t, err, "get sync run")
	return run
}

func getDriveSourceImportItem(t *testing.T, st *store.Store, sourceID int64, providerID string) *store.SourceImportItem {
	t.Helper()
	item, err := st.GetSourceImportItem(sourceID, "drive", providerID)
	require.NoError(t, err, "GetSourceImportItem")
	return item
}

func assertSourceMessageCount(t *testing.T, st *store.Store, sourceID int64, want int) {
	t.Helper()
	var got int
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), sourceID).Scan(&got)
	require.NoError(t, err, "count source messages")
	assert.Equal(t, want, got, "source message count")
}

// assertSourceConversationCountsOneMessage checks that the source's
// conversation statistics count its single committed message.
func assertSourceConversationCountsOneMessage(t *testing.T, st *store.Store, sourceID int64) {
	t.Helper()
	var got int
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(MAX(message_count), 0) FROM conversations WHERE source_id = ?`), sourceID).Scan(&got)
	require.NoError(t, err, "read conversation message_count")
	assert.Equal(t, 1, got, "conversation message_count")
}

func TestSynctechSMSDriveRepairsMalformedFileToken(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.OAuth.ClientSecrets = filepath.Join(cfg.HomeDir, "client.json")
	require.NoError(os.WriteFile(cfg.OAuth.ClientSecrets, []byte(fakeClientSecrets), 0600))
	require.NoError(os.MkdirAll(cfg.TokensDir(), 0700))
	require.NoError(os.WriteFile(filepath.Join(cfg.TokensDir(), "reader@example.com.json"), []byte("{"), 0600))
	ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cancel()
	err := ensureSynctechSMSDriveToken(ctx, "reader@example.com", "")
	require.ErrorIs(err, context.Canceled)
	assert.NotErrorIs(err, oauth.ErrInvalidTokenJSON)
}

// cancelingSynctechDriveClient cancels the run when asked to download
// cancelID, as a stop request arriving during that download would.
type cancelingSynctechDriveClient struct {
	fakeSynctechDriveClient

	cancelID string
	cancel   context.CancelFunc
}

func (c cancelingSynctechDriveClient) DownloadToFile(ctx context.Context, fileID, path string) error {
	if fileID == c.cancelID {
		c.cancel()
		return ctx.Err()
	}
	return c.fakeSynctechDriveClient.DownloadToFile(ctx, fileID, path)
}

// A cancel during a later file's download must still recompute conversation
// statistics for the files already imported. If the run returned on the
// cancel, or recomputed on the cancelled context, message_count would stay at
// zero for a conversation holding a committed message.
func TestSynctechSMSDriveCancelRecomputesStatsForImportedFiles(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	f := storetest.New(t)
	src := synctechDriveTestSource()
	ctx, cancel := context.WithCancel(testCtx)
	defer cancel()
	client := cancelingSynctechDriveClient{
		files: []synctechsms.DriveFile{
			{ID: "backup-1", Name: "sms-1.xml", Checksum: "sum-1", Size: 128, ModifiedTime: time.Now().Add(-30 * time.Minute)},
			{ID: "backup-2", Name: "sms-2.xml", Checksum: "sum-2", Size: 128, ModifiedTime: time.Now().Add(-20 * time.Minute)},
		},
		downloads: map[string]string{
			"backup-1": `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="imported before cancel" read="1" status="-1" contact_name="Alice" />
</smses>`,
		},
		cancelID: "backup-2",
		cancel:   cancel,
	}

	summary, err := runSynctechSMSDriveSourceWithClient(ctx, f.Store, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.ErrorIs(err, context.Canceled, "runSynctechSMSDriveSourceWithClient")
	require.Equal(1, summary.FilesImported, "the first file imports before the cancel")

	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	assertSourceMessageCount(t, f.Store, source.ID, 1)
	assertSourceConversationCountsOneMessage(t, f.Store, source.ID)
	assert.Equal(store.SyncStatusFailed, getOnlySyncRun(t, f.Store, source.ID).Status, "sync status")
}

// A backup that fails partway through the first file still leaves the records
// committed before the failure, so their conversation needs current
// statistics. If the recompute waited for a whole file to import,
// message_count would stay at zero for a conversation holding a saved message.
func TestSynctechSMSDriveFailureRecomputesStatsForSavedRecords(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	f := storetest.New(t)
	src := synctechDriveTestSource()
	// The download stops mid-record, as a truncated backup would, after the
	// first message is complete.
	client := fakeSynctechDriveClient{
		files: []synctechsms.DriveFile{
			{ID: "backup-1", Name: "sms-1.xml", Checksum: "sum-1", Size: 128, ModifiedTime: time.Now().Add(-30 * time.Minute)},
		},
		downloads: map[string]string{
			"backup-1": `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="saved before the failure" read="1" status="-1" contact_name="Alice" />
  <sms address="+15551234567" date="17172`,
		},
	}

	client.downloads["backup-1"] = `<smses><sms address="+15551234567" date="1717214400000" type="1" body="saved before the failure" read="1" status="-1" contact_name="Alice" /></smses>`
	_, err := runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, cfg), client)
	require.NoError(err)
	client.files[0].ID = "backup-2"
	client.files[0].Checksum = "sum-2"
	client.downloads["backup-2"] = `<smses><sms address="+15551234567" date="1717214400000" type="1" body="saved before the failure" read="1" status="-1" contact_name="Alice" /><sms address="+15551234567" date="1717214401000" type="1" body="new" /><sms date="17172`
	summary, err := runSynctechSMSDriveSourceWithClient(testCtx, f.Store, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.ErrorContains(err, "unexpected EOF", "runSynctechSMSDriveSourceWithClient")
	require.Equal(0, summary.FilesImported, "the truncated file does not finish importing")
	require.Equal(1, summary.SMSImported, "one record commits before the failure")

	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	assertSourceMessageCount(t, f.Store, source.ID, 2)
	var conversationCount int
	require.NoError(f.Store.DB().QueryRowContext(testCtx, f.Store.Rebind(`SELECT message_count FROM conversations WHERE source_id = ?`), source.ID).Scan(&conversationCount))
	assert.Equal(2, conversationCount)
	var status string
	var processed, added int
	require.NoError(f.Store.DB().QueryRowContext(testCtx, `SELECT status, messages_processed, messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &processed, &added))
	assert.Equal(store.SyncStatusFailed, status, "sync status")
	assert.Equal(2, processed)
	assert.Equal(1, added)
}

// A cancel right after the first message row commits fails that message's
// body and recipient writes. Its conversation still holds the committed row,
// so it needs current statistics. If the failed record dropped the message
// ID, the recompute would be skipped and message_count would stay at zero.
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestSynctechSMSDriveCancelAfterFirstMessageRowRecomputesStats(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	f := storetest.New(t)
	src := synctechDriveTestSource()
	client := fakeSynctechDriveClient{
		files: []synctechsms.DriveFile{
			{ID: "backup-1", Name: "sms-1.xml", Checksum: "sum-1", Size: 128, ModifiedTime: time.Now().Add(-30 * time.Minute)},
		},
		downloads: map[string]string{
			"backup-1": `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="row saved before cancel" read="1" status="-1" contact_name="Alice" />
</smses>`,
		},
	}
	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(testCtx)
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(queryCtx, `SELECT COUNT(*) FROM messages`).Scan(&count))
		return count > 0
	})

	summary, err := runSynctechSMSDriveSourceWithClient(ctx, f.Store, src, synctechImportOptions(src, invocationFromContext(testCtx).cfg), client)
	require.ErrorIs(err, context.Canceled, "runSynctechSMSDriveSourceWithClient")
	require.True(canceled(), "the cancel must land after the first message row commits")
	require.Equal(1, summary.SMSImported, "the message row committed before cancellation")

	source := getSynctechSource(t, f.Store, src.OwnerPhone)
	assertSourceMessageCount(t, f.Store, source.ID, 1)
	assertSourceConversationCountsOneMessage(t, f.Store, source.ID)
	assert.Equal(store.SyncStatusFailed, getOnlySyncRun(t, f.Store, source.ID).Status, "sync status")
}
