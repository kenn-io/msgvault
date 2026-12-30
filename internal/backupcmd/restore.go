package backupcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/gofrs/flock"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/backupapp"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
)

func removeSQLiteVectorBackendPath(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("backup restore: open vector backend directory for reset: %w", err)
	}
	defer func() { _ = root.Close() }()
	return removeSQLiteVectorBackend(root, filepath.Base(path))
}

func removeSQLiteVectorBackend(root *os.Root, name string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		fileName := name + suffix
		if err := root.Remove(fileName); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("backup restore: remove excluded vector backend %s: %w", fileName, err)
		}
	}
	return nil
}

// PackedContentTarget configures attachment restore, forcing loose files when requested.
func PackedContentTarget(loose bool) backup.PackedContentTarget {
	limits := packstore.DefaultLimits()
	if loose {
		// Every real pack exceeds one byte, so Kit restores every selected
		// attachment loose and atomically replaces staged pack authority with
		// an empty catalog before publishing the database.
		limits.PackBytes = 1
	}
	return backupapp.NewPackedRestoreTarget(limits)
}

// NewRestoreTargetCoordinator prepares locking and overwrite checks for the configured archive.
// The boolean reports whether a coordinator was created.
func NewRestoreTargetCoordinator(
	target string,
	overwrite bool,
	cfg *config.Config,
) (backup.RestoreTargetCoordinator, bool, error) {
	if cfg == nil || target == "" || cfg.Data.DataDir == "" {
		return nil, false, nil
	}
	databasePath := ""
	configuredVectorPath := ""
	if !store.IsPostgresURL(cfg.DatabaseDSN()) {
		var err error
		databasePath, err = cfg.DatabasePath()
		if err != nil {
			return nil, false, fmt.Errorf("backup restore: resolving configured database: %w", err)
		}
		configuredVectorPath = cfg.Vector.DBPath
		if configuredVectorPath == "" {
			configuredVectorPath = filepath.Join(cfg.Data.DataDir, "vectors.db")
		}
	}
	coordinator := &daemonRestoreTargetCoordinator{
		dataDir:              cfg.Data.DataDir,
		databasePath:         databasePath,
		configuredVectorPath: configuredVectorPath,
		target:               target,
		overwrite:            overwrite,
	}
	mayNeedCoordination, err := restorePathsMayBeEquivalent(target, cfg.Data.DataDir)
	if err != nil {
		return nil, false, fmt.Errorf("backup restore: compare target with configured data directory: %w", err)
	}
	if !mayNeedCoordination && databasePath != "" {
		restoredDatabasePath := filepath.Join(target, backupapp.DatabaseFileName)
		mayNeedCoordination, err = restorePathsMayBeEquivalent(restoredDatabasePath, databasePath)
		if err != nil {
			return nil, false, fmt.Errorf("backup restore: compare target database with configured database: %w", err)
		}
	}
	if !mayNeedCoordination {
		return coordinator, true, nil
	}
	if overwrite && configuredVectorPath != "" {
		restoredDatabasePath := filepath.Join(target, backupapp.DatabaseFileName)
		matchesDatabase, err := restorePathsMayBeEquivalent(configuredVectorPath, restoredDatabasePath)
		if err != nil {
			return nil, false, fmt.Errorf(
				"backup restore: compare vector database with restored archive database: %w",
				err,
			)
		}
		if matchesDatabase {
			return nil, false, errors.New(
				"backup restore: vector database path resolves to the restored archive database",
			)
		}
	}
	return coordinator, true, nil
}

type daemonRestoreTargetCoordinator struct {
	dataDir              string
	databasePath         string
	configuredVectorPath string
	target               string
	overwrite            bool
}

type pinnedRestoreTargetKind uint8

const (
	pinnedRestoreTargetUnrelated pinnedRestoreTargetKind = iota
	pinnedRestoreTargetDataDir
	pinnedRestoreTargetDatabaseDir
)

func (c *daemonRestoreTargetCoordinator) AcquireRestoreTarget(
	ctx context.Context,
	root *os.Root,
) (backup.RestoreTargetLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	targetKind, err := c.classifyPinnedRestoreTarget(root)
	if err != nil {
		return nil, err
	}
	if targetKind == pinnedRestoreTargetUnrelated {
		// Check before creating lock artifacts, while accepting artifacts left by
		// an earlier attempt so an interrupted restore can be retried.
		if err := c.validateRestoreTargetContents(root, true); err != nil {
			return nil, err
		}
	}
	lease, err := c.newRestoreTargetLease(root, targetKind)
	if err != nil {
		return nil, err
	}

	var configuredRoot *os.Root
	success := false
	defer func() {
		if configuredRoot != nil {
			_ = configuredRoot.Close()
		}
		if !success {
			lease.targetRoot = nil // No restore was published by this lease.
			_ = lease.Release()
		}
	}()

	if targetKind != pinnedRestoreTargetUnrelated && targetKind != pinnedRestoreTargetDataDir {
		if err := os.MkdirAll(c.dataDir, 0o700); err != nil {
			return nil, fmt.Errorf("create configured data directory for restore exclusion: %w", err)
		}
		configuredRoot, err = os.OpenRoot(c.dataDir)
		if err != nil {
			return nil, fmt.Errorf("pin configured data directory for restore exclusion: %w", err)
		}
		lease.daemonOwner, lease.writeOwner, err = acquireRestoreExclusionLocks(configuredRoot, c.dataDir)
		if err != nil {
			return nil, err
		}
	}
	lockDir := c.target
	if targetKind == pinnedRestoreTargetDataDir {
		lockDir = c.dataDir
	}
	lease.targetDaemonOwner, lease.targetWriteOwner, err = acquireRestoreExclusionLocks(root, lockDir)
	if err != nil {
		return nil, err
	}
	if err := c.validateRestoreTargetContents(root, true); err != nil {
		return nil, err
	}
	// An external database directory can also be its own archive. Invalidate
	// both caches only after we hold both homes' exclusion locks.
	if targetKind != pinnedRestoreTargetDatabaseDir || c.overwrite {
		if err := lease.invalidateRestoreCache(ctx, root); err != nil {
			return nil, err
		}
	}
	if configuredRoot != nil {
		err := lease.invalidateRestoreCache(ctx, configuredRoot)
		closeErr := configuredRoot.Close()
		configuredRoot = nil
		if err != nil || closeErr != nil {
			return nil, errors.Join(err, closeErr)
		}
	}
	success = true
	return lease, nil
}

// acquireRestoreExclusionLocks follows daemon startup's lock order and verifies
// that pathname-based locks refer to the files in the pinned directory.
func acquireRestoreExclusionLocks(root *os.Root, dir string) (daemonLock *cliarchive.DaemonOwnerLock, writeLock *cliarchive.WriteOwnerLock, err error) {
	defer func() {
		if err != nil {
			_ = writeLock.Close()
			_ = daemonLock.Close()
			daemonLock, writeLock = nil, nil
		}
	}()
	for _, name := range []string{cliarchive.DaemonOwnerLockFile, cliarchive.WriteOwnerLockFile} {
		file, openErr := root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
		if openErr != nil {
			return nil, nil, fmt.Errorf("create restore exclusion lock %s: %w", name, openErr)
		}
		if closeErr := file.Close(); closeErr != nil {
			return nil, nil, fmt.Errorf("close restore exclusion lock file %s: %w", name, closeErr)
		}
	}
	daemonLock, err = cliarchive.TryAcquireDaemonOwnerLock(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("acquire daemon exclusion for restore: %w", err)
	}
	writeLock, err = cliarchive.TryAcquireWriteOwnerLock(dir)
	if err != nil {
		return daemonLock, nil, fmt.Errorf("acquire direct-writer exclusion for restore: %w", err)
	}
	for _, lock := range []struct{ name, path string }{
		{cliarchive.DaemonOwnerLockFile, cliarchive.DaemonOwnerLockPath(dir)},
		{cliarchive.WriteOwnerLockFile, cliarchive.WriteOwnerLockPath(dir)},
	} {
		rootInfo, statErr := root.Stat(lock.name)
		if statErr != nil {
			return daemonLock, writeLock, fmt.Errorf("inspect pinned restore exclusion lock %s: %w", lock.name, statErr)
		}
		pathInfo, statErr := os.Stat(lock.path)
		if statErr != nil {
			return daemonLock, writeLock, fmt.Errorf("inspect restore exclusion lock %s: %w", lock.path, statErr)
		}
		if !os.SameFile(rootInfo, pathInfo) {
			return daemonLock, writeLock, fmt.Errorf("restore lock directory changed while acquiring exclusion lock %s", lock.name)
		}
	}
	return daemonLock, writeLock, nil
}

// Invalidate before Kit can publish the database. A failed restore may leave
// the old database with an invalidated cache, which can safely be rebuilt.
func (l *daemonRestoreTargetLease) invalidateRestoreCache(ctx context.Context, root *os.Root) error {
	const cache = "analytics"
	// A first build stages beside analytics and creates it only at publication.
	// Leave fresh targets empty only when there's no builder to wait for either.
	if _, err := root.Lstat(cache); errors.Is(err, os.ErrNotExist) {
		if _, err := root.Lstat(cachebuild.CacheBuilderLockPath(cache)); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}

	pinnedInfo, err := root.Stat(".")
	if err != nil {
		return err
	}
	pathInfo, err := os.Stat(root.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(pinnedInfo, pathInfo) {
		return errors.New("restore cache directory changed")
	}

	// Lock files are siblings of analytics. Create them through the pinned
	// root and verify the path-based flock acquired the same inodes.
	for _, name := range []string{cachebuild.CacheBuilderLockPath(cache), cachepub.CacheBuildLockPath(cache)} {
		f, err := root.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return fmt.Errorf("open pinned cache lock: %w", err)
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	analyticsDir := filepath.Join(root.Name(), cache)
	builder, err := cachebuild.AcquireCacheBuildLock(ctx, analyticsDir)
	if err != nil {
		return err
	}
	l.cacheBuilders = append(l.cacheBuilders, builder)
	return cachebuild.InvalidateCacheWithPublicationLock(ctx, analyticsDir, func(publication *flock.Flock) error {
		for _, lock := range []*flock.Flock{builder, publication} {
			name := filepath.Base(lock.Path())
			pinned, err := root.Stat(name)
			if err != nil {
				return err
			}
			held, err := lock.Stat()
			if err != nil {
				return fmt.Errorf("inspect held restore cache lock %s: %w", name, err)
			}
			if !os.SameFile(pinned, held) {
				return fmt.Errorf("restore cache lock %s changed", name)
			}
		}
		err := root.Remove(cachepub.CacheStatePath(cache))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
}

func (c *daemonRestoreTargetCoordinator) newRestoreTargetLease(
	root *os.Root,
	targetKind pinnedRestoreTargetKind,
) (*daemonRestoreTargetLease, error) {
	databaseFileName := backupapp.DatabaseFileName
	databaseFile, err := root.Open(databaseFileName)
	databaseExisted := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect database before restore publication: %w", err)
	}
	var databaseInfo fs.FileInfo
	if databaseExisted {
		databaseInfo, err = databaseFile.Stat()
		closeErr := databaseFile.Close()
		if err != nil {
			return nil, errors.Join(
				fmt.Errorf("inspect database before restore publication: %w", err),
				closeErr,
			)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close database after restore inspection: %w", closeErr)
		}
	}
	lease := &daemonRestoreTargetLease{
		targetRoot:        root,
		databaseFileName:  databaseFileName,
		databaseInfo:      databaseInfo,
		databaseExisted:   databaseExisted,
		resetTargetVector: c.overwrite,
	}
	if c.overwrite && targetKind != pinnedRestoreTargetUnrelated {
		lease.configuredVectorPath = c.configuredVectorPath
	}
	return lease, nil
}

func (c *daemonRestoreTargetCoordinator) classifyPinnedRestoreTarget(
	root *os.Root,
) (pinnedRestoreTargetKind, error) {
	rootInfo, err := root.Stat(".")
	if err != nil {
		return pinnedRestoreTargetUnrelated, fmt.Errorf("inspect pinned restore target: %w", err)
	}
	dataDirInfo, err := os.Stat(c.dataDir)
	if err == nil {
		if os.SameFile(rootInfo, dataDirInfo) {
			return pinnedRestoreTargetDataDir, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return pinnedRestoreTargetUnrelated, fmt.Errorf("inspect configured data directory: %w", err)
	}
	if c.databasePath == "" {
		return pinnedRestoreTargetUnrelated, nil
	}

	dbFileName := backupapp.DatabaseFileName
	rootDBInfo, rootDBErr := root.Stat(dbFileName)
	configuredDBInfo, configuredDBErr := os.Stat(c.databasePath)
	if rootDBErr == nil && configuredDBErr == nil && os.SameFile(rootDBInfo, configuredDBInfo) {
		return pinnedRestoreTargetDatabaseDir, nil
	}
	if rootDBErr != nil && !errors.Is(rootDBErr, os.ErrNotExist) {
		return pinnedRestoreTargetUnrelated, fmt.Errorf("inspect database in pinned restore target: %w", rootDBErr)
	}
	if configuredDBErr != nil && !errors.Is(configuredDBErr, os.ErrNotExist) {
		return pinnedRestoreTargetUnrelated, fmt.Errorf("inspect configured database: %w", configuredDBErr)
	}

	databaseParentInfo, err := os.Stat(filepath.Dir(c.databasePath))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return pinnedRestoreTargetUnrelated, nil
		}
		return pinnedRestoreTargetUnrelated, fmt.Errorf("inspect configured database directory: %w", err)
	}
	if os.SameFile(rootInfo, databaseParentInfo) &&
		strings.EqualFold(dbFileName, filepath.Base(c.databasePath)) {
		return pinnedRestoreTargetDatabaseDir, nil
	}
	return pinnedRestoreTargetUnrelated, nil
}

func (c *daemonRestoreTargetCoordinator) validateRestoreTargetContents(
	root *os.Root,
	allowLockFiles bool,
) error {
	if c.overwrite {
		return nil
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return fmt.Errorf("inspect coordinated restore target: %w", err)
	}
	for _, entry := range entries {
		if allowLockFiles && (entry.Name() == cliarchive.DaemonOwnerLockFile || entry.Name() == cliarchive.WriteOwnerLockFile) {
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("inspect restore target entry %s: %w", entry.Name(), err)
			}
			if info.Mode().IsRegular() && info.Size() == 0 {
				continue
			}
		}
		return fmt.Errorf(
			"restore target %s is not empty (use --overwrite to restore into it anyway)",
			c.target,
		)
	}
	return nil
}

type daemonRestoreTargetLease struct {
	daemonOwner          *cliarchive.DaemonOwnerLock
	writeOwner           *cliarchive.WriteOwnerLock
	targetDaemonOwner    *cliarchive.DaemonOwnerLock
	targetWriteOwner     *cliarchive.WriteOwnerLock
	targetRoot           *os.Root
	databaseFileName     string
	databaseInfo         fs.FileInfo
	databaseExisted      bool
	resetTargetVector    bool
	configuredVectorPath string
	cacheBuilders        []*flock.Flock
}

func (l *daemonRestoreTargetLease) Release() error {
	if l == nil {
		return nil
	}
	writeOwner := l.writeOwner
	daemonOwner := l.daemonOwner
	targetRoot := l.targetRoot
	targetWriteOwner := l.targetWriteOwner
	targetDaemonOwner := l.targetDaemonOwner
	l.targetWriteOwner = nil
	l.targetDaemonOwner = nil
	l.writeOwner = nil
	l.daemonOwner = nil
	l.targetRoot = nil
	cleanupErr := l.removePublishedVectorBackends(targetRoot)
	for _, builder := range l.cacheBuilders {
		cleanupErr = errors.Join(cleanupErr, builder.Unlock())
	}
	l.cacheBuilders = nil
	return errors.Join(cleanupErr, targetWriteOwner.Close(), targetDaemonOwner.Close(),
		writeOwner.Close(), daemonOwner.Close())
}

func (l *daemonRestoreTargetLease) removePublishedVectorBackends(root *os.Root) error {
	if root == nil || !l.resetTargetVector {
		return nil
	}
	currentInfo, err := root.Stat(l.databaseFileName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect database after restore publication: %w", err)
	}
	if l.databaseExisted && os.SameFile(l.databaseInfo, currentInfo) {
		return nil
	}
	if l.configuredVectorPath != "" {
		configuredInfo, statErr := os.Stat(l.configuredVectorPath)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return fmt.Errorf("inspect configured vector database before restore cleanup: %w", statErr)
		}
		if statErr == nil && os.SameFile(configuredInfo, currentInfo) {
			return errors.New(
				"backup restore: vector database path resolves to the restored archive database",
			)
		}
	}
	cleanupErr := removeSQLiteVectorBackend(root, "vectors.db")
	if l.configuredVectorPath != "" {
		cleanupErr = errors.Join(cleanupErr, removeSQLiteVectorBackendPath(l.configuredVectorPath))
	}
	return cleanupErr
}

// PrintRestoreSummary writes the restored file counts, verification results and duration.
func PrintRestoreSummary(w io.Writer, target string, res *backup.RestoreResult, looseOnly bool) error {
	if res == nil {
		return errors.New("backup restore result is nil")
	}
	lines := []string{
		fmt.Sprintf("Restored snapshot %s to %s\n", res.SnapshotID, target),
		fmt.Sprintf("Database: %s (%s)\n", res.DBPath, clioutput.FormatSize(res.DBBytes)),
		fmt.Sprintf("Attachments: %d (%s); %d packed in %d pack(s), %d loose\n",
			res.AttachmentBlobs, clioutput.FormatSize(res.AttachmentBytes), res.PackedAttachmentBlobs,
			res.AttachmentPacks, res.LooseAttachmentBlobs),
	}
	if len(res.PackFallbacks) > 0 {
		counts := make(map[string]int)
		for _, fallback := range res.PackFallbacks {
			counts[string(fallback.Reason)]++
		}
		keys := make([]string, 0, len(counts))
		for reason := range counts {
			keys = append(keys, reason)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, reason := range keys {
			parts[i] = fmt.Sprintf("%s=%d", reason, counts[reason])
		}
		lines = append(lines, "Pack fallbacks: "+strings.Join(parts, ", ")+"\n")
	}
	if res.LooseAttachmentBlobs > 0 {
		if looseOnly {
			lines = append(lines,
				"Pack metadata cleared: attachments were restored as loose files\n")
		} else {
			lines = append(lines, fmt.Sprintf(
				"%d attachment blob(s) remain loose; 'msgvault pack-attachments' can pack eligible blobs later\n",
				res.LooseAttachmentBlobs))
		}
	}
	if res.ExtrasFiles > 0 {
		lines = append(lines, fmt.Sprintf("Extras files: %d\n", res.ExtrasFiles))
	}
	verification := "Verification: page and blob hashes verified; manifest stats match\n"
	if res.DatabaseIntegrityChecked {
		verification = "Verification: page and blob hashes verified; SQLite integrity_check ok; manifest stats match\n"
	}
	lines = append(lines, verification, fmt.Sprintf("Duration: %.1fs\n", res.Duration.Seconds()))
	for _, line := range lines {
		if _, err := io.WriteString(w, line); err != nil {
			return fmt.Errorf("write backup restore output: %w", err)
		}
	}
	return nil
}

// RestoreTargetsConfiguredArchive reports whether the target shares the configured data directory or SQLite database.
func RestoreTargetsConfiguredArchive(target string, cfg *config.Config) (bool, error) {
	if cfg == nil || target == "" || cfg.Data.DataDir == "" {
		return false, nil
	}
	dataDirMatch, err := RestorePathsEquivalent(target, cfg.Data.DataDir)
	if err != nil {
		return false, fmt.Errorf("backup restore: compare target with configured data directory: %w", err)
	}
	if dataDirMatch || store.IsPostgresURL(cfg.DatabaseDSN()) {
		return dataDirMatch, nil
	}
	databasePath, err := cfg.DatabasePath()
	if err != nil {
		return false, fmt.Errorf("backup restore: resolving configured database: %w", err)
	}
	restoredDatabasePath := filepath.Join(target, backupapp.DatabaseFileName)
	databaseMatch, err := RestorePathsEquivalent(restoredDatabasePath, databasePath)
	if err != nil {
		return false, fmt.Errorf("backup restore: compare target database with configured database: %w", err)
	}
	return databaseMatch, nil
}

// RestorePathsEquivalent compares canonical paths and checks for aliases of the same existing file.
func RestorePathsEquivalent(a, b string) (bool, error) {
	aCanonical, bCanonical, err := canonicalRestorePaths(a, b)
	if err != nil {
		return false, err
	}
	return aCanonical == bCanonical || sameExistingPath(aCanonical, bCanonical), nil
}

func restorePathsMayBeEquivalent(a, b string) (bool, error) {
	aCanonical, bCanonical, err := canonicalRestorePaths(a, b)
	if err != nil {
		return false, err
	}
	return aCanonical == bCanonical ||
		sameExistingPath(aCanonical, bCanonical) ||
		strings.EqualFold(aCanonical, bCanonical), nil
}

func canonicalRestorePaths(a, b string) (string, string, error) {
	aCanonical, err := canonicalPathThroughExistingAncestor(a)
	if err != nil {
		return "", "", fmt.Errorf("resolving %q: %w", a, err)
	}
	bCanonical, err := canonicalPathThroughExistingAncestor(b)
	if err != nil {
		return "", "", fmt.Errorf("resolving %q: %w", b, err)
	}
	return aCanonical, bCanonical, nil
}

// canonicalPathThroughExistingAncestor resolves symlinks in the deepest
// existing ancestor of path, then appends the still-missing suffix. Unlike
// filepath.EvalSymlinks on the complete path, this identifies equivalent
// future archive locations before restore creates their leaf directories.
func canonicalPathThroughExistingAncestor(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	existing := abs
	var missing []string
	for {
		if _, err := os.Stat(existing); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("no existing ancestor for %q", path)
		}
		missing = append(missing, filepath.Base(existing))
		existing = parent
	}
	canonical, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", err
	}
	for _, component := range slices.Backward(missing) {
		canonical = filepath.Join(canonical, component)
	}
	return canonical, nil
}

// sameExistingPath reports whether a and b name the same existing filesystem
// object even when their spellings differ. filepath.Abs alone compares
// strings, which a case-variant spelling on a case-insensitive filesystem or
// a symlinked path to the archive home would bypass; os.Stat resolves both
// to the object itself. Two paths that do not both exist are not the same
// object — in particular, a live archive home always exists.
func sameExistingPath(a, b string) bool {
	aInfo, err := os.Stat(a)
	if err != nil {
		return false
	}
	bInfo, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(aInfo, bInfo)
}
