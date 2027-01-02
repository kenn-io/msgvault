package whatsapp

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/msgvault/internal/store"
)

// hasColumn checks whether a table has a given column using PRAGMA table_info.
// Results are cached per (db pointer, table) to avoid repeated PRAGMA queries
// while correctly handling multiple databases with different schemas.
var (
	columnCache   = make(map[columnCacheKey]map[string]bool)
	columnCacheMu sync.Mutex
)

type columnCacheKey struct {
	db    *sql.DB
	table string
}

func hasColumn(ctx context.Context, db *sql.DB, table, column string) bool {
	columnCacheMu.Lock()
	defer columnCacheMu.Unlock()

	key := columnCacheKey{db: db, table: table}
	cols, ok := columnCache[key]
	if !ok {
		cols = make(map[string]bool)
		rows, err := db.QueryContext(
			ctx,
			fmt.Sprintf("PRAGMA table_info(%s)", table),
		)
		if err == nil {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var cid int
				var name, colType string
				var notNull, pk int
				var dfltValue sql.NullString
				if err := rows.Scan(
					&cid, &name, &colType,
					&notNull, &dfltValue, &pk,
				); err == nil {
					cols[name] = true
				}
			}
			err = rows.Err()
		}
		// Only cache a fully-read column set; on query or iteration error
		// re-probe next time rather than memoizing a partial result.
		if err == nil {
			columnCache[key] = cols
		}
	}
	return cols[column]
}

// resetColumnCache clears the cached column info (for testing).
func resetColumnCache() {
	columnCacheMu.Lock()
	defer columnCacheMu.Unlock()
	columnCache = make(map[columnCacheKey]map[string]bool)
}

// fetchChats returns all non-hidden chats from the WhatsApp database.
// Joins with the jid table to get JID details for each chat.
// Handles old WhatsApp schemas that lack the group_type column.
func fetchChats(ctx context.Context, db *sql.DB) ([]waChat, error) {
	return fetchChatsWithHidden(ctx, db, false)
}

// fetchAllChats returns every chat from the WhatsApp database, including hidden
// chats (hidden != 0), so ownership and cross-chat duplicate detection account
// for hidden chats before visible chats are imported.
func fetchAllChats(ctx context.Context, db *sql.DB) ([]waChat, error) {
	return fetchChatsWithHidden(ctx, db, true)
}

func fetchChatsWithHidden(ctx context.Context, db *sql.DB, includeHidden bool) ([]waChat, error) {
	hasGroupType := hasColumn(ctx, db, "chat", "group_type")

	groupTypeExpr := "0"
	if hasGroupType {
		groupTypeExpr = "COALESCE(c.group_type, 0)"
	}

	whereClause := "WHERE COALESCE(c.hidden, 0) = 0"
	if includeHidden {
		whereClause = ""
	}

	rows, err := db.QueryContext(ctx, fmt.Sprintf(`
		SELECT
			c._id,
			c.jid_row_id,
			j.raw_string,
			COALESCE(j.user, ''),
			COALESCE(j.server, ''),
			c.subject,
			%s,
			COALESCE(c.hidden, 0),
			COALESCE(c.sort_timestamp, 0)
		FROM chat c
		JOIN jid j ON c.jid_row_id = j._id
		%s
		ORDER BY c.sort_timestamp DESC
	`, groupTypeExpr, whereClause))
	if err != nil {
		return nil, fmt.Errorf("fetch chats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var chats []waChat
	for rows.Next() {
		var c waChat
		if err := rows.Scan(
			&c.RowID, &c.JIDRowID, &c.RawString, &c.User, &c.Server,
			&c.Subject, &c.GroupType, &c.Hidden,
			&c.LastMessageTimestamp,
		); err != nil {
			return nil, fmt.Errorf("scan chat: %w", err)
		}
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

// fetchCrossConversationSharedMessages returns the messages present in more
// than one resolved conversation across all chats, including hidden chats. Two
// copies in a phone chat and its mapped @lid alias chat share one resolved
// conversation and are folded before writing rather than treated as cross-chat
// duplicates.
func fetchCrossConversationSharedMessages(ctx context.Context, db *sql.DB, chatToConv map[int64]string) (map[messageKey]struct{}, error) {
	skipped := strings.Trim(fmt.Sprint(skippedTypes), "[]")
	rows, err := db.QueryContext(ctx, `
		SELECT key_id, COALESCE(from_me, 0) = 1, COALESCE(timestamp, 0) / 1000, GROUP_CONCAT(DISTINCT chat_row_id)
		FROM message
		WHERE COALESCE(key_id, '') <> ''
		  AND COALESCE(message_type, 0) NOT IN (`+strings.ReplaceAll(skipped, " ", ", ")+`)
		GROUP BY 1, 2, 3
		HAVING MIN(chat_row_id) <> MAX(chat_row_id)`)
	if err != nil {
		return nil, fmt.Errorf("find shared messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	shared := make(map[messageKey]struct{})
	for rows.Next() {
		var key messageKey
		var chatIDsCSV string
		if err := rows.Scan(&key.id, &key.fromMe, &key.second, &chatIDsCSV); err != nil {
			return nil, fmt.Errorf("scan shared message: %w", err)
		}
		var firstConv string
		crossConv := false
		for part := range strings.SplitSeq(chatIDsCSV, ",") {
			chatID, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
			if err != nil {
				continue
			}
			convID, ok := chatToConv[chatID]
			if !ok {
				// Any chat row missing from chatToConv (for example, an
				// orphaned or unjoined hidden chat) still counts as its own
				// conversation for ownership.
				convID = fmt.Sprintf("chat:%d", chatID)
			}
			if firstConv == "" {
				firstConv = convID
			} else if convID != firstConv {
				crossConv = true
				break
			}
		}
		if crossConv {
			shared[key] = struct{}{}
		}
	}
	return shared, rows.Err()
}

func waMessageKey(m waMessage) messageKey {
	return messageKey{id: m.KeyID, fromMe: m.FromMe == 1, second: m.Timestamp / 1000}
}

// fetchAliasMessagesByKeys returns non-skipped messages from the given sibling
// visible chat_row_ids whose key_id is in keyIDs, keyed by (key_id, from_me,
// timestamp/1000).
func fetchAliasMessagesByKeys(ctx context.Context, db *sql.DB, chatRowIDs []int64, keyIDs []string) (map[messageKey][]waMessage, error) {
	result := make(map[messageKey][]waMessage)
	if len(chatRowIDs) == 0 || len(keyIDs) == 0 {
		return result, nil
	}

	uniqueKeys := make([]string, 0, len(keyIDs))
	seenKeys := make(map[string]struct{}, len(keyIDs))
	for _, k := range keyIDs {
		if k == "" {
			continue
		}
		if _, ok := seenKeys[k]; !ok {
			seenKeys[k] = struct{}{}
			uniqueKeys = append(uniqueKeys, k)
		}
	}
	if len(uniqueKeys) == 0 {
		return result, nil
	}

	chatPlaceholders := strings.Repeat("?,", len(chatRowIDs))
	chatPlaceholders = chatPlaceholders[:len(chatPlaceholders)-1]

	const chunkSize = 400
	for i := 0; i < len(uniqueKeys); i += chunkSize {
		end := min(i+chunkSize, len(uniqueKeys))
		chunk := uniqueKeys[i:end]

		keyPlaceholders := make([]string, len(chunk))
		args := make([]any, 0, len(chatRowIDs)+len(chunk))
		for _, id := range chatRowIDs {
			args = append(args, id)
		}
		for j, k := range chunk {
			keyPlaceholders[j] = "?"
			args = append(args, k)
		}

		query := fmt.Sprintf(`
			SELECT
				m._id,
				m.chat_row_id,
				COALESCE(m.from_me, 0),
				COALESCE(m.key_id, ''),
				m.sender_jid_row_id,
				sj.raw_string,
				sj.user,
				sj.server,
				COALESCE(m.timestamp, 0),
				COALESCE(m.message_type, 0),
				m.text_data,
				COALESCE(m.status, 0),
				COALESCE(m.starred, 0)
			FROM message m
			LEFT JOIN jid sj ON m.sender_jid_row_id = sj._id
			WHERE m.chat_row_id IN (%s)
			  AND m.key_id IN (%s)
			ORDER BY m._id ASC
		`, chatPlaceholders, strings.Join(keyPlaceholders, ","))

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("fetch alias messages: %w", err)
		}
		if err := scanAliasMessageChunk(rows, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func scanAliasMessageChunk(rows *sql.Rows, result map[messageKey][]waMessage) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var m waMessage
		if err := rows.Scan(
			&m.RowID, &m.ChatRowID, &m.FromMe, &m.KeyID,
			&m.SenderJIDRowID, &m.SenderRawString, &m.SenderUser, &m.SenderServer,
			&m.Timestamp, &m.MessageType, &m.TextData,
			&m.Status, &m.Starred,
		); err != nil {
			return fmt.Errorf("scan alias message: %w", err)
		}
		if isSkippedType(m.MessageType) || m.KeyID == "" {
			continue
		}
		key := waMessageKey(m)
		result[key] = append(result[key], m)
	}
	return rows.Err()
}

// chatMessagesNewestFirst lists the messages of an Android chat that the import
// can archive and that are in no other chat, without the import's limit.
func chatMessagesNewestFirst(
	ctx context.Context, db *sql.DB, chatRowID, conversationID int64, shared map[messageKey]struct{},
) iter.Seq2[*store.Message, error] {
	return func(yield func(*store.Message, error) bool) {
		rows, err := db.QueryContext(ctx, `
			SELECT key_id, COALESCE(from_me, 0), COALESCE(timestamp, 0), COALESCE(message_type, 0) FROM message
			WHERE chat_row_id = ? AND COALESCE(key_id, '') <> ''
			ORDER BY _id DESC`, chatRowID)
		if err != nil {
			yield(nil, fmt.Errorf("find messages of chat: %w", err))
			return
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var row waMessage
			if err := rows.Scan(&row.KeyID, &row.FromMe, &row.Timestamp, &row.MessageType); err != nil {
				yield(nil, fmt.Errorf("scan message of chat: %w", err))
				return
			}
			if isSkippedType(row.MessageType) {
				continue
			}
			message := mapMessage(row, sql.NullString{}, conversationID, 0, sql.NullInt64{})
			if _, ok := shared[keyOf(&message)]; ok {
				continue
			}
			if !yieldArchiveIDs(message, yield) {
				return
			}
		}
		if err := rows.Err(); err != nil {
			yield(nil, fmt.Errorf("read messages of chat: %w", err))
		}
	}
}

// fetchMessages returns messages for a chat, batched after a given _id.
// Messages are ordered by _id ascending for deterministic resumability.
// Joins with jid to resolve sender information.
func fetchMessages(ctx context.Context, db *sql.DB, chatRowID int64, afterID int64, limit int) ([]waMessage, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT
			m._id,
			m.chat_row_id,
			COALESCE(m.from_me, 0),
			COALESCE(m.key_id, ''),
			m.sender_jid_row_id,
			sj.raw_string,
			sj.user,
			sj.server,
			COALESCE(m.timestamp, 0),
			COALESCE(m.message_type, 0),
			m.text_data,
			COALESCE(m.status, 0),
			COALESCE(m.starred, 0)
		FROM message m
		LEFT JOIN jid sj ON m.sender_jid_row_id = sj._id
		WHERE m.chat_row_id = ?
		  AND m._id > ?
		ORDER BY m._id ASC
		LIMIT ?
	`, chatRowID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("fetch messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var messages []waMessage
	for rows.Next() {
		var m waMessage
		if err := rows.Scan(
			&m.RowID, &m.ChatRowID, &m.FromMe, &m.KeyID,
			&m.SenderJIDRowID, &m.SenderRawString, &m.SenderUser, &m.SenderServer,
			&m.Timestamp, &m.MessageType, &m.TextData,
			&m.Status, &m.Starred,
		); err != nil {
			return nil, fmt.Errorf("scan message: %w", err)
		}
		messages = append(messages, m)
	}
	return messages, rows.Err()
}

// fetchMedia returns media metadata for a batch of message row IDs.
// Returns a map of message_row_id → waMedia.
// Handles old WhatsApp schemas that lack the media_caption column.
func fetchMedia(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64]waMedia, error) {
	if len(messageRowIDs) == 0 {
		return make(map[int64]waMedia), nil
	}

	hasCaption := hasColumn(ctx, db, "message_media", "media_caption")

	result := make(map[int64]waMedia)

	// Process in chunks to stay within SQLite's parameter limit.
	const chunkSize = 500
	for i := 0; i < len(messageRowIDs); i += chunkSize {
		end := min(i+chunkSize, len(messageRowIDs))
		chunk := messageRowIDs[i:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for j, id := range chunk {
			placeholders[j] = "?"
			args[j] = id
		}

		captionExpr := "NULL"
		if hasCaption {
			captionExpr = "mm.media_caption"
		}

		query := fmt.Sprintf(`
			SELECT
				mm.message_row_id,
				mm.mime_type,
				%s,
				mm.file_size,
				mm.file_path,
				mm.width,
				mm.height,
				mm.media_duration
			FROM message_media mm
			WHERE mm.message_row_id IN (%s)
		`, captionExpr, strings.Join(placeholders, ","))

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("fetch media: %w", err)
		}
		if err := scanMediaChunk(rows, result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// scanMediaChunk scans one media query's rows into result and closes the rows.
// Taking ownership of a single *sql.Rows here keeps the deferred Close scoped
// to one query so it cannot leak across the caller's chunk loop.
func scanMediaChunk(rows *sql.Rows, result map[int64]waMedia) error {
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var m waMedia
		if err := rows.Scan(
			&m.MessageRowID, &m.MimeType, &m.MediaCaption,
			&m.FileSize, &m.FilePath, &m.Width, &m.Height,
			&m.MediaDuration,
		); err != nil {
			return fmt.Errorf("scan media: %w", err)
		}
		result[m.MessageRowID] = m
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate media: %w", err)
	}
	return nil
}

// fetchReactions returns reactions for a batch of message row IDs.
// Returns a map of message_row_id → []waReaction.
func fetchReactions(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64][]waReaction, error) {
	if len(messageRowIDs) == 0 {
		return make(map[int64][]waReaction), nil
	}

	result := make(map[int64][]waReaction)

	const chunkSize = 500
	for i := 0; i < len(messageRowIDs); i += chunkSize {
		end := min(i+chunkSize, len(messageRowIDs))
		chunk := messageRowIDs[i:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for j, id := range chunk {
			placeholders[j] = "?"
			args[j] = id
		}

		// WhatsApp stores reactions in message_add_on (metadata) joined with
		// message_add_on_reaction (the actual emoji). The link to the original
		// message is via parent_message_row_id.
		query := fmt.Sprintf(`
			SELECT
				ao.parent_message_row_id,
				COALESCE(ao.from_me, -1),
				ao.sender_jid_row_id,
				sj.raw_string,
				sj.user,
				sj.server,
				ar.reaction,
				COALESCE(ar.sender_timestamp, 0)
			FROM message_add_on ao
			JOIN message_add_on_reaction ar ON ar.message_add_on_row_id = ao._id
			LEFT JOIN jid sj ON ao.sender_jid_row_id = sj._id
			WHERE ao.parent_message_row_id IN (%s)
			  AND ar.reaction IS NOT NULL
			  AND ar.reaction != ''
		`, strings.Join(placeholders, ","))

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			// Table might not exist in older DB versions
			if isTableNotFound(err) {
				return result, nil
			}
			return nil, fmt.Errorf("fetch reactions: %w", err)
		}

		if err := scanReactionChunk(rows, result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// scanReactionChunk scans one reaction query's rows into result and closes the
// rows. Owning a single *sql.Rows here scopes the deferred Close to one query
// so it cannot leak across the caller's chunk loop.
func scanReactionChunk(rows *sql.Rows, result map[int64][]waReaction) error {
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var r waReaction
		if err := rows.Scan(
			&r.MessageRowID, &r.FromMe, &r.SenderJIDRowID,
			&r.SenderRawString, &r.SenderUser, &r.SenderServer,
			&r.ReactionValue, &r.Timestamp,
		); err != nil {
			return fmt.Errorf("scan reaction: %w", err)
		}
		result[r.MessageRowID] = append(result[r.MessageRowID], r)
	}
	return rows.Err()
}

// fetchGroupParticipants returns all participants of a group chat.
// The group_participants table is optional in newer WhatsApp Android schemas.
// When absent, it returns an empty result without an error.
// In the WhatsApp schema, group_participants.gjid and .jid are TEXT fields
// containing raw JID strings (e.g., "447700900000@s.whatsapp.net"),
// not integer row IDs.
func fetchGroupParticipants(ctx context.Context, db *sql.DB, groupJIDRawString string) ([]waGroupMember, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT
			gp.gjid,
			gp.jid,
			j._id,
			COALESCE(j.user, ''),
			COALESCE(j.server, ''),
			COALESCE(gp.admin, 0)
		FROM group_participants gp
		LEFT JOIN jid j ON gp.jid = j.raw_string
		WHERE gp.gjid = ?
	`, groupJIDRawString)
	if err != nil {
		if isTableNotFound(err) && strings.HasSuffix(err.Error(), "no such table: group_participants") {
			return nil, nil
		}
		return nil, fmt.Errorf("fetch group participants: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var members []waGroupMember
	for rows.Next() {
		var m waGroupMember
		if err := rows.Scan(
			&m.GroupJID, &m.MemberJID, &m.MemberJIDRowID,
			&m.MemberUser, &m.MemberServer, &m.Admin,
		); err != nil {
			return nil, fmt.Errorf("scan group participant: %w", err)
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// fetchQuotedMessages returns quoted message references for a batch of message row IDs.
// Returns a map of message_row_id → waQuoted (the message that contains the quote).
func fetchQuotedMessages(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64]waQuoted, error) {
	if len(messageRowIDs) == 0 {
		return make(map[int64]waQuoted), nil
	}

	result := make(map[int64]waQuoted)

	const chunkSize = 500
	for i := 0; i < len(messageRowIDs); i += chunkSize {
		end := min(i+chunkSize, len(messageRowIDs))
		chunk := messageRowIDs[i:end]

		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for j, id := range chunk {
			placeholders[j] = "?"
			args[j] = id
		}

		query := fmt.Sprintf(`
			SELECT
				mq.message_row_id,
				mq.key_id
			FROM message_quoted mq
			WHERE mq.message_row_id IN (%s)
			  AND mq.key_id IS NOT NULL
			  AND mq.key_id != ''
		`, strings.Join(placeholders, ","))

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			if isTableNotFound(err) {
				return result, nil
			}
			return nil, fmt.Errorf("fetch quoted messages: %w", err)
		}

		if err := scanQuotedChunk(rows, result); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// scanQuotedChunk scans one quoted-message query's rows into result and closes
// the rows. Owning a single *sql.Rows here scopes the deferred Close to one
// query so it cannot leak across the caller's chunk loop.
func scanQuotedChunk(rows *sql.Rows, result map[int64]waQuoted) error {
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var q waQuoted
		if err := rows.Scan(&q.MessageRowID, &q.QuotedKeyID); err != nil {
			return fmt.Errorf("scan quoted message: %w", err)
		}
		result[q.MessageRowID] = q
	}
	return rows.Err()
}

// fetchLidMap reads the WhatsApp jid_map table to build a mapping from
// lid JID row IDs to their corresponding phone JIDs. The jid_map table
// links two jid rows: one with server="lid" and one with the real phone
// (server="s.whatsapp.net"). Returns an empty map gracefully if the
// jid_map table doesn't exist (older WhatsApp DB versions).
func fetchLidMap(ctx context.Context, db *sql.DB) (map[int64]waLidMapping, error) {
	result := make(map[int64]waLidMapping)

	rows, err := db.QueryContext(ctx, `
		SELECT
			jm.lid_row_id,
			COALESCE(lid_jid.raw_string, ''),
			COALESCE(phone_jid.user, ''),
			COALESCE(phone_jid.server, ''),
			COALESCE(phone_jid.raw_string, '')
		FROM jid_map jm
		JOIN jid phone_jid ON jm.jid_row_id = phone_jid._id
		LEFT JOIN jid lid_jid ON jm.lid_row_id = lid_jid._id
	`)
	if err != nil {
		if isTableNotFound(err) {
			return result, nil
		}
		return nil, fmt.Errorf("fetch lid map: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var m waLidMapping
		if err := rows.Scan(&m.LidRowID, &m.LidRawString, &m.PhoneUser, &m.PhoneServer, &m.PhoneRawString); err != nil {
			return nil, fmt.Errorf("scan lid mapping: %w", err)
		}
		result[m.LidRowID] = m
	}
	return result, rows.Err()
}

// isTableNotFound returns true if the error indicates a missing table.
func isTableNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}
