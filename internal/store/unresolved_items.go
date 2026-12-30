package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

const sourceTypeIMAP = "imap"

// Causes that Sources shows for mail a sync or import left out.
const (
	SynctechAttachmentsTooLarge = "synctech_attachments_too_large"
	SynctechAttachmentsDamaged  = "synctech_attachments_damaged"
	UnresolvedCauseUnreadable   = "unreadable"
	UnresolvedCauseTooLarge     = "too_large"
	// UnresolvedCauseAttachmentsTooLarge counts archived messages missing attachments over the size limit.
	UnresolvedCauseAttachmentsTooLarge = "attachments_too_large"
	// UnresolvedCauseFolders counts folders that couldn't be read, rather than messages.
	UnresolvedCauseFolders  = "folders"
	UnresolvedCauseDownload = "download"
	UnresolvedCauseSave     = "save"
	// UnresolvedCauseAttachments counts archived messages missing attachments or images.
	UnresolvedCauseAttachments    = "attachments"
	UnresolvedCauseOther          = "other"
	UnresolvedCauseDiscordSkipped = "discord_skipped_rows"
)

var unresolvedCauseOrder = []string{UnresolvedCauseUnreadable, UnresolvedCauseFolders, UnresolvedCauseTooLarge, UnresolvedCauseAttachmentsTooLarge, UnresolvedCauseDownload, UnresolvedCauseSave, UnresolvedCauseAttachments, UnresolvedCauseOther, UnresolvedCauseDiscordSkipped}

// Package outcomes with IDs share an identity; ID-less skips also need their
// path, kind, and diagnostic. A later first archive settles an older skip,
// while equal timestamps do not establish which event came first.
const discordUnresolvedRows = `WITH ranked AS (
 SELECT i.*, r.source_id, ROW_NUMBER() OVER (PARTITION BY i.source_message_id,
  CASE WHEN TRIM(i.source_message_id) = '' THEN i.phase ELSE '' END,
  CASE WHEN TRIM(i.source_message_id) = '' THEN COALESCE(i.error_kind, '') ELSE '' END,
  CASE WHEN TRIM(i.source_message_id) = '' THEN COALESCE(i.error_message, '') ELSE '' END
  ORDER BY i.id DESC) AS rank
 FROM sync_runs r JOIN sync_run_items i ON i.sync_run_id = r.id
 WHERE r.source_id = ? AND r.sync_type = 'import-discord-package'
  AND (i.status = 'skipped' OR (i.status = 'resolved' AND TRIM(i.source_message_id) <> ''))
), unresolved AS (
 SELECT i.* FROM ranked i WHERE i.rank = 1 AND i.status = 'skipped'
  AND NOT EXISTS (SELECT 1 FROM messages m JOIN message_raw raw ON raw.message_id = m.id
   WHERE TRIM(i.source_message_id) <> '' AND m.source_id = i.source_id AND m.source_message_id = i.source_message_id
   AND raw.raw_format IN ('discord_package_json', 'discord_package_csv') AND m.archived_at > i.created_at)
) `

// UnresolvedDiscordSkipIDs returns skipped message IDs a package import can resolve.
func (s *Store) UnresolvedDiscordSkipIDs(ctx context.Context, sourceID int64) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, discordUnresolvedRows+`SELECT source_message_id FROM unresolved WHERE TRIM(source_message_id) <> ''`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("load unresolved Discord skips: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan unresolved Discord skip: %w", err)
		}
		ids[id] = true
	}
	return ids, rows.Err()
}

// unresolvedCauses maps each recorded error kind to its cause. Other kinds are UnresolvedCauseOther.
var unresolvedCauses = map[string]string{
	"mbox_read": UnresolvedCauseUnreadable, "directory_read_error": UnresolvedCauseUnreadable,
	"mbox_too_large": UnresolvedCauseTooLarge, "directory_too_large": UnresolvedCauseTooLarge,
	"pst_too_large": UnresolvedCauseTooLarge, "pst_build_failed": UnresolvedCauseUnreadable, "pst_ingest": UnresolvedCauseSave,
	SynctechAttachmentsTooLarge: UnresolvedCauseAttachmentsTooLarge, SynctechAttachmentsDamaged: UnresolvedCauseAttachments,
	"pst_attachments_too_large": UnresolvedCauseAttachmentsTooLarge, "pst_attachments_unreadable": UnresolvedCauseAttachments,
	"pst_attachments_mixed": UnresolvedCauseAttachments,
	"pst_folder_unreadable": UnresolvedCauseFolders, "pst_folders_unreadable": UnresolvedCauseFolders, "pst_subfolders_unreadable": UnresolvedCauseFolders, "pst_subfolder_unreadable": UnresolvedCauseFolders,
	"fetch_error": UnresolvedCauseDownload, "batch_fetch_error": UnresolvedCauseDownload, "msmail_download": UnresolvedCauseDownload,
	"ingest_error": UnresolvedCauseSave, "mbox_ingest": UnresolvedCauseSave, "directory_ingest_error": UnresolvedCauseSave,
	"attachment_error": UnresolvedCauseAttachments, "msmail_attachment": UnresolvedCauseAttachments,
	"directory_attachment": UnresolvedCauseAttachments, "mbox_attachment": UnresolvedCauseAttachments,
	"remote_image_error": UnresolvedCauseAttachments, "attachment_remote_image_error": UnresolvedCauseAttachments,
	"directory_remote_image": UnresolvedCauseAttachments, "mbox_remote_image": UnresolvedCauseAttachments,
	"directory_attachment_remote_image": UnresolvedCauseAttachments, "mbox_attachment_remote_image": UnresolvedCauseAttachments,
	"pst_attachment": UnresolvedCauseAttachments, "pst_remote_image": UnresolvedCauseAttachments, "pst_attachment_remote_image": UnresolvedCauseAttachments,
}

// HasMailImportsContext reports whether a source holds MBOX, EML, or Maildir
// imports, which can use any source type, such as import-mbox --source-type yahoo.
func (s *Store) HasMailImportsContext(ctx context.Context, sourceID int64) (bool, error) {
	var found bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sync_runs WHERE source_id = ? AND sync_type IN ('import-mbox', 'import-eml', 'import-maildir', 'import-pst'))`, sourceID).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("find mail imports: %w", err)
	}
	return found, nil
}

// UnresolvedBaseKind strips what an import appends to a failure kind to note
// content an earlier failure left missing, such as "+remote_image".
func UnresolvedBaseKind(kind string) string {
	base, _, _ := strings.Cut(kind, "+")
	return base
}

// messageErrorKinds name failures to archive a whole message, which its later arrival resolves.
var messageErrorKinds = map[string]bool{"fetch_error": true, "batch_fetch_error": true, "ingest_error": true, "msmail_download": true}

// UnresolvedItemGroup counts a source's unresolved items with one cause.
type UnresolvedItemGroup struct {
	Cause    string
	Count    int64
	Examples []string
}

// UnresolvedSummary counts a source's unresolved items by cause.
type UnresolvedSummary struct {
	Groups []UnresolvedItemGroup
	// Messages counts the distinct messages the groups name.
	Messages      int64
	PendingImages bool
	// FromImports, FromPst, and FromSyncs say whether the remaining failures
	// came from MBOX, EML, or Maildir imports, which only a re-import retries;
	// from PST imports, which a re-import settles only when it starts over and
	// skips no folders; or from syncs.
	FromImports bool
	FromPst     bool
	FromSyncs   bool
	// ImportsNeedAttachments says some import failures miss attachments or
	// images, which a re-import saves only with attachment storage on.
	ImportsNeedAttachments bool
}

// SummarizeUnresolved groups a source's unresolved fetch and ingest errors
// by cause, with up to three examples each, oldest first. An example is a file
// name or location the importer recorded, or the stored message's subject,
// sender, and date.
func (s *Store) SummarizeUnresolved(ctx context.Context, sourceID int64) (UnresolvedSummary, error) {
	var summary UnresolvedSummary
	items, err := s.ListUnresolvedSyncItemErrors(ctx, sourceID)
	if err != nil {
		return summary, err
	}
	var messageIDs, recoveryIDs []string
	for _, item := range items {
		messageIDs = append(messageIDs, item.SourceMessageID)
		if messageErrorKinds[item.ErrorKind] {
			recoveryIDs = append(recoveryIDs, item.SourceMessageID)
		}
	}
	archived, err := s.MessageExistsBatchContext(ctx, sourceID, messageIDs)
	if err != nil {
		return summary, fmt.Errorf("find archived messages: %w", err)
	}
	withRaw, err := s.MessageExistsWithRawBatchContext(ctx, sourceID, recoveryIDs)
	if err != nil {
		return summary, fmt.Errorf("find archived message originals: %w", err)
	}
	// IMAP may archive the same mailbox UID under another source key.
	source, err := s.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return summary, err
	}
	if source.SourceType == sourceTypeIMAP {
		mailboxes := make(map[string][]uint32)
		for _, item := range items {
			if mailbox, uid, ok := decodeIMAPSourceKey(item.SourceMessageID); ok && messageErrorKinds[item.ErrorKind] {
				mailboxes[mailbox] = append(mailboxes[mailbox], uid)
			}
		}
		aliasesByID := make(map[string]string)
		var canonicalIDs []string
		for mailbox, uids := range mailboxes {
			aliases, err := s.GetIMAPSourceMessageAliases(ctx, sourceID, mailbox, uids)
			if err != nil {
				return summary, err
			}
			for id, canonical := range aliases {
				aliasesByID[id] = canonical
				canonicalIDs = append(canonicalIDs, canonical)
			}
		}
		canonicalRaw, err := s.MessageExistsWithRawBatchContext(ctx, sourceID, canonicalIDs)
		if err != nil {
			return summary, fmt.Errorf("find archived IMAP originals: %w", err)
		}
		for id, canonical := range aliasesByID {
			if _, ok := canonicalRaw[canonical]; ok {
				withRaw[id] = 0
			}
		}
	}
	ordinary := make(map[string]string)
	for _, item := range items {
		if (strings.HasPrefix(item.ErrorKind, "mbox_") || strings.HasPrefix(item.ErrorKind, "directory_")) && !strings.HasSuffix(item.SourceMessageID, "#saving") {
			ordinary[item.SourceMessageID] = item.ErrorKind
		}
	}
	groups := make(map[string]*UnresolvedItemGroup)
	messages := make(map[string]bool)
	counted := make(map[[2]string]bool)
	described := make(map[string]bool)
	for _, item := range items {
		_, isArchived := archived[item.SourceMessageID]
		_, hasRaw := withRaw[item.SourceMessageID]
		if hasRaw && messageErrorKinds[item.ErrorKind] {
			continue
		}
		// A marker and its ordinary failure describe the same message.
		id := item.SourceMessageID
		if strings.HasPrefix(item.ErrorKind, "pst_") {
			id = strings.TrimSuffix(strings.TrimSuffix(id, "#attachments"), "#saving")
		} else if strings.HasPrefix(item.ErrorKind, "directory_") {
			id = strings.TrimSuffix(id, "#saving")
		} else if strings.HasPrefix(item.ErrorKind, "mbox_") && strings.HasSuffix(id, "#saving") {
			id = strings.TrimSuffix(strings.TrimSuffix(id, "#saving"), MboxKeySuffix)
			if len(id) >= 65 && id[len(id)-65] == '#' {
				if _, err := hex.DecodeString(id[len(id)-64:]); err == nil {
					id = id[:len(id)-65]
				}
			}
		}
		kind := item.ErrorKind
		if other := ordinary[id]; other != "" && id != item.SourceMessageID {
			kind = other
		}
		cause := unresolvedCauses[UnresolvedBaseKind(kind)]
		if cause == "" {
			cause = UnresolvedCauseOther
		}
		group := groups[cause]
		if group == nil {
			group = &UnresolvedItemGroup{Cause: cause, Examples: []string{}}
			groups[cause] = group
		}
		if !counted[[2]string{cause, id}] {
			counted[[2]string{cause, id}] = true
			group.Count++
		}
		if cause != UnresolvedCauseFolders {
			messages[id] = true
		}
		switch base := UnresolvedBaseKind(item.ErrorKind); {
		case strings.HasPrefix(base, "pst_"):
			summary.FromPst = true
		case strings.HasPrefix(base, "mbox_") || strings.HasPrefix(base, "directory_"):
			summary.FromImports = true
		default:
			summary.FromSyncs = true
		}
		fromImport := strings.HasPrefix(item.ErrorKind, "pst_") || strings.HasPrefix(item.ErrorKind, "mbox_") || strings.HasPrefix(item.ErrorKind, "directory_")
		if fromImport && (strings.Contains(item.ErrorKind, "attachment") || strings.Contains(item.ErrorKind, "remote_image")) {
			summary.ImportsNeedAttachments = true
		}
		// A kind naming remote images still needs the images setting.
		if strings.Contains(item.ErrorKind, "remote_image") {
			summary.PendingImages = true
		}
		example := ""
		switch {
		case strings.HasPrefix(item.ErrorKind, "directory_"):
			example = id
		case item.ErrorKind == SynctechAttachmentsTooLarge, item.ErrorKind == SynctechAttachmentsDamaged, strings.HasPrefix(item.ErrorKind, "mbox_"), strings.HasPrefix(item.ErrorKind, "pst_"):
			example = item.ErrorMessage
		case isArchived && len(group.Examples) < 3:
			example = item.SourceMessageID
			described[example] = true
		case source.SourceType == sourceTypeIMAP && messageErrorKinds[item.ErrorKind]:
			example, _, _ = decodeIMAPSourceKey(item.SourceMessageID)
		}
		if example != "" && len(group.Examples) < 3 && !slices.Contains(group.Examples, example) {
			group.Examples = append(group.Examples, example)
		}
	}
	descriptions, err := s.describeMessages(ctx, sourceID, slices.Collect(maps.Keys(described)))
	if err != nil {
		return summary, err
	}
	summary.Messages = int64(len(messages))
	if source.SourceType == "discord_package" {
		rows, err := s.db.QueryContext(ctx, discordUnresolvedRows+`SELECT phase, COALESCE(error_message, ''), COALESCE(error_kind, '') FROM unresolved ORDER BY phase, id`, sourceID)
		if err != nil {
			return summary, fmt.Errorf("load Discord skips: %w", err)
		}
		defer func() { _ = rows.Close() }()
		group := &UnresolvedItemGroup{Cause: UnresolvedCauseDiscordSkipped, Examples: []string{}}
		for rows.Next() {
			var path, detail, kind string
			if err := rows.Scan(&path, &detail, &kind); err != nil {
				return summary, fmt.Errorf("scan Discord skip: %w", err)
			}
			group.Count++
			group.Examples = append(group.Examples, path+" · "+detail+": "+strings.ReplaceAll(kind, "_", " "))
			slices.SortFunc(group.Examples, compareDiscordExamples)
			if len(group.Examples) > 3 {
				group.Examples = group.Examples[:3]
			}
		}
		if err := rows.Err(); err != nil {
			return summary, fmt.Errorf("iterate Discord skips: %w", err)
		}
		if group.Count > 0 {
			groups[group.Cause] = group
			summary.Messages += group.Count
			summary.FromImports = true
		}
	}
	for _, cause := range unresolvedCauseOrder {
		if group := groups[cause]; group != nil {
			for i, example := range group.Examples {
				if described[example] {
					group.Examples[i] = descriptions[example]
				}
			}
			group.Examples = slices.DeleteFunc(group.Examples, func(example string) bool { return example == "" })
			summary.Groups = append(summary.Groups, *group)
		}
	}
	return summary, nil
}

func compareDiscordExamples(a, b string) int {
	pathA, detailA, _ := strings.Cut(a, " · record ")
	pathB, detailB, _ := strings.Cut(b, " · record ")
	if c := strings.Compare(pathA, pathB); c != 0 {
		return c
	}
	ordinalA, _, _ := strings.Cut(detailA, ":")
	ordinalB, _, _ := strings.Cut(detailB, ":")
	nA, _ := strconv.Atoi(ordinalA)
	nB, _ := strconv.Atoi(ordinalB)
	if nA < nB {
		return -1
	}
	if nA > nB {
		return 1
	}
	return strings.Compare(a, b)
}

// describeMessages names stored messages by subject, sender, and date.
func (s *Store) describeMessages(ctx context.Context, sourceID int64, sourceMessageIDs []string) (map[string]string, error) {
	descriptions := make(map[string]string, len(sourceMessageIDs))
	err := queryInChunksContext(ctx, s.db, sourceMessageIDs, []any{sourceID}, `
		SELECT m.source_message_id, COALESCE(m.subject, ''), COALESCE(NULLIF(p.display_name, ''), p.email_address, ''), m.sent_at
		FROM messages m LEFT JOIN participants p ON p.id = m.sender_id
		WHERE m.source_id = ? AND m.source_message_id IN (%s)`,
		func(rows *sqltrace.Rows) error {
			var id, subject, sender string
			var sent sql.NullTime
			if err := rows.Scan(&id, &subject, &sender, &sent); err != nil {
				return err
			}
			parts := []string{subject, sender}
			if sent.Valid {
				parts = append(parts, sent.Time.UTC().Format("2006-01-02"))
			}
			descriptions[id] = strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), " · ")
			return nil
		})
	if err != nil {
		return nil, fmt.Errorf("describe messages: %w", err)
	}
	keyByRequestedID(s, descriptions, sourceMessageIDs)
	return descriptions, nil
}

// SettleGoneIMAPFailuresContext clears download and save failures for IMAP
// messages that a complete scan no longer finds. scanned maps each mailbox
// the scan covered to every UID it holds. current names every mailbox on the
// server when the scan covered all of them, and is nil otherwise; a mailbox
// missing from it is gone. Mailboxes the scan skipped keep their failures,
// and so do attachment failures, whose message is archived.
func (s *Store) SettleGoneIMAPFailuresContext(ctx context.Context, sourceID, syncRunID int64, scanned map[string][]uint32, current map[string]bool) error {
	items, err := s.ListUnresolvedSyncItemErrors(ctx, sourceID)
	if err != nil {
		return err
	}
	for _, item := range items {
		mailbox, uid, ok := decodeIMAPSourceKey(item.SourceMessageID)
		uids, covered := scanned[mailbox]
		covered = covered || current != nil && !current[mailbox]
		if !ok || !covered || !messageErrorKinds[item.ErrorKind] || slices.Contains(uids, uid) {
			continue
		}
		if err := s.RecordSyncRunItemContext(ctx, SyncRunItem{SyncRunID: syncRunID, SourceMessageID: item.SourceMessageID, Phase: "fetch", Status: SyncRunItemStatusSkipped, ErrorKind: "message_gone"}); err != nil {
			return fmt.Errorf("settle deleted IMAP message: %w", err)
		}
	}
	return nil
}
