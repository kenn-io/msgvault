package store

import (
	"context"
)

// activityUnsentSQL keeps sent copies eligible even when dedup retained draft
// evidence. Saved IMAP Sent origin survives moves out of Sent.
func (s *Store) activityUnsentSQL() string {
	return activityUnsentInSchemaSQL(s.dialect, "")
}

func activityUnsentInSchemaSQL(dialect Dialect, schema string) string {
	return `(NOT COALESCE(m.is_sent, TRUE) OR (` + draftEvidenceInSchemaSQL(schema, "m", "src") + `
		AND NOT ` + SentConfirmedSQL(dialect, schema, "m", "src") + `))`
}

func imapContentOriginSQL(dialect Dialect, m string) string {
	metadata := m + ".metadata"
	if dialect.DriverName() != postgresDriverName {
		metadata = "(CASE WHEN json_valid(" + metadata + ") THEN " + metadata + " END)"
	}
	return `COALESCE(` + metadata + ` ->> 'imap_content_origin', '')`
}

// SentConfirmedSQL recognizes saved sent evidence after a folder change or a
// current Sent label belonging to the message source.
func SentConfirmedSQL(dialect Dialect, schema, m, src string) string {
	return `(` + imapContentOriginSQL(dialect, m) + ` = 'sent'
		OR EXISTS (SELECT 1 FROM ` + schema + `message_labels ml JOIN ` + schema + `labels l ON l.id = ml.label_id
		WHERE ml.message_id = ` + m + `.id AND l.source_id = ` + m + `.source_id
		  AND (` + sentFolderLabelSQL("l") + ` OR ` + sentGmailLabelSQL("l", src) + `)))`
}

// MessageSentConfirmed reports saved sent evidence; a failed read counts as none.
func (s *Store) MessageSentConfirmed(ctx context.Context, id int64) (sent bool) {
	query := `SELECT ` + SentConfirmedSQL(s.dialect, "", "m", "src") + ` FROM messages m JOIN sources src ON src.id=m.source_id WHERE m.id=?`
	return s.db.QueryRowContext(ctx, s.Rebind(query), id).Scan(&sent) == nil && sent
}
