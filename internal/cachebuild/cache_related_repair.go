package cachebuild

import (
	"context"
	"fmt"
	"os"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
)

type relatedChangeKinds struct {
	mailboxState bool
	recipients   bool
	labels       bool
	attachments  bool
	// records marks body edits that can change the message_records projection.
	records bool
	other   bool
}

func inspectRelatedChangeKinds(ctx context.Context, snapshot *cacheSourceSnapshot, after, through, lastMessageID int64) (relatedChangeKinds, error) {
	var kinds relatedChangeKinds
	err := snapshot.QueryRowContext(ctx, `SELECT
		count(*) FILTER (WHERE dataset = 'message_recipients') > 0,
		count(*) FILTER (WHERE dataset IN ('message_labels', 'labels')) > 0,
		count(*) FILTER (WHERE dataset = 'attachments') > 0,
		count(*) FILTER (WHERE dataset IN ('mailbox_state', 'message_labels')) > 0,
		count(*) FILTER (WHERE dataset = 'message_records') > 0,
		count(*) FILTER (WHERE dataset NOT IN
			('message_recipients', 'message_labels', 'labels', 'attachments', 'mailbox_state', 'message_records')) > 0
		FROM cache_related_change_journal WHERE seq > ? AND seq <= ? AND message_id <= ?`,
		after, through, lastMessageID).Scan(&kinds.recipients, &kinds.labels, &kinds.attachments, &kinds.mailboxState, &kinds.records, &kinds.other)
	if err != nil {
		return relatedChangeKinds{}, fmt.Errorf("inspect related change kinds: %w", err)
	}
	return kinds, nil
}

func refreshRelatedCacheStats(ctx context.Context, db sqlRunner, state *cachepub.CacheSyncState, kinds relatedChangeKinds) error {
	if kinds.recipients {
		statement := `SELECT count(DISTINCT ` + identityindex.SenderAddressExpr("mr", "p") + `), count(DISTINCT ` + identityindex.SenderDomainExpr("mr", "p") + `)
			FROM sqlite_db.message_recipients mr
			JOIN sqlite_db.messages m ON m.id = mr.message_id
			JOIN sqlite_db.participants p ON p.id = mr.participant_id
			WHERE mr.recipient_type = 'from' AND m.id <= ? AND ` + exportableMessageWhere("m") + " AND " + cacheFullMessageWhere("m")
		if err := db.QueryRowContext(ctx, statement, state.LastMessageID).
			Scan(&state.Stats.UniqueSenders, &state.Stats.UniqueDomains); err != nil {
			return fmt.Errorf("refresh related sender statistics: %w", err)
		}
	}
	if kinds.attachments {
		statement := `SELECT ` + identityindex.SaturatedSumSQL("try_cast(a.size AS BIGINT)") + `
			FROM sqlite_db.attachments a JOIN sqlite_db.messages m ON m.id = a.message_id
			WHERE m.id <= ? AND ` + exportableMessageWhere("m") + " AND " + cacheFullMessageWhere("m")
		if err := db.QueryRowContext(ctx, statement, state.LastMessageID).
			Scan(&state.Stats.AttachmentSizeBytes); err != nil {
			return fmt.Errorf("refresh related attachment statistics: %w", err)
		}
	}
	return nil
}

// The marker is published before pruning. A failed publication keeps all
// journal entries available for replay; a failed prune only leaves redundant
// entries, since sqlite_sequence preserves the acknowledged high watermark.
func pruneAcknowledgedRelatedChanges(ctx context.Context, dbPath string, relatedSeq, derivedRevision int64) error {
	st, err := store.OpenContext(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("open store to prune related changes: %w", err)
	}
	defer func() { _ = st.Close() }()
	tx, err := st.DB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin related-change prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM cache_related_change_journal WHERE seq <= ?`, relatedSeq); err != nil {
		return fmt.Errorf("prune related changes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM cache_related_revision_journal WHERE revision <= ?`, derivedRevision); err != nil {
		return fmt.Errorf("prune related revisions: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit related-change prune: %w", err)
	}
	return nil
}

func warnRelatedChangePrune(ctx context.Context, dbPath string, relatedSeq, derivedRevision int64) {
	if err := pruneAcknowledgedRelatedChanges(ctx, dbPath, relatedSeq, derivedRevision); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: %v\n", err)
	}
}

func inspectRelatedSnapshotColumns(ctx context.Context, snapshot *cacheSourceSnapshot) error {
	var hasProviderObservations, hasIMAPFolderState, hasIMAPMemberships, hasSourceMergeArchiveOnlyMessages bool
	for _, column := range []struct {
		table   string
		name    string
		present *bool
	}{
		{"message_recipients", "email_address", &snapshot.hasRecipientEnvelope},
		{"attachments", "mime_type", &snapshot.hasAttachmentMIME},
		{"attachments", "attachment_metadata", &snapshot.hasAttachmentMetadata},
		{"provider_mailbox_observations", "message_id", &hasProviderObservations},
		{"imap_folder_state", "mailbox", &hasIMAPFolderState},
		{"imap_message_memberships", "message_id", &hasIMAPMemberships},
		{"source_merge_archive_only_messages", "message_id", &hasSourceMergeArchiveOnlyMessages},
	} {
		var count int
		statement := fmt.Sprintf("SELECT COUNT(*) FROM pragma_table_info('%s') WHERE name = '%s'",
			column.table, column.name)
		if err := snapshot.QueryRowContext(ctx, statement).Scan(&count); err != nil {
			return fmt.Errorf("inspect %s.%s for related repair: %w", column.table, column.name, err)
		}
		*column.present = count > 0
	}
	snapshot.hasMailboxObservations = hasProviderObservations && hasIMAPFolderState &&
		hasIMAPMemberships && hasSourceMergeArchiveOnlyMessages
	return nil
}

// datasets lists replacements needed for edits to already-cached messages.
func (k relatedChangeKinds) datasets() map[string]bool {
	return map[string]bool{
		"mailbox_state":      k.mailboxState,
		"message_recipients": k.recipients,
		TableLabels:          k.labels,
		"message_labels":     k.labels,
		TableAttachments:     k.attachments,
	}
}

// exportRelatedDatasets exports the requested child datasets from one snapshot.
// Each lower message-ID boundary is zero for a replacement, or the committed
// watermark for an append. Label definitions are always replaced.
func exportRelatedDatasets(
	ctx context.Context, db sqlRunner, snapshot *cacheSourceSnapshot,
	lastMessageID int64, export cacheExport, afterMessageIDs map[string]int64,
) error {
	parents, children := make(map[string]string), make(map[string]string)
	for _, dataset := range []string{"message_recipients", "message_labels", TableAttachments} {
		after, ok := afterMessageIDs[dataset]
		if !ok {
			continue
		}
		parent, err := snapshot.messageSliceRelation(ctx, "messages", "id", after, lastMessageID)
		if err != nil {
			return err
		}
		children[dataset], err = snapshot.messageSliceRelation(ctx, dataset, "message_id", after, lastMessageID)
		if err != nil {
			return err
		}
		parents[dataset] = fmt.Sprintf(`SELECT CAST(m.id AS BIGINT) FROM %s m
			WHERE %s AND TRY_CAST(m.id AS BIGINT) <= %d AND TRY_CAST(m.id AS BIGINT) > %d`,
			parent, exportableMessageWhere("m"), lastMessageID, after)
	}
	// Missing envelopes fall back to the participant address. A damaged but
	// present envelope stays unknown and must still suppress that fallback.
	envelope := "NULL::VARCHAR"
	presence := "FALSE"
	participant := "CASE WHEN " + cacheIdentityTextSQL("p.email_address") +
		" = '' THEN NULL ELSE " + snapshot.identityExportSQL("p.email_address") + " END"
	if snapshot.hasRecipientEnvelope {
		envelope = "CASE WHEN " + cacheIdentityTextSQL("mr.email_address") +
			" = '' THEN NULL ELSE " + snapshot.identityExportSQL("mr.email_address") + " END"
		presence = snapshot.identityPresenceSQL("mr.email_address", "mr.envelope_present")
	}
	mimeType := "'' AS mime_type"
	if snapshot.hasAttachmentMIME {
		mimeType = "COALESCE(" + snapshot.textSQL("mime_type") + ", '') AS mime_type"
	}
	metadata := "NULL::VARCHAR AS attachment_metadata"
	if snapshot.hasAttachmentMetadata {
		metadata = snapshot.textSQL("attachment_metadata") + " AS attachment_metadata"
	}
	exports := []struct {
		dataset   string
		selectSQL string
	}{
		{"mailbox_state", snapshot.mailboxStateExportSQL(afterMessageIDs["mailbox_state"], lastMessageID)},
		{TableLabels, `SELECT id, COALESCE(` + snapshot.textSQL("name") + `, '') AS name
			FROM sqlite_db.labels`},
		{"message_recipients", fmt.Sprintf(`SELECT mr.message_id, mr.participant_id,
			%[3]s AS recipient_type,
			COALESCE(%[4]s, '') AS display_name,
			CASE WHEN %[5]s THEN %[1]s ELSE %[6]s END AS email_address,
			%[1]s AS envelope_address, mr.is_relayed AS is_relayed
			FROM %[7]s mr
			LEFT JOIN sqlite_db.participants p ON p.id = mr.participant_id
			WHERE mr.message_id > %[8]d AND TRY_CAST(mr.message_id AS BIGINT) IN (%[2]s)`, envelope, parents["message_recipients"], snapshot.identityExportSQL("mr.recipient_type"), snapshot.textSQL("mr.display_name"), presence, participant, children["message_recipients"], afterMessageIDs["message_recipients"])},
		{"message_labels", fmt.Sprintf(`SELECT message_id, label_id
			FROM %s WHERE message_id > %d AND TRY_CAST(message_id AS BIGINT) IN (%s)`, children["message_labels"], afterMessageIDs["message_labels"], parents["message_labels"])},
		{TableAttachments, fmt.Sprintf(`SELECT id AS attachment_id, message_id, size,
			COALESCE(%s, '') AS filename,
			%s, %s FROM %s
			WHERE message_id > %d AND TRY_CAST(message_id AS BIGINT) IN (%s)`, snapshot.textSQL("filename"), mimeType, metadata, children[TableAttachments], afterMessageIDs[TableAttachments], parents[TableAttachments])},
	}
	for _, item := range exports {
		if _, ok := afterMessageIDs[item.dataset]; !ok {
			continue
		}
		if err := export.dataset(ctx, db, item.dataset, "data.parquet", item.selectSQL); err != nil {
			return fmt.Errorf("export related dataset %s: %w", item.dataset, query.HintRepairEncoding(err))
		}
	}
	return nil
}
