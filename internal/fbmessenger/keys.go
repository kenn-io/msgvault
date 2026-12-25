package fbmessenger

import (
	"cmp"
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
	stored, err := storedMessageKeys(ctx, st, sourceID, convID)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]string, len(messages))
	bases := make([]string, len(messages))
	// renames holds the full key for a row found under its keyed one.
	renames := make([]string, len(messages))
	counts := make(map[string]int)
	family := ""
	if format == "html" {
		family = "html_"
	}
	baseOf := func(sentAt time.Time, identity string) string {
		digest := sha256.Sum256([]byte(identity))
		return fmt.Sprintf("%s%sc%d-%x-", prefix, family, messageStamp(sentAt), digest[:6])
	}
	for i, m := range messages {
		// full names every attachment; keyed omits those an earlier parser did
		// not read, giving the key such a message was archived under.
		var full, keyed strings.Builder
		full.WriteString(m.IdentityBody)
		keyed.WriteString(m.IdentityBody)
		for _, att := range m.Attachments {
			part := "\x00" + path.Clean(filepath.ToSlash(cmp.Or(att.URI, att.Filename)))
			full.WriteString(part)
			if !att.Unkeyed {
				keyed.WriteString(part)
			}
		}
		base := baseOf(m.SentAt, keyed.String())
		keys[i] = base + strconv.Itoa(counts[base])
		counts[base]++
		if full.Len() != keyed.Len() {
			fullBase := baseOf(m.SentAt, full.String())
			next := fullBase + strconv.Itoa(counts[fullBase])
			_, older := stored[keys[i]]
			if _, ok := stored[next]; ok || !older {
				base, keys[i] = fullBase, next
			} else {
				renames[i] = next
			}
			counts[fullBase]++
		}
		bases[i] = base
		legacy := prefix + strconv.Itoa(m.Index)
		if sent, ok := stored[legacy]; ok && ((!sent.Valid && m.SentAt.IsZero()) || (sent.Valid && sent.Time.Equal(m.SentAt))) {
			keys[i], renames[i] = legacy, ""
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
	if err := renameMessageKeys(ctx, st, sourceID, convID, keys, renames, preserve); err != nil {
		return nil, nil, err
	}
	return keys, preserve, nil
}

func storedMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64) (map[string]sql.NullTime, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT source_message_id, sent_at FROM messages WHERE source_id = ? AND conversation_id = ?`), sourceID, convID)
	if err != nil {
		return nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	stored := make(map[string]sql.NullTime)
	for rows.Next() {
		var key string
		var sent sql.NullTime
		if err := rows.Scan(&key, &sent); err != nil {
			return nil, fmt.Errorf("scan message key: %w", err)
		}
		stored[key] = sent
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read message keys: %w", err)
	}
	return stored, nil
}

// renameMessageKeys moves a row that gains videos or files to the key naming
// them, so a message a later export adds at the same time cannot take the row.
// A preserved row may belong to another message and keeps its key.
func renameMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64, keys, renames []string, preserve []bool) error {
	for i, next := range renames {
		if next == "" || preserve[i] {
			continue
		}
		if _, err := st.MigrateSourceMessageID(ctx, sourceID, convID, keys[i], next); err != nil {
			return fmt.Errorf("rename message key: %w", err)
		}
		keys[i] = next
	}
	return nil
}
