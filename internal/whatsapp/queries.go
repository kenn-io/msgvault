package whatsapp

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"iter"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vcard"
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
	hasGroupType := hasColumn(ctx, db, "chat", "group_type")

	groupTypeExpr := "0"
	if hasGroupType {
		groupTypeExpr = "COALESCE(c.group_type, 0)"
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
		WHERE COALESCE(c.hidden, 0) = 0
		ORDER BY c.sort_timestamp DESC
	`, groupTypeExpr))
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

// fetchCrossConversationSharedMessages returns the messages that the import
// can archive from more than one resolved conversation. Two copies in a phone
// chat and its mapped @lid alias chat share one resolved conversation and are
// folded before writing rather than treated as cross-conversation duplicates.
func fetchCrossConversationSharedMessages(ctx context.Context, db *sql.DB, chatToConv map[int64]string) (map[messageKey]struct{}, error) {
	skipped := strings.Trim(fmt.Sprint(skippedTypes), "[]")
	rows, err := db.QueryContext(ctx, `
		SELECT key_id, COALESCE(from_me, 0) = 1, timestamp / 1000, GROUP_CONCAT(DISTINCT chat_row_id)
		FROM message
		WHERE COALESCE(key_id, '') <> '' AND timestamp > 0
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
				continue // hidden or unimported chat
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
// chat_row_ids whose key_id is in keyIDs, keyed by (key_id, from_me, timestamp/1000).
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

	chatPlaceholders, chatArgs := sqlInPlaceholders(chatRowIDs)
	const chunkSize = 400
	for i := 0; i < len(uniqueKeys); i += chunkSize {
		chunk := uniqueKeys[i:min(i+chunkSize, len(uniqueKeys))]
		keyPlaceholders := make([]string, len(chunk))
		args := make([]any, 0, len(chatArgs)+len(chunk))
		args = append(args, chatArgs...)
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
	hasTranscription := hasColumn(ctx, db, "message_media", "raw_transcription_text")
	hasMediaName := hasColumn(ctx, db, "message_media", "media_name")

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
		transcriptionExpr := "NULL"
		if hasTranscription {
			transcriptionExpr = "mm.raw_transcription_text"
		}
		mediaNameExpr := "NULL"
		if hasMediaName {
			mediaNameExpr = "mm.media_name"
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
				mm.media_duration,
				%s,
				%s
			FROM message_media mm
			WHERE mm.message_row_id IN (%s)
		`, captionExpr, transcriptionExpr, mediaNameExpr, strings.Join(placeholders, ","))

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
			&m.MediaDuration, &m.RawTranscriptionText, &m.MediaName,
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

// fetchTemplates returns business template text, footer, and button labels from
// message_template and message_template_button for a batch of message row IDs.
func fetchTemplates(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64][3]string, error) {
	result := make(map[int64][3]string)
	if len(messageRowIDs) == 0 {
		return result, nil
	}

	hasTemplateTable := hasColumn(ctx, db, "message_template", "message_row_id")
	hasContent := hasTemplateTable && hasColumn(ctx, db, "message_template", "content_text_data")
	hasFooter := hasTemplateTable && hasColumn(ctx, db, "message_template", "footer_text_data")
	hasButtons := hasColumn(ctx, db, "message_template_button", "message_row_id") &&
		hasColumn(ctx, db, "message_template_button", "text_data")
	if (!hasContent && !hasFooter) && !hasButtons {
		return result, nil
	}

	const chunkSize = 500
	if hasContent || hasFooter {
		contentExpr := "NULL"
		if hasContent {
			contentExpr = "content_text_data"
		}
		footerExpr := "NULL"
		if hasFooter {
			footerExpr = "footer_text_data"
		}
		for i := 0; i < len(messageRowIDs); i += chunkSize {
			chunk := messageRowIDs[i:min(i+chunkSize, len(messageRowIDs))]
			placeholders, args := sqlInPlaceholders(chunk)
			query := fmt.Sprintf(`
				SELECT message_row_id, %s, %s
				FROM message_template
				WHERE message_row_id IN (%s)
			`, contentExpr, footerExpr, placeholders)
			rows, err := db.QueryContext(ctx, query, args...)
			if err != nil {
				if isTableNotFound(err) {
					break
				}
				return nil, fmt.Errorf("fetch templates: %w", err)
			}
			if err := scanTemplateChunk(rows, result); err != nil {
				return nil, err
			}
		}
	}

	if hasButtons {
		orderCol := "rowid"
		if hasColumn(ctx, db, "message_template_button", "_id") {
			orderCol = "_id"
		}
		addButton := func(rowID int64, s string) {
			s = strings.TrimSpace(s)
			if s == "" {
				return
			}
			cur := result[rowID]
			if cur[2] == "" {
				cur[2] = s
			} else if !slices.Contains(strings.Split(cur[2], "\n"), s) {
				cur[2] += "\n" + s
			}
			result[rowID] = cur
		}
		for i := 0; i < len(messageRowIDs); i += chunkSize {
			chunk := messageRowIDs[i:min(i+chunkSize, len(messageRowIDs))]
			placeholders, args := sqlInPlaceholders(chunk)
			query := fmt.Sprintf(`
				SELECT message_row_id, text_data
				FROM message_template_button
				WHERE message_row_id IN (%s)
				ORDER BY %s ASC
			`, placeholders, orderCol)
			rows, err := db.QueryContext(ctx, query, args...)
			if err != nil {
				if isTableNotFound(err) {
					break
				}
				return nil, fmt.Errorf("fetch template buttons: %w", err)
			}
			if err := scanSingleTextChunk(rows, "template button", addButton); err != nil {
				return nil, err
			}
		}
	}

	return result, nil
}

func scanTemplateChunk(rows *sql.Rows, result map[int64][3]string) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rowID int64
		var content, footer sql.NullString
		if err := rows.Scan(&rowID, &content, &footer); err != nil {
			return fmt.Errorf("scan template: %w", err)
		}
		cur := result[rowID]
		if content.Valid {
			if s := strings.TrimSpace(content.String); s != "" && cur[0] == "" {
				cur[0] = s
			}
		}
		if footer.Valid {
			if s := strings.TrimSpace(footer.String); s != "" && cur[1] == "" {
				cur[1] = s
			}
		}
		if cur[0] != "" || cur[1] != "" {
			result[rowID] = cur
		}
	}
	return rows.Err()
}

// fetchUIElements returns parsed human-readable text from message_ui_elements
// for a batch of message row IDs.
func fetchUIElements(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64]string, error) {
	result := make(map[int64]string)
	if len(messageRowIDs) == 0 ||
		!hasColumn(ctx, db, "message_ui_elements", "message_row_id") ||
		!hasColumn(ctx, db, "message_ui_elements", "element_content") {
		return result, nil
	}

	orderCol := "rowid"
	if hasColumn(ctx, db, "message_ui_elements", "_id") {
		orderCol = "_id"
	}

	partsByMsg := make(map[int64][]string)
	addPart := func(rowID int64, raw string) {
		parsed := parseUIElementContent(raw)
		if parsed == "" || slices.Contains(partsByMsg[rowID], parsed) {
			return
		}
		partsByMsg[rowID] = append(partsByMsg[rowID], parsed)
	}

	const chunkSize = 500
	for i := 0; i < len(messageRowIDs); i += chunkSize {
		chunk := messageRowIDs[i:min(i+chunkSize, len(messageRowIDs))]
		placeholders, args := sqlInPlaceholders(chunk)
		query := fmt.Sprintf(`
			SELECT message_row_id, element_content
			FROM message_ui_elements
			WHERE message_row_id IN (%s)
			ORDER BY %s ASC
		`, placeholders, orderCol)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			if isTableNotFound(err) {
				return result, nil
			}
			return nil, fmt.Errorf("fetch ui elements: %w", err)
		}
		if err := scanSingleTextChunk(rows, "ui element", addPart); err != nil {
			return nil, err
		}
	}

	for rowID, parts := range partsByMsg {
		result[rowID] = strings.Join(parts, "\n")
	}
	return result, nil
}

// parseUIElementContent extracts display text from message_ui_elements.element_content.
// Structured JSON payloads yield their title, subtitle, description, body,
// footer, button labels, and section items; raw JSON is never returned verbatim.
func parseUIElementContent(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []jsontext.Value
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			// Plain text starting with '[' (e.g., "[Order] ready").
			return trimmed
		}
		var parts []string
		for _, item := range items {
			if text := parseUIElementContent(string(item)); text != "" && !slices.Contains(parts, text) {
				parts = append(parts, text)
			}
		}
		return strings.Join(parts, "\n")
	}
	if !strings.HasPrefix(trimmed, "{") {
		if strings.HasPrefix(trimmed, `"`) {
			var s string
			if err := json.Unmarshal([]byte(trimmed), &s); err == nil {
				return strings.TrimSpace(s)
			}
		}
		return trimmed
	}

	var payload struct {
		Title       string           `json:"title"`
		SubTitle    string           `json:"sub_title"`
		Description string           `json:"description"`
		Footer      string           `json:"footer"`
		ButtonText  string           `json:"button_text"`
		Buttons     []jsontext.Value `json:"buttons"`
		Sections    []struct {
			Title string `json:"title"`
			Rows  []struct {
				Title       string `json:"title"`
				Description string `json:"description"`
			} `json:"rows"`
		} `json:"sections"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}

	var parts []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || slices.Contains(parts, s) {
			return
		}
		parts = append(parts, s)
	}
	add(payload.Title)
	add(payload.SubTitle)
	add(payload.Description)
	add(payload.Footer)
	add(payload.ButtonText)
	for _, rawBtn := range payload.Buttons {
		var label string
		if err := json.Unmarshal(rawBtn, &label); err == nil {
			add(label)
			continue
		}
		var btn struct {
			DisplayText string `json:"display_text"`
			Text        string `json:"text"`
			Title       string `json:"title"`
			Name        string `json:"name"`
		}
		if err := json.Unmarshal(rawBtn, &btn); err != nil {
			continue
		}
		add(btn.DisplayText)
		add(btn.Text)
		add(btn.Title)
		if btn.DisplayText == "" && btn.Text == "" && btn.Title == "" {
			add(btn.Name)
		}
	}
	for _, sec := range payload.Sections {
		add(sec.Title)
		for _, r := range sec.Rows {
			add(r.Title)
			add(r.Description)
		}
	}
	return strings.Join(parts, "\n")
}

// fetchVCards returns formatted contact card text from message_vcard for a
// batch of message row IDs.
func fetchVCards(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64]string, error) {
	result := make(map[int64]string)
	if len(messageRowIDs) == 0 ||
		!hasColumn(ctx, db, "message_vcard", "message_row_id") ||
		!hasColumn(ctx, db, "message_vcard", "vcard") {
		return result, nil
	}

	orderCol := "rowid"
	if hasColumn(ctx, db, "message_vcard", "_id") {
		orderCol = "_id"
	}

	partsByMsg := make(map[int64][]string)
	addPart := func(rowID int64, raw string) {
		formatted := formatVCardContacts(raw)
		if formatted == "" || slices.Contains(partsByMsg[rowID], formatted) {
			return
		}
		partsByMsg[rowID] = append(partsByMsg[rowID], formatted)
	}

	const chunkSize = 500
	for i := 0; i < len(messageRowIDs); i += chunkSize {
		chunk := messageRowIDs[i:min(i+chunkSize, len(messageRowIDs))]
		placeholders, args := sqlInPlaceholders(chunk)
		query := fmt.Sprintf(`
			SELECT message_row_id, vcard
			FROM message_vcard
			WHERE message_row_id IN (%s)
			ORDER BY %s ASC
		`, placeholders, orderCol)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			if isTableNotFound(err) {
				return result, nil
			}
			return nil, fmt.Errorf("fetch vcards: %w", err)
		}
		if err := scanSingleTextChunk(rows, "vcard", addPart); err != nil {
			return nil, err
		}
	}

	for rowID, parts := range partsByMsg {
		result[rowID] = strings.Join(parts, "\n\n")
	}
	return result, nil
}

// formatVCardContacts parses one or more vCard blocks using the repository's
// vCard decoder (handling quoted-printable soft line breaks, charsets, and
// folding) into readable lines containing name, phones, and emails.
func formatVCardContacts(raw string) string {
	contacts, err := vcard.ParseReaderWithOptions(strings.NewReader(raw), vcard.ParseFileOptions{
		NormalizePhone: strings.TrimSpace,
	})
	if err != nil {
		return ""
	}

	var formatted []string
	for _, c := range contacts {
		var lines []string
		if c.FullName != "" {
			lines = append(lines, "Contact: "+c.FullName)
		} else if len(c.Phones) > 0 || len(c.Emails) > 0 {
			lines = append(lines, "Contact")
		}
		for _, phone := range c.Phones {
			line := "Phone: " + phone
			if !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		}
		for _, email := range c.Emails {
			line := "Email: " + email
			if !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		}
		if len(lines) > 0 {
			formatted = append(formatted, strings.Join(lines, "\n"))
		}
	}
	return strings.Join(formatted, "\n\n")
}

// fetchLocations returns structured location parts from message_location for a
// batch of message row IDs.
func fetchLocations(ctx context.Context, db *sql.DB, messageRowIDs []int64) (map[int64][4]string, error) {
	result := make(map[int64][4]string)
	if len(messageRowIDs) == 0 || !hasColumn(ctx, db, "message_location", "message_row_id") {
		return result, nil
	}

	colOrNull := func(col string) string {
		if hasColumn(ctx, db, "message_location", col) {
			return col
		}
		return "NULL"
	}

	latExpr := colOrNull("latitude")
	lonExpr := colOrNull("longitude")
	nameExpr := colOrNull("place_name")
	addrExpr := colOrNull("place_address")
	urlExpr := colOrNull("url")
	finalLatExpr := colOrNull("live_location_final_latitude")
	finalLonExpr := colOrNull("live_location_final_longitude")

	const chunkSize = 500
	for i := 0; i < len(messageRowIDs); i += chunkSize {
		chunk := messageRowIDs[i:min(i+chunkSize, len(messageRowIDs))]
		placeholders, args := sqlInPlaceholders(chunk)
		query := fmt.Sprintf(`
			SELECT message_row_id, %s, %s, %s, %s, %s, %s, %s
			FROM message_location
			WHERE message_row_id IN (%s)
		`, latExpr, lonExpr, nameExpr, addrExpr, urlExpr, finalLatExpr, finalLonExpr, placeholders)
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			if isTableNotFound(err) {
				return result, nil
			}
			return nil, fmt.Errorf("fetch locations: %w", err)
		}
		if err := scanLocationChunk(rows, result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func scanLocationChunk(rows *sql.Rows, result map[int64][4]string) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rowID int64
		var lat, lon, finalLat, finalLon sql.NullFloat64
		var name, addr, url sql.NullString
		if err := rows.Scan(&rowID, &lat, &lon, &name, &addr, &url, &finalLat, &finalLon); err != nil {
			return fmt.Errorf("scan location: %w", err)
		}
		useLat, useLon := lat, lon
		if (!useLat.Valid || !useLon.Valid || (useLat.Float64 == 0 && useLon.Float64 == 0)) &&
			finalLat.Valid && finalLon.Valid && (finalLat.Float64 != 0 || finalLon.Float64 != 0) {
			useLat, useLon = finalLat, finalLon
		}
		parts := [4]string{
			strings.TrimSpace(name.String),
			strings.TrimSpace(addr.String),
			strings.TrimSpace(url.String),
		}
		if useLat.Valid && useLon.Valid && (useLat.Float64 != 0 || useLon.Float64 != 0) {
			parts[3] = fmt.Sprintf("%.6f, %.6f", useLat.Float64, useLon.Float64)
		}
		if parts != ([4]string{}) {
			result[rowID] = parts
		}
	}
	return rows.Err()
}

func sqlInPlaceholders(ids []int64) (string, []any) {
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return strings.Join(placeholders, ","), args
}

func scanSingleTextChunk(rows *sql.Rows, kind string, addPart func(int64, string)) error {
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rowID int64
		var text sql.NullString
		if err := rows.Scan(&rowID, &text); err != nil {
			return fmt.Errorf("scan %s: %w", kind, err)
		}
		if text.Valid {
			addPart(rowID, text.String)
		}
	}
	return rows.Err()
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
