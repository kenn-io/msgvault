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
	if thread.Format != "html" {
		if err := matchReactionGroups(ctx, st, sourceID, threadKey, prefix, thread, keys); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

// matchReactionGroups preserves rows when a same-timestamp group changes size.
func matchReactionGroups(ctx context.Context, st *store.Store, sourceID int64, threadKey, prefix string, thread *Thread, keys []string) error {
	type storedMessage struct {
		key       string
		reactions []string
	}
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT m.source_message_id, m.sent_at, COALESCE(p.email_address, ''), COALESCE(r.reaction_value, '')
 FROM conversations c JOIN messages m ON m.conversation_id = c.id
 LEFT JOIN reactions r ON r.message_id = m.id LEFT JOIN participants p ON p.id = r.participant_id
 WHERE m.source_id = ? AND c.source_conversation_id = ? ORDER BY m.id, r.id`), sourceID, threadKey)
	if err != nil {
		return fmt.Errorf("query stored reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	groups := make(map[string][]storedMessage)
	keyPrefix := threadKey + "__" + prefix
	for rows.Next() {
		var key, actor, value string
		var sent sql.NullTime
		if err := rows.Scan(&key, &sent, &actor, &value); err != nil {
			return fmt.Errorf("scan stored reactions: %w", err)
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}
		suffix := strings.TrimPrefix(key, keyPrefix)
		class := messageClass(thread.Format, sent.Time, "", "", nil)
		if _, err := strconv.Atoi(suffix); err != nil && !strings.HasPrefix(suffix, fmt.Sprintf("v1-%x-", sha256.Sum256([]byte(class)))) {
			continue
		}
		group := groups[class]
		if len(group) == 0 || group[len(group)-1].key != key {
			group = append(group, storedMessage{key: key})
		}
		if value != "" {
			group[len(group)-1].reactions = append(group[len(group)-1].reactions, fmt.Sprintf("%q %q", actor, value))
		}
		groups[class] = group
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read stored reactions: %w", err)
	}
	incoming := make(map[string][]int)
	for i, m := range thread.Messages {
		class := messageClass(thread.Format, m.SentAt, "", "", nil)
		incoming[class] = append(incoming[class], i)
	}
	for class, indexes := range incoming {
		old := groups[class]
		if len(old) == 0 || (len(old) == 1 && len(indexes) == 1) {
			continue
		}
		used := make([]bool, len(old))
		matched := make([]bool, len(indexes))
		signatures := make([][]string, len(indexes))
		for j, index := range indexes {
			for _, r := range thread.Messages[index].Reactions {
				signatures[j] = append(signatures[j], fmt.Sprintf("%q %q", Address(r.Actor).Email, r.Reaction))
			}
			slices.Sort(signatures[j])
		}
		for j, index := range indexes {
			reactions := signatures[j]
			incomingCount := 0
			for _, signature := range signatures {
				if slices.Equal(signature, reactions) {
					incomingCount++
				}
			}
			candidate, count := -1, 0
			for k, m := range old {
				slices.Sort(m.reactions)
				if !used[k] && slices.Equal(m.reactions, reactions) {
					candidate, count = k, count+1
				}
			}
			if count == 1 && incomingCount == 1 {
				keys[index], used[candidate], matched[j] = old[candidate].key, true, true
			}
		}
		var oldLeft, newLeft []int
		for i := range old {
			if !used[i] {
				oldLeft = append(oldLeft, i)
			}
		}
		for i := range indexes {
			if !matched[i] {
				newLeft = append(newLeft, i)
			}
		}
		// A same-size replay can finish rows interrupted before reactions were saved,
		// or reuse the existing order for rows with identical reactions.
		if len(old) == len(indexes) && len(oldLeft) > 1 {
			interchangeable := true
			first := old[oldLeft[0]].reactions
			for _, k := range oldLeft {
				if !slices.Equal(first, old[k].reactions) {
					interchangeable = false
				}
			}
			if len(first) != 0 {
				for _, j := range newLeft {
					if !slices.Equal(first, signatures[j]) {
						interchangeable = false
					}
				}
			}
			if interchangeable {
				for _, j := range newLeft {
					for _, k := range oldLeft {
						if !used[k] && old[k].key == keys[indexes[j]] {
							used[k] = true
							matched[j] = true
							break
						}
					}
				}
				oldLeft, newLeft = nil, nil
				for k := range old {
					if !used[k] {
						oldLeft = append(oldLeft, k)
					}
				}
				for j := range indexes {
					if !matched[j] {
						newLeft = append(newLeft, j)
					}
				}
			}
		}
		if len(oldLeft) == 1 && len(newLeft) == 1 {
			keys[indexes[newLeft[0]]] = old[oldLeft[0]].key
			newLeft = nil
			oldLeft = nil
		}
		if len(oldLeft) > 0 && len(newLeft) > 0 {
			return fmt.Errorf("ambiguous Messenger messages at %s", class)
		}
		reserved := make(map[string]bool)
		for _, m := range old {
			reserved[m.key] = true
		}
		for _, j := range newLeft {
			for n := 0; ; n++ {
				key := fmt.Sprintf("%s__%sv1-%x-%d", threadKey, prefix, sha256.Sum256([]byte(class)), n)
				if !reserved[key] {
					keys[indexes[j]] = key
					reserved[key] = true
					break
				}
			}
		}
	}
	return nil
}
