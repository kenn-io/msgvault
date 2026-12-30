package backupcmd

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/backupapp"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func TestBackupRestoreTargetCoordinatorMatchesConfiguredDatabasePath(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	lockDir := t.TempDir()
	target := t.TempDir()

	cfg := &config.Config{Data: config.DataConfig{
		DataDir:     lockDir,
		DatabaseURL: "file:" + filepath.Join(target, "msgvault.db"),
	}}
	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, true, cfg)
	require.NoError(err, "select restore coordination by configured database path")
	require.True(coordinated, "restoring the configured database requires ownership coordination")
	require.NotNil(coordinator, "configured database target receives a coordinator")

	root, err := os.OpenRoot(target)
	require.NoError(err, "pin restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close restore target root") })
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(err, "acquire configured database restore coordination")
	t.Cleanup(func() { require.NoError(lease.Release(), "release restore coordination") })

	for _, dir := range []string{lockDir, target} {
		held, err := cliarchive.DaemonOwnerLockHeld(dir)
		require.NoError(err, "probe daemon ownership")
		assert.True(held, "daemon ownership must be held in %s", dir)
		writer, writeErr := cliarchive.TryAcquireWriteOwnerLock(dir)
		if writer != nil {
			require.NoError(writer.Close(), "release unexpected writer")
		}
		var heldErr cliarchive.WriteOwnerLockHeldError
		require.ErrorAs(writeErr, &heldErr, "writer must be excluded in %s", dir)
	}
	require.NoError(lease.Release(), "release restore coordination")
	for _, dir := range []string{lockDir, target} {
		held, err := cliarchive.DaemonOwnerLockHeld(dir)
		require.NoError(err)
		assert.False(held, "daemon ownership must be released in %s", dir)
		writer, err := cliarchive.TryAcquireWriteOwnerLock(dir)
		require.NoError(err, "writer ownership must be released in %s", dir)
		require.NoError(writer.Close())
	}
}

func TestBackupRestoreTargetCoordinatorRejectsPrimaryDatabaseAsVectorBackend(t *testing.T) {
	require := require.New(t)
	target := t.TempDir()

	cfg := &config.Config{Data: config.DataConfig{DataDir: target}}
	cfg.Vector.DBPath = filepath.Join(target, "msgvault.db")

	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, true, cfg)
	require.ErrorContains(err, "vector database path resolves to the restored archive database")
	require.Nil(coordinator)
	require.False(coordinated)
}

func TestBackupRestoreTargetCoordinatorDefersMissingCaseVariantMatch(t *testing.T) {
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
	cfg := &config.Config{Data: config.DataConfig{DataDir: configuredDataDir}}

	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, false, cfg)
	require.NoError(err, "select conditional restore coordination")
	require.True(coordinated,
		"missing case variants require comparison after Kit pins the target")
	require.NotNil(coordinator, "case-variant target receives a conditional coordinator")
	require.NoDirExists(target, "coordinator selection remains non-mutating")

	require.NoError(os.Mkdir(target, 0o700), "create restore target through folded spelling")
	root, err := os.OpenRoot(target)
	require.NoError(err, "pin folded restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close folded restore target root") })
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.NoError(err, "acquire folded restore target coordination")
	t.Cleanup(func() { require.NoError(lease.Release(), "release folded restore coordination") })

	writer, writeErr := cliarchive.TryAcquireWriteOwnerLock(configuredDataDir)
	if writer != nil {
		require.NoError(writer.Close(), "release unexpected case-variant writer")
	}
	assert.Nil(t, writer, "case-variant writer must remain excluded")
	var heldErr cliarchive.WriteOwnerLockHeldError
	require.ErrorAs(writeErr, &heldErr, "case-variant data-directory write lock is held")
}

func TestRestoreUnrelatedTargetLockArtifacts(t *testing.T) {
	for _, name := range []string{cliarchive.DaemonOwnerLockFile, cliarchive.WriteOwnerLockFile} {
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
				coordinator, _, err := NewRestoreTargetCoordinator(target, false, cfg)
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
	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, false, cfg)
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
	require.NoFileExists(cliarchive.DaemonOwnerLockPath(target))
	require.NoFileExists(cliarchive.WriteOwnerLockPath(target))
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
			owner, ownerErr := cliarchive.TryAcquireDaemonOwnerLock(target)
			if owner != nil {
				require.NoError(owner.Close())
			}
			var held cliarchive.DaemonOwnerLockHeldError
			require.ErrorAs(ownerErr, &held)
			writer, writerErr := cliarchive.TryAcquireWriteOwnerLock(target)
			if writer != nil {
				require.NoError(writer.Close())
			}
			var writeHeld cliarchive.WriteOwnerLockHeldError
			require.ErrorAs(writerErr, &writeHeld)
		},
	})
	require.NoError(err)
	require.True(checked)
	require.FileExists(filepath.Join(target, "msgvault.db"))
}

func TestDaemonRestoreTargetCoordinatorHoldsDaemonAndWriteLeasesThroughoutRestore(t *testing.T) {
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
	cfg := &config.Config{Data: config.DataConfig{DataDir: target}}
	cfg.Vector.DBPath = customVectorPath
	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, true, cfg)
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
			contender, acquireErr := cliarchive.TryAcquireDaemonOwnerLock(target)
			if contender != nil {
				require.NoError(contender.Close(), "release unexpected contender ownership")
			}
			var heldErr cliarchive.DaemonOwnerLockHeldError
			require.ErrorAs(acquireErr, &heldErr,
				"daemon ownership must remain excluded during restore")
			writer, writeErr := cliarchive.TryAcquireWriteOwnerLock(target)
			if writer != nil {
				require.NoError(writer.Close(), "release unexpected direct-writer ownership")
			}
			var writeHeldErr cliarchive.WriteOwnerLockHeldError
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
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(target)
	require.NoError(err, "target coordination releases after restore")
	require.NoError(owner.Close(), "release post-restore ownership")
	writer, err := cliarchive.TryAcquireWriteOwnerLock(target)
	require.NoError(err, "target coordination releases direct-writer exclusion after restore")
	require.NoError(writer.Close(), "release post-restore direct-writer ownership")
}

func TestDaemonRestoreTargetCoordinatorPreservesVectorsWithoutPublication(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	target := t.TempDir()
	databasePath := filepath.Join(target, "msgvault.db")
	require.NoError(os.WriteFile(databasePath, []byte("current database"), 0o600),
		"seed current database")
	customVectorPath := filepath.Join(t.TempDir(), "custom-vectors.db")
	require.NoError(os.WriteFile(customVectorPath, []byte("current vectors"), 0o600),
		"seed current vector backend")

	cfg := &config.Config{Data: config.DataConfig{DataDir: target}}
	cfg.Vector.DBPath = customVectorPath
	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, true, cfg)
	require.NoError(err, "select configured restore coordination")
	require.True(coordinated, "configured archive restore requires ownership coordination")

	root, err := os.OpenRoot(target)
	require.NoError(err, "pin restore target")
	t.Cleanup(func() { require.NoError(root.Close(), "close restore target root") })
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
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

	cfg := &config.Config{Data: config.DataConfig{DataDir: configuredDataDir}}
	coordinator, coordinated, err := NewRestoreTargetCoordinator(target, false, cfg)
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
			contender, acquireErr := cliarchive.TryAcquireDaemonOwnerLock(configuredDataDir)
			if contender != nil {
				require.NoError(contender.Close(), "release unexpected contender ownership")
			}
			var heldErr cliarchive.DaemonOwnerLockHeldError
			require.ErrorAs(acquireErr, &heldErr,
				"daemon ownership through the symlinked spelling must remain excluded")
		},
	})
	require.NoError(err, "restore through canonicalized daemon target coordination")
	require.True(checkedDuringRestore, "daemon ownership was checked during restore")
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(configuredDataDir)
	require.NoError(err, "restore releases canonicalized daemon exclusion")
	require.NoError(owner.Close(), "release post-restore daemon ownership")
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
			require.NoError(PrintRestoreSummary(&out, "/target", &tt.result, tt.looseFlag))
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

func restoreCacheTarget(t *testing.T, target string, cfg *config.Config) (backup.RestoreTargetCoordinator, *os.Root) {
	t.Helper()
	coordinator, _, err := NewRestoreTargetCoordinator(target, true, cfg)
	require.NoError(t, err)
	root, err := os.OpenRoot(target)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })
	return coordinator, root
}

func TestRestoreCacheWaitsForFirstPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		target := t.TempDir()
		analytics := filepath.Join(target, "analytics")
		builder, err := cachebuild.AcquireCacheBuildLock(t.Context(), analytics)
		require.NoError(t, err)
		t.Cleanup(func() { _ = builder.Unlock() })
		require.NoDirExists(t, analytics)

		coordinator, root := restoreCacheTarget(t, target, cachetest.Config(target))
		var lease backup.RestoreTargetLease
		done := make(chan struct{})
		go func() {
			defer close(done)
			lease, err = coordinator.AcquireRestoreTarget(t.Context(), root)
		}()
		synctest.Wait()
		select {
		case <-done:
			require.FailNow(t, "restore must wait for staging outside analytics")
		default:
		}

		cachetest.WriteSyncState(t, analytics, 2)
		require.NoError(t, builder.Unlock())
		<-done
		require.NoError(t, err)
		require.NotNil(t, lease)
		assert.NoFileExists(t, cachepub.CacheStatePath(analytics))
		assert.False(t, clitest.BuilderLockFree(t, analytics))
		require.NoError(t, lease.Release())
		assert.True(t, clitest.BuilderLockFree(t, analytics))
	})
}

func TestRestoreCachePinnedPaths(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		separateDB, targetCache bool
	}{
		{"separate database and archive home", true, true},
		{"unrelated overwrite", false, true},
		{"unrelated empty target", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := t.TempDir()
			analytics := filepath.Join(target, "analytics")
			cfg := cachetest.Config(t.TempDir())
			cachetest.WriteSyncState(t, cfg.AnalyticsDir(), 2)
			if tc.targetCache {
				cachetest.WriteSyncState(t, analytics, 2)
			}
			if tc.separateDB {
				cfg.Data.DatabaseURL = filepath.Join(target, "msgvault.db")
			}
			coordinator, root := restoreCacheTarget(t, target, cfg)
			lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
			require.NoError(t, err)
			require.NoError(t, lease.Release())
			assert.NoFileExists(t, cachepub.CacheStatePath(analytics))
			if tc.separateDB {
				assert.NoFileExists(t, cachepub.CacheStatePath(cfg.AnalyticsDir()))
			} else {
				assert.FileExists(t, cachepub.CacheStatePath(cfg.AnalyticsDir()))
			}
			if !tc.targetCache {
				assert.NoFileExists(t, cachebuild.CacheBuilderLockPath(analytics))
				assert.NoFileExists(t, cachepub.CacheBuildLockPath(analytics))
			}
		})
	}
}

func TestRestoreCacheRejectsEscapingSymlink(t *testing.T) {
	target, external := t.TempDir(), t.TempDir()
	cfg := cachetest.Config(t.TempDir())
	cfg.Data.DatabaseURL = filepath.Join(target, "msgvault.db")
	analytics := filepath.Join(target, "analytics")
	cachetest.WriteSyncState(t, analytics, 2)
	cachetest.WriteSyncState(t, external, 2)
	if err := os.Symlink(external, cfg.AnalyticsDir()); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	coordinator, root := restoreCacheTarget(t, target, cfg)
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.Error(t, err)
	require.Nil(t, lease)
	assert.FileExists(t, cachepub.CacheStatePath(external))
	assert.True(t, clitest.BuilderLockFree(t, analytics), "failure on the second cache releases the first")
	assert.True(t, clitest.BuilderLockFree(t, cfg.AnalyticsDir()))
}

func TestRestoreCacheRejectsReplacedTargetPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows prevents renaming a directory held by os.OpenRoot")
	}
	parent := t.TempDir()
	target, moved := filepath.Join(parent, "target"), filepath.Join(parent, "moved")
	analytics := filepath.Join(target, "analytics")
	cachetest.WriteSyncState(t, analytics, 2)
	coordinator, root := restoreCacheTarget(t, target, cachetest.Config(target))
	require.NoError(t, os.Rename(target, moved))
	cachetest.WriteSyncState(t, analytics, 1)
	lease, err := coordinator.AcquireRestoreTarget(t.Context(), root)
	require.ErrorContains(t, err, "restore lock directory changed")
	require.Nil(t, lease)
	assert.FileExists(t, cachepub.CacheStatePath(analytics))
	assert.FileExists(t, cachepub.CacheStatePath(filepath.Join(moved, "analytics")))
}
