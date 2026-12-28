package cachebuild

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
)

var buildCacheBeforePublicationMovesHook func() error
var cachePublicationAfterMoveHook func(string) error

type cachePolicyRevisionMismatchError struct {
	staged int64
	live   int64
}

func (e *cachePolicyRevisionMismatchError) Error() string {
	return fmt.Sprintf(
		"%v: analytics cache publication expected conversation policy revision %d, live is %d",
		store.ErrConversationPolicyStale,
		e.staged,
		e.live,
	)
}

func (e *cachePolicyRevisionMismatchError) Unwrap() error {
	return store.ErrConversationPolicyStale
}

type cacheStaging struct {
	// Empty only in archive-free publication fixtures.
	policyDBPath string
	root         string
	buildID      string
}

func cacheStagingPrefix(analyticsDir string) string {
	return "." + filepath.Base(filepath.Clean(analyticsDir)) + ".build-"
}

func newCacheStaging(analyticsDir string) (*cacheStaging, error) {
	parent := filepath.Dir(filepath.Clean(analyticsDir))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, fmt.Errorf("create analytics cache parent: %w", err)
	}
	prefix := cacheStagingPrefix(analyticsDir)
	root, err := os.MkdirTemp(parent, prefix)
	if err != nil {
		return nil, fmt.Errorf("create analytics cache staging directory: %w", err)
	}
	buildID := strings.TrimPrefix(filepath.Base(root), prefix)
	if buildID == "" {
		_ = os.RemoveAll(root)
		return nil, errors.New("create analytics cache staging directory: empty build ID")
	}
	if err := os.WriteFile(
		filepath.Join(root, ".builder-pid"),
		[]byte(strconv.Itoa(os.Getpid())),
		0o600,
	); err != nil {
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("record analytics cache builder process: %w", err)
	}
	return &cacheStaging{root: root, buildID: buildID}, nil
}

func cleanupStaleCacheStaging(analyticsDir string) error {
	parent := filepath.Dir(filepath.Clean(analyticsDir))
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("list analytics cache staging directories: %w", err)
	}
	prefix := cacheStagingPrefix(analyticsDir)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		root := filepath.Join(parent, entry.Name())
		pidData, readErr := os.ReadFile(filepath.Join(root, ".builder-pid"))
		if readErr == nil {
			pid, parseErr := strconv.Atoi(strings.TrimSpace(string(pidData)))
			if parseErr == nil && daemon.ProcessAlive(pid) {
				continue
			}
		}
		if err := os.RemoveAll(root); err != nil {
			return fmt.Errorf(
				"remove abandoned analytics cache staging directory %s: %w",
				entry.Name(),
				err,
			)
		}
	}
	return nil
}

func (s *cacheStaging) cleanup() error {
	if s == nil || s.root == "" {
		return nil
	}
	return os.RemoveAll(s.root)
}

type cachePublishMove struct {
	source      string
	destination string
	dataset     string
	replace     bool
}

type cachePublishPlan struct {
	Append  map[string]bool
	Replace map[string]bool
}

func cachePublishPlanForMode(replaceAll bool) cachePublishPlan {
	plan := cachePublishPlan{
		Append:  make(map[string]bool),
		Replace: make(map[string]bool),
	}
	if replaceAll {
		for _, dataset := range cachepub.RequiredParquetDirs {
			plan.Replace[dataset] = true
		}
		return plan
	}
	for _, dataset := range []string{
		TableMessages,
		"mailbox_state",
		"message_recipients",
		"message_labels",
		TableAttachments,
		identityindex.DatasetActivity,
	} {
		plan.Append[dataset] = true
	}
	for _, dataset := range []string{
		TableParticipants,
		tableParticipantIdentifiers,
		TableLabels,
		"sources",
		TableConversations,
		tableConversationParticipants,
		tableOwnerParticipants,
		tableParticipantClusters,
		tablePersonDisplayNames,
		identityindex.DatasetPeople,
		identityindex.DatasetDomains,
		identityindex.DatasetExploreGroupTotals,
		identityindex.DatasetDomainMembers,
		identityindex.DatasetRelationshipDaily,
		identityindex.DatasetLogicalContributions,
		identityindex.DatasetTemperatureContributions,
		identityindex.DatasetMeetingGroups,
	} {
		plan.Replace[dataset] = true
	}
	return plan
}

// cachePublishedDatasets adds the optional datasets, such as the
// message_records projection, to the datasets every complete cache has.
func cachePublishedDatasets() []string {
	return slices.Concat(cachepub.RequiredParquetDirs, cachepub.OptionalParquetDirs)
}

func (p cachePublishPlan) datasets() []string {
	datasets := make([]string, 0, len(p.Append)+len(p.Replace))
	for _, dataset := range cachePublishedDatasets() {
		if p.Append[dataset] || p.Replace[dataset] {
			datasets = append(datasets, dataset)
		}
	}
	return datasets
}

func planCacheMoves(
	staging *cacheStaging,
	analyticsDir string,
	plan cachePublishPlan,
) ([]cachePublishMove, error) {
	if staging == nil || staging.root == "" || staging.buildID == "" {
		return nil, errors.New("plan analytics cache publication: invalid staging directory")
	}
	var moves []cachePublishMove
	for _, dataset := range plan.datasets() {
		stagedDataset := filepath.Join(staging.root, dataset)
		liveDataset := filepath.Join(analyticsDir, dataset)
		if plan.Replace[dataset] {
			info, err := os.Stat(stagedDataset)
			if err != nil {
				return nil, fmt.Errorf("plan analytics cache publication for %s: %w", dataset, err)
			}
			if !info.IsDir() {
				return nil, fmt.Errorf(
					"plan analytics cache publication for %s: staging path is not a directory",
					dataset,
				)
			}
			moves = append(moves, cachePublishMove{
				source: stagedDataset, destination: liveDataset,
				dataset: dataset, replace: true,
			})
			continue
		}
		if _, err := os.Stat(stagedDataset); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, fmt.Errorf("inspect staged analytics cache dataset %s: %w", dataset, err)
		}
		err := filepath.WalkDir(stagedDataset, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".parquet") {
				return nil
			}
			rel, err := filepath.Rel(stagedDataset, path)
			if err != nil {
				return err
			}
			destination := filepath.Join(
				liveDataset,
				filepath.Dir(rel),
				staging.buildID+"-"+filepath.Base(rel),
			)
			if _, err := os.Lstat(destination); err == nil {
				return fmt.Errorf(
					"analytics cache publication destination already exists: %s",
					destination,
				)
			} else if !os.IsNotExist(err) {
				return fmt.Errorf(
					"inspect analytics cache publication destination %s: %w",
					destination,
					err,
				)
			}
			moves = append(moves, cachePublishMove{
				source: path, destination: destination, dataset: dataset,
			})
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("plan analytics cache publication for %s: %w", dataset, err)
		}
	}
	return moves, nil
}

// syncStagedMoveContents flushes every regular file under a staged
// publication source (a dataset directory for replace moves, a single
// parquet file for append moves), then every directory deepest-first, so
// both file contents AND directory entries (nested partition paths like
// occurred_year=*) are durable before the rename that makes the tree
// visible. File fsync alone is not enough: a crash after the marker commit
// could otherwise lose a nested parquet's directory entry, leaving a
// committed generation missing files the marker vouches for.
func syncStagedMoveContents(source string) error {
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return syncFile(source)
	}
	var directories []string
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			directories = append(directories, path)
			return nil
		}
		return syncFile(path)
	})
	if err != nil {
		return err
	}
	for _, directory := range slices.Backward(directories) {
		if err := atomicfile.SyncDir(directory); err != nil {
			return fmt.Errorf("sync staged directory: %w", err)
		}
	}
	return nil
}

// Flush each directory up to the analytics root once before committing the
// marker. An append can create messages/year=2026, so its entry in messages
// must reach disk too.
func syncDestinationParents(moves []cachePublishMove, analyticsDir string, flushLimit int) error {
	root := filepath.Clean(analyticsDir)
	directories := make(map[string]bool)
	for _, move := range moves {
		for dir := filepath.Dir(move.destination); !directories[dir]; dir = filepath.Dir(dir) {
			directories[dir] = true
			if dir == root {
				break
			}
		}
	}
	var flushes errgroup.Group
	flushes.SetLimit(flushLimit)
	for dir := range directories {
		flushes.Go(func() error { return atomicfile.SyncDir(dir) })
	}
	return flushes.Wait()
}

func publishCache(
	ctx context.Context,
	staging *cacheStaging,
	analyticsDir string,
	plan cachePublishPlan,
	stateData []byte,
) error {
	return publishCacheWithBeforeMarker(ctx, staging, analyticsDir, plan, stateData, nil)
}

func publishCacheWithBeforeMarker(
	ctx context.Context,
	staging *cacheStaging,
	analyticsDir string,
	plan cachePublishPlan,
	stateData []byte,
	beforeMarker func() error,
) error {
	moves, err := planCacheMoves(staging, analyticsDir, plan)
	if err != nil {
		return err
	}
	if buildCacheBeforePublicationMovesHook != nil {
		if err := buildCacheBeforePublicationMovesHook(); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(analyticsDir, 0o755); err != nil {
		return fmt.Errorf("create analytics cache root: %w", err)
	}
	// Rename publishes names, not contents: without flushing the staged
	// files first, a crash after publication could commit a marker that
	// references parquet files whose pages never reached disk.
	// Bound open files by dataset count, even when an append spans many years.
	flushLimit := len(plan.datasets())
	var flushes errgroup.Group
	flushes.SetLimit(flushLimit)
	for _, move := range moves {
		flushes.Go(func() error {
			if err := syncStagedMoveContents(move.source); err != nil {
				return fmt.Errorf("sync staged cache dataset %s: %w", move.dataset, err)
			}
			return nil
		})
	}
	if err := flushes.Wait(); err != nil {
		return err
	}
	var state cachepub.CacheSyncState
	if err := json.Unmarshal(stateData, &state); err != nil {
		return fmt.Errorf("decode cache policy marker: %w", err)
	}
	var authority *store.Store
	if staging.policyDBPath != "" {
		var err error
		authority, err = store.OpenReadOnly(staging.policyDBPath)
		if err != nil {
			return fmt.Errorf("open publication policy authority: %w", err)
		}
		defer func() { _ = authority.Close() }()
		// Waiting behind a policy change must honor the build's cancellation.
		// Nothing committed has changed before the moves below.
		release, err := authority.AcquireSQLiteConversationPolicyFence(ctx, store.ConversationPolicyShared)
		if err != nil {
			return err
		}
		defer release()
	}
	// Readers are excluded only from here on: everything above touched
	// staged files, not the committed generation.
	readerLock, err := CacheBuildFileLock(analyticsDir)
	if err != nil {
		return fmt.Errorf("create cache publish lock: %w", err)
	}
	if err := readerLock.Lock(); err != nil {
		return fmt.Errorf("acquire cache publish lock: %w", err)
	}
	defer func() { _ = readerLock.Unlock() }()

	if authority != nil {
		live, err := authority.ConversationPolicyRevision(ctx)
		if err != nil {
			return err
		}
		if live != state.ConversationPolicyRevision {
			return &cachePolicyRevisionMismatchError{
				staged: state.ConversationPolicyRevision,
				live:   live,
			}
		}
	}
	for _, move := range moves {
		if move.replace {
			if err := os.RemoveAll(move.destination); err != nil {
				return fmt.Errorf("replace cache dataset %s: %w", move.dataset, err)
			}
		} else if err := os.MkdirAll(filepath.Dir(move.destination), 0o755); err != nil {
			return fmt.Errorf("create cache append directory for %s: %w", move.dataset, err)
		}
		if err := atomicfile.Replace(move.source, move.destination); err != nil {
			return fmt.Errorf("publish cache dataset %s: %w", move.dataset, err)
		}
		if cachePublicationAfterMoveHook != nil {
			if err := cachePublicationAfterMoveHook(move.dataset); err != nil {
				return err
			}
		}
	}
	if err := syncDestinationParents(moves, analyticsDir, flushLimit); err != nil {
		return fmt.Errorf("sync published cache datasets: %w", err)
	}
	if beforeMarker != nil {
		if err := beforeMarker(); err != nil {
			return err
		}
	}
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	if err != nil {
		return fmt.Errorf("fingerprint published analytics cache: %w", err)
	}
	state.PublishedAt = time.Now().UTC()
	state.DatasetFingerprint = fingerprint
	stateData, err = json.Marshal(state, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode committed cache sync state: %w", err)
	}
	return commitCacheMarker(analyticsDir, stateData)
}

func commitCacheMarker(analyticsDir string, stateData []byte) error {
	if err := BuildCacheWriteStateFile(cachepub.CacheStatePath(analyticsDir), stateData, 0o600); err != nil {
		return fmt.Errorf("commit cache marker: %w", err)
	}
	return nil
}
