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

func messageContentKey(stamp int64, sender, body string, paths []string) string {
	return contentKey(stamp, sender, body+"\x00"+strings.Join(paths, "\x00"))
}

const contentKeyVersion = "v1:"

type archivedMessage struct {
	id              int64
	key             string
	index           uint64
	stamp           int64
	sender          string
	body            string
	reactionBody    sql.NullString
	legacy          bool
	paths           []string
	bodyFound       bool
	attachmentCount int
}

func archivedMessages(ctx context.Context, st *store.Store, sourceID, convID int64, prefix string, stamps map[int64]bool) ([]archivedMessage, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT id, source_message_id, sent_at, COALESCE(attachment_count, 0) FROM messages WHERE source_id = ? AND conversation_id = ?`), sourceID, convID)
	if err != nil {
		return nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var old []archivedMessage
	for rows.Next() {
		var r archivedMessage
		var sent sql.NullTime
		if err := rows.Scan(&r.id, &r.key, &sent, &r.attachmentCount); err != nil {
			return nil, fmt.Errorf("scan message key: %w", err)
		}
		suffix, ok := strings.CutPrefix(r.key, prefix)
		if !ok || suffix == "" {
			continue
		}
		if strings.Trim(suffix, "0123456789") == "" {
			r.legacy = true
			r.index, _ = strconv.ParseUint(suffix, 10, 64)
		} else if !strings.HasPrefix(suffix, contentKeyVersion) {
			continue
		}
		if sent.Valid {
			r.stamp = messageStamp(sent.Time)
		}
		if stamps[r.stamp] {
			old = append(old, r)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read message keys: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close message keys: %w", err)
	}
	sort.Slice(old, func(i, j int) bool { return old[i].index < old[j].index })
	for i := range old {
		var body, sender sql.NullString
		err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), old[i].id).Scan(&body)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read message body: %w", err)
		}
		old[i].body = body.String
		old[i].bodyFound = err == nil
		if old[i].legacy && stripReactionSuffix(body.String) != body.String {
			if err := loadReactionBody(ctx, st, &old[i]); err != nil {
				return nil, err
			}
		}
		err = st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COALESCE(NULLIF((SELECT display_name FROM message_recipients WHERE message_id = m.id AND recipient_type = 'from' LIMIT 1), ''), p.display_name, '') FROM messages m LEFT JOIN participants p ON p.id = m.sender_id WHERE m.id = ?`), old[i].id).Scan(&sender)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read message sender: %w", err)
		}
		old[i].sender = sender.String
		if err := loadArchivedAttachments(ctx, st, &old[i]); err != nil {
			return nil, err
		}
	}
	return old, nil
}

func loadReactionBody(ctx context.Context, st *store.Store, message *archivedMessage) error {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT r.reaction_value, COALESCE(p.display_name, '') FROM reactions r JOIN participants p ON p.id = r.participant_id WHERE r.message_id = ? ORDER BY r.id`), message.id)
	if err != nil {
		return fmt.Errorf("read archived reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var reactions []Reaction
	for rows.Next() {
		var r Reaction
		if err := rows.Scan(&r.Reaction, &r.Actor); err != nil {
			return fmt.Errorf("scan archived reaction: %w", err)
		}
		reactions = append(reactions, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read archived reactions: %w", err)
	}
	body := stripReactionSuffix(message.body)
	if len(reactions) > 0 && appendReactionSummary(body, reactions) == message.body {
		message.reactionBody = sql.NullString{String: body, Valid: true}
	}
	return nil
}

func loadArchivedAttachments(ctx context.Context, st *store.Store, message *archivedMessage) error {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT COALESCE(source_attachment_id, '') FROM attachments WHERE message_id = ?`), message.id)
	if err != nil {
		return fmt.Errorf("read archived attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return fmt.Errorf("scan archived attachment: %w", err)
		}
		message.paths = append(message.paths, path)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read archived attachments: %w", err)
	}
	slices.Sort(message.paths)
	return nil
}

// assignMessageKeys reuses matching archived keys and assigns free ordinals to new messages.
func assignMessageKeys(messages []Message, old []archivedMessage, prefix string) []string {
	keys := make([]string, len(messages))
	used := make([]bool, len(old))
	paired := make([]bool, len(messages))
	occupied := make(map[string]bool, len(old))
	paths := make([][]string, len(messages))
	oldByStamp := make(map[int64][]int)
	incomingByStamp := make(map[int64][]int)
	for j, o := range old {
		occupied[o.key] = true
		oldByStamp[o.stamp] = append(oldByStamp[o.stamp], j)
	}
	for i, m := range messages {
		incomingByStamp[messageStamp(m.SentAt)] = append(incomingByStamp[messageStamp(m.SentAt)], i)
		for _, a := range m.Attachments {
			paths[i] = append(paths[i], a.URI)
		}
		slices.Sort(paths[i])
	}
	senderlessMatches := func(i, j int) bool {
		m, o := messages[i], old[j]
		if m.SenderName != "" || o.attachmentCount != len(m.Attachments) || !slices.Equal(o.paths, paths[i]) {
			return false
		}
		if o.legacy {
			return !o.bodyFound || o.body == m.Body || o.reactionBody.Valid && o.reactionBody.String == m.IdentityBody
		}
		keyPrefix := prefix + contentKeyVersion + messageContentKey(o.stamp, o.sender, stripReactionSuffix(o.body), o.paths) + "-"
		return o.bodyFound && stripReactionSuffix(o.body) == m.IdentityBody && strings.HasPrefix(o.key, keyPrefix)
	}
	for i, m := range messages {
		stamp := messageStamp(m.SentAt)
		hash := messageContentKey(stamp, m.SenderName, m.IdentityBody, paths[i])
		best := -1
		keyPrefix := prefix + contentKeyVersion + hash + "-"
		var lowest uint64
		for _, j := range oldByStamp[stamp] {
			o := old[j]
			if used[j] || !strings.HasPrefix(o.key, keyPrefix) {
				continue
			}
			n, err := strconv.ParseUint(strings.TrimPrefix(o.key, keyPrefix), 10, 64)
			if err == nil && (best < 0 || o.body == m.Body && old[best].body != m.Body || (o.body == m.Body) == (old[best].body == m.Body) && n < lowest) {
				best, lowest = j, n
			}
		}
		for _, j := range oldByStamp[stamp] {
			o := old[j]
			if best < 0 && !used[j] && o.legacy && (o.sender == m.SenderName || o.sender == "" && !o.bodyFound) && o.attachmentCount == len(m.Attachments) &&
				(m.SenderName != "" && !o.bodyFound || o.bodyFound && (o.body == m.Body || o.reactionBody.Valid && o.reactionBody.String == m.IdentityBody) && slices.Equal(o.paths, paths[i])) {
				best = j
			}
		}
		if best < 0 && m.SenderName == "" {
			for _, j := range oldByStamp[stamp] {
				if !used[j] && senderlessMatches(i, j) {
					if best != -1 {
						best = -2
						break
					}
					best = j
				}
			}
			if best >= 0 {
				for _, k := range incomingByStamp[stamp] {
					if k != i && !paired[k] && senderlessMatches(k, best) {
						best = -1
						break
					}
				}
			}
		}
		if best >= 0 {
			keys[i] = old[best].key
			paired[i] = true
			used[best] = true
			continue
		}
		for n := 0; ; n++ {
			key := fmt.Sprintf("%s%s%s-%d", prefix, contentKeyVersion, hash, n)
			if !occupied[key] {
				keys[i] = key
				occupied[key] = true
				break
			}
		}
	}
	return keys
}
