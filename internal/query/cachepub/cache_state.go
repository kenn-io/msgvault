// Package cachepub coordinates publication and validation of the analytics cache.
package cachepub

import (
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
)

// CacheSchemaVersion is the sole schema compatibility version shared by the
// cache publisher and analytical readers. Version 15 adds the compact
// relationship activity, people, domain, and daily read model; version 16
// adds has_attachments to the relationship activity dataset; version 17 adds
// the envelope address snapshot (email_address) to message_recipients; version
// 18 adds participant-directory revision tracking; version 19 exports
// attachment_metadata for raw attachment queries; version 20 rebuilds
// relationship activity with message-relative owner attribution; version 21
// preserves the exact message-relative owner participant in message Parquet;
// version 22 adds message_type to logical relationship activity and derived
// meeting_count fields to relationship people and their source rollups;
// version 23 adds typed search primitives to relationship people for bounded,
// explainable contact completion without reopening archive tables; version 24
// adds graph-relative current and annual relationship temperature summaries to
// the compact relationship people dataset; version 25 adds the scalar list_id
// message dimension; version 26 adds envelope_address (the header address as
// recorded, NULL when absent) to message_recipients and makes email_address
// the resolved recipient address (envelope, else participant), never an empty
// string. Version 27 adds curated person display names.
// Version 28 projects RFC Message-ID into every messages cache shard.
// Version 29 persists compact logical and temperature contributions so
// incremental builds can update them without rescanning expanded activity.
// Version 30 stores direct activity edges and expands conversation membership
// from the current roster when queried.
// Version 31 adds the message account_address and account_path projection.
// Version 32 marks merged archive-only messages so deletion preflight counts
// only messages that can still be deleted from their source.
// Version 33 flags unsent messages in the relationship activity dataset.
// Version 34 carries hidden_text_present in message rows.
// Version 35 excludes unlinked calendar rooms from derived people and domains.
// Schema bumps force a full rebuild before readers use an older publication,
// so committed caches never mix shards of different shapes.
// Version 36 rebuilds sender projections for relayed authors.
// Version 37 retains email invitation edges while marking them as non-activity.
// Version 38 stores resolved meeting groups and each person's owning transcript for meeting counts.
// Version 39 groups attendance after filtering and rebuilds relationship counts.
// Version 40 retains conversation tiers, fences live policy publications, and
// filters exported participant identity values by Full-room or independent
// support, so older publications must be rebuilt to remove values that were
// only available from Cold rooms.
// Version 41 normalizes offset-bearing SQLite sent_at timestamps (such as
// legacy Google Calendar events) to UTC during cache export, so older
// publications must be rebuilt to correct offset-shifted event times and buckets.
// Version 42 adds the mailbox_state dataset for provider Inbox and read filters.
// Version 43 adds the message_records projection of schema.org mail records.
// Version 44 exports participant values only with per-value room support, so
// older publications must be rebuilt to drop values only a Cold room supported.
// Version 46 adds cached domain membership.
// Version 47 re-extracts mail records so merchant prefers the provider.
// Version 48 re-reads mail records for Gmail's hotel and invoice field names.
// Version 49 stores the domains of a very large conversation once instead of per
// message.
// Version 50 rebuilds mail records with linked JSON-LD fields.
// Version 51 stores both directions of each chat in relationship contributions.
const CacheSchemaVersion = 51

// CacheSyncState is the commit marker written after a complete analytics
// cache publication. SQLite remains authoritative; these watermarks only
// describe the Parquet snapshot that readers may use.
type CacheSyncState struct {
	LastMessageID          int64     `json:"last_message_id"`
	LastSyncAt             time.Time `json:"last_sync_at"`
	SchemaVersion          int       `json:"schema_version,omitzero"`
	LastCompletedSyncRunID int64     `json:"last_completed_sync_run_id,omitzero"`
	LastCacheAdditionCount int64     `json:"last_cache_addition_count,omitzero"`
	LastCacheUpdateCount   int64     `json:"last_cache_update_count,omitzero"`
	// ArchivedMessageCount counts physical rows, including Cold, for export repair.
	ArchivedMessageCount int64 `json:"archived_message_count"`
	// LastRelatedChangeSeq is the highest child-row journal entry represented
	// by this committed publication. The journal is written transactionally
	// with SQLite mutations and advances only after marker-last publication.
	LastRelatedChangeSeq int64 `json:"last_related_change_seq,omitzero"`
	// ConversationPolicyRevision identifies the Full/Cold eligibility snapshot.
	ConversationPolicyRevision int64 `json:"conversation_policy_revision,omitzero"`
	IdentityRevision           int64 `json:"identity_revision,omitzero"`
	// DerivedDataRevision tracks offline repairs that rewrite existing
	// message, snippet, search, or attachment facts. Those rows are already
	// inside the committed message ID boundary, so drift requires a full cache
	// rebuild rather than an incremental append.
	DerivedDataRevision int64 `json:"derived_data_revision,omitzero"`
	// AccountIdentityRevision tracks identity mutations that invalidate
	// baked message data — confirming or removing a "me" address, and
	// participant merges (which repoint messages.sender_id) — separately
	// from IdentityRevision (which also covers plain participant
	// link/unlink). These changes invalidate the message-baked is_from_me
	// flag, which the lightweight identity-only refresh does not re-derive,
	// so this field must only advance on a full rebuild — see
	// cacheops.RefreshIdentityDatasets.
	AccountIdentityRevision int64 `json:"account_identity_revision,omitzero"`
	// ParticipantIdentifierRevision tracks identifier row and classification
	// changes. Identifiers bake into the identity directory datasets
	// (participant_identifiers, relationship_people search values) but not
	// into per-row activity facts, so drift here alone is repaired by the
	// derived-dataset refresh and never forces a full rebuild.
	ParticipantIdentifierRevision int64 `json:"participant_identifier_revision,omitzero"`
	// ParticipantDisplayNameRevision tracks participant display-name changes.
	// Display names bake into participants.parquet and the relationship_people
	// labels/search values, but not into message facts, so drift here is
	// repaired by the derived-dataset refresh without rewriting message
	// shards.
	ParticipantDisplayNameRevision int64 `json:"participant_display_name_revision,omitzero"`
	// PersonDisplayNameRevision tracks curated names in replaceable derived datasets.
	PersonDisplayNameRevision int64     `json:"person_display_name_revision,omitzero"`
	PublishedAt               time.Time `json:"published_at"`
	DatasetFingerprint        string    `json:"dataset_fingerprint"`
	// FullRebuildRequired marks an overlapping sync on a legacy archive without
	// a child-row repair journal. Later children may be absent for parents inside
	// LastMessageID, so no append can safely repair that publication. Journaled
	// archives instead retain their snapshot watermarks for normal catch-up.
	FullRebuildRequired bool `json:"full_rebuild_required,omitempty"`

	ConversationParticipantsFingerprint string `json:"conversation_participants_fingerprint,omitempty"`
	// ConversationTypesFingerprint hashes (id, conversation_type, title) for
	// every conversation inside the committed message watermark. Both metadata
	// fields are mutable and bake into cache datasets that incremental builds
	// otherwise never revisit; this fingerprint detects that drift.
	ConversationTypesFingerprint string                          `json:"conversation_types_fingerprint,omitempty"`
	UnsentFingerprint            string                          `json:"unsent_fingerprint,omitempty"`
	Stats                        identityindex.CacheStatsSummary `json:"stats"`
}

type CacheReadiness string

const (
	CacheAbsent      CacheReadiness = "absent"
	CacheReady       CacheReadiness = "ready"
	CacheInterrupted CacheReadiness = "interrupted"
	CacheStaleSchema CacheReadiness = "stale_schema"
	CacheDrifted     CacheReadiness = "drifted"
)

var (
	ErrCacheUnavailable  = errors.New("analytics cache unavailable")
	ErrInvalidCacheState = errors.New("invalid analytics cache state")
)

// CacheUnavailableError preserves the named readiness reason while remaining
// compatible with errors.Is(err, ErrCacheUnavailable).
type CacheUnavailableError struct {
	Readiness CacheReadiness
}

func (e *CacheUnavailableError) Error() string {
	return fmt.Sprintf("%s: cache is %s", ErrCacheUnavailable, e.Readiness)
}

func (e *CacheUnavailableError) Unwrap() error { return ErrCacheUnavailable }

// Revision identifies one committed cache publication. It intentionally uses
// only commit-marker fields, never ambient filesystem state.
func (s CacheSyncState) Revision() string {
	payload := fmt.Sprintf("v=%d|message=%d|watermark=%s|run=%d|add=%d|update=%d|related=%d|identity=%d|derived_data=%d|account_identity=%d|participant_identifier=%d|participant_display_name=%d|person_display_name=%d|conversation_policy=%d|published=%s",
		s.SchemaVersion,
		s.LastMessageID,
		s.LastSyncAt.UTC().Format(time.RFC3339Nano),
		s.LastCompletedSyncRunID,
		s.LastCacheAdditionCount,
		s.LastCacheUpdateCount,
		s.LastRelatedChangeSeq,
		s.IdentityRevision,
		s.DerivedDataRevision,
		s.AccountIdentityRevision,
		s.ParticipantIdentifierRevision,
		s.ParticipantDisplayNameRevision,
		s.PersonDisplayNameRevision,
		s.ConversationPolicyRevision,
		s.PublishedAt.UTC().Format(time.RFC3339Nano),
	)
	return fmt.Sprintf("cache-%x", sha256.Sum256([]byte(payload)))
}

func CacheStatePath(analyticsDir string) string {
	return filepath.Join(analyticsDir, "_last_sync.json")
}

func ReadCacheSyncState(analyticsDir string) (CacheSyncState, error) {
	data, err := os.ReadFile(CacheStatePath(analyticsDir))
	if err != nil {
		return CacheSyncState{}, err
	}
	var state CacheSyncState
	if err := json.Unmarshal(data, &state); err != nil {
		return CacheSyncState{}, fmt.Errorf("%w: %w", ErrInvalidCacheState, err)
	}
	return state, nil
}

// InspectDatasetFingerprint indirects CacheDatasetFingerprint for readiness
// inspection so tests can count full fingerprint walks. Production code never
// replaces it.
var InspectDatasetFingerprint = CacheDatasetFingerprint

// InspectCacheMarkerReadiness checks the marker without walking Parquet files.
// Serving paths use it for freshness decisions; DuckDBEngine validates the
// committed files before executing a query.
func InspectCacheMarkerReadiness(analyticsDir string) (CacheReadiness, error) {
	info, err := os.Stat(analyticsDir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return CacheAbsent, nil
	case err != nil:
		return "", fmt.Errorf("inspect analytics cache root: %w", err)
	case !info.IsDir():
		return "", fmt.Errorf("inspect analytics cache root: %s is not a directory", analyticsDir)
	}
	state, err := ReadCacheSyncState(analyticsDir)
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, ErrInvalidCacheState):
		return CacheInterrupted, nil
	case err != nil:
		return "", fmt.Errorf("read analytics cache state: %w", err)
	}
	if state.LastSyncAt.IsZero() || state.PublishedAt.IsZero() || state.DatasetFingerprint == "" {
		return CacheInterrupted, nil
	}
	if state.SchemaVersion != CacheSchemaVersion {
		return CacheStaleSchema, nil
	}
	return CacheReady, nil
}

// InspectCacheReadiness classifies only committed live cache paths. Sibling
// staging directories are deliberately outside analyticsDir and never enter
// this inspection.
//
// This is the full-cost integrity check: it walks and stats every Parquet
// shard to compare against the marker's DatasetFingerprint. Per-query readers
// use DuckDBEngine.validateCommittedCache, which memoizes this inspection and
// reruns it only when the commit marker or the shard stat signature changes.
func InspectCacheReadiness(analyticsDir string) (CacheReadiness, error) {
	info, err := os.Stat(analyticsDir)
	switch {
	case err == nil && !info.IsDir():
		return "", fmt.Errorf("inspect analytics cache root: %s is not a directory", analyticsDir)
	case errors.Is(err, os.ErrNotExist):
		return CacheAbsent, nil
	case err != nil:
		return "", fmt.Errorf("inspect analytics cache root: %w", err)
	}

	anyParquet := false
	complete := true
	for _, dataset := range RequiredParquetDirs {
		hasParquet, err := datasetHasParquet(analyticsDir, dataset)
		if err != nil {
			return "", fmt.Errorf("inspect analytics cache dataset %s: %w", dataset, err)
		}
		anyParquet = anyParquet || hasParquet
		complete = complete && hasParquet
	}

	state, err := ReadCacheSyncState(analyticsDir)
	switch {
	case err == nil:
		if state.LastSyncAt.IsZero() {
			return CacheInterrupted, nil
		}
		if state.SchemaVersion != CacheSchemaVersion {
			return CacheStaleSchema, nil
		}
		if !complete {
			return CacheInterrupted, nil
		}
		if state.PublishedAt.IsZero() || state.DatasetFingerprint == "" {
			return CacheInterrupted, nil
		}
		fingerprint, fingerprintErr := InspectDatasetFingerprint(analyticsDir)
		if fingerprintErr != nil {
			return "", fingerprintErr
		}
		if fingerprint != state.DatasetFingerprint {
			return CacheDrifted, nil
		}
		return CacheReady, nil
	case errors.Is(err, os.ErrNotExist):
		if !anyParquet {
			return CacheAbsent, nil
		}
		return CacheInterrupted, nil
	case errors.Is(err, ErrInvalidCacheState):
		return CacheInterrupted, nil
	default:
		return "", fmt.Errorf("read analytics cache state: %w", err)
	}
}

// CacheDatasetFingerprint records the committed dataset file set. It covers
// names, sizes, and modification times for every Parquet file without reading
// archive content into memory. An optional dataset may be absent, but files
// that vanish after publication still change the fingerprint.
func CacheDatasetFingerprint(analyticsDir string) (string, error) {
	var records []string
	for _, dataset := range slices.Concat(RequiredParquetDirs, OptionalParquetDirs) {
		root := filepath.Join(analyticsDir, dataset)
		if slices.Contains(OptionalParquetDirs, dataset) {
			if _, err := os.Stat(root); errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".parquet") {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return fmt.Errorf("read analytics dataset file info: %w", err)
			}
			rel, err := filepath.Rel(analyticsDir, path)
			if err != nil {
				return err
			}
			records = append(records, fmt.Sprintf("%s|%d|%d", filepath.ToSlash(rel), info.Size(), info.ModTime().UnixNano()))
			return nil
		})
		if err != nil {
			return "", fmt.Errorf("fingerprint analytics dataset %s: %w", dataset, err)
		}
	}
	sort.Strings(records)
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(strings.Join(records, "\n")))), nil
}

func datasetHasParquet(analyticsDir, dataset string) (bool, error) {
	datasetDir := filepath.Join(analyticsDir, dataset)
	found := false
	err := filepath.WalkDir(datasetDir, func(_ string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ".parquet") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return found, err
}
