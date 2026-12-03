package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

func messageStamp(sentAt time.Time, format string) int64 {
	if sentAt.IsZero() {
		return 0
	}
	if format == formatHTML {
		sentAt = sentAt.Truncate(time.Minute)
	}
	return sentAt.UnixMilli()
}

func contentKey(stamp int64, sender, body string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", stamp, sender, body)))
	return hex.EncodeToString(sum[:16])
}

func identityBody(m Message) string {
	if len(m.Reactions) == 0 {
		return m.Body
	}
	return strings.TrimSuffix(m.Body, appendReactionSummary("", m.Reactions))
}

func identityText(format string, m Message) string {
	body := identityBody(m)
	if format == formatHTML && body == "[photo]" && len(m.Attachments) > 0 {
		names := make([]string, 0, len(m.Attachments))
		for _, attachment := range m.Attachments {
			names = append(names, attachment.Filename)
		}
		sort.Strings(names)
		return fmt.Sprintf("%s\x00%q", body, names)
	}
	return body
}

type archivedMessage struct {
	id     int64
	key    string
	index  uint64
	stamp  int64
	sender string
	body   string
	legacy bool
}

// archivedIdentityBody verifies a generated suffix against the stored content key.
func archivedIdentityBody(m archivedMessage, prefix string) string {
	index := strings.LastIndex(m.body, "\n\n[reacted: ")
	if index < 0 || !strings.HasSuffix(m.body, "]") {
		return m.body
	}
	body := m.body[:index]
	key := contentKey(m.stamp, m.sender, body)
	if strings.HasPrefix(strings.TrimPrefix(m.key, prefix), key+"-") {
		return body
	}
	return m.body
}

func archivedMessages(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, format string, needUnnamed bool) ([]archivedMessage, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT id, source_message_id, sent_at FROM messages WHERE source_id = ? AND conversation_id = ?`), sourceID, convID)
	if err != nil {
		return nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var old []archivedMessage
	for rows.Next() {
		var r archivedMessage
		var sent sql.NullTime
		if err := rows.Scan(&r.id, &r.key, &sent); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan message key: %w", err)
		}
		suffix, ok := strings.CutPrefix(r.key, prefix)
		if !ok || suffix == "" {
			continue
		}
		if strings.Trim(suffix, "0123456789") == "" {
			r.legacy = true
			r.index, err = strconv.ParseUint(suffix, 10, 64)
			if err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("parse positional message key: %w", err)
			}
		}
		if sent.Valid {
			r.stamp = messageStamp(sent.Time, format)
		}
		old = append(old, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("read message keys: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close message keys: %w", err)
	}
	sort.Slice(old, func(i, j int) bool { return old[i].index < old[j].index })
	for i := range old {
		if !old[i].legacy && (!needUnnamed || !contentKeySuffix(strings.TrimPrefix(old[i].key, prefix))) {
			continue
		}
		var body, sender sql.NullString
		err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), old[i].id).Scan(&body)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read message body: %w", err)
		}
		err = st.DB().QueryRowContext(ctx, st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from' LIMIT 1`), old[i].id).Scan(&sender)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read message sender: %w", err)
		}
		old[i].body, old[i].sender = body.String, sender.String
	}
	return old, nil
}

func contentKeySuffix(s string) bool {
	return len(s) > 33 && s[32] == '-' && strings.Trim(s[:32], "0123456789abcdef") == "" && strings.Trim(s[33:], "0123456789") == "" && s[33:] != ""
}
