package store

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/sourcescope"
)

// MessageImportReference identifies an email or an imported message.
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
			targets = rfc822MessageIDStorageForms(ref.RFCMessageID)
		}
		for _, target := range targets {
			if _, err := q.Exec(`INSERT INTO import_message_links (message_id, target_source, target_id) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, id, ref.SourceIdentifier, target); err != nil {
				return err
			}
		}
	}
	return nil
}

type resolvedImportLink struct {
	anchor, peer int64
}

func resolveImportLinks(ctx context.Context, db SQLReader, rebind func(string) string, lower func(string) string, prefix string, ids []int64) ([]resolvedImportLink, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	incoming, incomingArgs := sourcescope.IncomingPredicate(ctx, "m.id", "m.source_id", lower)
	visible := LiveMessagesWhere("m", false) + scope + " AND " + incoming
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	statement := fmt.Sprintf(`WITH anchors AS (
 SELECT m.id, m.rfc822_message_id, m.source_id, m.source_message_id, m.message_type
 FROM %[1]smessages m WHERE m.id IN (%[2]s) AND %[3]s
), pairs(anchor, peer) AS (
 SELECT a.id, t.id FROM anchors a JOIN %[1]simport_message_links l ON l.message_id=a.id AND l.target_source='' JOIN %[1]smessages t ON t.rfc822_message_id=l.target_id AND COALESCE(t.message_type,'') IN ('','email')
 UNION SELECT a.id, t.id FROM anchors a JOIN %[1]simport_message_links l ON l.message_id=a.id AND l.target_source<>'' JOIN %[1]ssources s ON s.identifier=l.target_source AND s.source_type='message_import' JOIN %[1]smessages t ON t.source_id=s.id AND t.source_message_id=l.target_id
 UNION SELECT a.id, l.message_id FROM anchors a JOIN %[1]simport_message_links l ON l.target_source='' AND l.target_id=a.rfc822_message_id WHERE COALESCE(a.message_type,'') IN ('','email')
 UNION SELECT a.id, l.message_id FROM anchors a JOIN %[1]ssources s ON s.id=a.source_id AND s.source_type='message_import' JOIN %[1]simport_message_links l ON l.target_source=s.identifier AND l.target_id=a.source_message_id
)
SELECT p.anchor, m.id FROM pairs p JOIN %[1]smessages m ON m.id=p.peer WHERE m.id<>p.anchor AND %[3]s ORDER BY p.anchor,m.id`, prefix, placeholders, visible)
	args = append(args, scopeArgs...)
	args = append(args, incomingArgs...)
	args = append(args, scopeArgs...)
	args = append(args, incomingArgs...)
	rows, err := db.QueryContext(ctx, rebind(statement), args...)
	if err != nil {
		return nil, fmt.Errorf("resolve imported message links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var links []resolvedImportLink
	for rows.Next() {
		var l resolvedImportLink
		if err := rows.Scan(&l.anchor, &l.peer); err != nil {
			return nil, err
		}
		links = append(links, l)
	}
	return links, rows.Err()
}

func populateImportLinks(ctx context.Context, db SQLReader, rebind func(string) string, lower func(string) string, prefix string, messages []APIMessage) error {
	ids := make([]int64, len(messages))
	index := make(map[int64]int, len(messages))
	for i := range messages {
		ids[i] = messages[i].ID
		index[ids[i]] = i
		messages[i].LinkedMessageIDs = nil
	}
	links, err := resolveImportLinks(ctx, db, rebind, lower, prefix, ids)
	if err != nil {
		return err
	}
	for _, l := range links {
		m := &messages[index[l.anchor]]
		if len(m.LinkedMessageIDs) == 0 || m.LinkedMessageIDs[len(m.LinkedMessageIDs)-1] != l.peer {
			m.LinkedMessageIDs = append(m.LinkedMessageIDs, l.peer)
		}
	}
	return nil
}
