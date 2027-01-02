package export

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// messageFilter selects messages that are not hidden and whose effective time
// is in [start, end).
type messageFilter struct {
	personScope  *personscope.Scope
	start        time.Time
	end          time.Time
	sourceIDs    []int64
	messageTypes []string
}

func (f messageFilter) validate() error {
	if f.start.IsZero() || f.end.IsZero() || !f.start.Before(f.end) {
		return errors.New("message export requires increasing non-zero bounds")
	}
	for _, sourceID := range f.sourceIDs {
		if sourceID <= 0 {
			return fmt.Errorf("message export source ID must be positive: %d", sourceID)
		}
	}
	for _, messageType := range f.messageTypes {
		if strings.TrimSpace(messageType) == "" {
			return errors.New("message export type must be non-empty")
		}
	}
	if f.personScope != nil {
		return personscope.Validate(*f.personScope)
	}
	return nil
}

// writeMessageRecords streams sources, then conversations, then messages, each
// in identity order. ctx carries the caller's read snapshot.
func writeMessageRecords(
	ctx context.Context, st *store.Store, filter messageFilter, encoder *jsontext.Encoder,
) (messagesCounts, error) {
	var counts messagesCounts
	if err := filter.validate(); err != nil {
		return counts, err
	}
	if err := writeSourceRecords(ctx, st, filter, encoder, &counts); err != nil {
		return counts, err
	}
	if err := writeConversationRecords(ctx, st, filter, encoder, &counts); err != nil {
		return counts, err
	}
	if err := writeMessageRows(ctx, st, filter, encoder, &counts); err != nil {
		return counts, err
	}
	return counts, nil
}

func writeRecord(encoder *jsontext.Encoder, record any) error {
	return json.MarshalEncode(encoder, record, json.Deterministic(true))
}

func writeSourceRecords(
	ctx context.Context, st *store.Store, filter messageFilter, encoder *jsontext.Encoder, counts *messagesCounts,
) error {
	messagePredicate, messageArgs := messageFilterPredicate("m", filter, st.IsPostgreSQL())
	var query string
	var args []any
	if len(filter.sourceIDs) > 0 && filter.personScope == nil {
		sourceClause, sourceArgs := dbcore.InClause("s.id", filter.sourceIDs)
		query = `
			SELECT s.id, s.source_type, s.identifier, COALESCE(s.display_name, '')
			FROM sources s
			WHERE ` + sourceClause + `
			ORDER BY s.source_type, s.identifier
		`
		args = sourceArgs
	} else {
		query = `
			SELECT s.id, s.source_type, s.identifier, COALESCE(s.display_name, '')
			FROM sources s
			WHERE EXISTS (
				SELECT 1
				FROM messages m
				WHERE m.source_id = s.id AND ` + messagePredicate + `
			)
			ORDER BY s.source_type, s.identifier
		`
		args = messageArgs
	}
	rows, err := st.Core().QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query message export sources: %w", err)
	}
	type sourceRow struct {
		id     int64
		record messagesSourceRecord
	}
	var selected []sourceRow
	for rows.Next() {
		source := sourceRow{record: messagesSourceRecord{RecordType: "source"}}
		if err := rows.Scan(
			&source.id, &source.record.SourceType, &source.record.Identifier, &source.record.DisplayName,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan message export source: %w", err)
		}
		if source.record.SourceType == "" || source.record.Identifier == "" {
			_ = rows.Close()
			return errors.New("message export source has an empty stable identity")
		}
		selected = append(selected, source)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate message export sources: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close message export sources: %w", err)
	}

	for _, source := range selected {
		// A webhook run applies single changes, so it is no evidence of a sync.
		run, err := st.GetLastSuccessfulSyncExcludingTypeContext(ctx, source.id, store.SyncTypeWebhook)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return fmt.Errorf("load message export source sync: %w", err)
		}
		if err == nil && run.CompletedAt.Valid {
			completedAt := run.CompletedAt.Time.UTC()
			source.record.LastSuccessfulSyncAt = &completedAt
		}
		if err := writeRecord(encoder, source.record); err != nil {
			return fmt.Errorf("emit message export source: %w", err)
		}
		counts.Sources++
	}
	return nil
}

func messageConversationsQuery(filter messageFilter, postgres bool) (string, []any) {
	predicate, args := messageFilterPredicate("m", filter, postgres)
	var sourcePredicate string
	if len(filter.sourceIDs) > 0 {
		clause, sourceArgs := dbcore.InClause("c.source_id", filter.sourceIDs)
		sourcePredicate = " AND " + clause
		args = append(args, sourceArgs...)
	}
	return `
		SELECT s.source_type, s.identifier, c.source_conversation_id,
		       COALESCE(c.title, ''), c.conversation_type,
		       COALESCE(c.metadata, '{}')
		FROM conversations c
		JOIN sources s ON s.id = c.source_id
		WHERE EXISTS (
			SELECT 1
			FROM messages m
			WHERE m.conversation_id = c.id AND ` + predicate + `
		)` + sourcePredicate + `
		ORDER BY s.source_type, s.identifier, c.source_conversation_id
	`, args
}

func writeConversationRecords(
	ctx context.Context, st *store.Store, filter messageFilter, encoder *jsontext.Encoder, counts *messagesCounts,
) error {
	query, args := messageConversationsQuery(filter, st.IsPostgreSQL())
	rows, err := st.Core().QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("query message export conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		record := messagesConversationRecord{RecordType: "conversation"}
		var id sql.NullString
		var rawType, rawMetadata string
		if err := rows.Scan(
			&record.SourceType, &record.SourceIdentifier, &id, &record.Title, &rawType, &rawMetadata,
		); err != nil {
			return fmt.Errorf("scan message export conversation: %w", err)
		}
		if record.SourceType == "" || record.SourceIdentifier == "" || id.String == "" {
			return errors.New("message export conversation has an empty stable identity")
		}
		record.ID = id.String
		record.ConversationType, record.ParentID, err = normalizeConversation(record.SourceType, rawType, rawMetadata)
		if err != nil {
			return fmt.Errorf("normalize message export conversation %q: %w", record.ID, err)
		}
		if err := writeRecord(encoder, record); err != nil {
			return fmt.Errorf("emit message export conversation: %w", err)
		}
		counts.Conversations++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate message export conversations: %w", err)
	}
	return nil
}

func writeMessageRows(
	ctx context.Context, st *store.Store, filter messageFilter, encoder *jsontext.Encoder, counts *messagesCounts,
) error {
	postgres := st.IsPostgreSQL()
	predicate, args := messageFilterPredicate("m", filter, postgres)
	effectiveTimestamp := "COALESCE(m.sent_at, m.received_at, m.internal_date)"
	occurredAtKey := dbcore.TimeKey(postgres, effectiveTimestamp)
	// The window makes SQLite sort metadata before evaluating the body subquery.
	// Match the final order so both backends emit that order without another sort.
	// WhatsApp messages with tied timestamps preserve archived chat sequence
	// rather than sorting by content-derived or random source message IDs.
	const messageOrder = `metadata.source_type, metadata.identifier, metadata.source_conversation_id,
		         metadata.occurred_at_key, metadata.sequence_order,
		         metadata.source_message_id, metadata.export_message_id`
	reactionArray := "json_group_array(json_object('type',r.reaction_type,'value',r.reaction_value) ORDER BY r.id)"
	fileArray := "json_group_array(a.filename ORDER BY a.id)"
	if postgres {
		reactionArray = "json_agg(json_build_object('type',r.reaction_type,'value',r.reaction_value) ORDER BY r.id)"
		fileArray = "json_agg(a.filename ORDER BY a.id)"
	}
	// The open cursor holds a SQLite read snapshot while a slow sink blocks.
	rows, err := st.Core().QueryContext(ctx, `
		SELECT metadata.*,
		       ROW_NUMBER() OVER (
		           ORDER BY `+messageOrder+`
		       ),
		       (SELECT body_text FROM message_bodies WHERE message_id = metadata.export_message_id)
		FROM (
		SELECT m.id AS export_message_id, s.source_type, s.identifier, m.source_message_id,
		       c.source_conversation_id, m.message_type,
		       COALESCE(m.subject, ''), COALESCE(m.metadata, '{}'),
		       `+effectiveTimestamp+` AS occurred_at,
		       `+occurredAtKey+` AS occurred_at_key,
		       CASE WHEN s.source_type = 'whatsapp' OR m.message_type = 'whatsapp' THEN m.id ELSE 0 END AS sequence_order,
		       m.deleted_from_source_at, p_sender.id,
		       (SELECT parent.source_message_id FROM messages parent WHERE parent.id = m.reply_to_message_id
		       AND parent.source_id = m.source_id AND parent.deleted_at IS NULL) AS reply_to_id,
		       COALESCE(m.is_edited, FALSE),
		       `+st.MessageUnsentSQL("m", "s")+`,
		       CASE WHEN m.message_type = 'calendar_event'
		            THEN COALESCE((SELECT original_start_date FROM calendar_events WHERE message_id = m.id), '')
		            ELSE ''
		       END,
		       COALESCE((SELECT `+reactionArray+` FROM reactions r WHERE r.message_id = m.id AND r.removed_at IS NULL),'[]'),
		       COALESCE((SELECT `+fileArray+` FROM attachments a WHERE a.message_id = m.id AND a.filename <> ''),'[]'),
		       CASE
		           WHEN m.sender_id IS NULL
		                OR mr_from.participant_id = m.sender_id
		           THEN COALESCE(mr_from.display_name, '')
		           ELSE ''
		       END,
		       COALESCE((SELECT NULLIF(TRIM(person_name.display_name), '')
		                 FROM person_participants person_binding JOIN persons person_name ON person_name.id = person_binding.person_id
		                 WHERE person_binding.participant_id = p_sender.id), ''),
		       COALESCE(p_sender.display_name, ''),
		       COALESCE(`+identityindex.SenderAddressExpr("mr_from", "p_sender")+`, p_sender.phone_number, '')
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN sources s ON s.id = m.source_id
		LEFT JOIN message_recipients mr_from ON mr_from.id = (
			SELECT mr.id FROM message_recipients mr
			WHERE mr.message_id = m.id AND mr.recipient_type = 'from'
			ORDER BY mr.id LIMIT 1
		)
		LEFT JOIN participants p_sender
		       ON p_sender.id = COALESCE(m.sender_id, mr_from.participant_id)
		WHERE `+predicate+`
		) metadata
		ORDER BY `+messageOrder, args...)
	if err != nil {
		return fmt.Errorf("query message export messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		record, err := scanMessageRecord(rows)
		if err != nil {
			return err
		}
		if err := writeRecord(encoder, record); err != nil {
			return fmt.Errorf("emit message export message: %w", err)
		}
		counts.Messages++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate message export messages: %w", err)
	}
	return nil
}

func scanMessageRecord(row dbcore.Scanner) (messagesMessageRecord, error) {
	record := messagesMessageRecord{RecordType: "message"}
	var (
		messageID, sequenceOrder, position int64
		id, conversationID, text           sql.NullString
		occurredAt                         sqliteutil.NullableTimestamp
		occurredAtKey                      any
		deletedFromSource                  sql.NullTime
		originalStartDate                  string
		reactionJSON, fileJSON             []byte
		sender                             messageSender
	)
	if err := row.Scan(
		&messageID, &record.SourceType, &record.SourceIdentifier, &id,
		&conversationID, &record.MessageType, &record.Subject, &sender.metadata,
		&occurredAt, &occurredAtKey, &sequenceOrder,
		&deletedFromSource, &sender.id, &record.ReplyToID, &record.Edited, &record.Unsent, &originalStartDate,
		&reactionJSON, &fileJSON,
		&sender.recipientName, &sender.personName, &sender.participantName, &sender.address,
		&position, &text,
	); err != nil {
		return record, fmt.Errorf("scan message export message: %w", err)
	}
	if err := json.Unmarshal(reactionJSON, &record.Reactions); err != nil {
		return record, fmt.Errorf("decode exported reactions: %w", err)
	}
	if err := json.Unmarshal(fileJSON, &record.AttachmentNames); err != nil {
		return record, fmt.Errorf("decode exported file names: %w", err)
	}
	if record.SourceType == "" || record.SourceIdentifier == "" || id.String == "" || conversationID.String == "" {
		return record, errors.New("message export message has an empty stable identity")
	}
	record.ID, record.ConversationID, record.Text = id.String, conversationID.String, text.String
	record.OccurredAt = occurredAt.Time.UTC()
	record.DeletedFromSource = deletedFromSource.Valid
	if record.MessageType == "calendar_event" {
		record.Calendar = store.ParseCalendarProjection(sender.metadata, originalStartDate)
	}
	var err error
	if record.Author, err = sender.author(record.SourceType); err != nil {
		return record, fmt.Errorf("normalize message export author: %w", err)
	}
	return record, nil
}

func messageFilterPredicate(alias string, filter messageFilter, postgres bool) (string, []any) {
	effectiveTimestamp := fmt.Sprintf(
		"COALESCE(%[1]s.sent_at, %[1]s.received_at, %[1]s.internal_date)",
		alias,
	)
	effectiveInstant := dbcore.TimeKey(postgres, effectiveTimestamp)
	bound := dbcore.TimeKey(postgres, "?")
	parts := []string{
		alias + ".deleted_at IS NULL",
		effectiveInstant + " >= " + bound,
		effectiveInstant + " < " + bound,
	}
	args := []any{filter.start, filter.end}
	if len(filter.sourceIDs) > 0 {
		clause, values := dbcore.InClause(alias+".source_id", filter.sourceIDs)
		parts = append(parts, clause)
		args = append(args, values...)
	}
	if len(filter.messageTypes) > 0 {
		clause, values := dbcore.InClause(alias+".message_type", filter.messageTypes)
		parts = append(parts, clause)
		args = append(args, values...)
	}
	if filter.personScope != nil {
		predicate, values := personscope.MessagePredicate(*filter.personScope, alias, "person_scope_c")
		parts = append(parts, "EXISTS (SELECT 1 FROM conversations person_scope_c WHERE person_scope_c.id = "+alias+".conversation_id AND ("+predicate+"))")
		args = append(args, values...)
	}
	return strings.Join(parts, " AND "), args
}

func normalizeConversation(sourceType, rawType, rawMetadata string) (string, *string, error) {
	if sourceType == "discord" {
		var metadata struct {
			ParentChannelID    string `json:"parent_channel_id"`
			DiscordChannelType int    `json:"discord_channel_type"`
		}
		if err := json.Unmarshal([]byte(rawMetadata), &metadata); err != nil {
			return "", nil, fmt.Errorf("decode metadata: %w", err)
		}
		conversationType := "channel"
		if metadata.DiscordChannelType >= 10 && metadata.DiscordChannelType <= 12 {
			conversationType = "thread"
		}
		if metadata.ParentChannelID == "" {
			return conversationType, nil, nil
		}
		return conversationType, &metadata.ParentChannelID, nil
	}
	switch rawType {
	case "email", "email_thread":
		return "email_thread", nil, nil
	case "channel", "thread", "meeting":
		return rawType, nil, nil
	case "direct_chat", "oneOnOne":
		return "direct_chat", nil, nil
	case "group", "group_chat":
		return "group_chat", nil, nil
	case "calendar", "calendar_event":
		return "calendar", nil, nil
	default:
		return "other", nil, nil
	}
}

// messageSender holds the names and address recorded for a message's sender.
type messageSender struct {
	id              sql.NullInt64
	metadata        string
	recipientName   string
	personName      string
	participantName string
	address         string
}

// author prefers the curated person name, then the name on the message, then
// the observed participant name. It is nil when the sender is unknown.
func (s messageSender) author(sourceType string) (*messagesAuthorRecord, error) {
	displayName := strings.TrimSpace(s.personName)
	if displayName == "" {
		displayName = strings.TrimSpace(s.recipientName)
	}
	if sourceType == "discord" && displayName == "" {
		var metadata struct {
			AuthorDisplayName string `json:"author_display_name"`
		}
		if err := json.Unmarshal([]byte(s.metadata), &metadata); err != nil {
			return nil, fmt.Errorf("decode metadata: %w", err)
		}
		displayName = strings.TrimSpace(metadata.AuthorDisplayName)
	}
	if displayName == "" {
		displayName = s.participantName
	}
	if !s.id.Valid && displayName == "" {
		//nolint:nilnil // The contract writes a null author for an unknown sender.
		return nil, nil
	}
	return &messagesAuthorRecord{DisplayName: displayName, Address: s.address}, nil
}
