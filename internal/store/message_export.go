package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

const messageExportPageSize = 256

type MessageExportConversationType string

const (
	MessageExportConversationEmailThread MessageExportConversationType = "email_thread"
	MessageExportConversationChannel     MessageExportConversationType = "channel"
	MessageExportConversationThread      MessageExportConversationType = "thread"
	MessageExportConversationDirectChat  MessageExportConversationType = "direct_chat"
	MessageExportConversationGroupChat   MessageExportConversationType = "group_chat"
	MessageExportConversationMeeting     MessageExportConversationType = "meeting"
	MessageExportConversationCalendar    MessageExportConversationType = "calendar"
	MessageExportConversationOther       MessageExportConversationType = "other"
)

type MessageExportFilter struct {
	PersonScope  *personscope.Scope
	Start        time.Time
	End          time.Time
	SourceIDs    []int64
	MessageTypes []string
}

type MessageExportSource struct {
	SourceType           string
	Identifier           string
	DisplayName          string
	LastSuccessfulSyncAt *time.Time
}

type MessageExportConversation struct {
	SourceType       string
	SourceIdentifier string
	ID               string
	Title            string
	ConversationType MessageExportConversationType
	ParentID         *string
}

type MessageExportAuthor struct {
	DisplayName string
	Address     string
}

type MessageExportMessage struct {
	SourceType        string
	SourceIdentifier  string
	ID                string
	ConversationID    string
	MessageType       string
	Subject           string
	Text              string
	Author            *MessageExportAuthor
	OccurredAt        time.Time
	ReplyToID         *string
	Edited            bool
	Reactions         []MessageReaction
	AttachmentNames   []string
	DeletedFromSource bool
}

type MessageExportCounts struct {
	Sources       int
	Conversations int
	Messages      int
}

type MessageExportSink interface {
	Source(source MessageExportSource) error
	Conversation(conversation MessageExportConversation) error
	Message(message MessageExportMessage) error
}

type messageExportConversationMetadata struct {
	ParentChannelID    string `json:"parent_channel_id"`
	DiscordChannelType int    `json:"discord_channel_type"`
}

type messageExportMessageMetadata struct {
	AuthorDisplayName string `json:"author_display_name"`
}

type messageExportSourceRow struct {
	id          int64
	sourceType  string
	identifier  string
	displayName string
}

type messageExportMessageRow struct {
	id                   int64
	sourceType           string
	sourceIdentifier     string
	sourceMessageID      string
	sourceConversationID string
	messageType          string
	subject              string
	metadata             string
	occurredAt           time.Time
	replyToID            *string
	edited               bool
	reactions            []MessageReaction
	attachmentNames      []string
	deletedFromSource    bool
	senderID             sql.NullInt64
	recipientDisplayName string
	personDisplayName    string
	senderDisplayName    string
	senderAddress        string
}

func (s *Store) ExportMessages(
	ctx context.Context,
	filter MessageExportFilter,
	sink MessageExportSink,
) (MessageExportCounts, error) {
	if sink == nil {
		return MessageExportCounts{}, errors.New("message export sink is required")
	}
	if filter.Start.IsZero() || filter.End.IsZero() || !filter.Start.Before(filter.End) {
		return MessageExportCounts{}, errors.New("message export requires increasing non-zero bounds")
	}
	for _, sourceID := range filter.SourceIDs {
		if sourceID <= 0 {
			return MessageExportCounts{}, fmt.Errorf("message export source ID must be positive: %d", sourceID)
		}
	}
	for _, messageType := range filter.MessageTypes {
		if strings.TrimSpace(messageType) == "" {
			return MessageExportCounts{}, errors.New("message export type must be non-empty")
		}
	}

	if filter.PersonScope != nil {
		if err := personscope.Validate(*filter.PersonScope); err != nil {
			return MessageExportCounts{}, err
		}
	}
	var counts MessageExportCounts
	if err := s.exportMessageSources(ctx, filter, sink, &counts); err != nil {
		return counts, err
	}
	if err := s.exportMessageConversations(ctx, filter, sink, &counts); err != nil {
		return counts, err
	}
	if err := s.exportMessageRows(ctx, filter, sink, &counts); err != nil {
		return counts, err
	}
	return counts, nil
}

func (s *Store) exportMessageSources(
	ctx context.Context,
	filter MessageExportFilter,
	sink MessageExportSink,
	counts *MessageExportCounts,
) error {
	messagePredicate, messageArgs := messageExportPredicate("m", filter, true)
	var query string
	var args []any
	if len(filter.SourceIDs) > 0 && filter.PersonScope == nil {
		sourceClause, sourceArgs := messageExportInClause("s.id", filter.SourceIDs)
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
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(query), args...)
	if err != nil {
		return fmt.Errorf("query message export sources: %w", err)
	}
	var selected []messageExportSourceRow
	for rows.Next() {
		var source messageExportSourceRow
		if err := rows.Scan(
			&source.id, &source.sourceType, &source.identifier, &source.displayName,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan message export source: %w", err)
		}
		if source.sourceType == "" || source.identifier == "" {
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
		var completedAt *time.Time
		// A webhook run applies single changes, so it is no evidence of a sync.
		run, err := s.GetLastSuccessfulSyncExcludingTypeContext(ctx, source.id, SyncTypeWebhook)
		if err != nil && !errors.Is(err, ErrSyncRunNotFound) {
			return fmt.Errorf("load message export source sync: %w", err)
		}
		if err == nil && run.CompletedAt.Valid {
			value := run.CompletedAt.Time.UTC()
			completedAt = &value
		}
		if err := sink.Source(MessageExportSource{
			SourceType:           source.sourceType,
			Identifier:           source.identifier,
			DisplayName:          source.displayName,
			LastSuccessfulSyncAt: completedAt,
		}); err != nil {
			return fmt.Errorf("emit message export source: %w", err)
		}
		counts.Sources++
	}
	return nil
}

// messageExportConversationsQuery builds the conversation export query and its arguments.
func messageExportConversationsQuery(filter MessageExportFilter) (string, []any) {
	predicate, args := messageExportPredicate("m", filter, true)
	var sourcePredicate string
	if len(filter.SourceIDs) > 0 {
		clause, sourceArgs := messageExportInClause("c.source_id", filter.SourceIDs)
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

func (s *Store) exportMessageConversations(
	ctx context.Context,
	filter MessageExportFilter,
	sink MessageExportSink,
	counts *MessageExportCounts,
) error {
	query, args := messageExportConversationsQuery(filter)
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(query), args...)
	if err != nil {
		return fmt.Errorf("query message export conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			sourceType, sourceIdentifier, title, rawType, rawMetadata string
			conversationID                                            sql.NullString
		)
		if err := rows.Scan(
			&sourceType, &sourceIdentifier, &conversationID,
			&title, &rawType, &rawMetadata,
		); err != nil {
			return fmt.Errorf("scan message export conversation: %w", err)
		}
		if sourceType == "" || sourceIdentifier == "" ||
			!conversationID.Valid || conversationID.String == "" {
			return errors.New("message export conversation has an empty stable identity")
		}
		conversationType, parentID, err := normalizeMessageExportConversation(
			sourceType, rawType, rawMetadata,
		)
		if err != nil {
			return fmt.Errorf(
				"normalize message export conversation %q: %w",
				conversationID.String, err,
			)
		}
		if err := sink.Conversation(MessageExportConversation{
			SourceType:       sourceType,
			SourceIdentifier: sourceIdentifier,
			ID:               conversationID.String,
			Title:            title,
			ConversationType: conversationType,
			ParentID:         parentID,
		}); err != nil {
			return fmt.Errorf("emit message export conversation: %w", err)
		}
		counts.Conversations++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate message export conversations: %w", err)
	}
	return nil
}

func (s *Store) exportMessageRows(
	ctx context.Context,
	filter MessageExportFilter,
	sink MessageExportSink,
	counts *MessageExportCounts,
) error {
	predicate, args := messageExportPredicate("m", filter, true)
	// The window makes SQLite sort metadata before evaluating the body subquery.
	// Match the final order so both backends emit that order without another sort.
	reactionArray := "json_group_array(json_object('type',r.reaction_type,'value',r.reaction_value) ORDER BY r.id)"
	fileArray := "json_group_array(a.filename ORDER BY a.id)"
	if s.IsPostgreSQL() {
		reactionArray = "json_agg(json_build_object('type',r.reaction_type,'value',r.reaction_value) ORDER BY r.id)"
		fileArray = "json_agg(a.filename ORDER BY a.id)"
	}
	// The open cursor holds a SQLite read snapshot while a slow sink blocks.
	rows, err := s.db.QueryContext(ctx, s.dialect.Rebind(`
		SELECT metadata.*,
		       ROW_NUMBER() OVER (
		           ORDER BY metadata.source_type, metadata.identifier, metadata.source_conversation_id,
		                    metadata.occurred_at, metadata.source_message_id, metadata.export_message_id
		       ),
		       (SELECT body_text FROM message_bodies WHERE message_id = metadata.export_message_id)
		FROM (
		SELECT m.id AS export_message_id, s.source_type, s.identifier, m.source_message_id,
		       c.source_conversation_id, m.message_type,
		       COALESCE(m.subject, ''), COALESCE(m.metadata, '{}'),
		       COALESCE(m.sent_at, m.received_at, m.internal_date) AS occurred_at,
		       m.deleted_from_source_at, p_sender.id,
		       (SELECT parent.source_message_id FROM messages parent WHERE parent.id = m.reply_to_message_id
		       AND parent.source_id = m.source_id AND parent.deleted_at IS NULL) AS reply_to_id,
		       COALESCE(m.is_edited, FALSE),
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
		ORDER BY metadata.source_type, metadata.identifier, metadata.source_conversation_id,
		         metadata.occurred_at, metadata.source_message_id, metadata.export_message_id
	`), args...)
	if err != nil {
		return fmt.Errorf("query message export messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var text sql.NullString
		row, err := scanMessageExportRow(rows, &text)
		if err != nil {
			return err
		}
		author, err := normalizeMessageExportAuthor(row)
		if err != nil {
			return fmt.Errorf("normalize message export author: %w", err)
		}
		if err := sink.Message(MessageExportMessage{
			SourceType:        row.sourceType,
			SourceIdentifier:  row.sourceIdentifier,
			ID:                row.sourceMessageID,
			ConversationID:    row.sourceConversationID,
			MessageType:       row.messageType,
			Subject:           row.subject,
			Text:              text.String,
			Author:            author,
			OccurredAt:        row.occurredAt.UTC(),
			ReplyToID:         row.replyToID,
			Edited:            row.edited,
			Reactions:         row.reactions,
			AttachmentNames:   row.attachmentNames,
			DeletedFromSource: row.deletedFromSource,
		}); err != nil {
			return fmt.Errorf("emit message export message: %w", err)
		}
		counts.Messages++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate message export messages: %w", err)
	}
	return nil
}

func scanMessageExportRow(rows *sqltrace.Rows, text *sql.NullString) (messageExportMessageRow, error) {
	var (
		row                                   messageExportMessageRow
		sourceMessageID, sourceConversationID sql.NullString
		occurredAt                            nullableTimestamp
		deletedFromSource                     sql.NullTime
		reactionJSON, fileJSON                []byte
		position                              int64
	)
	if err := rows.Scan(
		&row.id, &row.sourceType, &row.sourceIdentifier, &sourceMessageID,
		&sourceConversationID, &row.messageType, &row.subject, &row.metadata,
		&occurredAt, &deletedFromSource, &row.senderID, &row.replyToID, &row.edited, &reactionJSON, &fileJSON,
		&row.recipientDisplayName, &row.personDisplayName, &row.senderDisplayName, &row.senderAddress,
		&position, text,
	); err != nil {
		return row, fmt.Errorf("scan message export message: %w", err)
	}
	if err := json.Unmarshal(reactionJSON, &row.reactions); err != nil {
		return row, fmt.Errorf("decode exported reactions: %w", err)
	}
	if err := json.Unmarshal(fileJSON, &row.attachmentNames); err != nil {
		return row, fmt.Errorf("decode exported file names: %w", err)
	}
	if row.sourceType == "" || row.sourceIdentifier == "" ||
		!sourceMessageID.Valid || sourceMessageID.String == "" ||
		!sourceConversationID.Valid || sourceConversationID.String == "" {
		return row, errors.New("message export message has an empty stable identity")
	}
	row.sourceMessageID = sourceMessageID.String
	row.sourceConversationID = sourceConversationID.String
	row.occurredAt = occurredAt.Time
	row.deletedFromSource = deletedFromSource.Valid
	return row, nil
}

func messageExportPredicate(
	alias string,
	filter MessageExportFilter,
	includeSourceFilter bool,
) (string, []any) {
	effectiveTimestamp := fmt.Sprintf(
		"COALESCE(%[1]s.sent_at, %[1]s.received_at, %[1]s.internal_date)",
		alias,
	)
	parts := []string{
		alias + ".deleted_at IS NULL",
		effectiveTimestamp + " >= ?",
		effectiveTimestamp + " < ?",
	}
	args := []any{filter.Start, filter.End}
	if includeSourceFilter && len(filter.SourceIDs) > 0 {
		clause, values := messageExportInClause(alias+".source_id", filter.SourceIDs)
		parts = append(parts, clause)
		args = append(args, values...)
	}
	if len(filter.MessageTypes) > 0 {
		clause, values := messageExportInClause(alias+".message_type", filter.MessageTypes)
		parts = append(parts, clause)
		args = append(args, values...)
	}
	if filter.PersonScope != nil {
		predicate, values := personscope.MessagePredicate(*filter.PersonScope, alias, "person_scope_c")
		parts = append(parts, "EXISTS (SELECT 1 FROM conversations person_scope_c WHERE person_scope_c.id = "+alias+".conversation_id AND ("+predicate+"))")
		args = append(args, values...)
	}
	return strings.Join(parts, " AND "), args
}

func messageExportInClause[T any](column string, values []T) (string, []any) {
	placeholders := make([]string, len(values))
	args := make([]any, len(values))
	for i, value := range values {
		placeholders[i] = "?"
		args[i] = value
	}
	return column + " IN (" + strings.Join(placeholders, ", ") + ")", args
}

func normalizeMessageExportConversation(
	sourceType, rawType, rawMetadata string,
) (MessageExportConversationType, *string, error) {
	if sourceType == "discord" {
		var metadata messageExportConversationMetadata
		if err := json.Unmarshal([]byte(rawMetadata), &metadata); err != nil {
			return "", nil, fmt.Errorf("decode metadata: %w", err)
		}
		conversationType := MessageExportConversationChannel
		if metadata.DiscordChannelType >= 10 && metadata.DiscordChannelType <= 12 {
			conversationType = MessageExportConversationThread
		}
		var parentID *string
		if metadata.ParentChannelID != "" {
			value := metadata.ParentChannelID
			parentID = &value
		}
		return conversationType, parentID, nil
	}
	switch rawType {
	case string(AttributeFieldEmail), "email_thread":
		return MessageExportConversationEmailThread, nil, nil
	case "channel":
		return MessageExportConversationChannel, nil, nil
	case "thread":
		return MessageExportConversationThread, nil, nil
	case "direct_chat", "oneOnOne":
		return MessageExportConversationDirectChat, nil, nil
	case "group", "group_chat":
		return MessageExportConversationGroupChat, nil, nil
	case "meeting":
		return MessageExportConversationMeeting, nil, nil
	case "calendar", "calendar_event":
		return MessageExportConversationCalendar, nil, nil
	default:
		return MessageExportConversationOther, nil, nil
	}
}

func normalizeMessageExportAuthor(
	row messageExportMessageRow,
) (*MessageExportAuthor, error) {
	displayName := strings.TrimSpace(row.personDisplayName)
	if displayName == "" {
		displayName = strings.TrimSpace(row.recipientDisplayName)
	}
	if row.sourceType == "discord" && displayName == "" {
		var metadata messageExportMessageMetadata
		if err := json.Unmarshal([]byte(row.metadata), &metadata); err != nil {
			return nil, fmt.Errorf("decode metadata: %w", err)
		}
		displayName = strings.TrimSpace(metadata.AuthorDisplayName)
	}
	if displayName == "" {
		displayName = row.senderDisplayName
	}
	if !row.senderID.Valid && displayName == "" {
		// A missing normalized sender is represented by a null author.
		//nolint:nilnil
		return nil, nil
	}
	return &MessageExportAuthor{
		DisplayName: displayName,
		Address:     row.senderAddress,
	}, nil
}
