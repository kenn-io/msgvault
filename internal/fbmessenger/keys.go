package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path"
	"path/filepath"
	"slices"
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

func sameTimestamp(stored sql.NullTime, incoming time.Time) bool {
	return (!stored.Valid && incoming.IsZero()) || (stored.Valid && stored.Time.Equal(incoming))
}

func senderMatches(storedSender, incomingSender string) bool {
	if incomingSender == "" {
		return true
	}
	return strings.EqualFold(storedSender, incomingSender)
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
	if format == formatHTML {
		family = "html_"
	}
	return fmt.Sprintf("%s%sc%d-%x-", prefix, family, messageStamp(m.SentAt), digest[:6])
}

type storedMessageRow struct {
	id          int64
	key         string
	sentAt      sql.NullTime
	senderEmail string
	ordinal     int
}

type keyAssignment struct {
	keys          []string
	existingIDs   []int64
	preserve      []bool
	legacyMatched []bool
	hadStored     bool
}

// assignMessageKeys matches incoming messages to existing archived rows by
// conversation, sender, timestamp, and content key without rewriting or moving
// archived rows. For HTML messages with reactions that an earlier version of
// msgvault imported with reactions glued into the body text, an exact match on
// (conversation, sender, timestamp, legacy text) is counted as a match and left
// completely untouched. Unmatched messages receive a fresh unused ordinal key.
func assignMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, format string, messages []Message, senderEmails []string) (keyAssignment, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT m.id, m.source_message_id, m.sent_at, COALESCE(p.email_address, '')
		FROM messages m
		LEFT JOIN participants p ON p.id = m.sender_id
		WHERE m.source_id = ? AND m.conversation_id = ?
		ORDER BY m.id
	`), sourceID, convID)
	if err != nil {
		return keyAssignment{}, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	type baseSender struct {
		base, sender string
	}

	stored := make(map[string]storedMessageRow)
	storedByBase := make(map[string][]storedMessageRow)
	storedByBaseSender := make(map[baseSender]int)
	legacyCounts := make(map[int64]int)

	for rows.Next() {
		var r storedMessageRow
		if err := rows.Scan(&r.id, &r.key, &r.sentAt, &r.senderEmail); err != nil {
			return keyAssignment{}, fmt.Errorf("scan message key: %w", err)
		}
		stored[r.key] = r
		rest, ok := strings.CutPrefix(r.key, prefix)
		if !ok {
			continue
		}
		if _, err := strconv.Atoi(rest); err == nil {
			legacyCounts[messageStamp(r.sentAt.Time)]++
			continue
		}
		if i := strings.LastIndexByte(rest, '-'); i >= 0 {
			if ord, err := strconv.Atoi(rest[i+1:]); err == nil {
				base := prefix + rest[:i+1]
				r.ordinal = ord
				storedByBase[base] = append(storedByBase[base], r)
				storedByBaseSender[baseSender{base: base, sender: strings.ToLower(r.senderEmail)}]++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return keyAssignment{}, fmt.Errorf("read message keys: %w", err)
	}

	for base := range storedByBase {
		slices.SortFunc(storedByBase[base], func(a, b storedMessageRow) int {
			if a.ordinal != b.ordinal {
				return a.ordinal - b.ordinal
			}
			if a.id < b.id {
				return -1
			}
			if a.id > b.id {
				return 1
			}
			return 0
		})
	}

	bases := make([]string, len(messages))
	incomingByBase := make(map[string]int)
	incomingByBaseSender := make(map[baseSender]int)
	incomingStampCounts := make(map[int64]int)
	for i, m := range messages {
		bases[i] = messageKeyBase(prefix, format, m, m.IdentityBody)
		incomingByBase[bases[i]]++
		incomingByBaseSender[baseSender{base: bases[i], sender: strings.ToLower(senderEmails[i])}]++
		incomingStampCounts[messageStamp(m.SentAt)]++
	}

	out := keyAssignment{
		keys:          make([]string, len(messages)),
		existingIDs:   make([]int64, len(messages)),
		preserve:      make([]bool, len(messages)),
		legacyMatched: make([]bool, len(messages)),
		hadStored:     len(stored) > 0,
	}
	claimed := make(map[string]bool)

	// Pass 1a: preserve positional keys from unchanged older exports when both
	// timestamp and sender match.
	for i, m := range messages {
		incomingSender := senderEmails[i]
		legacy := prefix + strconv.Itoa(m.Index)
		if row, ok := stored[legacy]; ok && !claimed[legacy] && sameTimestamp(row.sentAt, m.SentAt) && senderMatches(row.senderEmail, incomingSender) {
			out.keys[i] = legacy
			out.existingIDs[i] = row.id
			claimed[legacy] = true
			if incomingSender == "" && legacyCounts[messageStamp(m.SentAt)] > incomingStampCounts[messageStamp(m.SentAt)] {
				out.preserve[i] = true
			}
		}
	}

	// Pass 1b: match HTML messages whose reactions were glued into the body
	// text by an earlier version of msgvault. Require exact conversation,
	// sender, timestamp, and legacy text, and leave the archived row as-is.
	for i, m := range messages {
		if out.keys[i] != "" || m.LegacyIdentityBody == "" {
			continue
		}
		incomingSender := senderEmails[i]
		legacyBase := messageKeyBase(prefix, format, m, m.LegacyIdentityBody)
		for _, candidate := range storedByBase[legacyBase] {
			if claimed[candidate.key] || !sameTimestamp(candidate.sentAt, m.SentAt) || !senderMatches(candidate.senderEmail, incomingSender) {
				continue
			}
			var bodyText string
			err := st.DB().QueryRowContext(ctx, st.Rebind(`
				SELECT COALESCE(body_text, '') FROM message_bodies WHERE message_id = ?
			`), candidate.id).Scan(&bodyText)
			if err != nil && err != sql.ErrNoRows {
				return keyAssignment{}, fmt.Errorf("read legacy message body %d: %w", candidate.id, err)
			}
			if bodyText != m.LegacyIdentityBody {
				continue
			}
			out.keys[i] = candidate.key
			out.existingIDs[i] = candidate.id
			out.preserve[i] = true
			out.legacyMatched[i] = true
			claimed[candidate.key] = true
			break
		}
	}

	// Pass 1c: reserve exact content-key matches by (base, sender) without
	// rewriting or matching across different senders.
	for i := range messages {
		if out.keys[i] != "" {
			continue
		}
		incomingSender := senderEmails[i]
		for _, candidate := range storedByBase[bases[i]] {
			if claimed[candidate.key] || !senderMatches(candidate.senderEmail, incomingSender) {
				continue
			}
			out.keys[i] = candidate.key
			out.existingIDs[i] = candidate.id
			claimed[candidate.key] = true
			if incomingSender == "" {
				out.preserve[i] = len(storedByBase[bases[i]]) > incomingByBase[bases[i]]
			} else {
				bs := baseSender{base: bases[i], sender: strings.ToLower(incomingSender)}
				out.preserve[i] = storedByBaseSender[bs] > incomingByBaseSender[bs]
			}
			break
		}
	}

	// Pass 2: assign the lowest unused ordinal to each unmatched message.
	nextOrdinal := make(map[string]int)
	for i := range messages {
		if out.keys[i] != "" {
			continue
		}
		base := bases[i]
		ord := nextOrdinal[base]
		for {
			candidate := base + strconv.Itoa(ord)
			ord++
			if _, exists := stored[candidate]; exists || claimed[candidate] {
				continue
			}
			out.keys[i] = candidate
			claimed[candidate] = true
			nextOrdinal[base] = ord
			break
		}
	}

	return out, nil
}
