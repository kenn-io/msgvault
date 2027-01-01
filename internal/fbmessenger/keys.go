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
	legacyCountsByBase := make(map[string]int)
	buildContentBase := func(m Message, body string) string {
		var identity strings.Builder
		identity.WriteString(body)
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
	for i, m := range messages {
		base := buildContentBase(m, m.IdentityBody)
		bases[i] = base
		keys[i] = base + strconv.Itoa(counts[base])
		counts[base]++
		if _, ok := stored[keys[i]]; !ok {
			for _, legacyBody := range m.LegacyIdentityBodies {
				lBase := buildContentBase(m, legacyBody)
				lKey := lBase + strconv.Itoa(legacyCountsByBase[lBase])
				if _, found := stored[lKey]; found {
					bases[i] = lBase
					keys[i] = lKey
					legacyCountsByBase[lBase]++
					counts[lBase]++
					break
				}
			}
		}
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
		if ok && counts[base] > 0 {
			if _, err := strconv.Atoi(ordinal); err == nil {
				storedCounts[base]++
			}
		}
	}
	preserve := make([]bool, len(messages))
	for i, key := range keys {
		_, exists := stored[key]
		preserve[i] = exists && storedCounts[bases[i]] > counts[bases[i]]
		// Positional keys cannot distinguish senderless rows at the same time.
		if exists && messages[i].SenderName == "" && key == prefix+strconv.Itoa(messages[i].Index) {
			stamp := messageStamp(messages[i].SentAt)
			preserve[i] = preserve[i] || legacyCounts[stamp] > incomingCounts[stamp]
		}
	}
	return keys, preserve, nil
}
