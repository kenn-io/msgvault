package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

// ErrDerivedRefreshRequiresFullBuild means the committed fact snapshot cannot
// safely support a derived-only refresh. Callers should run a full rebuild.
var ErrDerivedRefreshRequiresFullBuild = errors.New(
	"derived cache refresh requires a full rebuild",
)

var derivedPublishBeforeMarkerHook func() error

// derivedRefreshBeforeSnapshotHook is a deterministic test seam for writes
// that commit after a staleness check selects a refresh but before the refresh
// pins its source snapshot.
var derivedRefreshBeforeSnapshotHook func()

func refreshDerivedDatasetsOnly(
	ctx context.Context,
	dbPath, analyticsDir string,
	repairRelated bool,
	builderOverrides ...duckdbutil.BuilderOverrides,
) (result *buildResult, buildErr error) {
	readiness, err := query.InspectCacheReadiness(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("%w: inspect committed cache: %w",
			ErrDerivedRefreshRequiresFullBuild, err)
	}
	if readiness != query.CacheReady {
		return nil, fmt.Errorf("%w: cache is %s",
			ErrDerivedRefreshRequiresFullBuild, readiness)
	}
	state, err := query.ReadCacheSyncState(analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("%w: read committed marker: %w",
			ErrDerivedRefreshRequiresFullBuild, err)
	}
	if state.SchemaVersion != query.CacheSchemaVersion {
		return nil, fmt.Errorf("%w: cache schema v%d, need v%d",
			ErrDerivedRefreshRequiresFullBuild,
			state.SchemaVersion,
			query.CacheSchemaVersion,
		)
	}

	if err := cleanupStaleCacheStaging(analyticsDir); err != nil {
		return nil, err
	}
	staging, err := newCacheStaging(analyticsDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = staging.cleanup() }()
	staging.policyDBPath = dbPath

	st, err := store.OpenContext(ctx, dbPath)
	if err != nil {
		return nil, fmt.Errorf("open store for derived cache refresh: %w", err)
	}
	policyRevision, err := st.ConversationPolicyRevision(ctx)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	if policyRevision != state.ConversationPolicyRevision {
		_ = st.Close()
		return nil, fmt.Errorf("%w: conversation policy changed", ErrDerivedRefreshRequiresFullBuild)
	}
	identityRevision, err := st.IdentityRevision()
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read identity revision: %w", err)
	}
	derivedDataRevision, err := st.DerivedDataRevisionContext(ctx)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read derived-data revision: %w", err)
	}
	if derivedDataRevision != state.DerivedDataRevision {
		relatedOnly, relatedErr := st.RelatedDerivedRevisionsOnly(ctx,
			state.DerivedDataRevision, derivedDataRevision)
		if relatedErr != nil {
			_ = st.Close()
			return nil, fmt.Errorf("classify derived-data revision: %w", relatedErr)
		}
		if !repairRelated || !relatedOnly {
			_ = st.Close()
			return nil, fmt.Errorf("%w: derived-data revision changed",
				ErrDerivedRefreshRequiresFullBuild)
		}
	}
	accountIdentityRevision, err := st.AccountIdentityRevision()
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read account identity revision: %w", err)
	}
	if accountIdentityRevision != state.AccountIdentityRevision {
		_ = st.Close()
		return nil, fmt.Errorf("%w: account identity revision changed",
			ErrDerivedRefreshRequiresFullBuild)
	}
	participantIdentifierRevision, err := st.ParticipantIdentifierRevisionContext(ctx)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read participant identifier revision: %w", err)
	}
	participantDisplayNameRevision, err := st.ParticipantDisplayNameRevision()
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read participant display-name revision: %w", err)
	}
	personDisplayNameRevision, err := st.PersonDisplayNameRevision()
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read person display-name revision: %w", err)
	}
	clusters, err := st.ParticipantClusters(ctx)
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("read participant clusters: %w", err)
	}
	if err := st.Close(); err != nil {
		return nil, fmt.Errorf("close identity store: %w", err)
	}

	spillDir := filepath.Join(staging.root, "duckdb-tmp")
	policy := duckdbutil.BuilderPolicyWithOverrides(
		spillDir,
		firstBuilderOverrides(builderOverrides),
	)
	defer func() { buildErr = duckdbutil.BuilderError(buildErr, policy) }()
	duckDB, err := duckdbutil.Open(ctx, policy)
	if err != nil {
		return nil, fmt.Errorf("open bounded DuckDB for derived refresh: %w", err)
	}
	defer func() { _ = duckDB.Close() }()
	textRepairs := &cacheTextRepairs{}
	if err := registerCacheTextFunctions(ctx, duckDB, textRepairs); err != nil {
		return nil, err
	}

	if derivedRefreshBeforeSnapshotHook != nil {
		derivedRefreshBeforeSnapshotHook()
	}
	sourceSnapshot, err := openCacheSourceSnapshot(ctx, duckDB, dbPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sourceSnapshot.Close() }()
	var snapshotPolicyRevision int64
	if err := sourceSnapshot.QueryRowContext(ctx, `SELECT COALESCE((SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key='conversation_policy_revision'),0)`).Scan(&snapshotPolicyRevision); err != nil {
		return nil, err
	}
	if snapshotPolicyRevision != state.ConversationPolicyRevision {
		return nil, fmt.Errorf("%w: conversation policy changed during refresh", ErrDerivedRefreshRequiresFullBuild)
	}
	state.ConversationPolicyRevision = snapshotPolicyRevision
	grouping, err := store.ConversationGroupingRevision(ctx, sourceSnapshot)
	if err != nil {
		return nil, err
	}

	datasets := []string{
		"cache_unsent_messages",
		"conversation_policy", "sources", "conversation_replacements",
		tableMessages,
		"message_recipients",
		tableConversations,
		tableConversationParticipants,
		"account_identities",
		tableParticipants,
		tableParticipantIdentifiers,
		"persons", "person_participants",
		"person_contact_points", "participant_contact_observations",
		"participant_contact_observation_conversations", "communication_services",
		cacheExportParticipants, cacheExportParticipantIdentifiers,
	}
	var relatedChangeSeq int64
	var relatedKinds relatedChangeKinds
	if repairRelated {
		// Check message changes in the same snapshot used to repair child rows.
		// Changed facts and uncached messages need a full repair.
		counters, err := readCacheSyncCountersContext(ctx, sourceSnapshot)
		if err != nil {
			return nil, fmt.Errorf("read related-refresh sync counters: %w", err)
		}
		if counters.updates != state.LastCacheUpdateCount {
			return nil, fmt.Errorf("%w: sync counters require a full repair",
				ErrDerivedRefreshRequiresFullBuild)
		}
		state.LastCacheAdditionCount = counters.additions
		if err := sourceSnapshot.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence
			WHERE name = 'cache_related_change_journal'), 0)`).Scan(&relatedChangeSeq); err != nil {
			return nil, fmt.Errorf("read related-change boundary: %w", err)
		}
		if err := inspectRelatedSnapshotColumns(ctx, sourceSnapshot); err != nil {
			return nil, err
		}
		// The CSV fallback closes its SQLite transaction during preparation.
		// Read journal metadata while that snapshot is still available.
		relatedKinds, err = inspectRelatedChangeKinds(ctx, sourceSnapshot,
			state.LastRelatedChangeSeq, relatedChangeSeq, state.LastMessageID)
		if err != nil {
			return nil, err
		}
		if relatedKinds.other {
			return nil, fmt.Errorf("%w: unsupported related-row journal dataset",
				ErrDerivedRefreshRequiresFullBuild)
		}
		if err := verifyRelatedOnlyAdditions(ctx, sourceSnapshot, state); err != nil {
			return nil, err
		}
	}
	relatedExports := make(map[string]int64)
	relatedReplacements := make(map[string]bool)
	// This refresh republishes conversations, whose titles feed credential
	// detection, so records of messages in changed conversations and of
	// journaled body or attachment edits are read again. Stage from
	// primary-key body reads before CSV preparation closes the source
	// snapshot.
	recordsRefresh := mailRecordsRefresh{
		KeepThrough:  state.LastMessageID,
		Since:        state.LastSyncAt,
		JournalAfter: state.LastRelatedChangeSeq,
	}
	if repairRelated && relatedChangeSeq < state.LastRelatedChangeSeq {
		recordsRefresh = mailRecordsRefresh{Reason: "related-change journal reset"}
	}
	recordsChanged, err := stageMailRecords(ctx, sourceSnapshot, analyticsDir, recordsRefresh, state.LastMessageID)
	if err != nil {
		return nil, err
	}
	if recordsChanged {
		relatedReplacements[tableMessageRecords] = true
	}
	for dataset, changed := range relatedKinds.datasets() {
		if changed {
			relatedExports[dataset] = 0
			datasets = append(datasets, dataset)
			relatedReplacements[dataset] = true
		}
	}
	if err := stageMeetingGroups(ctx, sourceSnapshot, state.LastMessageID); err != nil {
		return nil, err
	}
	if err := sourceSnapshot.PrepareDatasets(ctx, state.LastMessageID, datasets...); err != nil {
		return nil, err
	}
	exportDB := sourceSnapshot.DuckDB()
	if recordsChanged {
		if err := exportMailRecords(ctx, sourceSnapshot, cacheExport{root: staging.root}); err != nil {
			return nil, err
		}
	}
	groupPath := strings.ReplaceAll(filepath.ToSlash(filepath.Join(analyticsDir, identityindex.DatasetMeetingGroups, "*.parquet")), "'", "''")
	var meetingGroupsChanged bool
	groupDiff := `SELECT EXISTS ((SELECT message_id, group_id FROM tmp_meeting_groups EXCEPT SELECT message_id, group_id FROM read_parquet('` + groupPath + `')) UNION ALL (SELECT message_id, group_id FROM read_parquet('` + groupPath + `') EXCEPT SELECT message_id, group_id FROM tmp_meeting_groups))`
	if err := exportDB.QueryRowContext(ctx, groupDiff).Scan(&meetingGroupsChanged); err != nil {
		return nil, fmt.Errorf("compare meeting groups: %w", err)
	}

	conversationFingerprint, err := fingerprintConversationParticipantsFromSnapshot(
		ctx,
		exportDB,
		state.LastMessageID,
	)
	if err != nil {
		return nil, err
	}
	typesFingerprint, err := fingerprintConversationTypesFromSnapshot(
		ctx,
		exportDB,
		state.LastMessageID,
	)
	if err != nil {
		return nil, err
	}

	unsentFingerprint, err := stageUnsentMessages(ctx, sourceSnapshot, state.LastMessageID)
	if err != nil {
		return nil, err
	}

	// Applying and undoing links between builds can restore identical
	// metadata. Publish the new navigation revision in that case too.
	typesChanged := typesFingerprint != state.ConversationTypesFingerprint || grouping != state.ConversationGroupingRevision
	state.ConversationGroupingRevision = grouping
	if !repairRelated && !recordsChanged && !meetingGroupsChanged && identityRevision == state.IdentityRevision &&
		participantIdentifierRevision == state.ParticipantIdentifierRevision &&
		participantDisplayNameRevision == state.ParticipantDisplayNameRevision &&
		personDisplayNameRevision == state.PersonDisplayNameRevision &&
		conversationFingerprint == state.ConversationParticipantsFingerprint &&
		!typesChanged &&
		unsentFingerprint == state.UnsentFingerprint {
		// Nothing the derived datasets read has changed (the account-identity
		// revision was already verified equal above). Republishing would only
		// advance PublishedAt, invalidating readers' cache revision — and with
		// it active pagination cursors — for no analytical difference.
		return &buildResult{OutputDir: analyticsDir, IdentityOnly: true, Skipped: true}, nil
	}
	if repairRelated && !meetingGroupsChanged && !relatedKinds.recipients && !relatedKinds.attachments &&
		identityRevision == state.IdentityRevision &&
		participantIdentifierRevision == state.ParticipantIdentifierRevision &&
		participantDisplayNameRevision == state.ParticipantDisplayNameRevision &&
		personDisplayNameRevision == state.PersonDisplayNameRevision &&
		conversationFingerprint == state.ConversationParticipantsFingerprint &&
		!typesChanged &&
		unsentFingerprint == state.UnsentFingerprint {
		// Labels do not enter relationship_activity or Explore group totals.
		// Publish their child rows and marker directly, avoiding a scan of the
		// expanded relationship population for a small metadata correction.
		if err := exportRelatedDatasets(ctx, exportDB, sourceSnapshot,
			state.LastMessageID, cacheExport{root: staging.root}, relatedExports); err != nil {
			return nil, err
		}
		if err := refreshRelatedCacheStats(ctx, exportDB, &state, relatedKinds); err != nil {
			return nil, err
		}
		if err := sourceSnapshot.Close(); err != nil {
			return nil, fmt.Errorf("close SQLite related-refresh snapshot: %w", err)
		}
		state.DerivedDataRevision = derivedDataRevision
		state.LastRelatedChangeSeq = relatedChangeSeq
		plan := cachePublishPlan{
			Append:  map[string]bool{},
			Replace: relatedReplacements,
		}
		if err := publishDerivedCache(ctx, staging, analyticsDir, plan, state); err != nil {
			return nil, err
		}
		reportCacheTextRepairs(os.Stderr, textRepairs)
		warnRelatedChangePrune(ctx, dbPath, relatedChangeSeq, derivedDataRevision)
		return &buildResult{OutputDir: analyticsDir, IdentityOnly: true}, nil
	}

	derivedCopy := func(table, selectSQL string) error {
		return copyParquet(ctx, exportDB, filepath.Join(staging.root, table), table+".parquet", selectSQL)
	}
	if err := derivedCopy(tableOwnerParticipants, ownerParticipantsSelectSQL(
		sourceSnapshot.identityPresenceSQL("email_address", "primary_email_present"))); err != nil {
		return nil, fmt.Errorf("export derived owner participants: %w", err)
	}
	if err := stageParticipantClusters(ctx, exportDB, clusters); err != nil {
		return nil, err
	}
	if err := derivedCopy(tableParticipantClusters, participantClustersSelectSQL); err != nil {
		return nil, fmt.Errorf("export derived participant clusters: %w", err)
	}
	conversationChanged :=
		conversationFingerprint != state.ConversationParticipantsFingerprint
	if conversationChanged {
		if err := derivedCopy(tableConversationParticipants, conversationParticipantsSelectSQL(state.LastMessageID)); err != nil {
			return nil, fmt.Errorf("export derived conversation participants: %w", err)
		}
	}
	displayNamesChanged :=
		participantDisplayNameRevision != state.ParticipantDisplayNameRevision
	identityChanged := identityRevision != state.IdentityRevision
	identifierProjectionChanged :=
		participantIdentifierRevision != state.ParticipantIdentifierRevision ||
			displayNamesChanged ||
			identityChanged ||
			(repairRelated && relatedKinds.recipients)
	if identifierProjectionChanged {
		// The directory rebuild reads identifier values from the
		// participant_identifiers base dataset (relationship_people search
		// values and label fallbacks). Recipient history, saved contact points
		// (which bump participant_display_name_revision), and person links
		// (which bump identity_revision) also control email/phone alias
		// eligibility, so any of those changes must re-stage this projection
		// even when the identifier mapping revision did not change.
		if err := derivedCopy(tableParticipantIdentifiers, sourceSnapshot.participantIdentifiersExportSelectSQL()); err != nil {
			return nil, fmt.Errorf("export derived participant identifiers: %w", err)
		}
	}
	participantProjectionChanged := identifierProjectionChanged
	if participantProjectionChanged {
		// Participant identifiers can create participant rows, and display-name
		// mutations change the row already present in participants.parquet. Recipient
		// evidence and person links can also change value eligibility without
		// advancing either revision: a link can back a cold-room email with the
		// person's saved contact point. Those changes refresh the same base dataset.
		if err := derivedCopy(tableParticipants, sourceSnapshot.participantsExportSelectSQL()); err != nil {
			return nil, fmt.Errorf("export derived participants: %w", err)
		}
	}
	personDisplayNamesChanged := personDisplayNameRevision != state.PersonDisplayNameRevision
	if personDisplayNamesChanged || identityChanged {
		if err := derivedCopy(tablePersonDisplayNames, sourceSnapshot.personDisplayNamesExportSelectSQL()); err != nil {
			return nil, fmt.Errorf("export derived person_display_names: %w", err)
		}
	}
	if typesChanged {
		// The index rebuild reads conversation_type from the conversations
		// base dataset, and the analytical view joins it live — both must
		// see the current types, so the dataset is re-staged and republished
		// alongside the derived index.
		if err := derivedCopy(tableConversations, sourceSnapshot.conversationsExportSelectSQL(state.LastMessageID)); err != nil {
			return nil, fmt.Errorf("export derived conversations: %w", err)
		}
	}
	if repairRelated {
		if err := exportRelatedDatasets(ctx, exportDB, sourceSnapshot, state.LastMessageID, cacheExport{root: staging.root}, relatedExports); err != nil {
			return nil, err
		}
		if err := refreshRelatedCacheStats(ctx, exportDB, &state, relatedKinds); err != nil {
			return nil, err
		}
	}

	derived, err := identityindex.Build(ctx, exportDB, identityindex.BuildOptions{
		Mode:           identityindex.ModeIndexOnly,
		UnsentMessages: "tmp_unsent_messages",
		MeetingGroups:  "tmp_meeting_groups",
		CommittedRoot:  analyticsDir,
		StagedBaseRoot: staging.root,
		OutputRoot:     staging.root,
		EffectiveAt:    state.LastSyncAt,
		Progress:       reportIdentityBuildProgress,
	})
	if err != nil {
		return nil, fmt.Errorf("build derived identity index: %w", err)
	}
	reportRelationshipActivityStats(derived.Activity)
	if derived.ConversationParticipantsFingerprint != conversationFingerprint {
		return nil, errors.New("derived conversation participant fingerprint changed during build")
	}
	if err := sourceSnapshot.Close(); err != nil {
		return nil, fmt.Errorf("close SQLite derived-refresh snapshot: %w", err)
	}

	state.IdentityRevision = identityRevision
	if repairRelated {
		state.DerivedDataRevision = derivedDataRevision
	}
	state.ParticipantIdentifierRevision = participantIdentifierRevision
	state.ParticipantDisplayNameRevision = participantDisplayNameRevision
	state.PersonDisplayNameRevision = personDisplayNameRevision
	state.ConversationParticipantsFingerprint = conversationFingerprint
	state.ConversationTypesFingerprint = typesFingerprint
	state.UnsentFingerprint = unsentFingerprint
	if repairRelated {
		state.LastRelatedChangeSeq = relatedChangeSeq
	}
	// The message snapshot remains unchanged; child-row statistics were
	// refreshed above when their source rows changed.
	plan := derivedCachePublishPlan(
		conversationChanged,
		typesChanged,
		identifierProjectionChanged,
		participantProjectionChanged,
		personDisplayNamesChanged || identityChanged,
	)
	if repairRelated {
		for dataset := range relatedReplacements {
			plan.Replace[dataset] = true
		}
	}
	if recordsChanged {
		plan.Replace[tableMessageRecords] = true
	}

	if err := publishDerivedCache(ctx, staging, analyticsDir, plan, state); err != nil {
		return nil, err
	}
	reportCacheTextRepairs(os.Stderr, textRepairs)
	if repairRelated {
		warnRelatedChangePrune(ctx, dbPath, relatedChangeSeq, derivedDataRevision)
	}
	return &buildResult{OutputDir: analyticsDir, IdentityOnly: true}, nil
}

func fingerprintConversationParticipantsFromSnapshot(
	ctx context.Context,
	db sqlRunner,
	lastMessageID int64,
) (string, error) {
	rows, err := db.QueryContext(ctx, conversationParticipantsSelectSQL(lastMessageID)+" ORDER BY 1, 2")
	if err != nil {
		return "", fmt.Errorf("query conversation participants from source snapshot: %w", err)
	}
	defer func() { _ = rows.Close() }()
	fingerprint, err := identityindex.FingerprintConversationParticipants(rows)
	if rowsErr := rows.Err(); rowsErr != nil && err == nil {
		return "", fmt.Errorf("iterate source conversation participants: %w", rowsErr)
	}
	return fingerprint, err
}

// fingerprintConversationTypesFromSnapshot mirrors
// sourceConversationTypesFingerprint over the export snapshot, so the stamp
// written at publish time describes exactly the type/title metadata the staged
// datasets baked. The query applies the same NULL defaults as the staleness
// query. FingerprintConversationMetadata repairs invalid UTF-8 on both paths
// before hashing.
func fingerprintConversationTypesFromSnapshot(
	ctx context.Context,
	db sqlRunner,
	lastMessageID int64,
) (string, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT c.id::BIGINT,
		       COALESCE(TRY_CAST(c.conversation_type AS VARCHAR), 'email_thread'),
		       COALESCE(TRY_CAST(c.title AS VARCHAR), ''),
		       `+query.ScannerPolicySQL(store.ConversationGroupSQL("c.id"))+`, `+query.ScannerPolicySQL(store.GroupRoomVisibleSQL("c"))+`
		FROM sqlite_db.conversations c
		WHERE EXISTS (
			SELECT 1
			FROM sqlite_db.messages m
			WHERE m.conversation_id = c.id
			  AND %s
			  AND TRY_CAST(m.id AS BIGINT) <= ?
		) OR EXISTS (SELECT 1 FROM sqlite_db.conversation_replacements cr WHERE cr.terminal_id=c.id OR cr.conversation_id=c.id)
		ORDER BY c.id
	`, exportableMessageWhere("m")), lastMessageID)
	if err != nil {
		return "", fmt.Errorf("query conversation metadata from source snapshot: %w", err)
	}
	defer func() { _ = rows.Close() }()
	fingerprint, err := identityindex.FingerprintConversationMetadata(rows)
	if rowsErr := rows.Err(); rowsErr != nil && err == nil {
		return "", fmt.Errorf("iterate source conversation metadata: %w", rowsErr)
	}
	return fingerprint, err
}

// stageParticipantClusters loads the Go-computed clusters into a DuckDB temp
// table that participantClustersSelectSQL reads.
func stageParticipantClusters(ctx context.Context, db sqlRunner, clusters map[int64]int64) error {
	if _, err := db.ExecContext(ctx,
		`CREATE TEMP TABLE tmp_participant_clusters (participant_id BIGINT, canonical_id BIGINT)`); err != nil {
		return fmt.Errorf("create participant clusters temp table: %w", err)
	}
	if len(clusters) == 0 {
		return nil
	}
	values := make([]string, 0, participantClusterMaxBatchRows)
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO tmp_participant_clusters VALUES `+strings.Join(values, ",")); err != nil {
			return fmt.Errorf("populate participant clusters temp table: %w", err)
		}
		values = values[:0]
		return nil
	}
	for participantID, canonicalID := range clusters {
		values = append(values, fmt.Sprintf("(%d,%d)", participantID, canonicalID))
		if len(values) >= participantClusterMaxBatchRows {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

const participantClustersSelectSQL = `SELECT participant_id, canonical_id FROM tmp_participant_clusters`

const participantClusterMaxBatchRows = 1024

func conversationParticipantsSelectSQL(maxMessageID int64) string {
	return query.ScannerPolicySQL(conversationParticipantsSQL(maxMessageID, "TRY_CAST(m.id AS BIGINT)"))
}

// Keep each eligible room's own roster for file provenance. Conversation
// reads resolve the group from the conversations dataset.
func conversationParticipantsSQL(maxMessageID int64, messageID string) string {
	return fmt.Sprintf(`SELECT cp.conversation_id, cp.participant_id
		FROM conversations c
		JOIN conversation_participants cp ON c.id=cp.conversation_id
		WHERE `+store.GroupRoomVisibleSQL("c")+` AND (EXISTS (
			SELECT 1 FROM messages m
			WHERE m.conversation_id = c.id
			  AND %s
			  AND %s <= %d
		) OR EXISTS (SELECT 1 FROM conversation_replacements cr WHERE cr.terminal_id=c.id OR cr.conversation_id=c.id))`, exportableMessageWhere("m"), messageID, maxMessageID)
}

// copyParquet writes selectSQL to dir/file as zstd Parquet, creating dir.
func copyParquet(ctx context.Context, db sqlRunner, dir, file, selectSQL string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, fmt.Sprintf(`COPY (%s) TO '%s' (FORMAT PARQUET, COMPRESSION 'zstd')`,
		selectSQL, quoteCacheSQL(filepath.Join(dir, file))))
	return err
}

func quoteCacheSQL(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func derivedCachePublishPlan(
	includeConversationParticipants, includeConversations,
	includeParticipantIdentifiers, includeParticipants, includePersonDisplayNames bool,
) cachePublishPlan {
	plan := cachePublishPlan{
		Append:  make(map[string]bool),
		Replace: make(map[string]bool),
	}
	for _, dataset := range []string{
		tableOwnerParticipants,
		tableParticipantClusters,
		identityindex.DatasetActivity,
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
	if includeConversationParticipants {
		plan.Replace[tableConversationParticipants] = true
	}
	if includeConversations {
		plan.Replace[tableConversations] = true
	}
	if includeParticipantIdentifiers {
		plan.Replace[tableParticipantIdentifiers] = true
	}
	if includeParticipants {
		plan.Replace[tableParticipants] = true
	}
	if includePersonDisplayNames {
		plan.Replace[tablePersonDisplayNames] = true
	}
	return plan
}

func publishDerivedCache(
	ctx context.Context,
	staging *cacheStaging,
	analyticsDir string,
	plan cachePublishPlan,
	state query.CacheSyncState,
) error {
	data, err := json.Marshal(state, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode derived cache marker: %w", err)
	}
	err = publishCacheWithBeforeMarker(
		ctx,
		staging,
		analyticsDir,
		plan,
		data,
		derivedPublishBeforeMarkerHook,
	)
	if mismatch, ok := errors.AsType[*cachePolicyRevisionMismatchError](err); ok {
		slog.WarnContext(ctx,
			"derived cache publication rejected: conversation policy revision changed",
			"expected_revision", mismatch.staged,
			"live_revision", mismatch.live,
		)
	}
	return err
}

// verifyRelatedOnlyAdditions prevents a refresh from acknowledging an
// exportable message above the cached boundary. Changes within the boundary
// are caught by the message-facts journal before this check.
func verifyRelatedOnlyAdditions(ctx context.Context, snapshot *cacheSourceSnapshot, state syncState) error {
	var uncachedExportable bool
	if err := snapshot.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages WHERE id > ? AND `+
		exportableMessageWhere("")+`)`, state.LastMessageID).Scan(&uncachedExportable); err != nil {
		return fmt.Errorf("check related-refresh message boundary: %w", err)
	}
	if uncachedExportable {
		return fmt.Errorf("%w: exportable messages above the cached boundary",
			ErrDerivedRefreshRequiresFullBuild)
	}
	return nil
}

// stageUnsentMessages materializes the pinned SQLite result once for the build
// and its marker, preserving SQLite's indexes on both snapshot paths.
func stageUnsentMessages(ctx context.Context, snapshot *cacheSourceSnapshot, through int64) (string, error) {
	query := unsentMessagesSQL(through)
	relation := "sqlite_db.cache_unsent_messages"
	if !snapshot.csvSnapshot {
		relation = "sqlite_query('sqlite_db', '" + strings.ReplaceAll(query, "'", "''") + "')"
	}
	db := snapshot.DuckDB()
	if _, err := db.ExecContext(ctx, "CREATE TEMP TABLE tmp_unsent_messages AS SELECT message_id::BIGINT AS message_id FROM "+relation); err != nil {
		return "", fmt.Errorf("stage unsent messages: %w", err)
	}
	fingerprint, err := messageIDsFingerprint(ctx, db, "SELECT message_id FROM tmp_unsent_messages ORDER BY message_id")
	if err != nil {
		return "", fmt.Errorf("fingerprint staged unsent messages: %w", err)
	}
	return fingerprint, nil
}
