package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// TimelineBurstQuery bounds one indexed read of projected activity bursts.
type TimelineBurstQuery struct {
	FromDate              string
	ToDate                string
	OccurredAfter         *time.Time
	OccurredAfterID       int64
	OccurredAfterOrEqual  bool
	OccurredBefore        *time.Time
	OccurredBeforeID      int64
	OccurredBeforeOrEqual bool
	PersonID              int64
	ParticipantID         int64
	ConversationID        int64
	Descending            bool
	Limit                 int
}

// TimelineCounterpart identifies one non-owner person or participant on a burst.
type TimelineCounterpart struct {
	PersonID      int64
	ParticipantID int64
	DisplayName   string
	Address       string
}

// TimelineBurst groups projected messages for one conversation and local date.
type TimelineBurst struct {
	Key             string
	SourceID        int64
	ConversationID  int64
	Channel         activityrecord.Channel
	LocalDate       string
	FirstAt         time.Time
	LastAt          time.Time
	Inbound         int
	Outbound        int
	MessageCount    int
	AnchorMessageID int64
	Subject         string
	Snippet         string
	HiddenText      bool
	Counterparts    []TimelineCounterpart

	ConversationType  string
	ConversationTitle string
}

// TimelineBurstPage is a capped slice of bursts plus truncation signal.
type TimelineBurstPage struct {
	Bursts    []TimelineBurst
	Truncated bool
}

// TimelineMessage carries metadata for one anchor or representative message.
type TimelineMessage struct {
	ID             int64
	SourceID       int64
	ConversationID int64
	Channel        activityrecord.Channel
	Direction      activityrecord.Direction
	OccurredAt     time.Time
	LocalDate      string
	Subject        string
	Snippet        string
	HiddenText     bool
	Counterparts   []TimelineCounterpart

	ConversationType  string
	ConversationTitle string
}

// TimelinePersonCandidate is one saved person or unbound participant match.
type TimelinePersonCandidate struct {
	PersonID      int64
	ParticipantID int64
	DisplayName   string
	Address       string
}

const maxTimelineBurstLimit = 200

// LatestTimelineActivityDateContext finds the latest visible message activity on or before a date.
func (s *Store) LatestTimelineActivityDateContext(ctx context.Context, before string) (string, error) {
	if !IsValidLocalDate(before) {
		return "", fmt.Errorf("%w: invalid date", ErrInvalidActivityRequest)
	}
	var date string
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		scope, args := sourceScopeClause(ctx, "ae.source_id")
		args = append([]any{before}, args...)
		err := tx.QueryRowContext(ctx, `SELECT ae.local_date FROM activity_events ae
			WHERE ae.local_date <= ? AND ae.ref_kind = 'message' AND `+FullActivityEventWhere("ae")+scope+`
			ORDER BY ae.local_date DESC LIMIT 1`, args...).Scan(&date)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return date, err
}

// timelineParticipantPredicate matches activity_events rows involving any linked address
// via message_recipients, sender_id fallback (when no 'from' recipient exists), or
// conversation_participants fallback (when no direct to/cc/bcc recipients exist).
func timelineParticipantPredicate(participantID int64, edges []linkEdge) (string, []any) {
	members := sortedComponentMembers(participantID, edges)
	match := " IN (" + dbcore.Placeholders(len(members)) + ")"
	pred := `(
		EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id = ae.message_id AND mr.participant_id` + match + `)
		OR EXISTS (
			SELECT 1 FROM messages pm
			WHERE pm.id = ae.message_id AND pm.sender_id` + match + `
			  AND NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id = pm.id AND mr.recipient_type = 'from')
		)
		OR EXISTS (
			SELECT 1 FROM conversation_participants cp
			WHERE cp.conversation_id = ae.conversation_id AND cp.participant_id` + match + `
			  AND NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id = ae.message_id AND mr.recipient_type IN ('to', 'cc', 'bcc'))
		)
	)`
	args := make([]any, 0, 3*len(members))
	for range 3 {
		args = appendInt64Args(args, members)
	}
	return pred, args
}

// ListTimelineBurstsContext groups projected activity_events rows by
// (source_id, conversation_id, local_date) using indexed date/person predicates
// and hydrates display metadata and counterparts in two batched queries.
func (s *Store) ListTimelineBurstsContext(ctx context.Context, q TimelineBurstQuery) (TimelineBurstPage, error) {
	page := TimelineBurstPage{Bursts: []TimelineBurst{}}
	if q.Limit < 1 || q.Limit > maxTimelineBurstLimit {
		return page, fmt.Errorf("%w: burst limit must be 1..%d", ErrInvalidActivityRequest, maxTimelineBurstLimit)
	}
	if q.FromDate != "" && !IsValidLocalDate(q.FromDate) {
		return page, fmt.Errorf("%w: invalid from date", ErrInvalidActivityRequest)
	}
	if q.ToDate != "" && !IsValidLocalDate(q.ToDate) {
		return page, fmt.Errorf("%w: invalid to date", ErrInvalidActivityRequest)
	}
	if q.FromDate != "" && q.ToDate != "" && q.FromDate > q.ToDate {
		return page, fmt.Errorf("%w: from date after to date", ErrInvalidActivityRequest)
	}

	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		where := []string{
			"ae.ref_kind = 'message'",
			FullActivityEventWhere("ae"),
		}
		args := make([]any, 0, 8)
		if q.FromDate != "" && q.ToDate != "" {
			where = append(where, "ae.local_date BETWEEN ? AND ?")
			args = append(args, q.FromDate, q.ToDate)
		} else if q.FromDate != "" {
			where = append(where, "ae.local_date >= ?")
			args = append(args, q.FromDate)
		} else if q.ToDate != "" {
			where = append(where, "ae.local_date <= ?")
			args = append(args, q.ToDate)
		}
		if q.OccurredAfter != nil {
			after := q.OccurredAfter.UTC()
			switch {
			case q.OccurredAfterID > 0:
				where = append(where, "(ae.occurred_at > ? OR (ae.occurred_at = ? AND ae.message_id > ?))")
				args = append(args, after, after, q.OccurredAfterID)
			case q.OccurredAfterOrEqual:
				where = append(where, "ae.occurred_at >= ?")
				args = append(args, after)
			default:
				where = append(where, "ae.occurred_at > ?")
				args = append(args, after)
			}
		}
		if q.OccurredBefore != nil {
			before := q.OccurredBefore.UTC()
			switch {
			case q.OccurredBeforeID > 0:
				where = append(where, "(ae.occurred_at < ? OR (ae.occurred_at = ? AND ae.message_id < ?))")
				args = append(args, before, before, q.OccurredBeforeID)
			case q.OccurredBeforeOrEqual:
				where = append(where, "ae.occurred_at <= ?")
				args = append(args, before)
			default:
				where = append(where, "ae.occurred_at < ?")
				args = append(args, before)
			}
		}
		if q.ConversationID > 0 {
			where = append(where, "ae.conversation_id = ?")
			args = append(args, q.ConversationID)
		}
		if scope, scopeArgs := sourceScopeClause(ctx, "ae.source_id"); scope != "" {
			where = append(where, strings.TrimPrefix(scope, " AND "))
			args = append(args, scopeArgs...)
		}
		if q.PersonID > 0 {
			personWhere := "aep.message_id = ae.message_id AND aep.person_id = ?"
			args = append(args, q.PersonID)
			if q.FromDate != "" && q.ToDate != "" {
				personWhere += " AND aep.local_date BETWEEN ? AND ?"
				args = append(args, q.FromDate, q.ToDate)
			}
			where = append(where, "EXISTS (SELECT 1 FROM activity_event_persons aep WHERE "+personWhere+")")
		} else if q.ParticipantID > 0 {
			edges, err := s.loadComponentEdgesTxContext(ctx, tx, q.ParticipantID, q.ParticipantID)
			if err != nil {
				return err
			}
			partPred, partArgs := timelineParticipantPredicate(q.ParticipantID, edges)
			where = append(where, partPred)
			args = append(args, partArgs...)
		}

		order := "ASC"
		if q.Descending {
			order = "DESC"
		}
		args = append(args, q.Limit+1)

		query := `
			WITH filtered AS (
				SELECT ae.source_id,
				       COALESCE(ae.conversation_id, -ae.message_id) AS conv_key,
				       COALESCE(ae.conversation_id, 0) AS conv_id,
				       ae.local_date,
				       ae.channel,
				       ae.occurred_at,
				       ae.direction,
				       ae.message_id,
				       ROW_NUMBER() OVER (
				           PARTITION BY ae.source_id, COALESCE(ae.conversation_id, -ae.message_id), ae.local_date
				           ORDER BY ae.occurred_at DESC, ae.message_id DESC
				       ) AS rn
				FROM activity_events ae
				WHERE ` + strings.Join(where, " AND ") + `
			)
			SELECT source_id,
			       conv_id,
			       local_date,
			       MIN(channel) AS channel,
			       MIN(occurred_at) AS first_at,
			       MAX(occurred_at) AS last_at,
			       SUM(CASE WHEN direction = 'inbound' THEN 1 ELSE 0 END) AS inbound,
			       SUM(CASE WHEN direction = 'outbound' THEN 1 ELSE 0 END) AS outbound,
			       COUNT(*) AS msg_count,
			       MAX(CASE WHEN rn = 1 THEN message_id END) AS anchor_id
			FROM filtered
			GROUP BY source_id, conv_key, conv_id, local_date
			ORDER BY MAX(occurred_at) ` + order + `, MAX(CASE WHEN rn = 1 THEN message_id END) ` + order + `
			LIMIT ?`

		rows, queryErr := tx.QueryContext(ctx, query, args...)
		if queryErr != nil {
			return fmt.Errorf("list timeline bursts: %w", queryErr)
		}
		anchorIDs := make([]int64, 0, q.Limit)
		for rows.Next() {
			var b TimelineBurst
			var channel string
			var firstAt, lastAt nullableTimestamp
			if scanErr := rows.Scan(
				&b.SourceID, &b.ConversationID, &b.LocalDate, &channel,
				&firstAt, &lastAt, &b.Inbound, &b.Outbound, &b.MessageCount, &b.AnchorMessageID,
			); scanErr != nil {
				_ = rows.Close()
				return fmt.Errorf("scan timeline burst: %w", scanErr)
			}
			if len(page.Bursts) == q.Limit {
				page.Truncated = true
				continue
			}
			b.Channel = activityrecord.Channel(channel)
			b.FirstAt = firstAt.Time.UTC()
			b.LastAt = lastAt.Time.UTC()
			b.Key = fmt.Sprintf("burst:%d:%d:%s", b.SourceID, b.ConversationID, b.LocalDate)
			if b.ConversationID == 0 {
				b.Key = fmt.Sprintf("msg:%d", b.AnchorMessageID)
			}
			b.Counterparts = []TimelineCounterpart{}
			page.Bursts = append(page.Bursts, b)
			anchorIDs = append(anchorIDs, b.AnchorMessageID)
		}
		if closeErr := rows.Close(); closeErr != nil {
			return fmt.Errorf("close timeline bursts: %w", closeErr)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return fmt.Errorf("iterate timeline bursts: %w", rowsErr)
		}
		if len(anchorIDs) == 0 {
			return nil
		}

		displays, err := loadTimelineDisplaysTx(ctx, tx, anchorIDs)
		if err != nil {
			return err
		}
		counterparts, err := s.loadTimelineCounterpartsTx(ctx, tx, anchorIDs)
		if err != nil {
			return err
		}
		for i := range page.Bursts {
			id := page.Bursts[i].AnchorMessageID
			if d, ok := displays[id]; ok {
				page.Bursts[i].Subject = d.subject
				page.Bursts[i].Snippet = d.snippet
				page.Bursts[i].HiddenText = d.hiddenText
				page.Bursts[i].ConversationType = d.conversationType
				page.Bursts[i].ConversationTitle = sourcescope.ConversationTitle(ctx, page.Bursts[i].SourceID, d.conversationTitle)
			}
			if people := counterparts[id]; len(people) > 0 {
				page.Bursts[i].Counterparts = people
			}
		}
		return nil
	})
	return page, err
}

type timelineMessageDisplay struct {
	subject           string
	snippet           string
	hiddenText        bool
	conversationType  string
	conversationTitle string
}

func loadTimelineDisplaysTx(ctx context.Context, tx *loggedTx, ids []int64) (map[int64]timelineMessageDisplay, error) {
	out := make(map[int64]timelineMessageDisplay, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	marks := placeholders(len(ids))
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT m.id, COALESCE(m.subject, ''), COALESCE(m.snippet, ''), COALESCE(m.hidden_text_present, FALSE),
		       COALESCE(c.conversation_type, ''), COALESCE(c.title, '')
		FROM messages m
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id IN (`+marks+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("read timeline message displays: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var d timelineMessageDisplay
		if err := rows.Scan(&id, &d.subject, &d.snippet, &d.hiddenText, &d.conversationType, &d.conversationTitle); err != nil {
			return nil, fmt.Errorf("scan timeline message display: %w", err)
		}
		out[id] = d
	}
	return out, rows.Err()
}

func (s *Store) loadTimelineCounterpartsTx(ctx context.Context, tx *loggedTx, ids []int64) (map[int64][]TimelineCounterpart, error) {
	out := make(map[int64][]TimelineCounterpart, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	marks := placeholders(len(ids))
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		args = append(args, id)
	}
	ownerProfileCheck := func(personIDExpr string) string {
		return `EXISTS (
			SELECT 1
			FROM person_participants op
			JOIN participants opp ON opp.id = op.participant_id
			JOIN account_identities ai ON (
				(` + ownerEmailMatch("opp.email_address", "ai.address") + `)
				OR EXISTS (
					SELECT 1
					FROM participant_identifiers oi
					WHERE oi.participant_id = opp.id
					  AND ` + ownerIdentifierMatch("oi.identifier_type", "oi.identifier_value", "ai.address", " AND (opp.email_address IS NULL OR TRIM(opp.email_address) = '')") + `
				)
			)
			WHERE op.person_id = ` + personIDExpr + `
		)`
	}

	// First load projected person links (already owner-excluded and evidence-ranked,
	// plus cross-account owner-profile exclusion).
	// A profile joins what all accounts know and what the owner wrote, so a caller
	// with a source scope gets the participants of the messages instead.
	profiles := ""
	if sourcescope.Restricted(ctx) {
		profiles = " AND 1=0"
	}
	representedPersons := make(map[int64]map[int64]bool, len(ids))
	rows, err := tx.QueryContext(ctx, `
		SELECT aep.message_id, p.id, COALESCE(p.display_name, ''), COALESCE((
		           SELECT MIN(NULLIF(pt.email_address, ''))
		           FROM person_participants pp
		           JOIN participants pt ON pt.id = pp.participant_id
		           WHERE pp.person_id = p.id
		       ), '')
		FROM activity_event_persons aep
		JOIN persons p ON p.id = aep.person_id
		WHERE aep.message_id IN (`+marks+`)`+profiles+`
		  AND NOT `+ownerProfileCheck("p.id")+`
		ORDER BY aep.message_id,
		         CASE WHEN aep.evidence = 'direct' THEN 0 ELSE 1 END,
		         p.id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read timeline person counterparts: %w", err)
	}
	for rows.Next() {
		var msgID int64
		var c TimelineCounterpart
		if err := rows.Scan(&msgID, &c.PersonID, &c.DisplayName, &c.Address); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan timeline person counterpart: %w", err)
		}
		out[msgID] = append(out[msgID], c)
		if representedPersons[msgID] == nil {
			representedPersons[msgID] = make(map[int64]bool)
		}
		representedPersons[msgID][c.PersonID] = true
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close timeline person counterparts: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Merge unbound non-owner participants using the canonical activity
	// counterpart query (handling source_is_from_me sender ownership,
	// email/identifier matching, and owner-profile links via activityrecord.OwnerLinked).
	candidates := make([]activityrecord.Candidate, len(ids))
	for i, id := range ids {
		candidates[i] = activityrecord.Candidate{MessageID: id}
	}
	candidates, err = activityrecord.AttachCounterparts(ctx, tx, s.ActivityRules(), candidates)
	if err != nil {
		return nil, fmt.Errorf("read timeline participant counterparts: %w", err)
	}

	pendingByMsg := make(map[int64][]int64, len(ids))
	uniquePartIDs := make([]int64, 0)
	seenPartGlobal := make(map[int64]bool)
	for _, cand := range candidates {
		ownerLinked := activityrecord.OwnerLinked(cand.Counterparts)
		seenMsg := make(map[int64]bool, len(cand.Counterparts))
		for _, cp := range cand.Counterparts {
			if seenMsg[cp.ParticipantID] || ownerLinked(cp) {
				continue
			}
			if cp.PersonID != nil && representedPersons[cand.MessageID][*cp.PersonID] {
				continue
			}
			seenMsg[cp.ParticipantID] = true
			pendingByMsg[cand.MessageID] = append(pendingByMsg[cand.MessageID], cp.ParticipantID)
			if !seenPartGlobal[cp.ParticipantID] {
				seenPartGlobal[cp.ParticipantID] = true
				uniquePartIDs = append(uniquePartIDs, cp.ParticipantID)
			}
		}
	}
	if len(uniquePartIDs) == 0 {
		return out, nil
	}

	// Hydrate display metadata for surviving participants while excluding any
	// participant bound to a saved person profile that owns an account identity.
	pArgs := make([]any, len(uniquePartIDs))
	for i, pid := range uniquePartIDs {
		pArgs[i] = pid
	}
	pRows, err := tx.QueryContext(ctx, `
		SELECT p.id, COALESCE(p.display_name, ''),
		       COALESCE(p.email_address, ''), COALESCE(p.phone_number, '')
		FROM participants p
		WHERE p.id IN (`+placeholders(len(uniquePartIDs))+`)
		  AND NOT EXISTS (
			  SELECT 1
			  FROM person_participants pp
			  WHERE pp.participant_id = p.id
			    AND `+ownerProfileCheck("pp.person_id")+`
		  )`, pArgs...)
	if err != nil {
		return nil, fmt.Errorf("hydrate timeline participant counterparts: %w", err)
	}
	defer func() { _ = pRows.Close() }()
	partByID := make(map[int64]TimelineCounterpart, len(uniquePartIDs))
	phones := make(map[int64]string)
	for pRows.Next() {
		var c TimelineCounterpart
		var phone string
		if err := pRows.Scan(&c.ParticipantID, &c.DisplayName, &c.Address, &phone); err != nil {
			return nil, fmt.Errorf("scan timeline participant counterpart: %w", err)
		}
		phones[c.ParticipantID] = phone
		c.Address = cmp.Or(c.Address, phone)
		partByID[c.ParticipantID] = c
	}
	if err := pRows.Err(); err != nil {
		return nil, err
	}
	foreign, err := s.foreignContactsContext(ctx, tx, uniquePartIDs)
	if err != nil {
		return nil, err
	}
	foreignEmails := false
	for pid, contact := range foreign {
		foreignEmails = foreignEmails || contact.email != ""
		c, ok := partByID[pid]
		if !ok {
			continue
		}
		if contact.phone != "" {
			phones[pid] = ""
		}
		if c.Address == contact.email || c.Address == contact.phone {
			c.Address = phones[pid]
		}
		if c.DisplayName == contact.name || c.DisplayName == contact.phone || strings.EqualFold(c.DisplayName, contact.email) {
			c.DisplayName = ""
		}
		partByID[pid] = c
	}
	// Show the address on the message instead of one that only another account has.
	type participation struct{ message, participant int64 }
	recorded := make(map[participation]string)
	if foreignEmails {
		if err := queryInChunksContext(ctx, tx, ids, nil, `SELECT message_id, participant_id, email_address FROM message_recipients
			WHERE COALESCE(email_address, '') <> '' AND message_id IN (%s) ORDER BY id DESC`, func(rows *sqltrace.Rows) error {
			var key participation
			var address string
			if err := rows.Scan(&key.message, &key.participant, &address); err != nil {
				return err
			}
			recorded[key] = address
			return nil
		}); err != nil {
			return nil, fmt.Errorf("read timeline message addresses: %w", err)
		}
	}

	for _, id := range ids {
		pids := pendingByMsg[id]
		if len(pids) == 0 {
			continue
		}
		slices.Sort(pids)
		for _, pid := range pids {
			if c, ok := partByID[pid]; ok {
				if foreign[pid].email != "" {
					c.Address = cmp.Or(recorded[participation{id, pid}], c.Address)
				}
				out[id] = append(out[id], c)
			}
		}
	}
	return out, nil
}

// GetTimelineMessageContext loads one source-scoped eligible message for anchor views.
func (s *Store) GetTimelineMessageContext(ctx context.Context, messageID int64) (TimelineMessage, error) {
	if messageID <= 0 {
		return TimelineMessage{}, ErrMessageNotFound
	}
	var out TimelineMessage
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		scope, scopeArgs := sourceScopeClause(ctx, "ae.source_id")
		args := make([]any, 0, 1+len(scopeArgs))
		args = append(args, messageID)
		args = append(args, scopeArgs...)
		var channel, direction string
		var occurred nullableTimestamp
		err := tx.QueryRowContext(ctx, `
			SELECT ae.message_id, ae.source_id, COALESCE(ae.conversation_id, 0),
			       ae.channel, ae.direction, ae.occurred_at, ae.local_date,
			       COALESCE(m.subject, ''), COALESCE(m.snippet, ''), COALESCE(m.hidden_text_present, FALSE),
			       COALESCE(c.conversation_type, ''), COALESCE(c.title, '')
			FROM activity_events ae
			JOIN messages m ON m.id = ae.message_id
			LEFT JOIN conversations c ON c.id = m.conversation_id
			WHERE ae.message_id = ? AND `+FullActivityEventWhere("ae")+scope, args...).Scan(
			&out.ID, &out.SourceID, &out.ConversationID,
			&channel, &direction, &occurred, &out.LocalDate,
			&out.Subject, &out.Snippet, &out.HiddenText,
			&out.ConversationType, &out.ConversationTitle,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMessageNotFound
		}
		if err != nil {
			return fmt.Errorf("read timeline message %d: %w", messageID, err)
		}
		out.ConversationTitle = sourcescope.ConversationTitle(ctx, out.SourceID, out.ConversationTitle)
		out.Channel = activityrecord.Channel(channel)
		out.Direction = activityrecord.Direction(direction)
		out.OccurredAt = occurred.Time.UTC()
		counterparts, err := s.loadTimelineCounterpartsTx(ctx, tx, []int64{out.ID})
		if err != nil {
			return err
		}
		out.Counterparts = counterparts[out.ID]
		return nil
	})
	return out, err
}

// LatestTimelineMessageInConversationContext returns the most recent eligible
// projected message ID in conversationID within the caller's source scope.
func (s *Store) LatestTimelineMessageInConversationContext(ctx context.Context, conversationID int64) (int64, error) {
	if conversationID <= 0 {
		return 0, ErrMessageNotFound
	}
	var id int64
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		scope, scopeArgs := sourceScopeClause(ctx, "ae.source_id")
		args := make([]any, 0, 1+len(scopeArgs))
		args = append(args, conversationID)
		args = append(args, scopeArgs...)
		err := tx.QueryRowContext(ctx, `
			SELECT ae.message_id
			FROM activity_events ae
			WHERE ae.conversation_id = ? AND `+FullActivityEventWhere("ae")+scope+`
			ORDER BY ae.occurred_at DESC, ae.message_id DESC
			LIMIT 1`, args...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrMessageNotFound
		}
		if err != nil {
			return fmt.Errorf("latest timeline message for conversation %d: %w", conversationID, err)
		}
		return nil
	})
	return id, err
}

// ResolveTimelinePersonContext resolves a person:<id>, participant:<id>, email,
// or case-insensitive display name to up to limit candidates. Exact name
// matches take precedence over partial matches.
func (s *Store) ResolveTimelinePersonContext(ctx context.Context, kind, value string, limit int) ([]TimelinePersonCandidate, error) {
	if limit < 1 || limit > 11 {
		return nil, fmt.Errorf("%w: candidate limit must be 1..11", ErrInvalidActivityRequest)
	}
	value = strings.TrimSpace(value)
	out := []TimelinePersonCandidate{}
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var clusters map[int64]int64
		if kind == "name" || kind == "email" {
			edges, err := s.loadLinkEdgesTxContext(ctx, tx)
			if err != nil {
				return err
			}
			clusters = clustersFromEdges(edges)
		}
		seenPerson := map[int64]bool{}
		seenParticipant := map[int64]bool{}
		add := func(c TimelinePersonCandidate) {
			if c.PersonID > 0 {
				if seenPerson[c.PersonID] {
					return
				}
				seenPerson[c.PersonID] = true
			} else if c.ParticipantID > 0 {
				id := c.ParticipantID
				if root, linked := clusters[id]; linked {
					id = root
				}
				if seenParticipant[id] {
					return
				}
				seenParticipant[id] = true
			}
			out = append(out, c)
		}

		switch kind {
		case string(AttributeObjectPerson):
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("%w: invalid person id", ErrInvalidActivityRequest)
			}
			var c TimelinePersonCandidate
			err = tx.QueryRowContext(ctx, `
				SELECT p.id, COALESCE(p.display_name, ''),
				       COALESCE((
				           SELECT MIN(NULLIF(pt.email_address, ''))
				           FROM person_participants pp
				           JOIN participants pt ON pt.id = pp.participant_id
				           WHERE pp.person_id = p.id
				       ), '')
				FROM persons p
				WHERE p.id = ?`, id).Scan(&c.PersonID, &c.DisplayName, &c.Address)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("resolve person %d: %w", id, err)
			}
			add(c)
		case "participant":
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil || id <= 0 {
				return fmt.Errorf("%w: invalid participant id", ErrInvalidActivityRequest)
			}
			var c TimelinePersonCandidate
			var personID sql.NullInt64
			err = tx.QueryRowContext(ctx, `
				SELECT pp.person_id, pt.id,
				       COALESCE(NULLIF(p.display_name, ''), pt.display_name, ''),
				       COALESCE(NULLIF(pt.email_address, ''), pt.phone_number, '')
				FROM participants pt
				LEFT JOIN person_participants pp ON pp.participant_id = pt.id
				LEFT JOIN persons p ON p.id = pp.person_id
				WHERE pt.id = ?`, id).Scan(&personID, &c.ParticipantID, &c.DisplayName, &c.Address)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("resolve participant %d: %w", id, err)
			}
			if personID.Valid {
				c.PersonID = personID.Int64
				c.ParticipantID = 0
			}
			add(c)
		case "email":
			lower := strings.ToLower(value)
			addr, err := mail.ParseAddress(lower)
			if err != nil || addr.Address != lower || addr.Name != "" {
				return fmt.Errorf("%w: invalid email reference", ErrInvalidActivityRequest)
			}
			rows, err := tx.QueryContext(ctx, `
				SELECT pp.person_id, pt.id,
				       COALESCE(NULLIF(p.display_name, ''), pt.display_name, ''),
				       COALESCE(NULLIF(pt.email_address, ''), ?)
				FROM participants pt
				LEFT JOIN person_participants pp ON pp.participant_id = pt.id
				LEFT JOIN persons p ON p.id = pp.person_id
				WHERE LOWER(pt.email_address) = ?
				   OR EXISTS (
				       SELECT 1 FROM participant_identifiers pi
				       WHERE pi.participant_id = pt.id
				         AND pi.identifier_type = 'email'
				         AND LOWER(pi.identifier_value) = ?
				   )
				ORDER BY COALESCE(pp.person_id, 0), pt.id`, lower, lower, lower)
			if err != nil {
				return fmt.Errorf("resolve email %q: %w", lower, err)
			}
			defer func() { _ = rows.Close() }()
			for len(out) < limit && rows.Next() {
				var c TimelinePersonCandidate
				var personID sql.NullInt64
				if err := rows.Scan(&personID, &c.ParticipantID, &c.DisplayName, &c.Address); err != nil {
					return err
				}
				if personID.Valid {
					c.PersonID = personID.Int64
					c.ParticipantID = 0
				}
				add(c)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		case "name":
			if value == "" {
				return fmt.Errorf("%w: empty name", ErrInvalidActivityRequest)
			}
			// One record must win, so the typed spelling is tried before folded
			// text, and a whole name before part of one.
			for _, pass := range []struct {
				expression func(string) string
				partial    bool
			}{
				{s.dialect.UnicodeLowerExpression, false},
				{s.dialect.FoldExpression, false},
				{s.dialect.FoldExpression, true},
			} {
				match, query := "= "+pass.expression("?"), value
				personName, participantName := pass.expression("p.display_name"), pass.expression("pt.display_name")
				if pass.partial {
					match, query = `LIKE `+pass.expression("?")+` ESCAPE '\'`, "%"+escapeLike(value)+"%"
				}
				rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
				SELECT p.id, COALESCE(p.display_name, ''),
				       COALESCE((
				           SELECT MIN(NULLIF(pt.email_address, ''))
				           FROM person_participants pp
				           JOIN participants pt ON pt.id = pp.participant_id
				           WHERE pp.person_id = p.id
				       ), '')
				FROM persons p
				WHERE %s %s
				   OR EXISTS (
				       SELECT 1 FROM person_participants pp
				       JOIN participants pt ON pt.id = pp.participant_id
				       WHERE pp.person_id = p.id AND %s %s
				   )
				ORDER BY p.id
				LIMIT ?`, personName, match, participantName, match), query, query, limit)
				if err != nil {
					return fmt.Errorf("resolve person name: %w", err)
				}
				for rows.Next() {
					var c TimelinePersonCandidate
					if err := rows.Scan(&c.PersonID, &c.DisplayName, &c.Address); err != nil {
						_ = rows.Close()
						return err
					}
					add(c)
				}
				if err := rows.Close(); err != nil {
					return err
				}
				if err := rows.Err(); err != nil {
					return err
				}
				if len(out) < limit {
					pRows, err := tx.QueryContext(ctx, fmt.Sprintf(`
					SELECT pt.id, COALESCE(pt.display_name, ''),
					       COALESCE(NULLIF(pt.email_address, ''), pt.phone_number, '')
					FROM participants pt
					WHERE %s %s
					  AND NOT EXISTS (SELECT 1 FROM person_participants pp WHERE pp.participant_id = pt.id)
					ORDER BY pt.id`, participantName, match), query)
					if err != nil {
						return fmt.Errorf("resolve participant name: %w", err)
					}
					defer func() { _ = pRows.Close() }()
					for len(out) < limit && pRows.Next() {
						var c TimelinePersonCandidate
						if err := pRows.Scan(&c.ParticipantID, &c.DisplayName, &c.Address); err != nil {
							return err
						}
						add(c)
					}
					if err := pRows.Err(); err != nil {
						return err
					}
				}
				if len(out) > 0 {
					break
				}
			}
		default:
			return fmt.Errorf("%w: unknown person reference kind %q", ErrInvalidActivityRequest, kind)
		}

		slices.SortFunc(out, func(a, b TimelinePersonCandidate) int {
			if c := cmpBool(a.PersonID == 0, b.PersonID == 0); c != 0 {
				return c
			}
			if c := cmp.Compare(a.PersonID, b.PersonID); c != 0 {
				return c
			}
			return cmp.Compare(a.ParticipantID, b.ParticipantID)
		})
		return nil
	})
	return out, err
}

func cmpBool(a, b bool) int {
	if a == b {
		return 0
	}
	if a {
		return 1
	}
	return -1
}
