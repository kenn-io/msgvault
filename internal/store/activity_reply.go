package store

import (
	"context"
	"fmt"
)

// ReplyMessages holds bounded metadata only. Callers fetch bodies individually
// until they have enough usable entries.
type ReplyMessages struct {
	Channel                         ActivityChannel
	Pending                         bool
	HistoryLimited, ExamplesLimited bool
	HistoryConversationLimited      map[int64]bool
	Key                             string
	History, Examples               []TimelineMessage
}

type replyRow struct {
	TimelineMessage

	kind                     string
	membership               membershipRecord
	rosterSize               int
	senderID, senderPersonID int64
}

func (r replyRow) direct() bool {
	if len(r.Counterparts) != 1 {
		return false
	}
	switch r.Channel {
	case ChannelEmail:
		return r.kind == "email_thread" && r.rosterSize <= 2
	case ChannelChat:
		// Native direct chats (e.g. Signal exports) need not store a
		// provider member count. An explicit unknown or interrupted repair
		// must never turn a partial group into a direct exchange.
		return r.kind == string(MessageExportConversationDirectChat) && !r.membership.unknown && !r.membership.repairPending &&
			r.rosterSize <= 2 && (!r.membership.counted || (r.membership.memberCount > 0 && r.membership.memberCount <= 2))
	default:
		return false
	}
}

func (r replyRow) completeGroup() bool {
	return r.Channel == ChannelEmail && r.kind == "email_thread" && r.rosterSize > 2 ||
		r.Channel == ChannelChat && (r.kind == "group_chat" || r.kind == "chat") &&
			r.membership.counted && !r.membership.unknown && !r.membership.repairPending &&
			r.rosterSize > 0 && r.rosterSize == r.membership.memberCount
}

// ListReplyMessagesContext resolves the current audience and both candidate
// pools in one snapshot. Apply live visibility even before projection catches up.
func (s *Store) ListReplyMessagesContext(ctx context.Context, conversationID int64) (ReplyMessages, error) {
	var result ReplyMessages
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		scope, args := sourceScopeClause(ctx, "ae.source_id")
		base := `SELECT ae.message_id, ae.conversation_id, ae.channel, ae.direction,
			ae.occurred_at, ae.local_date, COALESCE(m.sender_id,0) AS sender_id,
			COALESCE(sender.person_id,0) AS sender_person_id, c.conversation_type, COALESCE(CAST(c.metadata AS TEXT), '') AS metadata,
			CASE WHEN ae.channel = 'email' THEN
				(SELECT COUNT(*) FROM (` + replyEmailParticipants("m.id") + `) audience)
			ELSE (SELECT COUNT(*) FROM conversation_participants cp WHERE cp.conversation_id=c.id)
			END AS roster_size, m.reply_to_message_id
			FROM activity_events ae
			JOIN messages m ON m.id=ae.message_id AND m.conversation_id=ae.conversation_id AND m.source_id=ae.source_id
			JOIN sources src ON src.id=m.source_id
			LEFT JOIN person_participants sender ON sender.participant_id=m.sender_id
			JOIN conversations c ON c.id=m.conversation_id AND c.source_id=m.source_id
			WHERE ` + FullActivityEventWhere("ae") + scope + " AND " + LiveMessagesWhere("m", true) +
			" AND NOT " + s.activityUnsentSQL() + " AND NOT COALESCE(m.hidden_text_present, FALSE)"
		const columns = `r.message_id, r.conversation_id, r.channel, r.direction, r.occurred_at,
			r.local_date, r.sender_id, r.sender_person_id, r.conversation_type, r.metadata, r.roster_size`
		rows, err := s.replyRows(ctx, tx, "SELECT "+columns+" FROM ("+base+`
			AND ae.conversation_id=?) r ORDER BY r.occurred_at DESC, r.message_id DESC LIMIT 1`, append(args, conversationID)...)
		if err != nil {
			return err
		}
		// Any eligible unprojected change in this conversation can change its
		// audience. Do not use an older projection until it catches up.
		scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
		watermark, err := activityWatermark(ctx, tx)
		if err != nil {
			return err
		}
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages m
			JOIN sources src ON src.id=m.source_id
			WHERE m.conversation_id=? AND (m.id>? OR EXISTS (
				SELECT 1 FROM activity_projection_queue q WHERE q.message_id=m.id AND q.revision>q.processed_revision
			) OR EXISTS (
				SELECT 1 FROM activity_projection_conversation_queue q WHERE q.conversation_id=m.conversation_id AND m.id>q.after_message_id
			)) AND `+FullMessageWhere("m")+scope+` AND `+LiveMessagesWhere("m", true)+
			` AND NOT `+s.activityUnsentSQL()+` AND NOT COALESCE(m.hidden_text_present, FALSE))`,
			append([]any{conversationID, watermark}, scopeArgs...)...).Scan(&pending)
		if err != nil {
			return err
		}
		if pending {
			result.Pending = true
			return nil
		}
		if len(rows) == 0 {
			return ErrMessageNotFound
		}
		current := rows[0]
		result.Channel = current.Channel
		if current.Channel != ChannelEmail && current.Channel != ChannelChat {
			return nil
		}
		base += ` AND ae.ref_kind='message'
			AND (ae.direction IN ('inbound','outbound') OR
			     (ae.direction='observed' AND ae.channel='chat' AND m.source_is_from_me=FALSE AND m.sender_id IS NOT NULL))`
		key, predicate, values := current.audiencePredicate()
		result.Key = key
		if predicate == "" {
			return nil
		}
		base += " AND " + predicate
		args = append(args, values...)
		if current.direct() {
			// Group envelopes and rosters must not consume the bounded pool.
			membership := `CASE WHEN json_valid(c.metadata) THEN
				COALESCE(json_extract(c.metadata, '$.member_count_unknown'), FALSE) = FALSE AND
				COALESCE(json_extract(c.metadata, '$.roster_repair_pending'), FALSE) = FALSE AND
				(json_type(c.metadata, '$.member_count') IS NULL OR
				 json_type(c.metadata, '$.member_count') <> 'integer' OR
				 json_extract(c.metadata, '$.member_count') BETWEEN 1 AND 2)
				ELSE TRUE END`
			if s.IsPostgreSQL() {
				membership = `COALESCE(c.metadata->'member_count_unknown' = 'true'::jsonb, FALSE) = FALSE AND
					COALESCE(c.metadata->'roster_repair_pending' = 'true'::jsonb, FALSE) = FALSE AND
					CASE WHEN jsonb_typeof(c.metadata->'member_count') = 'number'
					THEN (c.metadata->>'member_count')::numeric BETWEEN 1 AND 2 ELSE TRUE END`
			}
			base += ` AND ((ae.channel='email' AND c.conversation_type='email_thread' AND
				(SELECT COUNT(*) FROM (` + replyEmailParticipants("m.id") + `) direct_audience)<=2) OR
				(ae.channel='chat' AND c.conversation_type='direct_chat' AND
				(SELECT COUNT(*) FROM conversation_participants cp WHERE cp.conversation_id=c.id)<=2 AND ` + membership + `))`
		}

		// Bound both the number of conversations and fallback messages per
		// conversation; callers choose the first usable body in each.
		history := `WITH eligible AS (` + base + ` AND ae.conversation_id<>?), ranked AS (
			SELECT eligible.*, ROW_NUMBER() OVER (PARTITION BY conversation_id ORDER BY occurred_at DESC, message_id DESC) AS rn FROM eligible),
			chosen AS (SELECT conversation_id FROM ranked WHERE rn=1 ORDER BY occurred_at DESC, message_id DESC LIMIT 50)
			SELECT ` + columns + ` FROM ranked r WHERE r.rn<=10 AND r.conversation_id IN (SELECT conversation_id FROM chosen)
			ORDER BY r.occurred_at DESC, r.message_id DESC`
		rows, err = s.replyRows(ctx, tx, history, append(append([]any{}, args...), conversationID)...)
		if err != nil {
			return err
		}
		counts := make(map[int64]int)
		for _, row := range rows {
			counts[row.ConversationID]++
		}
		result.HistoryLimited = len(counts) >= 50
		result.History = current.matching(rows)
		for _, msg := range result.History {
			if counts[msg.ConversationID] >= 10 {
				if result.HistoryConversationLimited == nil {
					result.HistoryConversationLimited = make(map[int64]bool)
				}
				result.HistoryConversationLimited[msg.ConversationID] = true
			}
		}

		// Prefer an explicit parent. Without a link, require the previous
		// turn in this exchange to be inbound, never a standalone sent item.
		parentFilter := ""
		if current.direct() {
			parentFilter = " AND p.roster_size<=2"
		}
		examples := `WITH eligible AS (` + base + ` AND ae.channel=?), turns AS (
			SELECT eligible.*, LAG(message_id) OVER (PARTITION BY conversation_id ORDER BY occurred_at, message_id) AS previous_id FROM eligible)
			SELECT ` + columns + ` FROM turns r
			JOIN eligible p ON p.message_id=COALESCE(r.reply_to_message_id, r.previous_id)
				AND p.conversation_id=r.conversation_id AND p.direction IN ('inbound','observed') AND p.occurred_at<=r.occurred_at
			WHERE r.direction='outbound' AND (r.conversation_id<>? OR r.occurred_at<? OR (r.occurred_at=? AND r.message_id<=?))` + parentFilter + `
			ORDER BY r.occurred_at DESC, r.message_id DESC LIMIT 50`
		rows, err = s.replyRows(ctx, tx, examples, append(append([]any{}, args...), current.Channel, conversationID, current.OccurredAt, current.OccurredAt, current.ID)...)
		if err != nil {
			return err
		}
		result.ExamplesLimited = len(rows) >= 50
		result.Examples = current.matching(rows)
		return nil
	})
	return result, err
}

func (r replyRow) audiencePredicate() (string, string, []any) {
	if !r.direct() {
		if len(r.Counterparts) == 0 && (r.kind == "email_thread" || r.kind == string(MessageExportConversationDirectChat)) {
			return "", "", nil
		}
		// A channel is its own audience even when its roster has one member.
		if r.kind == "channel" && r.Channel == ChannelChat {
			return "group", "c.id=?", []any{r.ConversationID}
		}
		if !r.completeGroup() {
			// An incomplete group roster cannot identify other conversations,
			// but its own conversation is still a safe audience key.
			if r.Channel == ChannelChat && (r.kind == "group_chat" || r.kind == "chat") {
				return "group", "c.id=?", []any{r.ConversationID}
			}
			return "group", "", nil
		}
		predicate, args := r.groupPredicate()
		return "group", predicate, args
	}

	const direct = "c.conversation_type IN ('direct_chat','email_thread') AND "
	cp := r.Counterparts[0]
	if cp.PersonID == 0 {
		predicate, args := timelineParticipantPredicate("ae", cp.ParticipantID)
		return "participant", direct + predicate + " AND (ae.direction<>'observed' OR m.sender_id=?)",
			append(args, cp.ParticipantID)
	}
	const personAudience = "person"
	return personAudience, direct + `EXISTS (
		SELECT 1 FROM activity_event_persons aep
		WHERE aep.message_id=ae.message_id AND aep.person_id=? AND (
			(aep.evidence='direct' AND ae.direction='inbound' AND aep.role='sender') OR
			(aep.evidence='direct' AND ae.direction='outbound' AND aep.role IN ('addressed','member')) OR
			(ae.direction='observed' AND aep.role='sender' AND sender.person_id=aep.person_id)
		))`, []any{cp.PersonID}
}

// Include the stored sender when an importer omitted the From envelope.
// Keep UNION inside its own query so EXCEPT compares the whole set.
func replyEmailParticipants(id string) string {
	return `SELECT participant_id FROM (
		SELECT mr.participant_id FROM message_recipients mr
		WHERE mr.message_id=` + id + ` AND mr.recipient_type IN ('from','to','cc','bcc')
		UNION
		SELECT msg.sender_id FROM messages msg WHERE msg.id=` + id + ` AND msg.sender_id IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id=msg.id AND mr.recipient_type='from')
	) envelope`
}

// groupPredicate compares the whole envelope (including the sender) or the
// authoritative chat roster in both directions. Never match on a shared member.
func (r replyRow) groupPredicate() (string, []any) {
	set := func(id string) string {
		return "SELECT participant_id FROM conversation_participants WHERE conversation_id=" + id
	}
	args := []any{r.ConversationID, r.ConversationID}
	column, kind := "c.id", "c.conversation_type IN ('group_chat','chat')"
	if r.Channel == ChannelChat {
		// Match rosters once per candidate conversation instead of
		// comparing sets for every message.
		return `c.id IN (SELECT candidate.id FROM conversations candidate
			WHERE candidate.conversation_type IN ('group_chat','chat')
			AND NOT EXISTS (` + set("?") + ` EXCEPT ` + set("candidate.id") + `)
			AND NOT EXISTS (` + set("candidate.id") + ` EXCEPT ` + set("?") + `))`,
			[]any{r.ConversationID, r.ConversationID}
	}
	if r.Channel == ChannelEmail {
		set = replyEmailParticipants
		args = []any{r.ID, r.ID, r.ID, r.ID}
		column, kind = "m.id", "c.conversation_type='email_thread'"
		// Any member of this envelope must be in a matching envelope, so
		// prefilter candidates on one (an optimization, not the match).
		member := "(SELECT MAX(participant_id) FROM (" + set("?") + "))"
		kind += " AND (m.sender_id=" + member + " OR m.id IN (SELECT mr.message_id FROM message_recipients mr WHERE mr.participant_id=" + member +
			" AND mr.recipient_type IN ('from','to','cc','bcc')))"
		args = append([]any{r.ID, r.ID, r.ID, r.ID}, args...)
	}
	return kind + " AND NOT EXISTS (" + set("?") + " EXCEPT " + set(column) +
		") AND NOT EXISTS (" + set(column) + " EXCEPT " + set("?") + ")", args
}

func (r replyRow) matching(rows []replyRow) []TimelineMessage {
	var matches []TimelineMessage
	for _, candidate := range rows {
		if r.direct() {
			if !candidate.direct() || candidate.Counterparts[0].PersonID != r.Counterparts[0].PersonID ||
				candidate.Counterparts[0].ParticipantID != r.Counterparts[0].ParticipantID {
				continue
			}
		} else if r.completeGroup() && !candidate.completeGroup() {
			continue
		}
		candidate.Counterparts = nil
		matches = append(matches, candidate.TimelineMessage)
	}
	return matches
}

func (s *Store) replyRows(ctx context.Context, tx *loggedTx, query string, args ...any) ([]replyRow, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read reply candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var result []replyRow
	var ids []int64
	for rows.Next() {
		var r replyRow
		var at nullableTimestamp
		var metadata string
		if err := rows.Scan(&r.ID, &r.ConversationID, &r.Channel, &r.Direction, &at, &r.LocalDate,
			&r.senderID, &r.senderPersonID, &r.kind, &metadata, &r.rosterSize); err != nil {
			return nil, err
		}
		r.OccurredAt = at.Time.UTC()
		r.membership = decodeMembershipRecord(metadata)
		result = append(result, r)
		ids = append(ids, r.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	people, err := s.loadTimelineCounterpartsTx(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for i := range result {
		r := &result[i]
		r.Counterparts = people[r.ID]
		// Some native chat imports (including Signal) record the owner's
		// outbound flag without an account identity for the recipient.
		// In a direct chat only, resolve the observed sender among the
		// owner-excluded counterparts. Never choose a group member this way.
		if r.Direction == DirectionObserved && r.kind == string(MessageExportConversationDirectChat) && len(r.Counterparts) <= 2 {
			r.Counterparts = nil
			for _, cp := range people[r.ID] {
				if cp.ParticipantID == r.senderID && r.senderID != 0 ||
					cp.PersonID == r.senderPersonID && r.senderPersonID != 0 {
					r.Counterparts = []TimelineCounterpart{cp}
					break
				}
			}
		}
	}
	return result, nil
}
