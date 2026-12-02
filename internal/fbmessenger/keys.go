package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

func messageClass(format string, sent time.Time, sender, body string, attachments []string) string {
	if format != "html" {
		return fmt.Sprint(sent.UnixMilli())
	}
	return fmt.Sprintf("%d %q %q %q", sent.Truncate(time.Minute).Unix(), sender, stripReactionSuffix(body), attachments)
}

// messageKeys preserves positional keys for the same export in older archives.
func messageKeys(ctx context.Context, st *store.Store, sourceID int64, threadKey, prefix string, thread *Thread) ([]string, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT m.id, m.source_message_id, m.sent_at,
  COALESCE((SELECT mr.display_name FROM message_recipients mr WHERE mr.message_id = m.id AND mr.recipient_type = 'from' LIMIT 1), ''),
  COALESCE(a.source_attachment_id, '')
  FROM conversations c JOIN messages m ON m.conversation_id = c.id LEFT JOIN attachments a ON a.message_id = m.id
  WHERE m.source_id = ? AND c.source_conversation_id = ? ORDER BY m.id, a.id`), sourceID, threadKey)
	if err != nil {
		return nil, fmt.Errorf("query stored messages: %w", err)
	}
	type oldMessage struct {
		id          int64
		key, sender string
		sent        time.Time
		number      int
		attachments []string
	}
	var old []oldMessage
	keyPrefix := threadKey + "__" + prefix
	for rows.Next() {
		var id int64
		var key, sender, attachment string
		var sent sql.NullTime
		if err := rows.Scan(&id, &key, &sent, &sender, &attachment); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan stored message: %w", err)
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}
		suffix := strings.TrimPrefix(key, keyPrefix)
		n, err := strconv.Atoi(suffix)
		if err != nil || n < 0 || strconv.Itoa(n) != suffix {
			continue
		}
		if len(old) == 0 || old[len(old)-1].id != id {
			old = append(old, oldMessage{id: id, key: key, sender: sender, sent: sent.Time, number: n})
		}
		if attachment != "" {
			old[len(old)-1].attachments = append(old[len(old)-1].attachments, attachment)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("read stored messages: %w", err)
	}
	slices.SortFunc(old, func(a, b oldMessage) int { return a.number - b.number })
	classes := make(map[string][]string)
	for _, m := range old {
		body := ""
		if thread.Format == "html" {
			body, err = st.GetMessageBodyText(ctx, m.id)
			if err != nil {
				return nil, fmt.Errorf("read stored message body: %w", err)
			}
		}
		class := messageClass(thread.Format, m.sent, m.sender, body, m.attachments)
		classes[class] = append(classes[class], m.key)
	}
	counts := make(map[string]int)
	keys := make([]string, len(thread.Messages))
	for i, m := range thread.Messages {
		var attachments []string
		for _, a := range m.Attachments {
			attachments = append(attachments, a.URI)
		}
		class := messageClass(thread.Format, m.SentAt, m.SenderName, m.Body, attachments)
		n := counts[class]
		counts[class]++
		if n < len(classes[class]) {
			keys[i] = classes[class][n]
		} else {
			keys[i] = fmt.Sprintf("%s__%sv1-%x-%d", threadKey, prefix, sha256.Sum256([]byte(class)), n)
		}
	}
	return keys, nil
}
