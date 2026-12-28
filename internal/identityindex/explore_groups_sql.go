package identityindex

import "strconv"

// ExploreGroupMembershipSQL deduplicates narrow numeric entry/group pairs before joining entry payload.
// Sparse direct edges avoid expanding every message by its conversation roster;
// roster membership is added once per logical entry instead. Chat speakers still
// come only from messages selected by the analytical context.
// Message IDs and negated globally unique conversation IDs keep entry keys numeric.
func ExploreGroupMembershipSQL(dimension, activity, clusters string) string {
	domainCTE := ""
	directJoin, resultJoin := "", ""
	rosterJoin := ""
	directValue := "a.canonical_id"
	rosterValue := "p.canonical_id"
	rosterFilter := "le.entry_kind = 'conversation'"
	resultValue := "gm.group_value AS person_id"
	if dimension == "domain" {
		// The same compact key is used for direct and roster domains, even
		// when several participants or linked aliases share a domain.
		domainCTE = `
), group_domains AS (
	SELECT lower(domain) AS domain, MIN(id) AS domain_id
	FROM participants WHERE domain <> '' GROUP BY lower(domain)`
		directValue, rosterValue = "d.domain_id", "d.domain_id"
		directJoin = " JOIN group_domains d ON d.domain = a.participant_domain"
		rosterJoin = "\n\t\tJOIN group_domains d ON d.domain = p.participant_domain"
		rosterFilter = "true"
		resultJoin = " JOIN group_domains d ON d.domain_id = gm.group_value"
		resultValue = "d.domain AS group_value"
	}
	return domainCTE + `
), group_members AS (
	SELECT entry_id, group_value FROM (
		SELECT CASE WHEN f.is_chat THEN -f.conversation_id ELSE f.message_id END AS entry_id,
			` + directValue + ` AS group_value
		FROM classified f
		JOIN ` + activity + ` a
			ON a.message_id = f.message_id` + directJoin + `
		WHERE a.canonical_id IS NOT NULL AND a.is_direct
		UNION ALL
		SELECT CASE WHEN le.entry_kind = 'conversation'
			THEN -le.conversation_id ELSE le.anchor_message_id END,
			` + rosterValue + `
		FROM logical_entries le
		JOIN conversation_participants cp ON cp.conversation_id = le.conversation_id
		JOIN (` + CanonicalParticipantsSQL("participants", clusters) + `) p ON p.participant_id = cp.participant_id` + rosterJoin + `
		WHERE ` + rosterFilter + `
	) members
	WHERE group_value IS NOT NULL
	GROUP BY entry_id, group_value
), group_entries AS (
	SELECT ` + resultValue + `, le.entry_key, le.occurred_at, le.estimated_bytes
	FROM logical_entries le
	JOIN group_members gm ON gm.entry_id =
		CASE WHEN le.entry_kind = 'conversation'
			THEN -le.conversation_id ELSE le.anchor_message_id END` + resultJoin
}

// SaturatedSumSQL adds up values that a sender can declare. DuckDB computes the
// sum in 128 bits and refuses to cast a larger one to BIGINT. LEAST skips NULL, so
// a value that can be NULL needs COALESCE first.
func SaturatedSumSQL(value string) string {
	return "LEAST(COALESCE(SUM(" + value + "), 0), 9223372036854775807)::BIGINT"
}

// ExploreEstimatedBytesSQL accounts for importers that include attachment bytes
// in their message estimates while bounding incomplete estimates from below.
const ExploreEstimatedBytesSQL = `CASE WHEN lower(source_type) IN ('beeper', 'matrix', 'slack', 'teams', 'inline')
	THEN GREATEST(size_estimate, attachment_size)
	ELSE size_estimate + attachment_size END`

// buildExploreGroupTotalsSQL rebuilds Explore's complete unfiltered population,
// including drafts and invitations, from committed and staged base rows.
func (b builder) buildExploreGroupTotalsSQL() string {
	stats := b.statsRelations()
	base := func(name string) string { return readParquetRelation([]string{b.base(name)}, false) }
	activityPaths := []string{b.outputActivity()}
	if b.opts.Mode == ModeIncremental {
		activityPaths = append([]string{b.committed(DatasetActivity)}, activityPaths...)
	}
	activity := readParquetRelation(activityPaths, true)
	prefix := `WITH participants AS (SELECT * FROM ` + stats.participants + `),
conversation_participants AS (SELECT * FROM ` + base("conversation_participants") + `),
attachment_totals AS (SELECT message_id, COALESCE(SUM(TRY_CAST(size AS BIGINT)), 0) AS attachment_size FROM ` + stats.attachments + ` GROUP BY message_id),
classified AS (
 SELECT m.id AS message_id, m.source_id, TRY_CAST(m.conversation_id AS BIGINT) AS conversation_id, m.sent_at AS occurred_at,
 COALESCE(s.source_type, '') AS source_type, TRY_CAST(m.size_estimate AS BIGINT) AS size_estimate, COALESCE(a.attachment_size, 0) AS attachment_size,
 ` + IsChatSQL("COALESCE(m.message_type, '')", "COALESCE(CAST(c.conversation_type AS VARCHAR), '')") + ` AS is_chat,
 ` + EntryKindSQL("COALESCE(m.message_type, '')") + ` AS entry_kind
 FROM ` + stats.messages + ` m JOIN ` + base("sources") + ` s ON s.id = m.source_id
 LEFT JOIN ` + base("conversations") + ` c ON c.id = m.conversation_id
 LEFT JOIN attachment_totals a ON a.message_id = m.id
), logical_entries AS (
 SELECT CAST(message_id AS VARCHAR) AS entry_key, entry_kind, message_id AS anchor_message_id,
 conversation_id, occurred_at, LEAST(COALESCE(` + ExploreEstimatedBytesSQL + `, 0), 9223372036854775807)::BIGINT AS estimated_bytes
 FROM classified WHERE NOT is_chat
 UNION ALL
 SELECT CAST(-conversation_id AS VARCHAR), 'conversation',
 arg_max(message_id, struct_pack(occurred_at := occurred_at, message_id := message_id)),
 conversation_id, MAX(occurred_at), ` + SaturatedSumSQL(ExploreEstimatedBytesSQL) + `
 FROM classified WHERE is_chat GROUP BY source_id, conversation_id`
	group := func(dimension, value string) string {
		return prefix + ExploreGroupMembershipSQL(dimension, activity, base("participant_clusters")) + `
), totals AS (
 SELECT '` + dimension + `' AS dimension, CAST(` + value + ` AS VARCHAR) AS group_value,
 COUNT(*)::BIGINT AS group_count, ` + SaturatedSumSQL("estimated_bytes") + ` AS estimated_bytes,
 MAX(occurred_at)::TIMESTAMP AS latest_at FROM group_entries GROUP BY ` + value + `
) SELECT * FROM totals`
	}
	return "(" + group("participant", "person_id") + ") UNION ALL (" + group("domain", "group_value") + ")"
}

// maxExpandedDomainRows bounds the domain member rows of one conversation. With
// one row for each domain and message, a thread with many recipient domains
// could need more rows than the disk can hold.
var maxExpandedDomainRows = 1_000_000

// DomainQuery is a query that reads the domain member rows. The filter and the
// overview do not count the same addresses.
type DomainQuery int

const (
	DomainFilter DomainQuery = iota
	DomainOverview
	domainQueryCount
)

// kinds returns the row kinds of a query: rows with a message ID, and rows with
// the ID of a conversation whose messages all belong to the domain.
func (q DomainQuery) kinds() (message, conversation string) {
	return strconv.Itoa(int(q)) + "::UTINYINT", strconv.Itoa(int(q+domainQueryCount)) + "::UTINYINT"
}

// DomainMessagesSQL selects the IDs of the messages of a domain. value is an
// expression with a parameter, and it is used twice.
func DomainMessagesSQL(query DomainQuery, members, messages, value string) string {
	message, conversation := query.kinds()
	return `SELECT id FROM ` + members + ` WHERE kind = ` + message + ` AND domain = ` + value + `
 UNION ALL
 SELECT id FROM ` + messages + ` WHERE conversation_id IN (
  SELECT id FROM ` + members + ` WHERE kind = ` + conversation + ` AND domain = ` + value + `)`
}

// buildDomainMembersSQL indexes the values compared by domain filters and
// overview narrowing, retaining their different case handling.
// The domains of a conversation expand to one row per message per kind, up to
// maxExpandedDomainRows. A larger conversation has one row per domain per kind.
func (b builder) buildDomainMembersSQL() string {
	stats := b.statsRelations()
	base := func(name string) string { return readParquetRelation([]string{b.base(name)}, false) }
	activityPaths := []string{b.outputActivity()}
	if b.opts.Mode == ModeIncremental {
		activityPaths = append([]string{b.committed(DatasetActivity)}, activityPaths...)
	}
	activity := readParquetRelation(activityPaths, true)
	relay := RelayAddressSubquery("m.id", stats.recipients)
	senderDomain := "lower(" + RelaySenderDomainExpr(relay, "p.domain") + ")"
	filterMessage, filterConversation := DomainFilter.kinds()
	overviewMessage, overviewConversation := DomainOverview.kinds()
	return `WITH roster_domains AS (
 SELECT COALESCE(p.domain, '') AS domain, cp.conversation_id
 FROM ` + base("conversation_participants") + ` cp JOIN ` + stats.participants + ` p ON p.id = cp.participant_id
 GROUP BY domain, cp.conversation_id
), activity_domains AS (
 SELECT participant_domain AS domain, conversation_id FROM ` + activity + ` WHERE is_direct
 GROUP BY domain, conversation_id
), conversation_domains AS (
 SELECT domain, conversation_id, ` + filterMessage + ` AS message_kind, ` + filterConversation + ` AS conversation_kind FROM roster_domains
 UNION ALL
 SELECT domain, conversation_id, ` + overviewMessage + `, ` + overviewConversation + ` FROM activity_domains
 UNION ALL
 SELECT lower(domain), conversation_id, ` + overviewMessage + `, ` + overviewConversation + ` FROM roster_domains
), sizes AS (
 SELECT d.conversation_id, d.domains * m.messages > ` + strconv.Itoa(maxExpandedDomainRows) + ` AS is_large
 FROM (SELECT conversation_id, COUNT(*) AS domains FROM conversation_domains GROUP BY conversation_id) d
 JOIN (SELECT conversation_id, COUNT(*) AS messages FROM ` + stats.messages + ` GROUP BY conversation_id) m USING (conversation_id)
-- Materialize first to keep the empty-domain filter out of the recipient join.
), members AS MATERIALIZED (
 SELECT ` + senderDomain + ` AS domain, ` + filterMessage + ` AS kind, m.id::BIGINT AS id
 FROM ` + stats.messages + ` m LEFT JOIN ` + stats.participants + ` p ON p.id = m.sender_id
 UNION ALL
 SELECT COALESCE(` + SenderDomainExpr("r", "p") + `, ''), ` + filterMessage + `, r.message_id::BIGINT
 FROM ` + stats.recipients + ` r JOIN ` + stats.participants + ` p ON p.id = r.participant_id
 UNION ALL
 SELECT participant_domain, ` + overviewMessage + `, message_id::BIGINT FROM ` + activity + ` WHERE is_direct
 UNION ALL
 SELECT d.domain, d.message_kind, m.id::BIGINT FROM conversation_domains d
 JOIN sizes s ON s.conversation_id = d.conversation_id AND NOT s.is_large
 JOIN ` + stats.messages + ` m ON m.conversation_id = d.conversation_id
 UNION ALL
 SELECT d.domain, d.conversation_kind, d.conversation_id::BIGINT FROM conversation_domains d
 JOIN sizes s ON s.conversation_id = d.conversation_id AND s.is_large
 ) SELECT domain::VARCHAR AS domain, kind::UTINYINT AS kind, id::BIGINT AS id
 FROM members WHERE domain <> '' AND id IS NOT NULL GROUP BY domain, kind, id ORDER BY domain, kind, id`
}
