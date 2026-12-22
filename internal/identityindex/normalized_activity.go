package identityindex

import (
	"fmt"

	"go.kenn.io/msgvault/internal/calevent"
)

// RoomDomainSQL matches a normalized domain against calendar resource domains.
func RoomDomainSQL(col string) string {
	return fmt.Sprintf("(%s = '%s' OR ends_with(%s, '.%s'))", col, calevent.RoomDomain, col, calevent.RoomDomain)
}

// CanonicalParticipantsSQL resolves participants through their identity clusters.
// Its arguments are trusted SQL relations from the cache builder or query engine.
func CanonicalParticipantsSQL(participants, clusters string) string {
	// Older caches can store these columns with other types; cast before
	// COALESCE so mixed BIGINT and VARCHAR columns cannot fail the query.
	return fmt.Sprintf(`SELECT p.id::BIGINT AS participant_id,
	       coalesce(try_cast(c.canonical_id AS BIGINT), p.id::BIGINT) AS canonical_id,
	       lower(coalesce(try_cast(p.domain AS VARCHAR), '')) AS participant_domain
	FROM %s p LEFT JOIN %s c ON c.participant_id = p.id
	WHERE NOT %s OR try_cast(c.canonical_id AS BIGINT) IN (SELECT try_cast(hc.canonical_id AS BIGINT) FROM %s h JOIN %s hc ON hc.participant_id = h.id WHERE NOT %s)`, participants, clusters, RoomDomainSQL("lower(coalesce(try_cast(p.domain AS VARCHAR), ''))"), participants, clusters, RoomDomainSQL("lower(coalesce(try_cast(h.domain AS VARCHAR), ''))"))
}

// OwnerCanonicalsSQL projects confirmed owners through a canonical participant relation.
// Callers deduplicate the result where they combine or join owner sets.
func OwnerCanonicalsSQL(owners, canon string) string {
	return fmt.Sprintf(`SELECT c.canonical_id FROM %s o
	JOIN %s c ON c.participant_id = o.participant_id`, owners, canon)
}

// ConversationRosterSQL unions eligible physical memberships once per
// logical conversation. Both arguments are trusted cache relations.
func ConversationRosterSQL(roster, conversations string) string {
	return `(SELECT c.group_id::BIGINT AS conversation_id, cp.participant_id::BIGINT AS participant_id
		FROM ` + roster + ` cp JOIN ` + conversations + ` c ON c.id = cp.conversation_id
		WHERE c.group_visible GROUP BY 1, 2)`
}

// buildSparseRelationshipActivitySQL writes message facts once and keeps only
// direct canonical edges beside them. Conversation membership stays in the
// conversation_participants base dataset, where it is stored once per thread.
func buildSparseRelationshipActivitySQL(path func(string) string, messages, recipients string, occurredYear int64, unsentMessages string) string {
	if unsentMessages == "" {
		unsentMessages = "(SELECT NULL::BIGINT AS message_id WHERE false)"
	}
	return fmt.Sprintf(`
WITH message_facts AS (
	SELECT m.id::BIGINT AS message_id, coalesce(c.group_id::BIGINT, m.conversation_id::BIGINT) AS conversation_id,
	       m.source_id::BIGINT AS source_id, s.source_type::VARCHAR AS source_type,
	       m.sent_at::TIMESTAMP AS occurred_at, m.message_type::VARCHAR AS message_type,
	       coalesce(try_cast(c.conversation_type AS VARCHAR), '') AS conversation_type,
	       %s AS entry_kind, (%s) AS is_chat,
	       m.is_from_me::BOOLEAN AS is_from_me, m.attachment_count::INTEGER AS attachment_count,
	       coalesce(m.has_attachments::BOOLEAN, false) AS has_attachments,
	       (m.deleted_from_source_at IS NOT NULL) AS deleted_from_source,
	       (u.message_id IS NOT NULL) AS unsent,
	       %s AS email_invite,
	       year(m.sent_at)::SMALLINT AS occurred_year,
	       m.sender_id::BIGINT AS sender_id,
	       m.owner_participant_id::BIGINT AS owner_participant_id
	FROM %s m
	JOIN read_parquet('%s') s ON s.id = m.source_id
	LEFT JOIN read_parquet('%s') c ON c.id = m.conversation_id
	LEFT JOIN %s u ON u.message_id = m.id
	WHERE year(m.sent_at) = %d
), canon AS (
	%s
), owner_canon AS (
	SELECT DISTINCT canonical_id FROM (%s)
), direct_edges AS (
	SELECT mr.message_id::BIGINT AS message_id, mr.participant_id::BIGINT AS participant_id,
	       (mr.recipient_type = 'from' AND mr.participant_id = m.owner_participant_id) AS is_sender,
	       (mr.recipient_type = 'from' AND mr.participant_id = m.owner_participant_id) AS is_owner_sender,
	       (mr.recipient_type = 'from') AS is_author
	FROM %s mr JOIN message_facts m ON m.message_id = mr.message_id
	UNION ALL
	SELECT m.message_id, m.sender_id, true,
	       coalesce(m.sender_id = m.owner_participant_id, false), true
	FROM message_facts m WHERE m.sender_id IS NOT NULL
), relay_domains AS (
	SELECT message_id, %s AS relay_domain FROM %s mr
	WHERE mr.recipient_type = 'from' AND mr.is_relayed
), direct_canon AS (
	SELECT e.*, c.canonical_id, CASE WHEN e.is_author THEN coalesce(r.relay_domain, c.participant_domain) ELSE c.participant_domain END AS participant_domain
	FROM direct_edges e LEFT JOIN canon c USING (participant_id)
	LEFT JOIN relay_domains r USING (message_id)
), direct_agg AS (
	SELECT message_id, canonical_id, participant_domain,
	       bool_or(is_sender) AS is_sender,
	       bool_or(is_owner_sender) AS is_owner_sender,
	       bool_or(is_author) AS is_author
	FROM direct_canon WHERE canonical_id IS NOT NULL
	GROUP BY message_id, canonical_id, participant_domain
)
SELECT m.message_id, m.conversation_id, m.source_id, m.source_type,
       m.occurred_at, m.message_type, m.conversation_type, m.entry_kind,
       m.is_chat, m.is_from_me, m.attachment_count, m.has_attachments,
       m.deleted_from_source, m.unsent, m.email_invite, d.canonical_id, d.participant_domain,
       true AS is_direct, false AS is_conversation_member,
       d.is_sender, d.is_author,
       (o.canonical_id IS NOT NULL OR (m.is_from_me AND d.is_owner_sender)) AS is_owner,
       m.occurred_year
FROM message_facts m JOIN direct_agg d USING (message_id)
LEFT JOIN owner_canon o ON o.canonical_id = d.canonical_id
UNION ALL
SELECT m.message_id, m.conversation_id, m.source_id, m.source_type,
       m.occurred_at, m.message_type, m.conversation_type, m.entry_kind,
       m.is_chat, m.is_from_me, m.attachment_count, m.has_attachments,
       m.deleted_from_source, m.unsent, m.email_invite, NULL::BIGINT AS canonical_id,
       NULL::VARCHAR AS participant_domain,
       EXISTS (SELECT 1 FROM direct_canon d
               WHERE d.message_id = m.message_id AND d.canonical_id IS NULL) AS is_direct,
       false AS is_conversation_member, false AS is_sender,
       false AS is_author, false AS is_owner, m.occurred_year
FROM message_facts m`, EntryKindSQL("m.message_type"),
		IsChatSQL("m.message_type", "coalesce(try_cast(c.conversation_type AS VARCHAR), '')"),
		calevent.EmailInviteSQL("m.message_type", "s.source_type", "COALESCE(m.archive_only, FALSE)"),
		messages, quoteSQLString(path("sources")),
		quoteSQLString(path("conversations")), unsentMessages, occurredYear,
		CanonicalParticipantsSQL(fmt.Sprintf("read_parquet('%s')", quoteSQLString(path("participants"))), fmt.Sprintf("read_parquet('%s')", quoteSQLString(path("participant_clusters")))),
		OwnerCanonicalsSQL(fmt.Sprintf("read_parquet('%s')", quoteSQLString(path("owner_participants"))), "canon"), recipients,
		SenderEnvelopeDomainExpr("mr.email_address"), recipients)
}

// ExpandedActivityRelation restores the logical edge relation on demand from
// sparse message facts and the normalized roster. Its arguments are trusted
// SQL relations produced by the cache builder or query engine. Keep the CTEs
// inlined so query predicates reach Parquet instead of materializing the archive.
func ExpandedActivityRelation(sparse, roster, participants, clusters, owners string) string {
	return expandedActivityRelation(sparse, roster, participants, clusters, owners, false)
}

// buildActivityRelation keeps full roster evidence at each logical chat anchor.
// Earlier group messages need only direct edges and owner presence for scores.
// Query expansion stays complete so message-level person filters keep working.
func buildActivityRelation(sparse, roster, participants, clusters, owners string) string {
	return expandedActivityRelation(sparse, roster, participants, clusters, owners, true)
}

func expandedActivityRelation(sparse, roster, participants, clusters, owners string, logicalBuild bool) string {
	memberCTEs := `, expanded_members AS NOT MATERIALIZED (SELECT * FROM members)`
	factMemberKey, directMemberKey := "", ""
	if logicalBuild {
		// Split the joins before expansion. A residual owner-or-anchor filter
		// on the full message/roster join would still visit the multiplied rows.
		memberCTEs = `, chat_anchors AS (
	SELECT source_id, conversation_id,
	       arg_max(message_id, struct_pack(at := occurred_at, id := message_id)) AS message_id
	FROM facts WHERE is_chat AND NOT unsent GROUP BY source_id, conversation_id
), roster_facts AS NOT MATERIALIZED (
	SELECT f.*, (
		NOT f.is_chat OR lower(f.conversation_type) = 'direct_chat'
		OR EXISTS (SELECT 1 FROM chat_anchors a
		           WHERE a.source_id = f.source_id AND a.conversation_id = f.conversation_id
		             AND a.message_id = f.message_id)
	) AS expand_roster FROM facts f
), expanded_members AS NOT MATERIALIZED (
	SELECT f.message_id, f.occurred_year, cm.*
	FROM (SELECT * FROM roster_facts WHERE expand_roster) f
	JOIN members cm ON cm.conversation_id = f.conversation_id
	UNION ALL
	SELECT f.message_id, f.occurred_year, cm.*
	FROM (SELECT * FROM roster_facts WHERE NOT expand_roster) f
	JOIN (SELECT * FROM members WHERE is_owner) cm ON cm.conversation_id = f.conversation_id
)`
		factMemberKey = " AND cm.message_id = f.message_id AND cm.occurred_year = f.occurred_year"
		directMemberKey = " AND cm.message_id = d.message_id AND cm.occurred_year = d.occurred_year"
	}
	return fmt.Sprintf(`(
WITH raw_activity AS NOT MATERIALIZED (SELECT * FROM %[1]s),
facts AS NOT MATERIALIZED (SELECT * FROM raw_activity WHERE canonical_id IS NULL),
direct AS NOT MATERIALIZED (SELECT * FROM raw_activity WHERE canonical_id IS NOT NULL),
canon AS NOT MATERIALIZED (
	%[3]s
), owner_canon AS NOT MATERIALIZED (
	SELECT DISTINCT canonical_id FROM (%[4]s)
), members AS NOT MATERIALIZED (
	SELECT DISTINCT cp.conversation_id::BIGINT AS conversation_id,
	       c.canonical_id, c.participant_domain,
	       (o.canonical_id IS NOT NULL) AS is_owner
	FROM %[2]s cp
	LEFT JOIN canon c ON c.participant_id = cp.participant_id
	LEFT JOIN owner_canon o ON o.canonical_id = c.canonical_id
)%[5]s
SELECT f.message_id, f.conversation_id, f.source_id, f.source_type,
       f.occurred_at, f.message_type, f.conversation_type, f.entry_kind,
       f.is_chat, f.is_from_me, f.attachment_count, f.has_attachments,
       f.deleted_from_source, f.unsent, f.email_invite, cm.canonical_id, cm.participant_domain,
       coalesce(d.is_direct, false) AS is_direct,
       true AS is_conversation_member, coalesce(d.is_sender, false) AS is_sender,
       coalesce(d.is_author, false) AS is_author,
       (cm.is_owner OR coalesce(d.is_owner, false)) AS is_owner,
       f.occurred_year
FROM facts f JOIN expanded_members cm ON cm.conversation_id = f.conversation_id%[6]s
LEFT JOIN direct d ON d.message_id = f.message_id
                  AND d.occurred_year = f.occurred_year
                  AND d.canonical_id = cm.canonical_id
                  AND d.participant_domain = cm.participant_domain
WHERE cm.canonical_id IS NOT NULL
UNION ALL
SELECT d.message_id, d.conversation_id, d.source_id, d.source_type,
       d.occurred_at, d.message_type, d.conversation_type, d.entry_kind,
       d.is_chat, d.is_from_me, d.attachment_count, d.has_attachments,
       d.deleted_from_source, d.unsent, d.email_invite, d.canonical_id, d.participant_domain,
       d.is_direct, false AS is_conversation_member,
       d.is_sender, d.is_author, d.is_owner, d.occurred_year
FROM direct d
WHERE NOT EXISTS (
	SELECT 1 FROM expanded_members cm WHERE cm.conversation_id = d.conversation_id%[7]s
	AND cm.canonical_id = d.canonical_id
	AND cm.participant_domain = d.participant_domain
)
UNION ALL
SELECT f.message_id, f.conversation_id, f.source_id, f.source_type,
       f.occurred_at, f.message_type, f.conversation_type, f.entry_kind,
       f.is_chat, f.is_from_me, f.attachment_count, f.has_attachments,
       f.deleted_from_source, f.unsent, f.email_invite, NULL::BIGINT AS canonical_id,
       NULL::VARCHAR AS participant_domain,
       false AS is_direct, false AS is_conversation_member,
       false AS is_sender, false AS is_author, false AS is_owner,
       f.occurred_year
FROM facts f
WHERE f.is_direct
   OR EXISTS (SELECT 1 FROM members cm
              WHERE cm.conversation_id = f.conversation_id AND cm.canonical_id IS NULL)
   OR (NOT EXISTS (SELECT 1 FROM direct d WHERE d.message_id = f.message_id)
	       AND NOT EXISTS (SELECT 1 FROM expanded_members cm
	                       WHERE cm.conversation_id = f.conversation_id%[6]s
	                         AND cm.canonical_id IS NOT NULL))
)`, sparse, roster, CanonicalParticipantsSQL(participants, clusters), OwnerCanonicalsSQL(owners, "canon"), memberCTEs, factMemberKey, directMemberKey)
}

// SenderAddressExpr selects the relay address for relayed From rows.
func SenderAddressExpr(recipient, participant string) string {
	return "COALESCE(CASE WHEN " + recipient + ".is_relayed THEN " + recipient + ".email_address END, " + participant + ".email_address)"
}

// SenderAddressMatchExpr keeps relay and participant address lookups separate.
func SenderAddressMatchExpr(recipient, participant string) string {
	return "((" + recipient + ".is_relayed AND LOWER(" + recipient + ".email_address) = ?) OR (NOT " + recipient + ".is_relayed AND (" + participant + ".email_address = ? OR " + participant + ".phone_number = ?)))"
}

// SenderDomainExpr selects the relay domain for relayed From rows.
func SenderDomainExpr(recipient, participant string) string {
	return "COALESCE(" + SenderEnvelopeDomainExpr("CASE WHEN "+recipient+".is_relayed THEN "+recipient+".email_address END") + ", " + participant + ".domain)"
}

// RelayAddressSubquery selects a message's relayed From address.
func RelayAddressSubquery(messageID, recipients string) string {
	return "(SELECT mr_relay.email_address FROM " + recipients + " mr_relay WHERE mr_relay.message_id = " + messageID + " AND mr_relay.recipient_type = 'from' AND mr_relay.is_relayed LIMIT 1)"
}

// RelayAbsentExpr prevents a linked author from replacing the relay sender.
func RelayAbsentExpr(messageID, recipients string) string {
	return "NOT EXISTS (SELECT 1 FROM " + recipients + " mr_guard WHERE mr_guard.message_id = " + messageID + " AND mr_guard.recipient_type = 'from' AND mr_guard.is_relayed)"
}

// ParticipantIdentifierExpr selects a service ID for display when no name is known.
func ParticipantIdentifierExpr(alias, prefix string) string {
	return "(SELECT pi.identifier_value FROM " + prefix + "participant_identifiers pi WHERE pi.participant_id = " + alias + ".id AND pi.identifier_type IN ('x_user', 'line') ORDER BY CASE WHEN pi.identifier_type = 'x_user' THEN 0 ELSE 1 END, pi.identifier_value LIMIT 1)"
}
