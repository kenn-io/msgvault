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
	positional := make([]bool, len(messages))
	matchedLegacy := make([]bool, len(messages))
	legacyBases := make([]string, len(messages))
	claimed := make(map[string]bool)

	// Pass 1a: preserve positional keys from unchanged older exports.
	for i, m := range messages {
		legacy := prefix + strconv.Itoa(m.Index)
		if sent, ok := stored[legacy]; ok && !claimed[legacy] && ((!sent.Valid && m.SentAt.IsZero()) || (sent.Valid && sent.Time.Equal(m.SentAt))) {
			keys[i] = legacy
			bases[i] = messageKeyBase(prefix, format, m, m.IdentityBody)
			positional[i] = true
			claimed[legacy] = true
		}
	}

	// Pass 1b: reserve existing legacy HTML reaction keys (from pre-reaction
	// imports) before assigning reaction-independent content keys so a reacted
	// message cannot steal a plain sibling's existing content key.
	legacyKeyCounts := make(map[string]int)
	legacyIncomingCounts := make(map[string]int)
	anyLegacyMatch := false
	for i, m := range messages {
		if keys[i] != "" || m.LegacyIdentityBody == "" {
			continue
		}
		legacyBase := messageKeyBase(prefix, format, m, m.LegacyIdentityBody)
		legacyBases[i] = legacyBase
		legacyIncomingCounts[legacyBase]++
		for {
			legacyKey := legacyBase + strconv.Itoa(legacyKeyCounts[legacyBase])
			legacyKeyCounts[legacyBase]++
			if !claimed[legacyKey] {
				if _, ok := stored[legacyKey]; ok {
					keys[i] = legacyKey
					bases[i] = legacyBase
					matchedLegacy[i] = true
					claimed[legacyKey] = true
					anyLegacyMatch = true
				}
				break
			}
		}
	}

	// Pass 1c: reserve existing content-key matches for remaining messages.
	existingCounts := make(map[string]int)
	for i, m := range messages {
		if keys[i] != "" {
			continue
		}
		base := messageKeyBase(prefix, format, m, m.IdentityBody)
		for {
			candidate := base + strconv.Itoa(existingCounts[base])
			existingCounts[base]++
			if !claimed[candidate] {
				if _, ok := stored[candidate]; ok {
					keys[i] = candidate
					bases[i] = base
					claimed[candidate] = true
				}
				break
			}
		}
	}

	legacyStoredCounts := make(map[string]int)
	if anyLegacyMatch {
		for key := range stored {
			base, ok := strings.CutPrefix(key, prefix)
			if !ok {
				continue
			}
			if idx := strings.LastIndexByte(base, '-'); idx >= 0 {
				fullBase, ordinal := prefix+base[:idx+1], base[idx+1:]
				if legacyIncomingCounts[fullBase] > 0 {
					if _, err := strconv.Atoi(ordinal); err == nil {
						legacyStoredCounts[fullBase]++
					}
				}
			}
		}

		// Pass 2: upgrade matched non-positional rows to reaction-independent
		// content keys in one transaction so subsequent reaction edits or
		// removals update in place without duplicating messages.
		unmatchedStored := make(map[string]bool)
		for key := range stored {
			if !claimed[key] {
				unmatchedStored[key] = true
			}
		}
		targetCounts := make(map[string]int)
		assignedTargets := make(map[string]bool)
		var rekeys []store.MessageSourceIDRekey
		newKeys := make([]string, len(messages))
		newBases := make([]string, len(messages))
		for i, m := range messages {
			if positional[i] {
				newKeys[i] = keys[i]
				newBases[i] = bases[i]
				continue
			}
			base := messageKeyBase(prefix, format, m, m.IdentityBody)
			var target string
			for {
				candidate := base + strconv.Itoa(targetCounts[base])
				targetCounts[base]++
				if !unmatchedStored[candidate] && !assignedTargets[candidate] {
					target = candidate
					break
				}
			}
			assignedTargets[target] = true
			newKeys[i] = target
			newBases[i] = base
			if keys[i] != "" && keys[i] != target {
				rekeys = append(rekeys, store.MessageSourceIDRekey{
					OldSourceMessageID: keys[i],
					NewSourceMessageID: target,
				})
			}
		}
		if len(rekeys) > 0 {
			if err := st.RekeyConversationMessagesContext(ctx, sourceID, convID, rekeys); err != nil {
				return nil, nil, fmt.Errorf("upgrade legacy HTML message keys: %w", err)
			}
			rekeySent := make([]sql.NullTime, len(rekeys))
			for i, rk := range rekeys {
				rekeySent[i] = stored[rk.OldSourceMessageID]
			}
			for _, rk := range rekeys {
				delete(stored, rk.OldSourceMessageID)
			}
			for i, rk := range rekeys {
				stored[rk.NewSourceMessageID] = rekeySent[i]
			}
		}
		keys = newKeys
		bases = newBases
	} else {
		// Assign fresh content keys to any messages not already in stored.
		assignCounts := make(map[string]int)
		for i, m := range messages {
			if keys[i] != "" {
				continue
			}
			base := messageKeyBase(prefix, format, m, m.IdentityBody)
			for {
				candidate := base + strconv.Itoa(assignCounts[base])
				assignCounts[base]++
				if _, exists := stored[candidate]; !exists && !claimed[candidate] {
					keys[i] = candidate
					bases[i] = base
					claimed[candidate] = true
					break
				}
			}
		}
	}

	activeCounts := make(map[string]int)
	for _, base := range bases {
		activeCounts[base]++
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
		if matchedLegacy[i] {
			preserve[i] = exists && legacyStoredCounts[legacyBases[i]] > legacyIncomingCounts[legacyBases[i]]
		} else {
			preserve[i] = exists && storedCounts[bases[i]] > activeCounts[bases[i]]
		}
		// Positional keys cannot distinguish senderless rows at the same time.
		if exists && messages[i].SenderName == "" && key == prefix+strconv.Itoa(messages[i].Index) {
			stamp := messageStamp(messages[i].SentAt)
			preserve[i] = preserve[i] || legacyCounts[stamp] > incomingCounts[stamp]
		}
	}
	return keys, preserve, nil
}
