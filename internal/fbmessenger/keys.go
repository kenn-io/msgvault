package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sort"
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

func identityText(m Message) string {
	body := identityBody(m)
	if body == "[photo]" && len(m.Attachments) > 0 {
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
	id      int64
	key     string
	index   uint64
	stamp   int64
	sender  string
	body    string
	rawBody string
	legacy  bool
}

func archivedMessages(ctx context.Context, st *store.Store, sourceID, convID int64, prefix string, needUnnamed bool) ([]archivedMessage, error) {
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
			r.stamp = messageStamp(sent.Time)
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
		if err := readArchivedDetails(ctx, st, &old[i]); err != nil {
			return nil, err
		}
	}
	return old, nil
}

func readArchivedDetails(ctx context.Context, st *store.Store, message *archivedMessage) error {
	var body, sender sql.NullString
	if message.legacy {
		err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), message.id).Scan(&body)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read message body: %w", err)
		}
	}
	err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from' LIMIT 1`), message.id).Scan(&sender)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read message sender: %w", err)
	}
	message.body, message.rawBody, message.sender = body.String, body.String, sender.String
	if message.legacy {
		message.body, err = legacyIdentityBody(ctx, st, message.id, message.body)
		if err != nil {
			return err
		}
	}
	return nil
}

func legacyIdentityBody(ctx context.Context, st *store.Store, messageID int64, body string) (string, error) {
	if !strings.Contains(body, "\n\n[reacted: ") || !strings.HasSuffix(body, "]") {
		return body, nil
	}
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT r.reaction_value, COALESCE(p.display_name, '') FROM reactions r JOIN participants p ON p.id = r.participant_id WHERE r.message_id = ? ORDER BY r.id`), messageID)
	if err != nil {
		return "", fmt.Errorf("read legacy reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var reactions []Reaction
	for rows.Next() {
		var reaction Reaction
		if err := rows.Scan(&reaction.Reaction, &reaction.Actor); err != nil {
			return "", fmt.Errorf("read legacy reaction: %w", err)
		}
		reactions = append(reactions, reaction)
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("read legacy reactions: %w", err)
	}
	if len(reactions) > 0 {
		body = strings.TrimSuffix(body, appendReactionSummary("", reactions))
	}
	return body, nil
}

func contentKeySuffix(s string) bool {
	return len(s) > 33 && s[32] == '-' && strings.Trim(s[:32], "0123456789abcdef") == "" && strings.Trim(s[33:], "0123456789") == "" && s[33:] != ""
}

// duplicateMessageKeys assigns existing rows only when their stored details match.
func duplicateMessageKeys(ctx context.Context, st *store.Store, prefix string, archived []archivedMessage, messages []Message, existing map[string]bool) (map[int]string, map[string]bool, error) {
	oldGroups := make(map[string][]archivedMessage)
	for _, message := range archived {
		suffix, ok := strings.CutPrefix(message.key, prefix)
		if !message.legacy && ok && contentKeySuffix(suffix) {
			oldGroups[suffix[:32]] = append(oldGroups[suffix[:32]], message)
		}
	}
	newGroups := make(map[string][]int)
	for i, message := range messages {
		key := contentKey(messageStamp(message.SentAt), message.SenderName, identityText(message))
		newGroups[key] = append(newGroups[key], i)
	}
	assigned := make(map[int]string)
	reserved := make(map[string]bool)
	for key, indexes := range newGroups {
		old := oldGroups[key]
		if len(old) == 0 || (len(old) == 1 && len(indexes) == 1) {
			continue
		}
		type candidate struct {
			key     string
			details duplicateDetails
		}
		var candidates []candidate
		for _, message := range old {
			reserved[message.key] = true
			details, err := storedDuplicateDetails(ctx, st, message.id)
			if err != nil {
				return nil, nil, err
			}
			candidates = append(candidates, candidate{key: message.key, details: details})
		}
		used := make(map[int]bool)
		allocated := make(map[string]bool)
		// Prefer the exact stored body, including any reaction summary.
		for _, i := range indexes {
			details := incomingDuplicateDetails(messages[i])
			for j, candidate := range candidates {
				if !used[j] && candidate.details.body == details.body && slices.Equal(candidate.details.names, details.names) {
					assigned[i], allocated[candidate.key], used[j] = candidate.key, true, true
					break
				}
			}
		}
		// Reaction rows also identify a match when the export changes their order.
		for _, i := range indexes {
			if assigned[i] != "" {
				continue
			}
			details := incomingDuplicateDetails(messages[i])
			for j, candidate := range candidates {
				if used[j] || !slices.Equal(candidate.details.names, details.names) || !slices.Equal(candidate.details.reactions, details.reactions) {
					continue
				}
				if len(candidate.details.reactions) == 0 && contentKey(old[j].stamp, messages[i].SenderName, identityText(Message{Body: candidate.details.body, Attachments: candidate.details.attachments})) != key {
					continue
				}
				assigned[i], allocated[candidate.key], used[j] = candidate.key, true, true
				break
			}
		}
		next := 0
		for _, i := range indexes {
			if assigned[i] != "" {
				continue
			}
			for {
				id := fmt.Sprintf("%s%s-%d", prefix, key, next)
				next++
				if !existing[id] && !allocated[id] {
					assigned[i], allocated[id] = id, true
					break
				}
			}
		}
	}
	return assigned, reserved, nil
}

type duplicateDetails struct {
	body        string
	names       []string
	attachments []Attachment
	reactions   []string
}

func storedDuplicateDetails(ctx context.Context, st *store.Store, messageID int64) (duplicateDetails, error) {
	var details duplicateDetails
	body, err := st.GetMessageBodyText(ctx, messageID)
	if err != nil {
		return details, fmt.Errorf("read message body: %w", err)
	}
	details.body = body
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT COALESCE(filename, '') FROM attachments WHERE message_id = ?`), messageID)
	if err != nil {
		return details, fmt.Errorf("read message attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return details, fmt.Errorf("read message attachment: %w", err)
		}
		details.names = append(details.names, name)
		details.attachments = append(details.attachments, Attachment{Filename: name})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return details, fmt.Errorf("read message attachments: %w", err)
	}
	if err := rows.Close(); err != nil {
		return details, fmt.Errorf("close message attachments: %w", err)
	}
	details.reactions, err = storedDuplicateReactions(ctx, st, messageID)
	if err != nil {
		return details, err
	}
	sort.Strings(details.names)
	return details, nil
}

func storedDuplicateReactions(ctx context.Context, st *store.Store, messageID int64) ([]string, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT r.reaction_value, COALESCE(p.email_address, '') FROM reactions r JOIN participants p ON p.id = r.participant_id WHERE r.message_id = ?`), messageID)
	if err != nil {
		return nil, fmt.Errorf("read message reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var reactions []string
	for rows.Next() {
		var value, actor string
		if err := rows.Scan(&value, &actor); err != nil {
			return nil, fmt.Errorf("read message reaction: %w", err)
		}
		reactions = append(reactions, fmt.Sprintf("%q %q", value, actor))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read message reactions: %w", err)
	}
	sort.Strings(reactions)
	return slices.Compact(reactions), nil
}

func incomingDuplicateDetails(message Message) duplicateDetails {
	details := duplicateDetails{body: message.Body}
	for _, attachment := range message.Attachments {
		details.names = append(details.names, attachment.Filename)
	}
	for _, reaction := range message.Reactions {
		details.reactions = append(details.reactions, fmt.Sprintf("%q %q", reaction.Reaction, Address(reaction.Actor).Email))
	}
	sort.Strings(details.names)
	sort.Strings(details.reactions)
	details.reactions = slices.Compact(details.reactions)
	return details
}

type legacyKeyMatches struct {
	keys, exactKeys         map[string][]string
	ordinals, exactOrdinals map[string]int
	claimed                 map[string]bool
}

func newLegacyKeyMatches(archived []archivedMessage) *legacyKeyMatches {
	matches := &legacyKeyMatches{
		keys: make(map[string][]string), exactKeys: make(map[string][]string),
		ordinals: make(map[string]int), exactOrdinals: make(map[string]int), claimed: make(map[string]bool),
	}
	for _, message := range archived {
		if message.legacy {
			key := contentKey(message.stamp, message.sender, message.body)
			matches.keys[key] = append(matches.keys[key], message.key)
			key = contentKey(message.stamp, message.sender, message.rawBody)
			matches.exactKeys[key] = append(matches.exactKeys[key], message.key)
		}
	}
	return matches
}

func (matches *legacyKeyMatches) migrate(ctx context.Context, st *store.Store, sourceID, convID int64, srcMsgID string, message Message) error {
	groups := []struct {
		key      string
		keys     map[string][]string
		ordinals map[string]int
	}{
		{contentKey(messageStamp(message.SentAt), message.SenderName, message.Body), matches.exactKeys, matches.exactOrdinals},
		{contentKey(messageStamp(message.SentAt), message.SenderName, identityBody(message)), matches.keys, matches.ordinals},
	}
	for _, group := range groups {
		keys := group.keys[group.key]
		for group.ordinals[group.key] < len(keys) && matches.claimed[keys[group.ordinals[group.key]]] {
			group.ordinals[group.key]++
		}
		if group.ordinals[group.key] == len(keys) {
			continue
		}
		oldKey := keys[group.ordinals[group.key]]
		if err := st.MigrateSourceMessageID(ctx, sourceID, convID, oldKey, srcMsgID); err != nil {
			return fmt.Errorf("migrate message key: %w", err)
		}
		matches.claimed[oldKey] = true
		group.ordinals[group.key]++
		break
	}
	return nil
}

func preclaimMessageKeys(messages []Message, prefix string, existing, reserved map[string]bool, assigned map[int]string) map[string]bool {
	claimed := reserved
	ordinals := make(map[string]int)
	for i, message := range messages {
		key := contentKey(messageStamp(message.SentAt), message.SenderName, identityText(message))
		id := fmt.Sprintf("%s%s-%d", prefix, key, ordinals[key])
		ordinals[key]++
		if assigned[i] != "" {
			id = assigned[i]
		}
		if existing[id] {
			claimed[id] = true
		}
	}
	return claimed
}
