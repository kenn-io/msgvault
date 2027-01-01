package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path"
	"path/filepath"
	"strconv"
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

func messageKeyBase(prefix, format string, m Message, identityBody string) string {
	var identity strings.Builder
	identity.WriteString(identityBody)
	for _, att := range m.Attachments {
		if att.Unkeyed {
			continue
		}
		uri := att.URI
		if uri == "" {
			uri = att.Filename
		}
		identity.WriteByte(0)
		identity.WriteString(path.Clean(filepath.ToSlash(uri)))
	}
	digest := sha256.Sum256([]byte(identity.String()))
	family := ""
	if format == "html" {
		family = "html_"
	}
	return fmt.Sprintf("%s%sc%d-%x-", prefix, family, messageStamp(m.SentAt), digest[:6])
}

// assignMessageKeys keeps positional keys from an unchanged older export and
// assigns content keys to new messages. A shortened group of identical keys
// cannot identify its surviving row, so its existing details are left alone.
func assignMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, format string, messages []Message) ([]string, []bool, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT source_message_id, sent_at FROM messages WHERE source_id = ? AND conversation_id = ?`), sourceID, convID)
	if err != nil {
		return nil, nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	stored := make(map[string]sql.NullTime)
	for rows.Next() {
		var key string
		var sent sql.NullTime
		if err := rows.Scan(&key, &sent); err != nil {
			return nil, nil, fmt.Errorf("scan message key: %w", err)
		}
		stored[key] = sent
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read message keys: %w", err)
	}
	keys := make([]string, len(messages))
	bases := make([]string, len(messages))
	counts := make(map[string]int)
	legacyKeyCounts := make(map[string]int)
	activeCounts := make(map[string]int)
	for i, m := range messages {
		base := messageKeyBase(prefix, format, m, m.IdentityBody)
		key := base + strconv.Itoa(counts[base])
		counts[base]++
		if _, existsNew := stored[key]; !existsNew && m.LegacyIdentityBody != "" {
			legacyBase := messageKeyBase(prefix, format, m, m.LegacyIdentityBody)
			legacyKey := legacyBase + strconv.Itoa(legacyKeyCounts[legacyBase])
			legacyKeyCounts[legacyBase]++
			if _, ok := stored[legacyKey]; ok {
				base = legacyBase
				key = legacyKey
			}
		}
		bases[i] = base
		keys[i] = key
		activeCounts[base]++
		legacy := prefix + strconv.Itoa(m.Index)
		if sent, ok := stored[legacy]; ok && ((!sent.Valid && m.SentAt.IsZero()) || (sent.Valid && sent.Time.Equal(m.SentAt))) {
			keys[i] = legacy
		}
	}
	storedCounts := make(map[string]int)
	legacyCounts := make(map[int64]int)
	incomingCounts := make(map[int64]int)
	for _, m := range messages {
		incomingCounts[messageStamp(m.SentAt)]++
	}
	for key := range stored {
		base, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		if _, err := strconv.Atoi(base); err == nil {
			legacyCounts[messageStamp(stored[key].Time)]++
			continue
		}
		ordinal := ""
		ok = false
		if i := strings.LastIndexByte(base, '-'); i >= 0 {
			base, ordinal, ok = prefix+base[:i+1], base[i+1:], true
		}
		if ok && activeCounts[base] > 0 {
			if _, err := strconv.Atoi(ordinal); err == nil {
				storedCounts[base]++
			}
		}
	}
	preserve := make([]bool, len(messages))
	for i, key := range keys {
		_, exists := stored[key]
		preserve[i] = exists && storedCounts[bases[i]] > activeCounts[bases[i]]
		// Positional keys cannot distinguish senderless rows at the same time.
		if exists && messages[i].SenderName == "" && key == prefix+strconv.Itoa(messages[i].Index) {
			stamp := messageStamp(messages[i].SentAt)
			preserve[i] = preserve[i] || legacyCounts[stamp] > incomingCounts[stamp]
		}
	}
	return keys, preserve, nil
}
