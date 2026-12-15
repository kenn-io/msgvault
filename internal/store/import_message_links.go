package store

import (
	"context"
	"database/sql"
	"encoding/json"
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
	_, err := q.Exec(`DELETE FROM message_link_pins WHERE message_id = ? AND target_id <> '' AND NOT EXISTS (SELECT 1 FROM import_message_links l WHERE l.message_id = message_link_pins.message_id AND l.target_source = message_link_pins.target_source AND l.target_id = message_link_pins.target_id)`, id)
	return err
}

// resolvedImportLink preserves which visible endpoint owns the claim.
type resolvedImportLink struct {
	anchor, peer, owner, claimOwner int64
	source, target                  string
	// Set only for pins, whose claim owner may no longer exist.
	claimSource sql.NullInt64
	claimFrom   sql.NullString
}

// importLinkOwnerScope applies read access to the claim's owner, which may be a
// hidden copy that neither visible endpoint check covers.
func importLinkOwnerScope(ctx context.Context, lower func(string) string) (string, []any) {
	scope, args := sourceScopeClause(ctx, "owner.source_id")
	incoming, incomingArgs := sourcescope.IncomingPredicate(ctx, "owner.id", "owner.source_id", lower)
	return scope + " AND " + incoming, append(args, incomingArgs...)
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
	ownerScope, ownerArgs := importLinkOwnerScope(ctx, lower)
	visible := LiveMessagesWhere("m", false) + scope + " AND " + incoming
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	// Edges only apply while their owning copy is hidden; undoing dedup therefore
	// immediately restores the independent message.
	statement := fmt.Sprintf(`WITH RECURSIVE
 anchors(id, rfc, message_type) AS (SELECT m.id, m.rfc822_message_id, m.message_type FROM %[1]smessages m WHERE m.id IN (%[2]s) AND %[3]s),
 sides(n) AS (SELECT 1 UNION ALL SELECT 2), -- one per survivor table, so each step stays an index lookup
 copies(anchor, id) AS (
  SELECT id, id FROM anchors
  UNION SELECT a.id, h.id FROM anchors a CROSS JOIN %[1]smessages h ON h.rfc822_message_id IN (a.rfc, CASE WHEN substr(a.rfc,1,1)='<' AND substr(a.rfc,length(a.rfc),1)='>' THEN substr(a.rfc,2,length(a.rfc)-2) ELSE '<' || a.rfc || '>' END) AND a.rfc IS NOT NULL AND a.rfc<>'' AND h.deleted_at IS NOT NULL AND h.delete_batch_id IS NOT NULL AND COALESCE(a.message_type,'') IN ('','email') AND COALESCE(h.message_type,'') IN ('','email') AND NOT EXISTS (SELECT 1 FROM %[1]smeeting_copy_survivors c WHERE c.message_id=h.id) AND NOT EXISTS (SELECT 1 FROM %[1]ssource_merge_messages sm WHERE sm.message_id=h.id AND sm.survivor_message_id IS NOT NULL)
  UNION SELECT c.anchor, h.id FROM copies c CROSS JOIN sides k ON k.n>0 LEFT JOIN %[1]smeeting_copy_survivors mc ON k.n=1 AND mc.survivor_message_id=c.id LEFT JOIN %[1]ssource_merge_messages sm ON k.n=2 AND sm.survivor_message_id=c.id CROSS JOIN %[1]smessages h ON h.id=COALESCE(mc.message_id,sm.message_id) AND h.deleted_at IS NOT NULL
 ),
 names(anchor, id, rfc, source, external) AS (
  SELECT c.anchor, m.id, CASE WHEN COALESCE(m.message_type,'') IN ('','email') THEN m.rfc822_message_id ELSE NULL END, CASE WHEN s.source_type='message_import' THEN s.identifier ELSE NULL END, m.source_message_id
  FROM copies c JOIN %[1]smessages m ON m.id=c.id JOIN %[1]ssources s ON s.id=m.source_id
  UNION SELECT c.anchor, c.id, NULL, s.identifier, sm.original_message_id FROM copies c JOIN %[1]ssource_merge_messages sm ON sm.message_id=c.id JOIN %[1]ssources s ON s.id=sm.original_source_id AND s.source_type='message_import'
 ),
 raw(anchor, peer, owner, target_source, target_id, claim_source_id, claim_from) AS (
  SELECT c.anchor, t.id, l.message_id, l.target_source, l.target_id, CAST(NULL AS BIGINT), CAST(NULL AS TEXT) FROM copies c CROSS JOIN %[1]simport_message_links l ON l.message_id=c.id AND l.target_source='' CROSS JOIN %[1]smessages t ON t.rfc822_message_id=l.target_id AND COALESCE(t.message_type,'') IN ('','email')
  UNION SELECT c.anchor, t.id, l.message_id, l.target_source, l.target_id, NULL, NULL FROM copies c CROSS JOIN %[1]simport_message_links l ON l.message_id=c.id AND l.target_source<>'' CROSS JOIN %[1]ssources s ON s.identifier=l.target_source AND s.source_type='message_import' CROSS JOIN %[1]smessages t ON t.source_id=s.id AND t.source_message_id=l.target_id
  UNION SELECT c.anchor, sm.message_id, l.message_id, l.target_source, l.target_id, NULL, NULL FROM copies c CROSS JOIN %[1]simport_message_links l ON l.message_id=c.id AND l.target_source<>'' CROSS JOIN %[1]ssources s ON s.identifier=l.target_source AND s.source_type='message_import' CROSS JOIN %[1]ssource_merge_messages sm ON sm.original_source_id=s.id AND sm.original_message_id=l.target_id
  UNION SELECT n.anchor, l.message_id, l.message_id, l.target_source, l.target_id, NULL, NULL FROM names n CROSS JOIN %[1]simport_message_links l ON l.target_source='' AND l.target_id=n.rfc
  UNION SELECT n.anchor, l.message_id, l.message_id, l.target_source, l.target_id, NULL, NULL FROM names n CROSS JOIN %[1]simport_message_links l ON l.target_source=n.source AND l.target_id=n.external
  UNION SELECT c.anchor, p.linked_message_id, p.message_id, p.target_source, p.target_id, p.claim_source_id, p.claim_from FROM copies c CROSS JOIN %[1]smessage_link_pins p ON p.message_id=c.id
  UNION SELECT c.anchor, p.message_id, p.message_id, p.target_source, p.target_id, p.claim_source_id, p.claim_from FROM copies c CROSS JOIN %[1]smessage_link_pins p ON p.linked_message_id=c.id
 ),
 resolved(anchor, peer, owner, target_source, target_id, claim_source_id, claim_from) AS (
  SELECT anchor, peer, owner, target_source, target_id, claim_source_id, claim_from FROM raw
  UNION SELECT r.anchor, COALESCE(mc.survivor_message_id,sm.survivor_message_id), r.owner, r.target_source, r.target_id, r.claim_source_id, r.claim_from FROM resolved r CROSS JOIN %[1]smessages h ON h.id=r.peer AND h.deleted_at IS NOT NULL CROSS JOIN sides k ON k.n>0 LEFT JOIN %[1]smeeting_copy_survivors mc ON k.n=1 AND mc.message_id=h.id LEFT JOIN %[1]ssource_merge_messages sm ON k.n=2 AND sm.message_id=h.id WHERE COALESCE(mc.survivor_message_id,sm.survivor_message_id) IS NOT NULL
 ),
 pairs AS (
  SELECT r.*, CASE WHEN EXISTS (SELECT 1 FROM copies c WHERE c.anchor=r.anchor AND c.id=r.owner) THEN r.anchor ELSE r.peer END AS visible_owner FROM resolved r
 )
 SELECT p.anchor, m.id, p.visible_owner, p.owner, p.target_source, p.target_id, p.claim_source_id, p.claim_from FROM pairs p JOIN %[1]smessages m ON m.id=p.peer JOIN %[1]smessages owner ON owner.id=p.owner WHERE m.id<>p.anchor AND %[3]s %[4]s ORDER BY p.anchor,m.id`, prefix, placeholders, visible, ownerScope)
	// SQLite uses CROSS JOIN to preserve lookup order; PostgreSQL's CROSS JOIN
	// and DuckDB do not accept an ON clause and choose their own join order.
	if prefix != "" || rebind("?") != "?" {
		statement = strings.ReplaceAll(statement, "CROSS JOIN", "JOIN")
	}
	args = append(args, scopeArgs...)
	args = append(args, incomingArgs...)
	args = append(args, scopeArgs...)
	args = append(args, incomingArgs...)
	args = append(args, ownerArgs...)
	rows, err := db.QueryContext(ctx, rebind(statement), args...)
	if err != nil {
		return nil, fmt.Errorf("resolve imported message links: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var links []resolvedImportLink
	for rows.Next() {
		var l resolvedImportLink
		if err := rows.Scan(&l.anchor, &l.peer, &l.owner, &l.claimOwner, &l.source, &l.target, &l.claimSource, &l.claimFrom); err != nil {
			return nil, err
		}
		if l.claimSource.Valid {
			var from []string
			if err := json.Unmarshal([]byte(l.claimFrom.String), &from); err != nil {
				return nil, fmt.Errorf("decode pinned link sender: %w", err)
			}
			if !sourcescope.Allows(ctx, l.claimSource.Int64, from) {
				continue
			}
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

type importLinkPinner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// pinImportLink saves a resolved link with its claim owner's source and From
// snapshot, so later reads can authorize it after that owner is gone.
func pinImportLink(ctx context.Context, tx importLinkPinner, rebind func(string) string, prefix string, peer int64, l resolvedImportLink) error {
	source, target := l.source, l.target
	if l.owner != l.claimOwner {
		source, target = "", ""
	}
	if !l.claimSource.Valid {
		rows, err := tx.QueryContext(ctx, rebind(`SELECT m.source_id, r.id, COALESCE(r.email_address, '') FROM `+prefix+`messages m LEFT JOIN `+prefix+`message_recipients r ON r.message_id = m.id AND r.recipient_type = 'from' WHERE m.id = ? ORDER BY 3`), l.claimOwner)
		if err != nil {
			return fmt.Errorf("read link claim sender: %w", err)
		}
		defer func() { _ = rows.Close() }()
		from := []string{}
		for rows.Next() {
			var recipient sql.NullInt64
			var address string
			if err := rows.Scan(&l.claimSource, &recipient, &address); err != nil {
				return err
			}
			if recipient.Valid {
				from = append(from, address)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		encoded, err := json.Marshal(from)
		if err != nil {
			return err
		}
		l.claimFrom.String = string(encoded)
	}
	_, err := tx.ExecContext(ctx, rebind(`INSERT INTO message_link_pins(message_id, linked_message_id, target_source, target_id, claim_source_id, claim_from) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`), l.owner, peer, source, target, l.claimSource.Int64, l.claimFrom.String)
	return err
}

// preservePurgedImportLinks retains resolved pairs before hidden copies vanish.
func (s *Store) preservePurgedImportLinks(ctx context.Context, tx *loggedTx, predicate string, args ...any) error {
	query := `WITH RECURSIVE edges(child, parent) AS (
 SELECT c.message_id, c.survivor_message_id FROM meeting_copy_survivors c JOIN messages h ON h.id=c.message_id WHERE h.deleted_at IS NOT NULL
 UNION SELECT c.message_id, c.survivor_message_id FROM source_merge_messages c JOIN messages h ON h.id=c.message_id WHERE h.deleted_at IS NOT NULL AND c.survivor_message_id IS NOT NULL
 ), chain(id) AS (
 SELECT id FROM messages WHERE ` + predicate + ` UNION SELECT e.parent FROM chain c JOIN edges e ON e.child=c.id
 ) SELECT m.id FROM chain c JOIN messages m ON m.id=c.id WHERE m.deleted_at IS NULL
 UNION SELECT v.id FROM messages h CROSS JOIN messages v ON v.rfc822_message_id IN (h.rfc822_message_id, CASE WHEN substr(h.rfc822_message_id,1,1)='<' AND substr(h.rfc822_message_id,length(h.rfc822_message_id),1)='>' THEN substr(h.rfc822_message_id,2,length(h.rfc822_message_id)-2) ELSE '<' || h.rfc822_message_id || '>' END) WHERE h.id IN (SELECT id FROM messages WHERE ` + predicate + `) AND h.rfc822_message_id IS NOT NULL AND h.rfc822_message_id<>'' AND COALESCE(h.message_type,'') IN ('','email') AND COALESCE(v.message_type,'') IN ('','email') AND v.deleted_at IS NULL AND NOT EXISTS (SELECT 1 FROM edges e WHERE e.child=h.id)`
	if s.IsPostgreSQL() {
		query = strings.ReplaceAll(query, "CROSS JOIN", "JOIN")
	}
	queryArgs := append(append([]any(nil), args...), args...)
	rows, err := tx.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return fmt.Errorf("find purge survivors: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for start := 0; start < len(ids); start += 200 {
		links, err := resolveImportLinks(ctx, tx.callerTransaction(), s.Rebind, s.dialect.UnicodeLowerExpression, "", ids[start:min(start+200, len(ids))])
		if err != nil {
			return err
		}
		for _, l := range links {
			peer := l.peer
			if l.owner != l.anchor {
				peer = l.anchor
			}
			if err := pinImportLink(ctx, tx.callerTransaction(), s.Rebind, "", peer, l); err != nil {
				return err
			}
		}
	}
	// Redirect incoming survivor edges past copies in this purge before their
	// foreign keys are cleared. The recursive UNION terminates even on bad cycles.
	for _, table := range []string{"meeting_copy_survivors", "source_merge_messages"} {
		statement := `WITH RECURSIVE purged(id) AS (SELECT id FROM messages WHERE ` + predicate + `), edges(child,parent) AS (
 SELECT c.message_id,c.survivor_message_id FROM meeting_copy_survivors c JOIN messages h ON h.id=c.message_id WHERE h.deleted_at IS NOT NULL
 UNION SELECT c.message_id,c.survivor_message_id FROM source_merge_messages c JOIN messages h ON h.id=c.message_id WHERE h.deleted_at IS NOT NULL AND c.survivor_message_id IS NOT NULL
 ), paths(origin,id) AS (
 SELECT child,parent FROM edges WHERE parent IN (SELECT id FROM purged)
 UNION SELECT p.origin,e.parent FROM paths p JOIN edges e ON e.child=p.id WHERE p.id IN (SELECT id FROM purged)
 ) UPDATE ` + table + ` SET survivor_message_id=(SELECT MIN(id) FROM paths WHERE origin=` + table + `.message_id AND id NOT IN (SELECT id FROM purged)) WHERE message_id NOT IN (SELECT id FROM purged) AND survivor_message_id IN (SELECT id FROM purged) AND EXISTS (SELECT 1 FROM paths WHERE origin=` + table + `.message_id AND id NOT IN (SELECT id FROM purged))`
		if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
			return fmt.Errorf("redirect %s survivor: %w", table, err)
		}
	}
	return nil
}
