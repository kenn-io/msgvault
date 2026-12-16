package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

// maxFullBuildPolicyReconcileAttempts bounds how many times a full cache
// rebuild will reconcile policy-dependent datasets in staging after losing the
// conversation policy revision race at publication time.
const maxFullBuildPolicyReconcileAttempts = 3

// maxReconcileCheckedMessageFactIDs caps the per-message routing verification
// performed when cached message facts were updated during a full rebuild.
const maxReconcileCheckedMessageFactIDs = 10_000

type fullBuildPolicyReconcileState struct {
	baseDerivedRevision     int64
	basePolicyDerivedCount  int64
	hasRelatedChangeJournal bool
	expectedBatchCount      int64
	builderOverrides        []duckdbutil.BuilderOverrides
	textRepairs             *cacheTextRepairs
}

func readStoreDerivedPolicyMetadata(ctx context.Context, st *store.Store) (derivedRev, policyDerivedCount int64, err error) {
	querySQL := `SELECT
		COALESCE(MAX(CASE WHEN key = 'derived_data_revision' THEN CAST(value AS BIGINT) END), 0),
		COALESCE(MAX(CASE WHEN key = '` + store.ConversationPolicyDerivedRevisionCountKey + `' THEN CAST(value AS BIGINT) END), 0)
	FROM archive_metadata
	WHERE key IN ('derived_data_revision', '` + store.ConversationPolicyDerivedRevisionCountKey + `')`
	if err := st.DB().QueryRowContext(ctx, querySQL).Scan(&derivedRev, &policyDerivedCount); err != nil {
		return 0, 0, fmt.Errorf("read store derived policy metadata: %w", err)
	}
	return derivedRev, policyDerivedCount, nil
}

type reconcileMessageFactCheck struct {
	id             int64
	exportable     bool
	sourceID       sql.NullInt64
	conversationID sql.NullInt64
}

func readSnapshotPolicyMetadata(ctx context.Context, snapshot *cacheSourceSnapshot) (policyRev, derivedRev, policyDerivedCount int64, err error) {
	querySQL := `SELECT
		COALESCE(MAX(CASE WHEN key = 'conversation_policy_revision' THEN CAST(value AS BIGINT) END), 0),
		COALESCE(MAX(CASE WHEN key = 'derived_data_revision' THEN CAST(value AS BIGINT) END), 0),
		COALESCE(MAX(CASE WHEN key = '` + store.ConversationPolicyDerivedRevisionCountKey + `' THEN CAST(value AS BIGINT) END), 0)
	FROM archive_metadata
	WHERE key IN ('conversation_policy_revision', 'derived_data_revision', '` + store.ConversationPolicyDerivedRevisionCountKey + `')`
	if err := snapshot.QueryRowContext(ctx, querySQL).Scan(&policyRev, &derivedRev, &policyDerivedCount); err != nil {
		return 0, 0, 0, fmt.Errorf("read snapshot conversation policy metadata: %w", err)
	}
	return policyRev, derivedRev, policyDerivedCount, nil
}

// reconcileFullBuildConversationPolicy updates only the policy-dependent
// datasets in staging.root (messages.conversation_tier, participants,
// participant_identifiers, and derived relationship datasets/stats) against a
// fresh SQLite read snapshot so a long full rebuild is not discarded when the
// conversation policy revision advances mid-build.
//
// It returns reconciled=false (with a human-readable skipReason) when the
// staged messages snapshot can no longer be safely reused (for example, when a
// concurrent source merge or channel purge reparented or deleted messages
// within state.LastMessageID).
func reconcileFullBuildConversationPolicy(
	ctx context.Context,
	dbPath string,
	staging *cacheStaging,
	analyticsDir string,
	publicationPlan cachePublishPlan,
	state *query.CacheSyncState,
	reconcileState *fullBuildPolicyReconcileState,
) (reconciled bool, skipReason string, retErr error) {
	if !reconcileState.hasRelatedChangeJournal {
		return false, "archive has no related-change journal", nil
	}

	reconcileDir := filepath.Join(staging.root, ".reconcile")
	if err := os.RemoveAll(reconcileDir); err != nil {
		return false, "", fmt.Errorf("clean policy reconciliation workspace: %w", err)
	}
	if err := os.MkdirAll(reconcileDir, 0o755); err != nil {
		return false, "", fmt.Errorf("create policy reconciliation workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(reconcileDir) }()

	policy := duckdbutil.BuilderPolicyWithOverrides(
		filepath.Join(reconcileDir, "duckdb-tmp"),
		firstBuilderOverrides(reconcileState.builderOverrides),
	)
	defer func() { retErr = duckdbutil.BuilderError(retErr, policy) }()

	db, err := duckdbutil.Open(ctx, policy)
	if err != nil {
		return false, "", fmt.Errorf("open DuckDB for policy reconciliation: %w", err)
	}
	defer func() { _ = db.Close() }()

	reconcileRepairs := &cacheTextRepairs{}
	if err := registerCacheTextFunctions(ctx, db, reconcileRepairs); err != nil {
		return false, "", err
	}
	s2, err := openCacheSourceSnapshot(ctx, db, dbPath)
	if err != nil {
		return false, "", fmt.Errorf("open SQLite snapshot for policy reconciliation: %w", err)
	}
	defer func() { _ = s2.Close() }()

	newPolicyRev, s2Derived, s2PolicyDerived, err := readSnapshotPolicyMetadata(ctx, s2)
	if err != nil {
		return false, "", err
	}
	if newPolicyRev == state.ConversationPolicyRevision {
		return false, "snapshot conversation policy revision did not advance", nil
	}

	// Verify that no message within the staged boundary was deleted, toggled in
	// exportability, or reparented to a different source/conversation (e.g.
	// source merge or channel purge). Harmless fact edits such as subject or
	// snippet updates do not affect conversation_tier and remain tracked by the
	// unadvanced LastRelatedChangeSeq for follow-up refresh.
	factChecks, tooManyFactChanges, err := loadReconcileMessageFactChecks(ctx, s2, state.LastRelatedChangeSeq, state.LastMessageID)
	if err != nil {
		return false, "", err
	}
	if tooManyFactChanges {
		return false, "too many cached message facts changed during build", nil
	}
	var coveredCount int64
	if err := s2.QueryRowContext(ctx, coveredCacheMessageCountSQL(), state.LastMessageID).Scan(&coveredCount); err != nil {
		return false, "", fmt.Errorf("count covered messages for policy reconciliation: %w", err)
	}
	if coveredCount != state.ArchivedMessageCount {
		return false, fmt.Sprintf("covered message count changed from %d to %d", state.ArchivedMessageCount, coveredCount), nil
	}

	if err := s2.PrepareDatasets(
		ctx,
		state.LastMessageID,
		"conversation_policy",
		"conversation_replacements",
		tableConversations,
		"sources",
		"cache_unsent_messages",
		cacheExportParticipants,
		cacheExportParticipantIdentifiers,
	); err != nil {
		return false, "", fmt.Errorf("prepare policy reconciliation snapshot: %w", err)
	}

	exportDB := s2.DuckDB()
	// Rewriting message tiers cannot repair a linked room's roster or
	// metadata. Compare the staged projection even for rooms with no messages.
	var groupingChanged bool
	if err := exportDB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM read_parquet(?) staged JOIN sqlite_db.conversations c ON c.id = staged.id
		WHERE staged.group_id IS DISTINCT FROM `+query.ScannerPolicySQL(store.ConversationGroupSQL("c.id"))+`
		   OR staged.group_visible IS DISTINCT FROM `+query.ScannerPolicySQL(store.GroupRoomVisibleSQL("c"))+`
	)`, filepath.ToSlash(filepath.Join(staging.root, tableConversations, "*.parquet"))).Scan(&groupingChanged); err != nil {
		return false, "", fmt.Errorf("check staged conversation grouping: %w", err)
	}
	if groupingChanged {
		return false, "linked conversation grouping or visibility changed", nil
	}
	messagesDir := filepath.Join(staging.root, tableMessages)
	if len(factChecks) > 0 {
		routingChanged, err := stagedMessageRoutingChanged(ctx, exportDB, messagesDir, factChecks)
		if err != nil {
			return false, "", err
		}
		if routingChanged {
			return false, "cached message conversation, source, or exportability changed during build", nil
		}
	}

	newUnsentFingerprint, err := stageUnsentMessages(ctx, s2, state.LastMessageID)
	if err != nil {
		return false, "", err
	}

	changedYears, err := reconcileStagedMessageTiers(ctx, exportDB, messagesDir, reconcileDir)
	if err != nil {
		return false, "", err
	}

	newParticipantsDir := filepath.Join(reconcileDir, tableParticipants)
	if err := copyParquet(ctx, exportDB, newParticipantsDir, tableParticipants+".parquet", s2.participantsExportSelectSQL()); err != nil {
		return false, "", fmt.Errorf("reconcile participants export: %w", err)
	}
	participantsChanged, err := parquetDatasetDiffers(ctx, exportDB, filepath.Join(staging.root, tableParticipants), newParticipantsDir)
	if err != nil {
		return false, "", fmt.Errorf("compare reconciled participants: %w", err)
	}
	if participantsChanged {
		if err := replaceStagedDatasetDir(newParticipantsDir, filepath.Join(staging.root, tableParticipants)); err != nil {
			return false, "", fmt.Errorf("replace staged participants: %w", err)
		}
	}

	newIdentifiersDir := filepath.Join(reconcileDir, tableParticipantIdentifiers)
	if err := copyParquet(ctx, exportDB, newIdentifiersDir, tableParticipantIdentifiers+".parquet", s2.participantIdentifiersExportSelectSQL()); err != nil {
		return false, "", fmt.Errorf("reconcile participant identifiers export: %w", err)
	}
	identifiersChanged, err := parquetDatasetDiffers(ctx, exportDB, filepath.Join(staging.root, tableParticipantIdentifiers), newIdentifiersDir)
	if err != nil {
		return false, "", fmt.Errorf("compare reconciled participant identifiers: %w", err)
	}
	if identifiersChanged {
		if err := replaceStagedDatasetDir(newIdentifiersDir, filepath.Join(staging.root, tableParticipantIdentifiers)); err != nil {
			return false, "", fmt.Errorf("replace staged participant identifiers: %w", err)
		}
	}
	if (participantsChanged || identifiersChanged) && reconcileState.textRepairs != nil {
		reconcileState.textRepairs.count.Add(reconcileRepairs.count.Load())
		reconcileState.textRepairs.identities.Add(reconcileRepairs.identities.Load())
	}

	if len(changedYears) > 0 || participantsChanged || identifiersChanged || newUnsentFingerprint != state.UnsentFingerprint {
		meetingGroupsGlob := quoteCacheSQL(filepath.ToSlash(filepath.Join(staging.root, identityindex.DatasetMeetingGroups, "*.parquet")))
		if _, err := exportDB.ExecContext(ctx, fmt.Sprintf(
			`CREATE TEMP TABLE tmp_meeting_groups AS SELECT CAST(message_id AS BIGINT) AS message_id, CAST(group_id AS BIGINT) AS group_id FROM read_parquet('%s')`,
			meetingGroupsGlob,
		)); err != nil {
			return false, "", fmt.Errorf("load staged meeting groups for policy reconciliation: %w", err)
		}
		derived, err := identityindex.Build(ctx, exportDB, identityindex.BuildOptions{
			UnsentMessages:       "tmp_unsent_messages",
			MeetingGroups:        "tmp_meeting_groups",
			Mode:                 identityindex.ModeFull,
			CommittedRoot:        analyticsDir,
			StagedBaseRoot:       staging.root,
			ReplacedBaseDatasets: publicationPlan.Replace,
			OutputRoot:           staging.root,
			EffectiveAt:          state.LastSyncAt,
			Progress:             reportIdentityBuildProgress,
		})
		if err != nil {
			return false, "", fmt.Errorf("rebuild identity index for policy reconciliation: %w", err)
		}
		reportRelationshipActivityStats(derived.Activity)

		stagedCount, err := countStagedMessages(exportDB, messagesDir, true)
		if err != nil {
			return false, "", err
		}
		if stagedCount != reconcileState.expectedBatchCount {
			return false, "", fmt.Errorf(
				"reconciled staged message row count %d does not match SQLite snapshot count %d; retry",
				stagedCount, reconcileState.expectedBatchCount,
			)
		}
		if err := validateStagedReplacementDatasets(exportDB, staging.root, publicationPlan); err != nil {
			return false, "", err
		}

		state.Stats = derived.Stats
		state.ConversationParticipantsFingerprint = derived.ConversationParticipantsFingerprint
		state.UnsentFingerprint = newUnsentFingerprint
	}

	if err := s2.Close(); err != nil {
		return false, "", fmt.Errorf("close SQLite snapshot after policy reconciliation: %w", err)
	}

	state.ConversationPolicyRevision = newPolicyRev
	// Advance DerivedDataRevision only when every derived_data_revision bump
	// since our baseline pair was emitted strictly by conversation policy
	// transitions (so (D - P) stayed constant). Any non-policy derived mutation
	// (either before the initial snapshot or during the build) leaves
	// state.DerivedDataRevision conservative so the next staleness check
	// schedules normal catch-up.
	if s2Derived >= reconcileState.baseDerivedRevision &&
		s2PolicyDerived >= reconcileState.basePolicyDerivedCount &&
		(s2Derived-s2PolicyDerived) == (reconcileState.baseDerivedRevision-reconcileState.basePolicyDerivedCount) {
		state.DerivedDataRevision = s2Derived
		reconcileState.baseDerivedRevision = s2Derived
		reconcileState.basePolicyDerivedCount = s2PolicyDerived
	}

	return true, "", nil
}

func loadReconcileMessageFactChecks(
	ctx context.Context,
	snapshot *cacheSourceSnapshot,
	afterSeq int64,
	lastMessageID int64,
) ([]reconcileMessageFactCheck, bool, error) {
	rows, err := snapshot.QueryContext(ctx, `
		SELECT j.message_id,
		       CASE WHEN m.id IS NOT NULL AND `+exportableMessageWhere("m")+` THEN 1 ELSE 0 END,
		       m.source_id,
		       m.conversation_id
		FROM (
			SELECT DISTINCT message_id
			FROM cache_related_change_journal
			WHERE seq > ? AND dataset = 'message_facts' AND message_id > 0 AND message_id <= ?
			LIMIT ?
		) j
		LEFT JOIN messages m ON m.id = j.message_id
	`, afterSeq, lastMessageID, maxReconcileCheckedMessageFactIDs+1)
	if err != nil {
		return nil, false, fmt.Errorf("inspect message facts journal for policy reconciliation: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var checks []reconcileMessageFactCheck
	for rows.Next() {
		var item reconcileMessageFactCheck
		var exportable int64
		if err := rows.Scan(&item.id, &exportable, &item.sourceID, &item.conversationID); err != nil {
			return nil, false, fmt.Errorf("scan message facts check for policy reconciliation: %w", err)
		}
		item.exportable = exportable != 0
		checks = append(checks, item)
		if len(checks) > maxReconcileCheckedMessageFactIDs {
			return nil, true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate message facts checks for policy reconciliation: %w", err)
	}
	return checks, false, nil
}

func stagedMessageRoutingChanged(
	ctx context.Context,
	exportDB sqlRunner,
	messagesDir string,
	checks []reconcileMessageFactCheck,
) (bool, error) {
	if _, err := exportDB.ExecContext(ctx, `
		CREATE TEMP TABLE tmp_reconcile_checked_messages (
			id BIGINT,
			exportable BOOLEAN,
			source_id BIGINT,
			conversation_id BIGINT
		)
	`); err != nil {
		return false, fmt.Errorf("create message routing check table: %w", err)
	}
	nullableInt := func(v sql.NullInt64) string {
		if !v.Valid {
			return "NULL"
		}
		return strconv.FormatInt(v.Int64, 10)
	}
	values := make([]string, 0, 1000)
	flush := func() error {
		if len(values) == 0 {
			return nil
		}
		_, err := exportDB.ExecContext(ctx, "INSERT INTO tmp_reconcile_checked_messages VALUES "+strings.Join(values, ","))
		values = values[:0]
		return err
	}
	for _, item := range checks {
		exp := "FALSE"
		if item.exportable {
			exp = "TRUE"
		}
		values = append(values, fmt.Sprintf("(%d,%s,%s,%s)", item.id, exp, nullableInt(item.sourceID), nullableInt(item.conversationID)))
		if len(values) == 1000 {
			if err := flush(); err != nil {
				return false, fmt.Errorf("populate message routing check table: %w", err)
			}
		}
	}
	if err := flush(); err != nil {
		return false, fmt.Errorf("populate message routing check table: %w", err)
	}

	messagesGlob := quoteCacheSQL(filepath.ToSlash(filepath.Join(messagesDir, "**", "*.parquet")))
	var changed bool
	if err := exportDB.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1
			FROM tmp_reconcile_checked_messages c
			LEFT JOIN read_parquet('%s', hive_partitioning=true) m
			  ON m.id = c.id
			WHERE (c.exportable AND m.id IS NULL)
			   OR (NOT c.exportable AND m.id IS NOT NULL)
			   OR (c.exportable AND (
			       m.source_id IS DISTINCT FROM c.source_id
			       OR m.conversation_id IS DISTINCT FROM c.conversation_id
			   ))
		)
	`, messagesGlob)).Scan(&changed); err != nil {
		return false, fmt.Errorf("verify staged message routing for policy reconciliation: %w", err)
	}
	return changed, nil
}

// reconcileStagedMessageTiers recomputes conversation_tier for staged messages
// using the exact cacheConversationTierSQL predicate and rewrites only the
// year partitions whose rows actually changed tier.
func reconcileStagedMessageTiers(
	ctx context.Context,
	exportDB sqlRunner,
	messagesDir string,
	reconcileDir string,
) ([]int, error) {
	messagesGlob := quoteCacheSQL(filepath.ToSlash(filepath.Join(messagesDir, "**", "*.parquet")))
	if _, err := exportDB.ExecContext(ctx, fmt.Sprintf(`
		CREATE TEMP TABLE tmp_reconcile_message_tiers AS
		SELECT m.conversation_id,
		       m.source_id,
		       CAST(%s AS VARCHAR) AS new_conversation_tier
		FROM (
			SELECT DISTINCT conversation_id, source_id
			FROM read_parquet('%s', hive_partitioning=true)
		) m
	`, cacheConversationTierSQL("m"), messagesGlob)); err != nil {
		return nil, fmt.Errorf("compute reconciled message tiers: %w", err)
	}

	rows, err := exportDB.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT CAST(m.year AS INTEGER)
		FROM read_parquet('%s', hive_partitioning=true) m
		LEFT JOIN tmp_reconcile_message_tiers t
		  ON m.conversation_id IS NOT DISTINCT FROM t.conversation_id
		 AND m.source_id IS NOT DISTINCT FROM t.source_id
		WHERE m.conversation_tier IS DISTINCT FROM t.new_conversation_tier
		ORDER BY 1
	`, messagesGlob))
	if err != nil {
		return nil, fmt.Errorf("find message partitions with changed policy tiers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var changedYears []int
	for rows.Next() {
		var year int
		if err := rows.Scan(&year); err != nil {
			return nil, fmt.Errorf("scan changed message year partition: %w", err)
		}
		changedYears = append(changedYears, year)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate changed message year partitions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close changed message year partitions: %w", err)
	}

	for _, year := range changedYears {
		yearName := fmt.Sprintf("year=%d", year)
		yearDir := filepath.Join(messagesDir, yearName)
		yearGlob := quoteCacheSQL(filepath.ToSlash(filepath.Join(yearDir, "*.parquet")))
		tmpYearDir := filepath.Join(reconcileDir, tableMessages, yearName)
		if err := os.MkdirAll(tmpYearDir, 0o755); err != nil {
			return nil, fmt.Errorf("create reconciled message partition %s: %w", yearName, err)
		}
		tmpYearFile := quoteCacheSQL(filepath.ToSlash(filepath.Join(tmpYearDir, "data_0.parquet")))
		if _, err := exportDB.ExecContext(ctx, fmt.Sprintf(`
			COPY (
				SELECT m.* REPLACE (CAST(t.new_conversation_tier AS VARCHAR) AS conversation_tier)
				FROM read_parquet('%s', hive_partitioning=false) m
				LEFT JOIN tmp_reconcile_message_tiers t
				  ON m.conversation_id IS NOT DISTINCT FROM t.conversation_id
				 AND m.source_id IS NOT DISTINCT FROM t.source_id
			) TO '%s' (FORMAT PARQUET, COMPRESSION 'zstd')
		`, yearGlob, tmpYearFile)); err != nil {
			return nil, fmt.Errorf("rewrite message partition %s for policy reconciliation: %w", yearName, err)
		}
		if err := replaceStagedDatasetDir(tmpYearDir, yearDir); err != nil {
			return nil, fmt.Errorf("replace staged message partition %s: %w", yearName, err)
		}
	}
	return changedYears, nil
}

func parquetDatasetDiffers(ctx context.Context, db sqlRunner, oldDir, newDir string) (bool, error) {
	oldGlob := quoteCacheSQL(filepath.ToSlash(filepath.Join(oldDir, "*.parquet")))
	newGlob := quoteCacheSQL(filepath.ToSlash(filepath.Join(newDir, "*.parquet")))
	var differs bool
	err := db.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			(SELECT * FROM read_parquet('%s') EXCEPT ALL SELECT * FROM read_parquet('%s'))
			UNION ALL
			(SELECT * FROM read_parquet('%s') EXCEPT ALL SELECT * FROM read_parquet('%s'))
		)
	`, oldGlob, newGlob, newGlob, oldGlob)).Scan(&differs)
	return differs, err
}

func replaceStagedDatasetDir(src, dst string) error {
	if err := os.RemoveAll(dst); err != nil {
		return err
	}
	return atomicfile.Replace(src, dst)
}
