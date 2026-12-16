package cmd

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

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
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
		for _, dataset := range query.RequiredParquetDirs {
			plan.Replace[dataset] = true
		}
		return plan
	}
	for _, dataset := range []string{
		tableMessages,
		"mailbox_state",
		"message_recipients",
		"message_labels",
		tableAttachments,
		identityindex.DatasetActivity,
	} {
		plan.Append[dataset] = true
	}
	for _, dataset := range []string{
		tableParticipants,
		tableParticipantIdentifiers,
		tableLabels,
		"sources",
		tableConversations,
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
	return slices.Concat(query.RequiredParquetDirs, query.OptionalParquetDirs)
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

// syncDestinationParents flushes the renamed destination's parent directory
// and every ancestor up to (and including) the analytics root. Append
// publications MkdirAll new partition paths (e.g. messages/year=2026), and
// syncing only the immediate parent would leave the new directory's own
// entry in ITS parent undurable — a crash could then drop the whole
// partition while the committed marker survives.
func syncDestinationParents(destination, analyticsDir string) error {
	root := filepath.Clean(analyticsDir)
	for dir := filepath.Dir(filepath.Clean(destination)); ; dir = filepath.Dir(dir) {
		if err := atomicfile.SyncDir(dir); err != nil {
			return fmt.Errorf("sync destination parent: %w", err)
		}
		if dir == root || dir == filepath.Dir(dir) {
			return nil
		}
	}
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
	for _, move := range moves {
		if err := syncStagedMoveContents(move.source); err != nil {
			return fmt.Errorf("sync staged cache dataset %s: %w", move.dataset, err)
		}
	}
	var state query.CacheSyncState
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
	readerLock, err := cacheBuildFileLock(analyticsDir)
	if err != nil {
		return fmt.Errorf("create cache publish lock: %w", err)
	}
	if err := readerLock.Lock(); err != nil {
		return fmt.Errorf("acquire cache publish lock: %w", err)
	}
	defer func() { _ = readerLock.Unlock() }()

	if authority != nil {
		grouping, err := store.ConversationGroupingRevision(ctx, authority.DB())
		if err != nil {
			return err
		}
		if grouping != state.ConversationGroupingRevision {
			return fmt.Errorf("conversation grouping changed during cache build (%d to %d); retry", state.ConversationGroupingRevision, grouping)
		}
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
		if err := syncDestinationParents(move.destination, analyticsDir); err != nil {
			return fmt.Errorf("sync published cache dataset %s: %w", move.dataset, err)
		}
		if cachePublicationAfterMoveHook != nil {
			if err := cachePublicationAfterMoveHook(move.dataset); err != nil {
				return err
			}
		}
	}
	if beforeMarker != nil {
		if err := beforeMarker(); err != nil {
			return err
		}
	}
	fingerprint, err := query.CacheDatasetFingerprint(analyticsDir)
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
	if err := buildCacheWriteStateFile(query.CacheStatePath(analyticsDir), stateData, 0o600); err != nil {
		return fmt.Errorf("commit cache marker: %w", err)
	}
	return nil
}
