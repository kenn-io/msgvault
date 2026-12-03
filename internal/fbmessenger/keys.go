package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

func messageStamp(sentAt time.Time) int64 {
	if sentAt.IsZero() {
		return 0
	}
	return sentAt.UnixMilli()
}

func contentKey(stamp int64, sender, body string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", stamp, sender, body)))
	return hex.EncodeToString(sum[:16])
}

func messageContentKey(stamp int64, sender, body string, paths []string) string {
	return contentKey(stamp, sender, body+"\x00"+strings.Join(paths, "\x00"))
}

func assignMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64, prefix string, messages []Message) ([]string, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT source_message_id, sent_at FROM messages WHERE source_id = ? AND conversation_id = ?`), sourceID, convID)
	if err != nil {
		return nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	legacy := make(map[string]int64)
	for rows.Next() {
		var key string
		var sent sql.NullTime
		if err := rows.Scan(&key, &sent); err != nil {
			return nil, fmt.Errorf("scan message key: %w", err)
		}
		suffix, ok := strings.CutPrefix(key, prefix)
		if !ok || suffix == "" || strings.Trim(suffix, "0123456789") != "" {
			continue
		}
		legacy[key] = messageStamp(sent.Time)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read message keys: %w", err)
	}
	keys := make([]string, len(messages))
	counts := make(map[string]int)
	for i, m := range messages {
		var paths []string
		for _, a := range m.Attachments {
			paths = append(paths, a.URI)
		}
		slices.Sort(paths)
		stamp := messageStamp(m.SentAt)
		hash := messageContentKey(stamp, m.SenderName, m.IdentityBody, paths)
		keys[i] = fmt.Sprintf("%sv1:%s-%d", prefix, hash, counts[hash])
		counts[hash]++
		positional := fmt.Sprintf("%s%d", prefix, m.Index)
		if oldStamp, ok := legacy[positional]; ok && oldStamp == stamp {
			keys[i] = positional
		}
	}
	return keys, nil
}
