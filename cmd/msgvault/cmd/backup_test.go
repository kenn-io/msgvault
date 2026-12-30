package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/backupapp"
	"go.kenn.io/msgvault/internal/backupcmd"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestBackupRestorePackedTargetSelection(t *testing.T) {
	assert := assert.New(t)
	assert.NotNil(backupcmd.PackedContentTarget(false), "packed restore is the default")
	assert.Equal(packstore.DefaultLimits(), backupcmd.PackedContentTarget(false).Limits())
	looseTarget := backupcmd.PackedContentTarget(true)
	require.NotNil(t, looseTarget, "explicit loose restore uses the catalog-aware fallback path")
	looseLimits := looseTarget.Limits()
	assert.Equal(int64(1), looseLimits.PackBytes, "explicit loose restore rejects every pack container")
	flag := backupRestoreCmd.Flags().Lookup("loose-attachments")
	require.NotNil(t, flag)
	assert.Equal("false", flag.DefValue)
	integrityFlag := backupRestoreCmd.Flags().Lookup("integrity-check")
	require.NotNil(t, integrityFlag)
	assert.Equal("false", integrityFlag.DefValue)
}

func TestRefuseRestoreIntoLiveDaemonHomeBlocksConfiguredExternalDatabase(t *testing.T) {
	dataDir := t.TempDir()
	target := t.TempDir()
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	cfg := &config.Config{Data: config.DataConfig{
		DataDir: dataDir, DatabaseURL: "file:" + filepath.Join(target, "msgvault.db"),
	}}
	require.ErrorContains(t, refuseRestoreIntoLiveDaemonHome(target, cfg), "running daemon")
}

func TestRunBackupRestorePackedDefaultAndExplicitLooseCleanup(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("gmail", "restore-cli@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "restore-cli-thread", "Restore CLI")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: source.ID,
		SourceMessageID: "restore-cli-message", MessageType: "email",
	})
	require.NoError(err)
	content := []byte("CLI restore must preserve packed bytes and clear loose-mode authority")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	attachmentsDir := filepath.Join(dataDir, "attachments")
	loosePath := filepath.Join(attachmentsDir, hash[:2], hash)
	require.NoError(os.MkdirAll(filepath.Dir(loosePath), 0o700))
	require.NoError(os.WriteFile(loosePath, content, 0o600))
	require.NoError(st.UpsertAttachment(t.Context(), messageID, "restore-cli.bin", "application/octet-stream",
		hash[:2]+"/"+hash, hash, len(content)))
	layout, err := packstore.NewLayout(attachmentsDir, packstore.LayoutOptions{
		Staging: packstore.StagingSameDirectory,
	})
	require.NoError(err)
	maintainer, err := packstore.NewMaintainer(packcatalog.New(st), layout, packstore.MaintainerOptions{})
	require.NoError(err)
	t.Cleanup(func() { _ = maintainer.Close() })
	packed, err := maintainer.Pack(ctx, packstore.PackOptions{})
	require.NoError(err)
	require.Equal(1, packed.BlobsPacked)

	repoPath := filepath.Join(t.TempDir(), "repo")
	repo, err := backup.Init(repoPath)
	require.NoError(err)
	_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachmentsDir, DataDir: dataDir,
		ContentSource: backupapp.NewContentSource(attachmentstore.Wrap(maintainer.Store()), attachmentsDir),
	})
	require.NoError(err)

	savedCfg := cfg
	savedRepo := backupRestoreRepo
	savedTarget := backupRestoreTarget
	savedOverwrite := backupRestoreOverwrite
	savedForceUnlock := backupRestoreForceUnlock
	savedJobs := backupRestoreJobs
	savedLoose := backupRestoreLooseAttachments
	savedIntegrityCheck := backupRestoreIntegrityCheck
	t.Cleanup(func() {
		cfg = savedCfg
		backupRestoreRepo = savedRepo
		backupRestoreTarget = savedTarget
		backupRestoreOverwrite = savedOverwrite
		backupRestoreForceUnlock = savedForceUnlock
		backupRestoreJobs = savedJobs
		backupRestoreLooseAttachments = savedLoose
		backupRestoreIntegrityCheck = savedIntegrityCheck
	})
	cfg = &config.Config{Data: config.DataConfig{DataDir: filepath.Join(t.TempDir(), "live")}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	backupRestoreRepo = repoPath
	backupRestoreOverwrite = false
	backupRestoreForceUnlock = false
	backupRestoreJobs = 1

	backupRestoreTarget = filepath.Join(t.TempDir(), "packed-target")
	backupRestoreLooseAttachments = false
	backupRestoreIntegrityCheck = false
	var packedOutput bytes.Buffer
	packedCmd := &cobra.Command{Use: "restore"}
	packedCmd.SetContext(testCtx)
	packedCmd.SetOut(&packedOutput)
	require.NoError(runBackupRestore(packedCmd, nil))
	assert.Contains(packedOutput.String(), "1 packed in 1 pack(s), 0 loose")
	assert.Contains(packedOutput.String(), "page and blob hashes verified; manifest stats match")
	assert.NotContains(packedOutput.String(), "SQLite integrity_check")
	assertRestoredCLIBlob(t, backupRestoreTarget, hash, content, true)

	backupRestoreTarget = filepath.Join(t.TempDir(), "loose-target")
	require.NoError(os.MkdirAll(backupRestoreTarget, 0o700))
	staleVectorPath := filepath.Join(backupRestoreTarget, "vectors.db")
	require.NoError(os.WriteFile(staleVectorPath, []byte("stale derived vectors"), 0o600))
	backupRestoreOverwrite = true
	backupRestoreLooseAttachments = true
	backupRestoreIntegrityCheck = true
	var looseOutput bytes.Buffer
	looseCmd := &cobra.Command{Use: "restore"}
	looseCmd.SetContext(testCtx)
	looseCmd.SetOut(&looseOutput)
	require.NoError(runBackupRestore(looseCmd, nil))
	assert.Contains(looseOutput.String(), "Pack metadata cleared")
	assert.Contains(looseOutput.String(), "SQLite integrity_check ok")
	assertRestoredCLIBlob(t, backupRestoreTarget, hash, content, false)
	assert.NoFileExists(staleVectorPath, "overwrite restore removes the excluded derived vector backend")
}

func TestRunBackupRestoreRejectsLiveDestinationFromDifferentHome(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	homeA := t.TempDir()
	homeB := t.TempDir()

	seedMessage := func(st *store.Store, subject string) {
		source, err := st.GetOrCreateSource("gmail", "restore-guard@example.test")
		require.NoError(err)
		conversationID, err := st.EnsureConversation(ctx, source.ID, subject+" thread", subject)
		require.NoError(err)
		messageID, err := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: subject,
			MessageType:     "email",
			Subject:         sql.NullString{String: subject, Valid: true},
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(messageID,
			sql.NullString{String: "Notebook", Valid: true}, sql.NullString{}))
	}

	dbA := filepath.Join(homeA, "msgvault.db")
	storeA := testutil.NewSQLiteTestStoreAt(t, dbA)
	seedMessage(storeA, "Daylily 0")
	require.NoError(storeA.Close(), "close source archive")
	attachmentsA := filepath.Join(homeA, "attachments")
	require.NoError(os.MkdirAll(attachmentsA, 0o700))

	repoPath := filepath.Join(t.TempDir(), "repo")
	repo, err := backup.Init(repoPath)
	require.NoError(err)
	_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbA, ContentDir: attachmentsA, DataDir: homeA,
	})
	require.NoError(err, "create source snapshot")

	dbB := filepath.Join(homeB, "msgvault.db")
	storeB := testutil.NewSQLiteTestStoreAt(t, dbB)
	seedMessage(storeB, "Magnolia 0")
	require.NoError(storeB.Close(), "close destination archive")
	liveB, err := os.ReadFile(dbB)
	require.NoError(err, "read destination archive")

	owner, err := cliarchive.TryAcquireDaemonOwnerLock(homeB)
	require.NoError(err, "claim destination daemon ownership")
	t.Cleanup(func() {
		if owner != nil {
			require.NoError(owner.Close(), "release destination daemon ownership")
		}
	})

	cfg := &config.Config{HomeDir: homeA, Data: config.DataConfig{DataDir: homeA}}
	savedRepo := backupRestoreRepo
	savedTarget := backupRestoreTarget
	savedOverwrite := backupRestoreOverwrite
	savedForceUnlock := backupRestoreForceUnlock
	savedJobs := backupRestoreJobs
	savedLoose := backupRestoreLooseAttachments
	savedIntegrityCheck := backupRestoreIntegrityCheck
	t.Cleanup(func() {
		backupRestoreRepo = savedRepo
		backupRestoreTarget = savedTarget
		backupRestoreOverwrite = savedOverwrite
		backupRestoreForceUnlock = savedForceUnlock
		backupRestoreJobs = savedJobs
		backupRestoreLooseAttachments = savedLoose
		backupRestoreIntegrityCheck = savedIntegrityCheck
	})
	backupRestoreRepo = repoPath
	backupRestoreTarget = homeB
	backupRestoreOverwrite = true
	backupRestoreForceUnlock = false
	backupRestoreJobs = 1
	backupRestoreLooseAttachments = false
	backupRestoreIntegrityCheck = false
	cmd := &cobra.Command{Use: "restore"}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	cmd.SetOut(io.Discard)

	err = runBackupRestore(cmd, nil)
	require.ErrorContains(err, "live archive home of a running daemon",
		"a restore from home A must refuse a live destination home B")
	got, err := os.ReadFile(dbB)
	require.NoError(err, "read destination after refused restore")
	require.Equal(liveB, got, "refused restore must preserve destination database")

	require.NoError(owner.Close(), "stop destination daemon")
	owner = nil
	require.NoError(runBackupRestore(cmd, nil), "retry after stopping destination daemon")
	restored, err := sql.Open("sqlite3", "file:"+dbB+"?mode=ro")
	require.NoError(err, "open restored destination archive")
	t.Cleanup(func() { require.NoError(restored.Close()) })
	var count int
	var subject string
	require.NoError(restored.QueryRowContext(ctx, "SELECT COUNT(*), MIN(subject) FROM messages").Scan(&count, &subject))
	require.Equal(1, count)
	require.Equal("Daylily 0", subject, "retry must publish the source archive into destination home")
}

func TestRunBackupRestoreIntoNonexistentConfiguredDataDir(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourceDir := t.TempDir()
	dbPath := filepath.Join(sourceDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	require.NoError(st.Close(), "close source store")
	attachmentsDir := filepath.Join(sourceDir, "attachments")
	require.NoError(os.MkdirAll(attachmentsDir, 0o700), "create source attachments")

	repoPath := filepath.Join(t.TempDir(), "repo")
	repo, err := backup.Init(repoPath)
	require.NoError(err, "initialize backup repository")
	_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachmentsDir, DataDir: sourceDir,
	})
	require.NoError(err, "create source snapshot")

	savedCfg := cfg
	savedRepo := backupRestoreRepo
	savedTarget := backupRestoreTarget
	savedOverwrite := backupRestoreOverwrite
	savedForceUnlock := backupRestoreForceUnlock
	savedJobs := backupRestoreJobs
	savedLoose := backupRestoreLooseAttachments
	savedIntegrityCheck := backupRestoreIntegrityCheck
	t.Cleanup(func() {
		cfg = savedCfg
		backupRestoreRepo = savedRepo
		backupRestoreTarget = savedTarget
		backupRestoreOverwrite = savedOverwrite
		backupRestoreForceUnlock = savedForceUnlock
		backupRestoreJobs = savedJobs
		backupRestoreLooseAttachments = savedLoose
		backupRestoreIntegrityCheck = savedIntegrityCheck
	})
	target := filepath.Join(t.TempDir(), "fresh-archive")
	cfg = &config.Config{Data: config.DataConfig{DataDir: target}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	backupRestoreRepo = repoPath
	backupRestoreTarget = target
	backupRestoreOverwrite = false
	backupRestoreForceUnlock = false
	backupRestoreJobs = 1
	backupRestoreLooseAttachments = false
	backupRestoreIntegrityCheck = false
	assert.NoDirExists(target, "restore target starts absent")

	cmd := &cobra.Command{Use: "restore"}
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)
	require.NoError(runBackupRestore(cmd, nil), "restore into fresh configured archive home")
	assert.FileExists(filepath.Join(target, "msgvault.db"), "restored database")
	assert.FileExists(cliarchive.DaemonOwnerLockPath(target), "restore exclusion lock artifact is preserved")
	held, probeErr := cliarchive.DaemonOwnerLockHeld(target)
	require.NoError(probeErr, "probe released restore exclusion")
	assert.False(held, "restore releases daemon exclusion after all cleanup")
}

func TestRunBackupRestoreRejectsDaemonClaimAfterPreflight(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourceDir := t.TempDir()
	dbPath := filepath.Join(sourceDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	require.NoError(st.Close(), "close source store")
	attachmentsDir := filepath.Join(sourceDir, "attachments")
	require.NoError(os.MkdirAll(attachmentsDir, 0o700), "create source attachments")

	repoPath := filepath.Join(t.TempDir(), "repo")
	repo, err := backup.Init(repoPath)
	require.NoError(err, "initialize backup repository")
	_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachmentsDir, DataDir: sourceDir,
	})
	require.NoError(err, "create source snapshot")

	savedCfg := cfg
	savedRepo := backupRestoreRepo
	savedTarget := backupRestoreTarget
	savedOverwrite := backupRestoreOverwrite
	savedForceUnlock := backupRestoreForceUnlock
	savedJobs := backupRestoreJobs
	savedLoose := backupRestoreLooseAttachments
	savedIntegrityCheck := backupRestoreIntegrityCheck
	savedAfterPreflight := backupRestoreAfterDaemonPreflight
	t.Cleanup(func() {
		cfg = savedCfg
		backupRestoreRepo = savedRepo
		backupRestoreTarget = savedTarget
		backupRestoreOverwrite = savedOverwrite
		backupRestoreForceUnlock = savedForceUnlock
		backupRestoreJobs = savedJobs
		backupRestoreLooseAttachments = savedLoose
		backupRestoreIntegrityCheck = savedIntegrityCheck
		backupRestoreAfterDaemonPreflight = savedAfterPreflight
	})
	target := t.TempDir()
	liveDatabase := []byte("live database must remain untouched")
	require.NoError(os.WriteFile(filepath.Join(target, "msgvault.db"), liveDatabase, 0o600),
		"seed live target database")
	configuredDir := t.TempDir()
	cfg = &config.Config{Data: config.DataConfig{
		DataDir: configuredDir, DatabaseURL: "file:" + filepath.Join(target, "msgvault.db"),
	}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	backupRestoreRepo = repoPath
	backupRestoreTarget = target
	backupRestoreOverwrite = true
	backupRestoreForceUnlock = false
	backupRestoreJobs = 1
	backupRestoreLooseAttachments = false
	backupRestoreIntegrityCheck = false
	var owner *cliarchive.DaemonOwnerLock
	backupRestoreAfterDaemonPreflight = func() {
		owner, err = cliarchive.TryAcquireDaemonOwnerLock(target)
		require.NoError(err, "claim daemon ownership after restore preflight")
	}
	t.Cleanup(func() {
		if owner != nil {
			require.NoError(owner.Close(), "release raced daemon ownership")
		}
	})

	cmd := &cobra.Command{Use: "restore"}
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)
	err = runBackupRestore(cmd, nil)
	require.ErrorContains(err, "daemon is already running",
		"restore must reject ownership acquired after its early probe")
	got, readErr := os.ReadFile(filepath.Join(target, "msgvault.db"))
	require.NoError(readErr, "read target database after rejected restore")
	assert.Equal(liveDatabase, got, "rejected restore preserves the live target database")
	for _, dir := range []string{configuredDir, target} {
		writer, err := cliarchive.TryAcquireWriteOwnerLock(dir)
		require.NoError(err, "failed restore releases writer ownership in %s", dir)
		require.NoError(writer.Close())
	}
	held, err := cliarchive.DaemonOwnerLockHeld(configuredDir)
	require.NoError(err)
	assert.False(held, "failed restore releases configured daemon ownership")
	require.NoError(owner.Close(), "release raced daemon ownership")
	owner = nil
	backupRestoreAfterDaemonPreflight = nil
	require.NoError(runBackupRestore(cmd, nil), "retry after daemon releases ownership")
	got, err = os.ReadFile(filepath.Join(target, "msgvault.db"))
	require.NoError(err)
	assert.NotEqual(liveDatabase, got, "successful retry replaces target database")
	for _, dir := range []string{configuredDir, target} {
		held, err := cliarchive.DaemonOwnerLockHeld(dir)
		require.NoError(err)
		assert.False(held, "successful restore releases daemon ownership in %s", dir)
		writer, err := cliarchive.TryAcquireWriteOwnerLock(dir)
		require.NoError(err, "successful restore releases writer ownership in %s", dir)
		require.NoError(writer.Close())
	}
}

func assertRestoredCLIBlob(t *testing.T, target, hash string, want []byte, packed bool) {
	t.Helper()
	require := require.New(t)
	assert := assert.New(t)
	restored, err := store.OpenForTest(t.Context(), filepath.Join(target, "msgvault.db"))
	require.NoError(err)
	defer func() { require.NoError(restored.Close()) }()
	records, err := restored.ListPackRecordsContext(t.Context())
	require.NoError(err)
	indexed, err := restored.ListIndexedBlobHashes()
	require.NoError(err)
	if packed {
		assert.NotEmpty(records)
		assert.Contains(indexed, hash)
		assert.NoFileExists(filepath.Join(target, "attachments", hash[:2], hash))
	} else {
		assert.Empty(records, "explicit loose restore must clear stale source-vault pack records")
		assert.Empty(indexed, "explicit loose restore must clear stale source-vault mappings")
		assert.FileExists(filepath.Join(target, "attachments", hash[:2], hash))
	}
	blobs, err := attachmentstore.New(packcatalog.New(restored), filepath.Join(target, "attachments"))
	require.NoError(err)
	reader, size, err := blobs.Open(t.Context(), hash)
	require.NoError(err)
	got, err := io.ReadAll(reader)
	require.NoError(err)
	require.NoError(reader.Close())
	require.NoError(blobs.Close())
	assert.Equal(int64(len(want)), size)
	assert.Equal(want, got)
}

func TestResolveBackupRepoPrecedence(t *testing.T) {
	cfg := testConfigValue()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()

	tests := []struct {
		name        string
		flagValue   string
		configRepo  string
		wantRepo    string
		wantErr     bool
		wantErrText string
	}{
		{
			name:       "flag wins over config",
			flagValue:  "/flag/repo",
			configRepo: "/config/repo",
			wantRepo:   "/flag/repo",
		},
		{
			name:       "config used when flag empty",
			flagValue:  "",
			configRepo: "/config/repo",
			wantRepo:   "/config/repo",
		},
		{
			name:        "error when neither is set",
			flagValue:   "",
			configRepo:  "",
			wantErr:     true,
			wantErrText: "backup: no repository configured; pass --repo or set [backup] repo in config.toml",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cfg = &config.Config{Backup: config.BackupConfig{Repo: tt.configRepo}}

			repo, err := resolveBackupRepo(tt.flagValue, cfg)

			if tt.wantErr {
				require.Error(err)
				assert.EqualError(err, tt.wantErrText)
				return
			}
			require.NoError(err)
			assert.Equal(tt.wantRepo, repo)
		})
	}
}

// TestRefuseRestoreIntoLiveDaemonHomeBlocksIncompatibleDaemon pins the guard
// against a daemon whose API version does not match this client's: such a
// daemon (left running across a CLI upgrade or downgrade) is invisible to
// the compatible-runtime lookup, yet it still owns the archive's SQLite
// database, so restoring into its home must be refused all the same.
func TestRefuseRestoreIntoLiveDaemonHomeBlocksIncompatibleDaemon(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	dataDir := t.TempDir()
	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "v-test",
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: "v-test",
		Metadata: map[string]string{
			runtimeHost:       host,
			runtimePort:       portText,
			runtimeAPIVersion: strconv.Itoa(daemonAPIVersion + 1),
			runtimeCreateTime: matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write runtime record")

	require.Nil(findDaemonRuntime(t.Context(), dataDir),
		"precondition: the daemon must read as incompatible to this client")
	require.NotNil(findAnyDaemonRuntime(dataDir),
		"the incompatible daemon still responds and must be discoverable")

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = &config.Config{Data: config.DataConfig{DataDir: dataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	err = refuseRestoreIntoLiveDaemonHome(dataDir, cfg)
	require.ErrorContains(err, "running daemon",
		"restore into the live archive home must be refused even when the daemon is incompatible")
	require.NoError(refuseRestoreIntoLiveDaemonHome(t.TempDir(), cfg),
		"a target outside the archive home stays allowed")

	// The guard compares filesystem identity, not path strings, so an
	// aliased spelling of the same home (a symlink here; a case-variant
	// path on case-insensitive filesystems) is refused too.
	alias := filepath.Join(t.TempDir(), "home-alias")
	if err := os.Symlink(dataDir, alias); err != nil {
		t.Skip("symlinks not supported on this platform")
	}
	require.ErrorContains(refuseRestoreIntoLiveDaemonHome(alias, cfg), "running daemon",
		"an aliased path to the archive home must be refused")
}

func TestRefuseRestoreIntoLiveDaemonHomeBlocksUnverifiableDaemonOwner(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	dataDir := t.TempDir()
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err, "acquire daemon ownership")
	t.Cleanup(func() { require.NoError(owner.Close(), "release daemon ownership") })
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: daemonService,
		Metadata: map[string]string{
			runtimeCreateTime: "10000",
		},
	})
	require.NoError(err, "write mismatched runtime record")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: dataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	err = refuseRestoreIntoLiveDaemonHome(dataDir, cfg)
	require.ErrorContains(err, "running daemon",
		"held daemon ownership must block restore even when endpoint identity is unverifiable")
}

func TestRefuseRestoreIntoLiveDaemonHomeFailsClosedWhenLockCannotBeProbed(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	dataDir := t.TempDir()
	require.NoError(os.Mkdir(cliarchive.DaemonOwnerLockPath(dataDir), 0o700),
		"make daemon lock path unopenable as a file")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: dataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	err := refuseRestoreIntoLiveDaemonHome(dataDir, cfg)
	require.ErrorContains(err, "inspect daemon ownership",
		"restore must fail closed when daemon ownership cannot be determined")
}

func TestResolveBackupRepoNilConfig(t *testing.T) {
	cfg := testConfigValue()

	savedCfg := cfg
	defer func() { cfg = savedCfg }()
	cfg = nil

	repo, err := resolveBackupRepo("/flag/repo", cfg)

	require.NoError(t, err)
	assert.Equal(t, "/flag/repo", repo)
}

func TestBackupVerifyReportsBeforeFirstProgressEvent(t *testing.T) {
	repoPath := filepath.Join(t.TempDir(), "repo")
	_, err := backup.Init(repoPath)
	require.NoError(t, err)
	previousRepo := backupVerifyRepo
	backupVerifyRepo = repoPath
	t.Cleanup(func() { backupVerifyRepo = previousRepo })
	var out bytes.Buffer
	cmd := commandWithInvocation(t, &cobra.Command{}, lifecycleTestConfig(t.TempDir()), invocationOptions{})
	cmd.SetOut(&out)
	err = runBackupVerify(cmd, nil)
	require.Error(t, err, "the synthetic repository has no snapshots")
	require.Contains(t, out.String(), "verify: in progress")
	require.NotContains(t, out.String(), "%")
}

func TestBackupRestoreRebuildsAnalyticsForReplacement(t *testing.T) {
	seed := func(t *testing.T, st *store.Store, subject string) []int64 {
		t.Helper()
		source, err := st.GetOrCreateSource("gmail", "reader@example.test")
		require.NoError(t, err)
		conv, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
		require.NoError(t, err)
		var ids []int64
		for i := range 2 {
			id := storetest.NewMessage(source.ID, conv).WithSubject(subject+" "+strconv.Itoa(i)).
				WithSentAt(time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC)).Create(t, st)
			ids = append(ids, id)
		}
		return ids
	}

	source := lifecycleTestConfig(t.TempDir())
	sourceStore := testutil.NewSQLiteTestStoreAt(t, source.DatabaseDSN())
	ids := seed(t, sourceStore, "Daylily")
	require.NoError(t, sourceStore.Close())
	require.NoError(t, os.Mkdir(source.AttachmentsDir(), 0700))
	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, err)
	_, err = backup.Create(t.Context(), repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: source.DatabaseDSN(), ContentDir: source.AttachmentsDir(), DataDir: source.Data.DataDir,
	})
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		overwrite bool
	}{
		{"overwrite", true},
		{"separate empty database directory", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg := lifecycleTestConfig(t.TempDir())
			// The archive to replace has the same message IDs with other subjects.
			old := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			require.Equal(t, ids, seed(t, old, "Marigold"))
			require.NoError(t, old.Close())
			cachetest.WriteSyncState(t, cfg.AnalyticsDir(), ids[1])
			cachetest.CreateFakeParquet(t, cfg.AnalyticsDir())
			require.Equal(t, cachepub.CacheReady, cachetest.MustInspectCacheReadiness(t, cfg.AnalyticsDir()))
			target := cfg.Data.DataDir
			if !tc.overwrite {
				target = t.TempDir()
				cfg.Data.DatabaseURL = filepath.Join(target, "msgvault.db")
			}
			coordinator, coordinatedTarget, err := backupcmd.NewRestoreTargetCoordinator(target, tc.overwrite, cfg)
			require.NoError(t, err)
			_, err = backup.Restore(ctx, repo, backupapp.New("test"), backup.RestoreOptions{
				TargetDir: target, Overwrite: tc.overwrite || coordinatedTarget, TargetCoordinator: coordinator,
			})
			require.NoError(t, err)
			require.Equal(t, cachepub.CacheInterrupted, cachetest.MustInspectCacheReadiness(t, cfg.AnalyticsDir()))

			st, err := store.OpenForTest(ctx, cfg.DatabaseDSN())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, st.Close()) })
			checkSearch := func(engine query.Engine) {
				t.Helper()
				defer func() { require.NoError(t, engine.Close()) }()
				for term, want := range map[string][]int64{"Daylily": ids, "Marigold": {}} {
					result, err := engine.SearchFastWithStats(ctx, search.ParseOR(term), term,
						query.MessageFilter{}, query.ViewNoStats, 10, 0)
					require.NoError(t, err)
					assert.Equal(t, want, cachetest.SummaryIDs(result.Messages), term)
				}
			}
			live, mode, _, _, err := analyticsStartup(ctx).Prepare(ctx, cfg, st, daemonanalytics.IntentNone)
			require.NoError(t, err)
			assert.Equal(t, api.AnalyticsModeSQLFallback, mode)
			checkSearch(live)
			var rebuilds []bool
			stubBuildCacheSubprocess(t, func(_ context.Context, full bool) error {
				rebuilds = append(rebuilds, full)
				return errors.New("synthetic build failure")
			})
			fallback, mode, _, err := analyticsStartup(ctx).Open(ctx, cfg, st, daemonanalytics.IntentNone)
			require.NoError(t, err)
			assert.Equal(t, api.AnalyticsModeSQLFallback, mode, "the replaced archive's cache must not be served")
			assert.Equal(t, []bool{true}, rebuilds, "startup must request a full rebuild")
			checkSearch(fallback)
		})
	}

	t.Run("cancel before publication", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		target := t.TempDir()
		cfg := lifecycleTestConfig(target)
		cachetest.WriteSyncState(t, cfg.AnalyticsDir(), 2)
		coordinator, _, err := backupcmd.NewRestoreTargetCoordinator(target, true, cfg)
		require.NoError(t, err)
		_, err = backup.Restore(ctx, repo, backupapp.New("test"), backup.RestoreOptions{
			TargetDir: target, Overwrite: true, TargetCoordinator: coordinator,
			Progress: func(event backup.ProgressEvent) {
				if event.Stage == backup.ProgressStageRestoreDB {
					assert.NoFileExists(t, cachepub.CacheStatePath(cfg.AnalyticsDir()))
					cancel()
				}
			},
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.True(t, clitest.BuilderLockFree(t, cfg.AnalyticsDir()))
	})
}
