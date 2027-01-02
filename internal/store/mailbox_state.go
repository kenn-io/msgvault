package store

import (
	"context"
	"fmt"
)

// MailboxStateSelectSQL projects each email's provider Inbox and read state,
// which is separate from msgvault's local read state. It runs on SQLite,
// PostgreSQL, and DuckDB over an attached SQLite archive; prefix is the
// attached schema qualifier, such as "sqlite_db.". A message deleted from its
// source, one with no provider observation, or an archive-only message from a
// merged account, which its destination provider never reports, is unknown:
// it has no row, or for Gmail a row of unknowns. An archive-only message keeps
// its labels, observations, and mailbox copies as history.
//
// Gmail state comes from the INBOX and UNREAD system labels, which sync keeps
// current from full fetches and label history. Only the account's own provider
// labels record an observation: a Gmail message whose only labels came from
// another source, or are history without a provider ID, is unknown. Microsoft state comes from
// provider_mailbox_observations. IMAP state comes from the flags on the
// message's archived mailbox copies, which IMAP sync keeps to each mailbox's
// current UIDVALIDITY epoch. Every copy has its own \Seen flag, so a message
// with an Inbox copy takes its read state from its Inbox copies only. A
// message with no Inbox copy is outside the Inbox only when the account syncs
// its Inbox; otherwise its Inbox membership is unknown. The flag match names
// an escape character so PostgreSQL reads the JSON backslash literally.
func MailboxStateSelectSQL(prefix string) string {
	return fmt.Sprintf(`
SELECT m.id AS message_id,
	CASE WHEN COUNT(l.id) = 0 THEN 'unknown'
		WHEN MAX(CASE WHEN l.label_type = 'system' AND l.source_label_id = 'INBOX' THEN 1 ELSE 0 END) = 1 THEN 'inbox' ELSE 'outside' END AS inbox_state,
	CASE WHEN COUNT(l.id) = 0 THEN 'unknown'
		WHEN MAX(CASE WHEN l.label_type = 'system' AND l.source_label_id = 'UNREAD' THEN 1 ELSE 0 END) = 1 THEN 'unread' ELSE 'read' END AS read_state
FROM %[1]smessages m
JOIN %[1]ssources s ON s.id = m.source_id
LEFT JOIN %[1]smessage_labels ml ON ml.message_id = m.id
LEFT JOIN %[1]slabels l ON l.id = ml.label_id AND l.source_id = m.source_id AND l.source_label_id <> ''
WHERE s.source_type = 'gmail' AND (m.message_type IS NULL OR m.message_type = '' OR m.message_type = 'email') AND m.deleted_from_source_at IS NULL
	AND NOT EXISTS (SELECT 1 FROM %[1]ssource_merge_archive_only_messages a WHERE a.message_id = m.id)
GROUP BY m.id
UNION ALL
SELECT o.message_id,
	CASE WHEN o.is_inbox THEN 'inbox' WHEN NOT o.is_inbox THEN 'outside' ELSE 'unknown' END AS inbox_state,
	CASE WHEN o.provider_read THEN 'read' WHEN NOT o.provider_read THEN 'unread' ELSE 'unknown' END AS read_state
FROM %[1]sprovider_mailbox_observations o
JOIN %[1]smessages m ON m.id = o.message_id
WHERE m.deleted_from_source_at IS NULL
	AND NOT EXISTS (SELECT 1 FROM %[1]ssource_merge_archive_only_messages a WHERE a.message_id = m.id)
UNION ALL
SELECT copies.message_id,
	CASE WHEN MAX(copies.in_inbox) = 1 THEN 'inbox'
		WHEN MAX(inbox_synced.source_id) IS NOT NULL THEN 'outside'
		ELSE 'unknown' END AS inbox_state,
	CASE WHEN MAX(copies.in_inbox) = 1 THEN
			CASE WHEN MIN(CASE WHEN copies.in_inbox = 1 THEN copies.seen END) = 1 THEN 'read' ELSE 'unread' END
		WHEN MIN(copies.seen) = 1 THEN 'read'
		ELSE 'unread' END AS read_state
FROM (
	SELECT mm.message_id, mm.source_id,
		CASE WHEN UPPER(mm.mailbox) = 'INBOX' THEN 1 ELSE 0 END AS in_inbox,
		CASE WHEN LOWER(CAST(mm.flags AS VARCHAR)) LIKE '%%"\\seen"%%' ESCAPE '!' THEN 1 ELSE 0 END AS seen
	FROM %[1]simap_message_memberships mm
	JOIN %[1]smessages m ON m.id = mm.message_id
	WHERE m.deleted_from_source_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM %[1]ssource_merge_archive_only_messages a WHERE a.message_id = m.id)
) copies
LEFT JOIN (
	SELECT DISTINCT source_id FROM %[1]simap_folder_state WHERE UPPER(mailbox) = 'INBOX'
) inbox_synced ON inbox_synced.source_id = copies.source_id
GROUP BY copies.message_id`, prefix)
}

// copyMergedLabelsBodySQL is the SELECT/INSERT body shared by
// copyMergedLabelsSQL and copyMergedNonDraftLabelsSQL.
const copyMergedLabelsBodySQL = `INSERT INTO message_labels(message_id, label_id)
 SELECT survivor.id, ml.label_id FROM message_labels ml JOIN messages survivor ON survivor.id = ?
 WHERE ml.message_id = ? AND NOT EXISTS (
 SELECT 1 FROM labels l JOIN sources s ON s.id = survivor.source_id
 WHERE l.id = ml.label_id AND l.source_id = survivor.source_id AND s.source_type = 'gmail'
 AND l.label_type = 'system' AND l.source_label_id IN ('INBOX', 'UNREAD')
 AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages a WHERE a.message_id = survivor.id))`

// copyMergedLabelsSQL copies a hidden copy's labels onto the surviving message
// of a source merge or deduplication. Its arguments are the survivor's and the
// hidden copy's message IDs. A live Gmail survivor's own INBOX and UNREAD
// labels are its provider status, so the hidden copy keeps those as history.
const copyMergedLabelsSQL = copyMergedLabelsBodySQL + `
 ON CONFLICT (message_id, label_id) DO NOTHING`

// MicrosoftMailboxObservation is what one Graph response reported about a
// message. A nil field is one the response did not report.
type MicrosoftMailboxObservation struct {
	ProviderID string
	Inbox      *bool
	Read       *bool
}

// ObserveMicrosoftMailboxesContext saves one sync page's observations
// together. Observations of messages the archive does not hold are skipped.
func (s *Store) ObserveMicrosoftMailboxesContext(ctx context.Context, sourceID int64, observations []MicrosoftMailboxObservation) error {
	if len(observations) == 0 {
		return nil
	}
	return s.withSyncSourceWriteContext(ctx, sourceID, func(q querier) error {
		for _, o := range observations {
			// A field the response did not report keeps the saved value, so a
			// message never observed stays unknown. Unchanged rows are not
			// rewritten, which keeps them out of the cache journal.
			if _, err := q.Exec(`INSERT INTO provider_mailbox_observations (message_id, is_inbox, provider_read)
SELECT m.id, ?, ? FROM messages m JOIN sources s ON s.id = m.source_id
WHERE m.source_id = ? AND m.source_message_id = ? AND s.source_type = 'msmail'
ON CONFLICT (message_id) DO UPDATE SET
	is_inbox = COALESCE(excluded.is_inbox, provider_mailbox_observations.is_inbox),
	provider_read = COALESCE(excluded.provider_read, provider_mailbox_observations.provider_read)
WHERE COALESCE(excluded.is_inbox, provider_mailbox_observations.is_inbox) IS DISTINCT FROM provider_mailbox_observations.is_inbox
	OR COALESCE(excluded.provider_read, provider_mailbox_observations.provider_read) IS DISTINCT FROM provider_mailbox_observations.provider_read`,
				o.Inbox, o.Read, sourceID, o.ProviderID); err != nil {
				return fmt.Errorf("observe Microsoft mailbox state: %w", err)
			}
		}
		return nil
	})
}
