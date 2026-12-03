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
	if format == "html" {
		sentAt = sentAt.Truncate(time.Minute)
	}
	return sentAt.UnixMilli()
}

func contentKey(stamp int64, sender, body string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", stamp, sender, body)))
	return hex.EncodeToString(sum[:16])
}

type archivedMessage struct {
	id     int64
	key    string
	index  uint64
	stamp  int64
	sender string
	body   string
	legacy bool
	paths  []string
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
		old[i].body = body.String
		if !old[i].legacy {
			continue
		}
		err = st.DB().QueryRowContext(ctx, st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from' LIMIT 1`), old[i].id).Scan(&sender)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read message sender: %w", err)
		}
		old[i].body, old[i].sender = body.String, sender.String
		attachments, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT source_attachment_id FROM attachments WHERE message_id = ? AND source_attachment_id IS NOT NULL ORDER BY source_attachment_id`), old[i].id)
		if err != nil {
			return nil, fmt.Errorf("read legacy attachments: %w", err)
		}
		for attachments.Next() {
			var path string
			if err := attachments.Scan(&path); err != nil {
				_ = attachments.Close()
				return nil, fmt.Errorf("scan legacy attachment: %w", err)
			}
			old[i].paths = append(old[i].paths, path)
		}
		if err := attachments.Err(); err != nil {
			_ = attachments.Close()
			return nil, fmt.Errorf("read legacy attachments: %w", err)
		}
		if err := attachments.Close(); err != nil {
			return nil, fmt.Errorf("close legacy attachments: %w", err)
		}
	}
	return old, nil
}

func contentKeySuffix(s string) bool {
	return len(s) > 33 && s[32] == '-' && strings.Trim(s[:32], "0123456789abcdef") == "" && strings.Trim(s[33:], "0123456789") == "" && s[33:] != ""
}
