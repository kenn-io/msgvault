package store

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/sourcescope"
)

// MessageImportReference holds either a mail Message-ID or an on-demand import's
// source identifier and external ID. It never stores a local archive row ID.
type MessageImportReference struct {
	RFCMessageID     string `json:"rfc822_message_id,omitempty" maxLength:"514"`
	SourceIdentifier string `json:"source_identifier,omitempty" maxLength:"128"`
	ExternalID       string `json:"external_id,omitempty" maxLength:"256"`
}

func replaceMessageReferences(q querier, id int64, refs []MessageImportReference) error {
	if _, err := q.Exec("DELETE FROM import_message_links WHERE message_id = ?", id); err != nil {
		return err
	}
	for _, ref := range refs {
		targets := []string{ref.ExternalID}
		if ref.RFCMessageID != "" {
			// Both forms can occur in archived headers. Index both so either
			// direction is an equality lookup, including mail imported later.
			targets = rfc822MessageIDStorageForms(ref.RFCMessageID)
		}
		for _, target := range targets {
			if _, err := q.Exec(`INSERT INTO import_message_links (message_id, target_source, target_id)
				VALUES (?, ?, ?)`, id, ref.SourceIdentifier, target); err != nil {
				return err
			}
		}
	}
	return nil
}

// populateImportLinks resolves both directions for a window in one query.
// Endpoints are filtered before any IDs leave the store. Nothing about an
// unresolved, deleted or out-of-scope target is exposed to the reader.
func populateImportLinks(ctx context.Context, db SQLReader, rebind func(string) string, lower func(string) string, prefix string, messages []APIMessage) error {
	if len(messages) == 0 {
		return nil
	}
	index := make(map[int64]int, len(messages))
	args := make([]any, 0, len(messages))
	for i := range messages {
		index[messages[i].ID] = i
		args = append(args, messages[i].ID)
		messages[i].LinkedMessageIDs = nil
	}
	scope, sourceArgs := sourceScopeClause(ctx, "m.source_id")
	incoming, senderArgs := sourcescope.IncomingPredicate(ctx, "m.id", "m.source_id", lower)
	visible := LiveMessagesWhere("m", true) + scope + " AND " + incoming
	ids := strings.TrimSuffix(strings.Repeat("?,", len(messages)), ",")
	// UNION collapses reciprocal references. A split order and separate
	// archived copies of the same mail still return each visible message.
	// Keep the link lookup before the mail lookup. Without CROSS JOIN,
	// SQLite can scan all messages even for one anchor with no links.
	statement := fmt.Sprintf(`WITH anchors AS (
		SELECT m.id, m.message_type, m.rfc822_message_id, m.source_message_id, s.source_type, s.identifier
		FROM %[1]smessages m JOIN %[1]ssources s ON s.id = m.source_id
		WHERE m.id IN (%[2]s) AND %[3]s
	), pairs(anchor_id, peer_id) AS (
		SELECT a.id, t.id FROM anchors a
		JOIN %[1]simport_message_links l ON l.message_id = a.id AND l.target_source = ''
		CROSS JOIN %[1]smessages t
		WHERE t.rfc822_message_id = l.target_id AND COALESCE(t.message_type, '') IN ('', 'email')
		UNION
		SELECT a.id, t.id FROM anchors a
		JOIN %[1]simport_message_links l ON l.message_id = a.id AND l.target_source <> ''
		JOIN %[1]ssources s ON s.source_type = 'message_import' AND s.identifier = l.target_source
		JOIN %[1]smessages t ON t.source_id = s.id AND t.source_message_id = l.target_id
		UNION
		SELECT a.id, l.message_id FROM anchors a
		JOIN %[1]simport_message_links l ON l.target_source = '' AND l.target_id = a.rfc822_message_id
		WHERE COALESCE(a.message_type, '') IN ('', 'email')
		UNION
		SELECT a.id, l.message_id FROM anchors a
		JOIN %[1]simport_message_links l ON l.target_source = a.identifier AND l.target_id = a.source_message_id
		WHERE a.source_type = 'message_import'
	)
	SELECT p.anchor_id, m.id FROM pairs p JOIN %[1]smessages m ON m.id = p.peer_id
	WHERE m.id <> p.anchor_id AND %[3]s ORDER BY p.anchor_id, m.id`, prefix, ids, visible)
	for range 2 {
		args = append(args, sourceArgs...)
		args = append(args, senderArgs...)
	}
	rows, err := db.QueryContext(ctx, rebind(statement), args...)
	if err != nil {
		return fmt.Errorf("resolve imported message links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var anchor, peer int64
		if err := rows.Scan(&anchor, &peer); err != nil {
			return err
		}
		msg := &messages[index[anchor]]
		msg.LinkedMessageIDs = append(msg.LinkedMessageIDs, peer)
	}
	return rows.Err()
}
