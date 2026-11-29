package store

import (
	"context"
	"fmt"
)

// MailboxStateSelectSQL projects each email's provider Inbox and read state,
// which is separate from msgvault's local read state. It runs on SQLite and on
// DuckDB over an attached SQLite archive; prefix is the attached schema
// qualifier, such as "sqlite_db.". A message without a provider observation,
// or one deleted from its source, has no row, and readers report it as
// unknown.
//
// Gmail and Microsoft states come from provider_mailbox_observations. IMAP
// states come from the flags on the message's archived mailbox copies, which
// IMAP sync keeps to each mailbox's current UIDVALIDITY epoch. Every copy has
// its own \Seen flag, so a message with an Inbox copy takes its read state
// from its Inbox copies only. A message with no Inbox copy is outside the
// Inbox only when the account syncs its Inbox; otherwise its Inbox membership
// is unknown.
func MailboxStateSelectSQL(prefix string) string {
	return fmt.Sprintf(`
SELECT o.message_id,
	CASE WHEN o.is_inbox THEN 'inbox' WHEN NOT o.is_inbox THEN 'outside' ELSE 'unknown' END AS inbox_state,
	CASE WHEN o.provider_read THEN 'read' WHEN NOT o.provider_read THEN 'unread' ELSE 'unknown' END AS read_state
FROM %[1]sprovider_mailbox_observations o
JOIN %[1]smessages m ON m.id = o.message_id
WHERE m.deleted_from_source_at IS NULL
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
		CASE WHEN instr(LOWER(CAST(mm.flags AS VARCHAR)), '"\\seen"') > 0 THEN 1 ELSE 0 END AS seen
	FROM %[1]simap_message_memberships mm
	JOIN %[1]smessages m ON m.id = mm.message_id
	WHERE m.deleted_from_source_at IS NULL
) copies
LEFT JOIN (
	SELECT DISTINCT source_id FROM %[1]simap_folder_state WHERE UPPER(mailbox) = 'INBOX'
) inbox_synced ON inbox_synced.source_id = copies.source_id
GROUP BY copies.message_id`, prefix)
}

// upsertProviderMailboxTx saves the (message_id, is_inbox, provider_read)
// rows selectSQL returns. A NULL field is one the provider response did not
// report: it keeps what an earlier observation saved, and a message never
// observed stays unknown. selectSQL needs a WHERE clause so SQLite can parse
// the upsert after it.
func upsertProviderMailboxTx(q querier, selectSQL string, args ...any) error {
	_, err := q.Exec(`INSERT INTO provider_mailbox_observations (message_id, is_inbox, provider_read)
`+selectSQL+`
ON CONFLICT (message_id) DO UPDATE SET
	is_inbox = COALESCE(excluded.is_inbox, provider_mailbox_observations.is_inbox),
	provider_read = COALESCE(excluded.provider_read, provider_mailbox_observations.provider_read)
WHERE COALESCE(excluded.is_inbox, provider_mailbox_observations.is_inbox) IS DISTINCT FROM provider_mailbox_observations.is_inbox
	OR COALESCE(excluded.provider_read, provider_mailbox_observations.provider_read) IS DISTINCT FROM provider_mailbox_observations.provider_read`,
		args...)
	return err
}

// observeGmailMailboxTx records a Gmail message's Inbox and read state from
// its INBOX and UNREAD system labels. Only a complete label set, from a full
// message fetch, can start an observation. A history delta reports only the
// labels that changed, so it refreshes an observation that exists but cannot
// start one for a message archived before observations began.
func observeGmailMailboxTx(q querier, messageID int64, complete bool) error {
	guard := ""
	if !complete {
		guard = " AND EXISTS (SELECT 1 FROM provider_mailbox_observations old WHERE old.message_id = m.id)"
	}
	if err := upsertProviderMailboxTx(q, `SELECT m.id,
	EXISTS (SELECT 1 FROM message_labels ml JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = m.id AND l.source_id = m.source_id AND l.source_label_id = 'INBOX' AND l.label_type = 'system'),
	NOT EXISTS (SELECT 1 FROM message_labels ml JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = m.id AND l.source_id = m.source_id AND l.source_label_id = 'UNREAD' AND l.label_type = 'system')
FROM messages m JOIN sources s ON s.id = m.source_id
WHERE m.id = ? AND s.source_type = 'gmail' AND m.message_type = 'email'`+guard, messageID); err != nil {
		return fmt.Errorf("observe Gmail mailbox state: %w", err)
	}
	return nil
}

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
			if err := upsertProviderMailboxTx(q, `SELECT m.id, ?, ?
FROM messages m JOIN sources s ON s.id = m.source_id
WHERE m.source_id = ? AND m.source_message_id = ? AND s.source_type = 'msmail'`,
				o.Inbox, o.Read, sourceID, o.ProviderID); err != nil {
				return fmt.Errorf("observe Microsoft mailbox state: %w", err)
			}
		}
		return nil
	})
}
