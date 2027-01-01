package fbmessenger

import (
	"cmp"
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

type messageKeyMigration struct {
	MessageID int64
	OldKey    string
	NewKey    string
}

type storedKeyRow struct {
	id          int64
	key         string
	sentAt      sql.NullTime
	senderEmail string
	senderName  string
	bodyText    string
	base        string
	ordinal     int
	hasOrdinal  bool
}

func parseContentKeyBase(prefix, key string) (string, int, bool) {
	rest, ok := strings.CutPrefix(key, prefix)
	if !ok {
		return "", 0, false
	}
	if _, err := strconv.Atoi(rest); err == nil {
		return "", 0, false
	}
	idx := strings.LastIndexByte(rest, '-')
	if idx < 0 {
		return "", 0, false
	}
	ord, err := strconv.Atoi(rest[idx+1:])
	if err != nil {
		return "", 0, false
	}
	return prefix + rest[:idx+1], ord, true
}

func storedSenderMatches(row storedKeyRow, senderName string) bool {
	if senderName == "" {
		return false
	}
	if row.senderName != "" && row.senderName == senderName {
		return true
	}
	if row.senderEmail == "" {
		return false
	}
	addr := Address(senderName).Email
	legacy := legacyAddress(senderName).Email
	return row.senderEmail == addr || row.senderEmail == legacy
}

func reactionSignature(reactions []Reaction) string {
	if len(reactions) == 0 {
		return ""
	}
	parts := make([]string, len(reactions))
	for i, r := range reactions {
		parts[i] = r.Reaction + "\x00" + r.Actor
	}
	slices.Sort(parts)
	return strings.Join(parts, "\x01")
}

func isLegacyReactionSuffix(bodyText, cleanBody string) bool {
	if cleanBody == "" || !strings.HasPrefix(bodyText, cleanBody+"\n") {
		return false
	}
	tail := strings.TrimPrefix(bodyText, cleanBody+"\n")
	lines := strings.Split(tail, "\n")
	sawReaction := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || isTimestampLeafText(line) {
			continue
		}
		if _, ok := parseHTMLReactionItem(line, nil); !ok {
			return false
		}
		sawReaction = true
	}
	return sawReaction
}

// assignMessageKeys keeps positional keys from an unchanged older export,
// migrates legacy HTML rows (such as reaction-appended or mis-split bodies)
// one-to-one onto stable content keys, and assigns content keys to new
// messages. A shortened group of identical keys cannot identify its surviving
// row, so its existing details are left alone.
func assignMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, format string, messages []Message) ([]string, []bool, []messageKeyMigration, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT m.id, m.source_message_id, m.sent_at,
		       COALESCE(p.email_address, ''),
		       COALESCE(
		           (SELECT mr.display_name FROM message_recipients mr
		            WHERE mr.message_id = m.id AND mr.recipient_type = 'from' AND mr.display_name <> ''
		            LIMIT 1),
		           p.display_name,
		           ''
		       ),
		       COALESCE(mb.body_text, '')
		FROM messages m
		LEFT JOIN participants p ON p.id = m.sender_id
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.conversation_id = ?
	`), sourceID, convID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	stored := make(map[string]storedKeyRow)
	byBase := make(map[string][]storedKeyRow)
	var allStoredRows []storedKeyRow
	for rows.Next() {
		var row storedKeyRow
		if err := rows.Scan(&row.id, &row.key, &row.sentAt, &row.senderEmail, &row.senderName, &row.bodyText); err != nil {
			return nil, nil, nil, fmt.Errorf("scan message key: %w", err)
		}
		row.base, row.ordinal, row.hasOrdinal = parseContentKeyBase(prefix, row.key)
		stored[row.key] = row
		allStoredRows = append(allStoredRows, row)
		if row.hasOrdinal {
			byBase[row.base] = append(byBase[row.base], row)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("read message keys: %w", err)
	}
	for base := range byBase {
		slices.SortFunc(byBase[base], func(a, b storedKeyRow) int {
			return cmp.Compare(a.ordinal, b.ordinal)
		})
	}

	// Load archived reaction signatures when multiple rows share a clean base so
	// identical same-minute messages from the same author stay paired with their
	// own reactions instead of swapping on replay.
	storedReactionSig := make(map[int64]string)
	hasMultiBase := false
	for _, list := range byBase {
		if len(list) > 1 {
			hasMultiBase = true
			break
		}
	}
	if hasMultiBase {
		var err error
		storedReactionSig, err = loadStoredReactionSignatures(ctx, st, sourceID, convID)
		if err != nil {
			return nil, nil, nil, err
		}
	}

	buildContentBaseAt := func(m Message, body string, at time.Time) string {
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
		if format == formatHTML {
			family = "html_"
		}
		return fmt.Sprintf("%s%sc%d-%x-", prefix, family, messageStamp(at), digest[:6])
	}
	buildContentBase := func(m Message, body string) string {
		return buildContentBaseAt(m, body, m.SentAt)
	}

	keys := make([]string, len(messages))
	bases := make([]string, len(messages))
	matched := make([]bool, len(messages))
	matchedLegacy := make([]*storedKeyRow, len(messages))
	claimed := make(map[string]bool, len(stored))
	cleanBases := make([]string, len(messages))
	for i, m := range messages {
		cleanBases[i] = buildContentBase(m, m.IdentityBody)
		bases[i] = cleanBases[i]
	}

	// Pass 0: positional legacy keys from unchanged older exports.
	for i, m := range messages {
		legacy := prefix + strconv.Itoa(m.Index)
		if row, ok := stored[legacy]; ok && !claimed[legacy] &&
			((!row.sentAt.Valid && m.SentAt.IsZero()) || (row.sentAt.Valid && row.sentAt.Time.Equal(m.SentAt))) {
			keys[i] = legacy
			matched[i] = true
			claimed[legacy] = true
		}
	}

	// Pass 1a: match exact non-RequireSender legacy reaction rows one-to-one
	// before allocating clean keys so a message with a legacy reaction row
	// never steals another message's existing clean row.
	for i, m := range messages {
		if matched[i] || len(m.LegacyIdentities) == 0 {
			continue
		}
		for _, cand := range m.LegacyIdentities {
			if cand.RequireSender {
				continue
			}
			at := m.SentAt
			if !cand.LegacySentAt.IsZero() {
				at = cand.LegacySentAt
			}
			lBase := buildContentBaseAt(m, cand.Body, at)
			candidates := byBase[lBase]
			if len(candidates) == 0 {
				continue
			}
			pickedIdx := -1
			for ci, row := range candidates {
				if claimed[row.key] {
					continue
				}
				if cand.SenderName != "" && storedSenderMatches(row, cand.SenderName) {
					pickedIdx = ci
					break
				}
			}
			if pickedIdx < 0 {
				for ci, row := range candidates {
					if !claimed[row.key] {
						pickedIdx = ci
						break
					}
				}
			}
			if pickedIdx >= 0 {
				row := candidates[pickedIdx]
				claimed[row.key] = true
				matched[i] = true
				matchedLegacy[i] = &row
				break
			}
		}
	}

	// Pass 2a: match remaining messages to unclaimed stored rows under their
	// clean base when sender matches. When multiple rows share (cleanBase, sender),
	// prefer a row whose archived reactions match first so identical messages
	// from one author never swap or accumulate duplicate reactions.
	for i, m := range messages {
		if matched[i] || m.SenderName == "" {
			continue
		}
		wantSig := reactionSignature(m.Reactions)
		for _, row := range byBase[cleanBases[i]] {
			if claimed[row.key] || !storedSenderMatches(row, m.SenderName) {
				continue
			}
			if storedReactionSig[row.id] == wantSig {
				keys[i] = row.key
				matched[i] = true
				claimed[row.key] = true
				break
			}
		}
	}
	for i, m := range messages {
		if matched[i] || m.SenderName == "" {
			continue
		}
		for _, row := range byBase[cleanBases[i]] {
			if claimed[row.key] || !storedSenderMatches(row, m.SenderName) {
				continue
			}
			keys[i] = row.key
			matched[i] = true
			claimed[row.key] = true
			break
		}
	}

	// Pass 1b: for still-unmatched messages (which had no existing clean row of
	// their own), match RequireSender legacy rows (such as pre-fix #3155
	// mis-split approvals) or legacy reaction rows whose emoji changed before
	// the first upgraded import.
	for i, m := range messages {
		if matched[i] {
			continue
		}
		for _, cand := range m.LegacyIdentities {
			if !cand.RequireSender {
				continue
			}
			at := m.SentAt
			if !cand.LegacySentAt.IsZero() {
				at = cand.LegacySentAt
			}
			lBase := buildContentBaseAt(m, cand.Body, at)
			candidates := byBase[lBase]
			if len(candidates) == 0 {
				continue
			}
			unclaimedMatching := 0
			for _, row := range candidates {
				if !claimed[row.key] && storedSenderMatches(row, cand.SenderName) {
					unclaimedMatching++
				}
			}
			incomingClean := 0
			for j, om := range messages {
				if !matched[j] && cleanBases[j] == lBase && om.SenderName == cand.SenderName {
					incomingClean++
				}
			}
			if unclaimedMatching <= incomingClean {
				continue
			}
			for _, row := range candidates {
				if !claimed[row.key] && storedSenderMatches(row, cand.SenderName) {
					picked := row
					claimed[picked.key] = true
					matched[i] = true
					matchedLegacy[i] = &picked
					break
				}
			}
			if matched[i] {
				break
			}
		}
		if matched[i] || format != formatHTML || m.SenderName == "" || len(m.Reactions) == 0 {
			continue
		}
		// Fallback for pre-fix HTML reaction rows whose emoji changed before
		// the first upgraded import: match an unclaimed stored row at the same
		// timestamp and sender whose archived body is IdentityBody + reaction
		// lines and whose stored key matches that legacy body.
		for _, row := range allStoredRows {
			if claimed[row.key] || !row.hasOrdinal || !storedSenderMatches(row, m.SenderName) {
				continue
			}
			if !row.sentAt.Valid || !row.sentAt.Time.Equal(m.SentAt) {
				continue
			}
			if !isLegacyReactionSuffix(row.bodyText, m.IdentityBody) {
				continue
			}
			if row.base != buildContentBase(m, row.bodyText) {
				continue
			}
			picked := row
			claimed[picked.key] = true
			matched[i] = true
			matchedLegacy[i] = &picked
			break
		}
	}

	// Pass 2b: match remaining messages to any unclaimed stored row under their
	// clean base in ascending ordinal order.
	for i := range messages {
		if matched[i] {
			continue
		}
		for _, row := range byBase[cleanBases[i]] {
			if claimed[row.key] {
				continue
			}
			keys[i] = row.key
			matched[i] = true
			claimed[row.key] = true
			break
		}
	}

	// Pass 3: assign stable clean keys to migrated legacy rows and new rows,
	// avoiding collisions with any existing stored key.
	usedKeys := make(map[string]bool, len(stored)+len(messages))
	for k := range stored {
		usedKeys[k] = true
	}
	nextOrd := make(map[string]int)
	allocCleanKey := func(base string) string {
		ord := nextOrd[base]
		for {
			candidate := base + strconv.Itoa(ord)
			ord++
			if !usedKeys[candidate] {
				nextOrd[base] = ord
				usedKeys[candidate] = true
				return candidate
			}
		}
	}

	var rekeys []messageKeyMigration
	for i := range messages {
		if matchedLegacy[i] != nil {
			oldRow := matchedLegacy[i]
			newKey := allocCleanKey(cleanBases[i])
			keys[i] = newKey
			if oldRow.key != newKey {
				rekeys = append(rekeys, messageKeyMigration{
					MessageID: oldRow.id,
					OldKey:    oldRow.key,
					NewKey:    newKey,
				})
			}
			continue
		}
		if matched[i] {
			continue
		}
		keys[i] = allocCleanKey(cleanBases[i])
	}

	incomingCountsByBase := make(map[string]int)
	for i := range messages {
		incomingCountsByBase[bases[i]]++
	}
	storedCounts := make(map[string]int)
	legacyCounts := make(map[int64]int)
	incomingCounts := make(map[int64]int)
	for _, m := range messages {
		incomingCounts[messageStamp(m.SentAt)]++
	}
	migratedOldKeys := make(map[string]string, len(rekeys))
	for i, oldRow := range matchedLegacy {
		if oldRow != nil {
			migratedOldKeys[oldRow.key] = bases[i]
		}
	}
	for key, row := range stored {
		if newBase, ok := migratedOldKeys[key]; ok {
			storedCounts[newBase]++
			continue
		}
		rest, ok := strings.CutPrefix(key, prefix)
		if !ok {
			continue
		}
		if _, err := strconv.Atoi(rest); err == nil {
			legacyCounts[messageStamp(row.sentAt.Time)]++
			continue
		}
		if row.hasOrdinal && incomingCountsByBase[row.base] > 0 {
			storedCounts[row.base]++
		}
	}

	preserve := make([]bool, len(messages))
	for i, key := range keys {
		_, exists := stored[key]
		if matchedLegacy[i] != nil {
			exists = true
		}
		preserve[i] = exists && storedCounts[bases[i]] > incomingCountsByBase[bases[i]]
		// Positional keys cannot distinguish senderless rows at the same time.
		if exists && messages[i].SenderName == "" && key == prefix+strconv.Itoa(messages[i].Index) {
			stamp := messageStamp(messages[i].SentAt)
			preserve[i] = preserve[i] || legacyCounts[stamp] > incomingCounts[stamp]
		}
	}
	return keys, preserve, rekeys, nil
}

func loadStoredReactionSignatures(ctx context.Context, st *store.Store, sourceID, convID int64) (map[int64]string, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT r.message_id, r.reaction_value, COALESCE(p.display_name, '')
		FROM reactions r
		JOIN participants p ON p.id = r.participant_id
		WHERE EXISTS (
			SELECT 1 FROM messages m
			WHERE m.id = r.message_id AND m.source_id = ? AND m.conversation_id = ?
		)
	`), sourceID, convID)
	if err != nil {
		return nil, fmt.Errorf("read message reactions for keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	byMsg := make(map[int64][]Reaction)
	for rows.Next() {
		var mid int64
		var rx Reaction
		if err := rows.Scan(&mid, &rx.Reaction, &rx.Actor); err != nil {
			return nil, fmt.Errorf("scan reaction for keys: %w", err)
		}
		byMsg[mid] = append(byMsg[mid], rx)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate reactions for keys: %w", err)
	}
	sigs := make(map[int64]string, len(byMsg))
	for mid, list := range byMsg {
		sigs[mid] = reactionSignature(list)
	}
	return sigs, nil
}
