package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/backupapp"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBackupRestorePackedTargetSelection(t *testing.T) {
	assert := assert.New(t)
	assert.NotNil(backupRestorePackedContentTarget(false), "packed restore is the default")
	assert.Equal(packstore.DefaultLimits(), backupRestorePackedContentTarget(false).Limits())
	looseTarget := backupRestorePackedContentTarget(true)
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

func TestBackupRestoreTargetCoordinatorMatchesConfiguredDatabasePath(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	lockDir := t.TempDir()
	target := t.TempDir()

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{
		DataDir:     lockDir,
		DatabaseURL: "file:" + filepath.Join(target, "msgvault.db"),
	}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(err, "select restore coordination by configured database path")
	require.True(coordinated, "restoring the configured database requires ownership coordination")
	require.NotNil(coordinator, "configured database target receives a coordinator")

	root, err := os.OpenRoot(target)
	require.NoError(err, "pin restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close restore target root") })
	lease, err := coordinator.AcquireRestoreTarget(testCtx, root)
	require.NoError(err, "acquire configured database restore coordination")
	t.Cleanup(func() { require.NoError(lease.Release(), "release restore coordination") })

	for _, dir := range []string{lockDir, target} {
		held, err := daemonOwnerLockHeld(dir)
		require.NoError(err, "probe daemon ownership")
		assert.True(held, "daemon ownership must be held in %s", dir)
		writer, writeErr := tryAcquireWriteOwnerLock(dir)
		if writer != nil {
			require.NoError(writer.Close(), "release unexpected writer")
		}
		var heldErr writeOwnerLockHeldError
		require.ErrorAs(writeErr, &heldErr, "writer must be excluded in %s", dir)
	}
	require.NoError(lease.Release(), "release restore coordination")
	for _, dir := range []string{lockDir, target} {
		held, err := daemonOwnerLockHeld(dir)
		require.NoError(err)
		assert.False(held, "daemon ownership must be released in %s", dir)
		writer, err := tryAcquireWriteOwnerLock(dir)
		require.NoError(err, "writer ownership must be released in %s", dir)
		require.NoError(writer.Close())
	}
}

func TestBackupRestoreTargetCoordinatorRejectsPrimaryDatabaseAsVectorBackend(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	target := t.TempDir()

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: target}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	_ = testCtx
	cfg.Vector.DBPath = filepath.Join(target, "msgvault.db")

	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.ErrorContains(err, "vector database path resolves to the restored archive database")
	require.Nil(coordinator)
	require.False(coordinated)
}

func TestBackupRestoreTargetCoordinatorDefersMissingCaseVariantMatch(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	parent := t.TempDir()
	probe := filepath.Join(parent, "CaseProbe")
	require.NoError(os.Mkdir(probe, 0o700), "create filesystem case-sensitivity probe")
	probeInfo, err := os.Stat(probe)
	require.NoError(err, "stat filesystem case-sensitivity probe")
	foldedProbeInfo, err := os.Stat(filepath.Join(parent, "caseprobe"))
	if err != nil || !os.SameFile(probeInfo, foldedProbeInfo) {
		t.Skip("filesystem is case-sensitive")
	}

	configuredDataDir := filepath.Join(parent, "FreshArchive")
	target := filepath.Join(parent, "fresharchive")
	require.NoDirExists(configuredDataDir, "configured archive starts absent")
	require.NoDirExists(target, "restore target starts absent")
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: configuredDataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, false, cfg)
	require.NoError(err, "select conditional restore coordination")
	require.True(coordinated,
		"missing case variants require comparison after Kit pins the target")
	require.NotNil(coordinator, "case-variant target receives a conditional coordinator")
	require.NoDirExists(target, "coordinator selection remains non-mutating")

	require.NoError(os.Mkdir(target, 0o700), "create restore target through folded spelling")
	root, err := os.OpenRoot(target)
	require.NoError(err, "pin folded restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close folded restore target root") })
	lease, err := coordinator.AcquireRestoreTarget(testCtx, root)
	require.NoError(err, "acquire folded restore target coordination")
	t.Cleanup(func() { require.NoError(lease.Release(), "release folded restore coordination") })

	writer, writeErr := tryAcquireWriteOwnerLock(configuredDataDir)
	if writer != nil {
		require.NoError(writer.Close(), "release unexpected case-variant writer")
	}
	assert.Nil(t, writer, "case-variant writer must remain excluded")
	var heldErr writeOwnerLockHeldError
	require.ErrorAs(writeErr, &heldErr, "case-variant data-directory write lock is held")
}

func TestRestoreUnrelatedTargetLockArtifacts(t *testing.T) {
	for _, name := range []string{daemonOwnerLockFile, writeOwnerLockFile} {
		for _, kind := range []string{"nonempty", "symlink", "directory", "empty"} {
			t.Run(name+"/"+kind, func(t *testing.T) {
				target := t.TempDir()
				path := filepath.Join(target, name)
				switch kind {
				case "nonempty":
					require.NoError(t, os.WriteFile(path, []byte("user data"), 0o600))
				case "symlink":
					require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "missing"), path))
				case "directory":
					require.NoError(t, os.Mkdir(path, 0o700))
				case "empty":
					require.NoError(t, os.WriteFile(path, nil, 0o600))
				}
				cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
				coordinator, _, err := backupRestoreTargetCoordinator(target, false, cfg)
				require.NoError(t, err)
				root, err := os.OpenRoot(target)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, root.Close()) })
				lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
				if kind == "empty" {
					require.NoError(t, err)
					require.NoError(t, lease.Release())
					return
				}
				require.ErrorContains(t, err, "not empty")
				require.Nil(t, lease)
				entries, err := os.ReadDir(target)
				require.NoError(t, err)
				require.Len(t, entries, 1, "rejection must precede lock creation")
				if kind == "nonempty" {
					content, err := os.ReadFile(path)
					require.NoError(t, err)
					assert.Equal(t, "user data", string(content))
				}
			})
		}
	}
}

func TestRefuseRestoreIntoLiveDaemonHomeBlocksConfiguredExternalDatabase(t *testing.T) {
	dataDir := t.TempDir()
	target := t.TempDir()
	owner, err := tryAcquireDaemonOwnerLock(dataDir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	cfg := &config.Config{Data: config.DataConfig{
		DataDir: dataDir, DatabaseURL: "file:" + filepath.Join(target, "msgvault.db"),
	}}
	require.ErrorContains(t, refuseRestoreIntoLiveDaemonHome(target, cfg), "running daemon")
}

func TestRestoreUnrelatedCaseSensitiveSibling(t *testing.T) {
	require := require.New(t)
	parent := t.TempDir()
	configured := filepath.Join(parent, "Home")
	target := filepath.Join(parent, "home")
	require.NoError(os.Mkdir(configured, 0o700))
	if _, err := os.Stat(target); err == nil {
		t.Skip("filesystem is case-insensitive")
	} else {
		require.ErrorIs(err, os.ErrNotExist)
	}

	source := t.TempDir()
	dbPath := filepath.Join(source, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	require.NoError(st.Close())
	attachments := filepath.Join(source, "attachments")
	require.NoError(os.Mkdir(attachments, 0o700))
	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(err)
	_, err = backup.Create(t.Context(), repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachments, DataDir: source,
	})
	require.NoError(err)

	cfg := &config.Config{Data: config.DataConfig{DataDir: configured}}
	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, false, cfg)
	require.NoError(err)
	require.True(coordinated)
	require.NotNil(coordinator)
	require.NoError(os.Mkdir(target, 0o700))
	content := filepath.Join(target, "existing")
	require.NoError(os.WriteFile(content, []byte("keep"), 0o600))
	root, err := os.OpenRoot(target)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(root.Close()) })
	_, err = coordinator.AcquireRestoreTarget(t.Context(), root)
	require.ErrorContains(err, "not empty")
	require.NoFileExists(daemonOwnerLockPath(target))
	require.NoFileExists(writeOwnerLockPath(target))
	require.NoError(os.Remove(content))

	// A failed attempt may leave lock files; the next attempt must accept them.
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(err)
	require.NoError(lease.Release())
	checked := false
	_, err = backup.Restore(t.Context(), repo, backupapp.New("test"), backup.RestoreOptions{
		TargetDir: target, Overwrite: true, TargetCoordinator: coordinator,
		Progress: func(event backup.ProgressEvent) {
			if checked || event.Stage != backup.ProgressStageAttachments {
				return
			}
			checked = true
			owner, ownerErr := tryAcquireDaemonOwnerLock(target)
			if owner != nil {
				require.NoError(owner.Close())
			}
			var held daemonOwnerLockHeldError
			require.ErrorAs(ownerErr, &held)
			writer, writerErr := tryAcquireWriteOwnerLock(target)
			if writer != nil {
				require.NoError(writer.Close())
			}
			var writeHeld writeOwnerLockHeldError
			require.ErrorAs(writerErr, &writeHeld)
		},
	})
	require.NoError(err)
	require.True(checked)
	require.FileExists(filepath.Join(target, "msgvault.db"))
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
	maintainer, err := packstore.NewMaintainer(store.NewPackCatalog(st), layout, packstore.MaintainerOptions{})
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

	owner, err := tryAcquireDaemonOwnerLock(homeB)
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
	assert.FileExists(daemonOwnerLockPath(target), "restore exclusion lock artifact is preserved")
	held, probeErr := daemonOwnerLockHeld(target)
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
	var owner *daemonOwnerLock
	backupRestoreAfterDaemonPreflight = func() {
		owner, err = tryAcquireDaemonOwnerLock(target)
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
		writer, err := tryAcquireWriteOwnerLock(dir)
		require.NoError(err, "failed restore releases writer ownership in %s", dir)
		require.NoError(writer.Close())
	}
	held, err := daemonOwnerLockHeld(configuredDir)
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
		held, err := daemonOwnerLockHeld(dir)
		require.NoError(err)
		assert.False(held, "successful restore releases daemon ownership in %s", dir)
		writer, err := tryAcquireWriteOwnerLock(dir)
		require.NoError(err, "successful restore releases writer ownership in %s", dir)
		require.NoError(writer.Close())
	}
}

func TestDaemonRestoreTargetCoordinatorHoldsDaemonAndWriteLeasesThroughoutRestore(t *testing.T) {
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

	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(err, "initialize backup repository")
	_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachmentsDir, DataDir: sourceDir,
	})
	require.NoError(err, "create source snapshot")

	target := t.TempDir()
	customVectorPath := filepath.Join(t.TempDir(), "custom-vectors.db")
	for _, path := range []string{
		customVectorPath,
		customVectorPath + "-wal",
		customVectorPath + "-shm",
		customVectorPath + "-journal",
	} {
		require.NoError(os.WriteFile(path, []byte("stale vector backend"), 0o600),
			"seed excluded custom vector backend")
	}
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: target}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Vector.DBPath = customVectorPath
	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(err, "select configured restore coordination")
	require.True(coordinated, "configured archive restore requires ownership coordination")
	require.NotNil(coordinator, "configured archive restore receives a coordinator")
	checkedDuringRestore := false
	_, err = backup.Restore(ctx, repo, backupapp.New("test"), backup.RestoreOptions{
		TargetDir:         target,
		Overwrite:         true,
		TargetCoordinator: coordinator,
		Progress: func(event backup.ProgressEvent) {
			if checkedDuringRestore || event.Stage != backup.ProgressStageAttachments {
				return
			}
			checkedDuringRestore = true
			contender, acquireErr := tryAcquireDaemonOwnerLock(target)
			if contender != nil {
				require.NoError(contender.Close(), "release unexpected contender ownership")
			}
			var heldErr daemonOwnerLockHeldError
			require.ErrorAs(acquireErr, &heldErr,
				"daemon ownership must remain excluded during restore")
			writer, writeErr := tryAcquireWriteOwnerLock(target)
			if writer != nil {
				require.NoError(writer.Close(), "release unexpected direct-writer ownership")
			}
			var writeHeldErr writeOwnerLockHeldError
			require.ErrorAs(writeErr, &writeHeldErr,
				"direct SQLite writers must remain excluded during restore")
		},
	})
	require.NoError(err, "restore with daemon target coordination")
	require.True(checkedDuringRestore, "ownership was checked during restore")
	assert.NoFileExists(customVectorPath,
		"restore lease removes the configured vector backend before releasing ownership")
	assert.NoFileExists(customVectorPath+"-wal", "restore lease removes the vector WAL")
	assert.NoFileExists(customVectorPath+"-shm", "restore lease removes the vector shared-memory file")
	assert.NoFileExists(customVectorPath+"-journal", "restore lease removes the vector journal")
	owner, err := tryAcquireDaemonOwnerLock(target)
	require.NoError(err, "target coordination releases after restore")
	require.NoError(owner.Close(), "release post-restore ownership")
	writer, err := tryAcquireWriteOwnerLock(target)
	require.NoError(err, "target coordination releases direct-writer exclusion after restore")
	require.NoError(writer.Close(), "release post-restore direct-writer ownership")
}

func TestDaemonRestoreTargetCoordinatorPreservesVectorsWithoutPublication(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	target := t.TempDir()
	databasePath := filepath.Join(target, "msgvault.db")
	require.NoError(os.WriteFile(databasePath, []byte("current database"), 0o600),
		"seed current database")
	customVectorPath := filepath.Join(t.TempDir(), "custom-vectors.db")
	require.NoError(os.WriteFile(customVectorPath, []byte("current vectors"), 0o600),
		"seed current vector backend")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: target}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Vector.DBPath = customVectorPath
	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(err, "select configured restore coordination")
	require.True(coordinated, "configured archive restore requires ownership coordination")

	root, err := os.OpenRoot(target)
	require.NoError(err, "pin restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close restore target root") })
	lease, err := coordinator.AcquireRestoreTarget(testCtx, root)
	require.NoError(err, "acquire restore coordination")
	require.NoError(lease.Release(), "release without publishing a restored database")

	assert.FileExists(customVectorPath,
		"a failed restore must preserve the vector backend for the unchanged database")
}

func TestDaemonRestoreTargetLeaseRefusesToRemovePublishedDatabase(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	target := t.TempDir()
	databasePath := filepath.Join(target, "msgvault.db")
	require.NoError(os.WriteFile(databasePath, []byte("current database"), 0o600),
		"seed current database")

	root, err := os.OpenRoot(target)
	require.NoError(err, "pin restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close restore target root") })
	coordinator := &daemonRestoreTargetCoordinator{
		overwrite:            true,
		configuredVectorPath: databasePath,
	}
	lease, err := coordinator.newRestoreTargetLease(root, pinnedRestoreTargetDataDir)
	require.NoError(err, "capture pre-restore database identity")
	replacementPath := filepath.Join(target, "replacement.db")
	require.NoError(os.WriteFile(replacementPath, []byte("restored database"), 0o600),
		"write replacement database")
	require.NoError(os.Rename(replacementPath, databasePath), "publish replacement database")

	err = lease.Release()
	require.ErrorContains(err, "vector database path resolves to the restored archive database")
	assert.FileExists(databasePath, "vector cleanup must not remove the published archive database")
}

func TestDaemonRestoreTargetCoordinatorCanonicalizesMissingSymlinkedParent(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	ctx := t.Context()
	sourceDir := t.TempDir()
	dbPath := filepath.Join(sourceDir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	require.NoError(st.Close(), "close source store")
	attachmentsDir := filepath.Join(sourceDir, "attachments")
	require.NoError(os.MkdirAll(attachmentsDir, 0o700), "create source attachments")

	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(err, "initialize backup repository")
	_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachmentsDir, DataDir: sourceDir,
	})
	require.NoError(err, "create source snapshot")

	parent := t.TempDir()
	realParent := filepath.Join(parent, "real")
	linkedParent := filepath.Join(parent, "linked")
	require.NoError(os.Mkdir(realParent, 0o700), "create real archive parent")
	if err := os.Symlink(realParent, linkedParent); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	configuredDataDir := filepath.Join(linkedParent, "fresh", "archive")
	target := filepath.Join(realParent, "fresh", "archive")
	require.NoDirExists(configuredDataDir, "configured archive starts absent")
	require.NoDirExists(target, "restore target starts absent")

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{Data: config.DataConfig{DataDir: configuredDataDir}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	coordinator, coordinated, err := backupRestoreTargetCoordinator(target, false, cfg)
	require.NoError(err, "select restore target coordination")
	require.True(coordinated,
		"resolved target must match an absent configured archive beneath a symlinked parent")
	require.NotNil(coordinator, "matching configured archive receives daemon exclusion")
	require.NoDirExists(target, "coordinator selection must not create the archive")

	checkedDuringRestore := false
	_, err = backup.Restore(ctx, repo, backupapp.New("test"), backup.RestoreOptions{
		TargetDir:         target,
		Overwrite:         true,
		TargetCoordinator: coordinator,
		Progress: func(event backup.ProgressEvent) {
			if checkedDuringRestore || event.Stage != backup.ProgressStageAttachments {
				return
			}
			checkedDuringRestore = true
			contender, acquireErr := tryAcquireDaemonOwnerLock(configuredDataDir)
			if contender != nil {
				require.NoError(contender.Close(), "release unexpected contender ownership")
			}
			var heldErr daemonOwnerLockHeldError
			require.ErrorAs(acquireErr, &heldErr,
				"daemon ownership through the symlinked spelling must remain excluded")
		},
	})
	require.NoError(err, "restore through canonicalized daemon target coordination")
	require.True(checkedDuringRestore, "daemon ownership was checked during restore")
	owner, err := tryAcquireDaemonOwnerLock(configuredDataDir)
	require.NoError(err, "restore releases canonicalized daemon exclusion")
	require.NoError(owner.Close(), "release post-restore daemon ownership")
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
	blobs, err := attachmentstore.New(store.NewPackCatalog(restored), filepath.Join(target, "attachments"))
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

func TestPrintBackupRestoreSummaryReportsPackedMixedAndLooseLayouts(t *testing.T) {
	tests := []struct {
		name        string
		looseFlag   bool
		result      backup.RestoreResult
		contains    []string
		notContains []string
	}{
		{
			name: "fully packed",
			result: backup.RestoreResult{SnapshotID: "snap", DBPath: "/target/msgvault.db",
				DBBytes: 10, AttachmentBlobs: 3, AttachmentBytes: 30,
				PackedAttachmentBlobs: 3, AttachmentPacks: 1, Duration: time.Second},
			contains:    []string{"Attachments: 3 (30B); 3 packed in 1 pack(s), 0 loose"},
			notContains: []string{"pack-attachments", "Pack fallbacks:"},
		},
		{
			name: "mixed compatibility fallback",
			result: backup.RestoreResult{SnapshotID: "snap", DBPath: "/target/msgvault.db",
				AttachmentBlobs: 3, AttachmentBytes: 30, PackedAttachmentBlobs: 2,
				LooseAttachmentBlobs: 1, AttachmentPacks: 1,
				PackFallbacks: []packstore.ImportFallback{{PackID: restorePackAForOutput, Hash: packstore.Hash(strings.Repeat("a", 64)), Reason: packstore.FallbackBlobLimit}}},
			contains: []string{"2 packed in 1 pack(s), 1 loose", "Pack fallbacks: blob_limit=1",
				"1 attachment blob(s) remain loose", "msgvault pack-attachments"},
		},
		{
			name:      "explicit loose",
			looseFlag: true,
			result: backup.RestoreResult{SnapshotID: "snap", DBPath: "/target/msgvault.db",
				AttachmentBlobs: 3, AttachmentBytes: 30, LooseAttachmentBlobs: 3},
			contains:    []string{"0 packed in 0 pack(s), 3 loose", "restored as loose files"},
			notContains: []string{"msgvault pack-attachments"},
		},
		{
			name: "whole pack fallback",
			result: backup.RestoreResult{SnapshotID: "snap", DBPath: "/target/msgvault.db",
				AttachmentBlobs: 3, AttachmentBytes: 30, LooseAttachmentBlobs: 3,
				PackFallbacks: []packstore.ImportFallback{{PackID: restorePackAForOutput, Reason: packstore.FallbackPackContainerLimit}}},
			contains: []string{"Pack fallbacks: pack_container_limit=1", "3 attachment blob(s) remain loose"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var out bytes.Buffer
			require.NoError(printBackupRestoreSummary(&out, "/target", &tt.result, tt.looseFlag))
			assert.Contains(out.String(), "Verification: page and blob hashes verified")
			assert.NotContains(out.String(), "Proof:")
			assert.Equal(tt.result.DatabaseIntegrityChecked,
				strings.Contains(out.String(), "SQLite integrity_check ok"))
			for _, want := range tt.contains {
				assert.Contains(out.String(), want)
			}
			for _, unwanted := range tt.notContains {
				assert.NotContains(out.String(), unwanted)
			}
		})
	}
}

const restorePackAForOutput = "01hzy3v7q8r9s0t1a2v3w4x5y6"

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
	owner, err := tryAcquireDaemonOwnerLock(dataDir)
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
	require.NoError(os.Mkdir(daemonOwnerLockPath(dataDir), 0o700),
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
	for _, separate := range []bool{false, true} {
		t.Run(map[bool]string{false: "overwrite", true: "separate database without overwrite"}[separate], func(t *testing.T) {
			ctx := t.Context()
			makeArchive := func(dir, subject string) []int64 {
				t.Helper()
				dbPath := filepath.Join(dir, "msgvault.db")
				st := testutil.NewSQLiteTestStoreAt(t, dbPath)
				source, err := st.GetOrCreateSource("gmail", "reader@example.test")
				require.NoError(t, err)
				conv, err := st.EnsureConversation(ctx, source.ID, "thread", "Thread")
				require.NoError(t, err)
				var ids []int64
				for i := range 2 {
					id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: strconv.Itoa(i), MessageType: store.MessageTypeEmail, Subject: sql.NullString{String: subject, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}})
					require.NoError(t, err)
					ids = append(ids, id)
				}
				require.NoError(t, st.Close())
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "attachments"), 0700))
				_, err = buildCache(ctx, dbPath, filepath.Join(dir, "analytics"), true)
				require.NoError(t, err)
				return ids
			}
			source, target := t.TempDir(), t.TempDir()
			sourceIDs := makeArchive(source, "Daylily")
			targetIDs := makeArchive(target, "Marigold")
			require.Equal(t, sourceIDs, targetIDs)
			repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
			require.NoError(t, err)
			_, err = backup.Create(ctx, repo, backupapp.New("test"), backup.CreateOptions{DBPath: filepath.Join(source, "msgvault.db"), ContentDir: filepath.Join(source, "attachments"), DataDir: source})
			require.NoError(t, err)
			dataDir := target
			if separate {
				dataDir = target
				target = t.TempDir()
			}
			cfg := &config.Config{Data: config.DataConfig{DataDir: dataDir}}
			if separate {
				cfg.Data.DatabaseURL = "file:" + filepath.Join(target, "msgvault.db")
			}
			coordinator, _, err := backupRestoreTargetCoordinator(target, !separate, cfg)
			require.NoError(t, err)
			_, err = backup.Restore(ctx, repo, backupapp.New("test"), backup.RestoreOptions{TargetDir: target, Overwrite: !separate, TargetCoordinator: coordinator})
			require.NoError(t, err)
			dbPath, analytics := filepath.Join(target, "msgvault.db"), filepath.Join(dataDir, "analytics")
			_, err = buildCacheAuto(ctx, dbPath, analytics)
			require.NoError(t, err)
			engine, err := query.NewDuckDBEngine(ctx, analytics, dbPath, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, engine.Close()) }()
			for term, want := range map[string][]int64{"Daylily": sourceIDs, "Marigold": {}} {
				rows, err := engine.SearchFast(ctx, search.Parse(term), query.MessageFilter{}, 10, 0)
				require.NoError(t, err)
				assert.Equal(t, want, summaryIDs(rows), term)
			}
		})
	}
}

// An interrupted restore must not leave a committed marker for the prior
// database, including when publication is interrupted after the database swap.
func TestBackupRestoreInvalidatesAnalyticsBeforePublication(t *testing.T) {
	target := t.TempDir()
	dbPath := filepath.Join(target, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	require.NoError(t, st.Close())
	analytics := filepath.Join(target, "analytics")
	_, err := buildCache(t.Context(), dbPath, analytics, true)
	require.NoError(t, err)
	readiness, err := query.InspectCacheReadiness(analytics)
	require.NoError(t, err)
	require.Equal(t, query.CacheReady, readiness)
	cfg := &config.Config{Data: config.DataConfig{DataDir: target}}
	coordinator, _, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(t, err)
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(t, err)
	readiness, err = query.InspectCacheReadiness(analytics)
	require.NoError(t, err)
	require.NotEqual(t, query.CacheReady, readiness)
	replacement := filepath.Join(target, "replacement.db")
	require.NoError(t, os.WriteFile(replacement, []byte("replacement"), 0600))
	require.NoError(t, os.Rename(replacement, dbPath))
	require.NoError(t, lease.Release())
	readiness, err = query.InspectCacheReadiness(analytics)
	require.NoError(t, err)
	assert.NotEqual(t, query.CacheReady, readiness)
}

func TestRestoreCachePinnedPaths(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		separate, overwrite, cache bool
	}{
		{"separate empty database", true, false, true},
		{"unrelated overwrite", false, true, true},
		{"unrelated empty cache", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, data := t.TempDir(), t.TempDir()
			if tc.cache {
				require.NoError(t, os.Mkdir(filepath.Join(target, "analytics"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(target, "analytics", "_last_sync.json"), []byte("old"), 0600))
			}
			cfg := &config.Config{Data: config.DataConfig{DataDir: data}}
			if tc.separate {
				require.NoError(t, os.Rename(filepath.Join(target, "analytics"), filepath.Join(data, "analytics")))
				cfg.Data.DatabaseURL = "file:" + filepath.Join(target, "msgvault.db")
			} else {
				require.NoError(t, os.Mkdir(filepath.Join(data, "analytics"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(data, "analytics", "_last_sync.json"), []byte("unrelated"), 0600))
			}
			coordinator, _, err := backupRestoreTargetCoordinator(target, tc.overwrite, cfg)
			require.NoError(t, err)
			root, err := os.OpenRoot(target)
			require.NoError(t, err)
			defer func() { require.NoError(t, root.Close()) }()
			lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
			require.NoError(t, err)
			require.NoError(t, lease.Release())
			if tc.separate {
				assert.NoFileExists(t, filepath.Join(data, "analytics", "_last_sync.json"))
				assert.NoFileExists(t, filepath.Join(target, "analytics.builder.lock"))
			} else {
				content, err := os.ReadFile(filepath.Join(data, "analytics", "_last_sync.json"))
				require.NoError(t, err)
				assert.Equal(t, "unrelated", string(content))
				if tc.cache {
					assert.NoFileExists(t, filepath.Join(target, "analytics", "_last_sync.json"))
				} else {
					assert.NoFileExists(t, filepath.Join(target, "analytics.builder.lock"))
					assert.NoFileExists(t, filepath.Join(target, "analytics.build.lock"))
				}
			}
		})
	}
}

func TestRestoreCacheRejectsEscapingSymlink(t *testing.T) {
	target, external := t.TempDir(), t.TempDir()
	marker := filepath.Join(external, "_last_sync.json")
	require.NoError(t, os.WriteFile(marker, []byte("external"), 0600))
	if err := os.Symlink(external, filepath.Join(target, "analytics")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	cfg := &config.Config{Data: config.DataConfig{DataDir: target}}
	coordinator, _, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(t, err)
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.Error(t, err)
	require.Nil(t, lease)
	contents, err := os.ReadFile(marker)
	require.NoError(t, err)
	assert.Equal(t, "external", string(contents))
}

func TestRestoreCacheRejectsReplacedTargetPath(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "target")
	require.NoError(t, os.MkdirAll(filepath.Join(target, "analytics"), 0700))
	marker := filepath.Join("analytics", "_last_sync.json")
	require.NoError(t, os.WriteFile(filepath.Join(target, marker), []byte("original"), 0600))
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	require.NoError(t, os.Rename(target, filepath.Join(parent, "moved")))
	require.NoError(t, os.MkdirAll(filepath.Join(target, "analytics"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(target, marker), []byte("replacement"), 0600))
	lease := &daemonRestoreTargetLease{targetRoot: root}
	require.Error(t, lease.invalidateRestoreCache(t.Context(), root))
	require.NoError(t, lease.Release())
	for path, want := range map[string]string{filepath.Join(target, marker): "replacement", filepath.Join(parent, "moved", marker): "original"} {
		contents, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, want, string(contents))
	}
}

func TestRestoreFailureReleasesCacheLock(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	source := t.TempDir()
	db := filepath.Join(source, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, db)
	require.NoError(t, st.Close())
	require.NoError(t, os.Mkdir(filepath.Join(source, "attachments"), 0700))
	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, err)
	_, err = backup.Create(t.Context(), repo, backupapp.New("test"), backup.CreateOptions{DBPath: db, ContentDir: filepath.Join(source, "attachments"), DataDir: source})
	require.NoError(t, err)
	target := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(target, "analytics"), 0700))
	marker := filepath.Join(target, "analytics", "_last_sync.json")
	require.NoError(t, os.WriteFile(marker, []byte("old"), 0600))
	cfg := &config.Config{Data: config.DataConfig{DataDir: target}}
	coordinator, _, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(t, err)
	_, err = backup.Restore(ctx, repo, backupapp.New("test"), backup.RestoreOptions{TargetDir: target, Overwrite: true, TargetCoordinator: coordinator, Progress: func(event backup.ProgressEvent) {
		if event.Stage == backup.ProgressStageRestoreDB {
			cancel()
		}
	}})
	require.Error(t, err)
	assert.NoFileExists(t, marker)
	lock, err := cacheBuilderFileLock(filepath.Join(target, "analytics"))
	require.NoError(t, err)
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	require.NoError(t, lock.Unlock())
}

func TestRestoreCacheReleasesFirstLockWhenSecondCacheFails(t *testing.T) {
	target, data, external := t.TempDir(), t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(target, "analytics"), 0700))
	if err := os.Symlink(external, filepath.Join(data, "analytics")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	cfg := &config.Config{Data: config.DataConfig{DataDir: data, DatabaseURL: "file:" + filepath.Join(target, "msgvault.db")}}
	coordinator, _, err := backupRestoreTargetCoordinator(target, true, cfg)
	require.NoError(t, err)
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	defer func() { require.NoError(t, root.Close()) }()
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.Error(t, err)
	require.Nil(t, lease)
	lock, err := cacheBuilderFileLock(filepath.Join(target, "analytics"))
	require.NoError(t, err)
	locked, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, locked)
	require.NoError(t, lock.Unlock())
}
