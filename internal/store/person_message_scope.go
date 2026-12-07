package store

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/personscope"
)

// PersonProvenanceForMessages hydrates the exact participant, role, and
// direction edges for a resolved scope over a bounded set of messages.
func (s *Store) PersonProvenanceForMessages(
	ctx context.Context,
	messageIDs []int64,
	scope personscope.Scope,
) (map[int64]*personscope.Provenance, error) {
	return s.personProvenanceForMessages(ctx, s.db, messageIDs, scope)
}

func (s *Store) personProvenanceForMessages(
	ctx context.Context,
	queryer contextRowsQuerier,
	messageIDs []int64,
	scope personscope.Scope,
) (map[int64]*personscope.Provenance, error) {
	if len(messageIDs) == 0 {
		return map[int64]*personscope.Provenance{}, nil
	}
	if len(scope.ParticipantIDs) == 0 {
		return map[int64]*personscope.Provenance{}, nil
	}
	messageIDs = slices.Clone(messageIDs)
	slices.Sort(messageIDs)
	messageIDs = slices.Compact(messageIDs)
	query, args := s.personProvenanceQuery(messageIDs, scope)
	rows, err := queryer.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read person message provenance: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type edgeSet map[personscope.Role]bool
	edges := make(map[int64]map[int64]edgeSet, len(messageIDs))
	for rows.Next() {
		var messageID, participantID int64
		var role personscope.Role
		if err := rows.Scan(&messageID, &participantID, &role); err != nil {
			return nil, fmt.Errorf("scan person message provenance: %w", err)
		}
		if edges[messageID] == nil {
			edges[messageID] = make(map[int64]edgeSet)
		}
		if edges[messageID][participantID] == nil {
			edges[messageID][participantID] = make(edgeSet)
		}
		edges[messageID][participantID][role] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person message provenance: %w", err)
	}
	result := make(map[int64]*personscope.Provenance, len(edges))
	for messageID, messageEdges := range edges {
		provenance := &personscope.Provenance{}
		for participantID := range messageEdges {
			provenance.ParticipantIDs = append(provenance.ParticipantIDs, participantID)
		}
		slices.Sort(provenance.ParticipantIDs)
		for _, role := range []personscope.Role{
			personscope.RoleFrom, personscope.RoleTo, personscope.RoleCC,
			personscope.RoleBCC, personscope.RoleConversationMember,
		} {
			for _, participantID := range provenance.ParticipantIDs {
				if messageEdges[participantID][role] {
					provenance.Roles = append(provenance.Roles, role)
					break
				}
			}
		}
		if slices.Contains(provenance.Roles, personscope.RoleFrom) {
			provenance.Directions = append(provenance.Directions, personscope.FromPerson)
		}
		if slices.Contains(provenance.Roles, personscope.RoleTo) || slices.Contains(provenance.Roles, personscope.RoleCC) || slices.Contains(provenance.Roles, personscope.RoleBCC) {
			provenance.Directions = append(provenance.Directions, personscope.ToPerson)
		}
		if slices.Contains(provenance.Roles, personscope.RoleConversationMember) {
			provenance.Directions = append(provenance.Directions, personscope.Group)
		}
		result[messageID] = provenance
	}
	return result, nil
}

// personProvenanceQuery builds the statement PersonProvenanceForMessages runs
// over sorted, deduplicated message IDs.
func (s *Store) personProvenanceQuery(messageIDs []int64, scope personscope.Scope) (string, []any) {
	messageRows := make([]string, len(messageIDs))
	participantRows := make([]string, len(scope.ParticipantIDs))
	args := make([]any, 0, len(messageIDs)+len(scope.ParticipantIDs))
	for i, id := range messageIDs {
		messageRows[i] = "(CAST(? AS BIGINT))"
		args = append(args, id)
	}
	for i, id := range scope.ParticipantIDs {
		participantRows[i] = "(CAST(? AS BIGINT))"
		args = append(args, id)
	}
	directionEvidence := `(m.is_from_me = TRUE OR m.sender_id IS NOT NULL OR EXISTS (
		SELECT 1 FROM message_recipients known_from
		WHERE known_from.message_id = m.id AND LOWER(known_from.recipient_type) = 'from'))`
	rosterCondition := `LOWER(COALESCE(c.conversation_type, '')) IN ('group_chat', 'channel')`
	if scope.IncludeUnclassifiedRosterRows {
		rosterCondition = `(LOWER(COALESCE(c.conversation_type, '')) <> 'direct_chat' OR NOT ` + directionEvidence + `)`
	}
	// Each branch walks the bound message and participant IDs and probes the
	// archive tables by key. Left to choose, both planners instead scan
	// messages or recipients, or walk every message in the person's
	// conversations, so each call costs the size of the archive. SQLite keeps
	// the left table of a CROSS JOIN in the outer loop. PostgreSQL treats that
	// as an inner join it may reorder, but cannot flatten a LATERAL subquery
	// with OFFSET 0, so it runs the subquery once per outer row. The WHERE
	// clauses repeat each key, which PostgreSQL has already applied.
	probe := func(table, alias, columns, key string) string {
		if s.IsPostgreSQL() {
			return `CROSS JOIN LATERAL (SELECT ` + columns + ` FROM ` + table + ` ` + alias +
				` WHERE ` + key + ` OFFSET 0) ` + alias
		}
		return `CROSS JOIN ` + table + ` ` + alias
	}
	recipientKey := `mr.message_id = sm.message_id AND mr.participant_id = p.participant_id`
	messageKey := `m.id = sm.message_id`
	conversationKey := `c.id = m.conversation_id`
	memberKey := `cp.conversation_id = m.conversation_id AND cp.participant_id = p.participant_id`
	messages := probe("messages", "m", "id, conversation_id, sender_id, is_from_me", messageKey)
	rosterRoots := `selected_messages sm CROSS JOIN person_ids p ` + messages + `
		` + probe("conversations", "c", "id, conversation_type", conversationKey) + `
		` + probe("conversation_participants", "cp", "conversation_id, participant_id", memberKey)
	rosterJoin := messageKey + ` AND ` + conversationKey + ` AND ` + memberKey
	query := `WITH selected_messages(message_id) AS (VALUES ` + strings.Join(messageRows, ",") + `),
	person_ids(participant_id) AS (VALUES ` + strings.Join(participantRows, ",") + `),
	person_edges AS (
		SELECT mr.message_id, mr.participant_id, LOWER(mr.recipient_type) AS role
		FROM selected_messages sm CROSS JOIN person_ids p
		` + probe("message_recipients", "mr", "message_id, participant_id, recipient_type", recipientKey) + `
		WHERE ` + recipientKey + `
		  AND LOWER(mr.recipient_type) IN ('from', 'to', 'cc', 'bcc')
		UNION ALL
		SELECT m.id, m.sender_id, 'from'
		FROM selected_messages sm CROSS JOIN person_ids p ` + messages + `
		WHERE ` + messageKey + ` AND m.sender_id = p.participant_id
		UNION ALL
		SELECT m.id, cp.participant_id, 'to'
		FROM ` + rosterRoots + `
		WHERE ` + rosterJoin + `
		  AND LOWER(COALESCE(c.conversation_type, '')) = 'direct_chat'
		  AND ` + directionEvidence + `
		  AND NOT EXISTS (
			SELECT 1 FROM person_ids sender_person
			WHERE sender_person.participant_id = m.sender_id OR (
				m.sender_id IS NULL AND EXISTS (
					SELECT 1 FROM message_recipients mr_from
					WHERE mr_from.message_id = m.id
					  AND LOWER(mr_from.recipient_type) = 'from'
					  AND mr_from.participant_id = sender_person.participant_id)))
		UNION ALL
		SELECT m.id, cp.participant_id, 'conversation_member'
		FROM ` + rosterRoots + `
		WHERE ` + rosterJoin + ` AND ` + rosterCondition + `
	)
	SELECT message_id, participant_id, role FROM person_edges`
	return s.dialect.Rebind(query), args
}
