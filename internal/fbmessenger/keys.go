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
	if format != formatHTML {
		return strconv.FormatInt(sent.UnixMilli(), 10)
	}
	return fmt.Sprintf("%d %q %q %q", sent.Unix(), sender, stripReactionSuffix(body), attachments)
}

// messageKeys preserves positional keys for the same export in older archives.
func messageKeys(ctx context.Context, st *store.Store, sourceID int64, threadKey, prefix string, thread *Thread) ([]string, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT m.id, m.source_message_id, m.sent_at,
  COALESCE((SELECT mr.display_name FROM message_recipients mr WHERE mr.message_id = m.id AND mr.recipient_type = 'from' LIMIT 1), ''),
  COALESCE(m.snippet, ''), COALESCE(a.source_attachment_id, ''), COALESCE(a.source_part_key, ''), COALESCE(a.content_hash, ''), COALESCE(a.filename, ''), COALESCE(a.id, 0), COALESCE(p.email_address, ''), COALESCE(r.reaction_value, '')
  FROM conversations c JOIN messages m ON m.conversation_id = c.id LEFT JOIN attachments a ON a.message_id = m.id
  LEFT JOIN reactions r ON r.message_id = m.id LEFT JOIN participants p ON p.id = r.participant_id
  WHERE m.source_id = ? AND c.source_conversation_id = ? ORDER BY m.id, a.id, r.id`), sourceID, threadKey)
	if err != nil {
		return nil, fmt.Errorf("query stored messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type oldMessage struct {
		id                     int64
		key, sender, snippet   string
		unknownAttachments     bool
		legacyHTMLAttachments  bool
		filenames              []string
		sent                   time.Time
		number                 int
		attachments, reactions []string
	}
	var old []oldMessage
	var lastAttachment int64
	keyPrefix := threadKey + "__" + prefix
	for rows.Next() {
		var id, attachmentID int64
		var key, sender, snippet, attachment, partKey, contentHash, filename, actor, reaction string
		var sent sql.NullTime
		if err := rows.Scan(&id, &key, &sent, &sender, &snippet, &attachment, &partKey, &contentHash, &filename, &attachmentID, &actor, &reaction); err != nil {
			return nil, fmt.Errorf("scan stored message: %w", err)
		}
		if !strings.HasPrefix(key, keyPrefix) {
			continue
		}
		suffix := strings.TrimPrefix(key, keyPrefix)
		n, err := strconv.Atoi(suffix)
		if err != nil || n < 0 || strconv.Itoa(n) != suffix {
			class := messageClass(thread.Format, sent.Time, "", "", nil)
			if thread.Format == formatHTML && !strings.HasPrefix(suffix, "v1-") || thread.Format != formatHTML && !strings.HasPrefix(suffix, fmt.Sprintf("v1-%x-", sha256.Sum256([]byte(class)))) {
				continue
			}
			n = -1
		}
		if len(old) == 0 || old[len(old)-1].id != id {
			old = append(old, oldMessage{id: id, key: key, sender: sender, snippet: snippet, sent: sent.Time, number: n})
			lastAttachment = 0
		}
		m := &old[len(old)-1]
		if attachmentID != 0 && attachmentID != lastAttachment {
			if attachment == "" {
				m.unknownAttachments = true
			}
			if thread.Format == formatHTML {
				m.filenames = append(m.filenames, filename)
				if attachment == "" && partKey == "" {
					m.legacyHTMLAttachments = true
				}
				if attachment != "" {
					attachment = fbAttachmentHash(Attachment{URI: attachment}, 0)
				} else if partKey != "" {
					attachment = partKey
				} else {
					attachment = contentHash
				}
			}
			if attachment != "" {
				m.attachments = append(m.attachments, attachment)
			}
			lastAttachment = attachmentID
		}
		if reaction != "" {
			value := fmt.Sprintf("%q %q", actor, reaction)
			if !slices.Contains(m.reactions, value) {
				m.reactions = append(m.reactions, value)
			}
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, fmt.Errorf("read stored messages: %w", err)
	}
	slices.SortFunc(old, func(a, b oldMessage) int { return a.number - b.number })
	classes := make(map[string][]string)
	legacyHTML := make(map[string][]string)
	groups := make(map[string][]keyReactionEntry)
	for _, m := range old {
		if thread.Format != formatHTML {
			class := messageClass(thread.Format, m.sent, "", "", nil)
			groups[class] = append(groups[class], keyReactionEntry{id: m.id, key: m.key, sender: m.sender, snippet: m.snippet, unknownAttachments: m.unknownAttachments, attachments: m.attachments, reactions: m.reactions})
		}
		if m.number < 0 && thread.Format != formatHTML {
			continue
		}
		body := ""
		if thread.Format == formatHTML {
			body, err = st.GetMessageBodyText(ctx, m.id)
			if err != nil {
				return nil, fmt.Errorf("read stored message body: %w", err)
			}
		}
		class := messageClass(thread.Format, m.sent, m.sender, body, m.attachments)
		if !m.legacyHTMLAttachments {
			classes[class] = append(classes[class], m.key)
		}
		if m.legacyHTMLAttachments {
			legacyClass := messageClass(thread.Format, m.sent, m.sender, body, m.filenames)
			legacyHTML[legacyClass] = append(legacyHTML[legacyClass], m.key)
		}
	}
	counts := make(map[string]int)
	legacyCounts := make(map[string]int)
	if thread.Format == formatHTML {
		for _, m := range thread.Messages {
			var filenames []string
			for _, a := range m.Attachments {
				filenames = append(filenames, a.Filename)
			}
			legacyCounts[messageClass(thread.Format, m.SentAt, m.SenderName, m.Body, filenames)]++
		}
	}
	keys := make([]string, len(thread.Messages))
	matched := make([]bool, len(thread.Messages))
	used := make(map[string]bool)
	for i, m := range thread.Messages {
		var attachments []string
		for i, a := range m.Attachments {
			if thread.Format == formatHTML {
				attachments = append(attachments, fbAttachmentHash(a, i))
			} else {
				attachments = append(attachments, a.URI)
			}
		}
		class := messageClass(thread.Format, m.SentAt, m.SenderName, m.Body, attachments)
		n := counts[class]
		counts[class]++
		if n < len(classes[class]) {
			keys[i] = classes[class][n]
			matched[i] = true
			used[keys[i]] = true
		} else {
			keys[i] = fmt.Sprintf("%s__%sv1-%x-%d", threadKey, prefix, sha256.Sum256([]byte(class)), n)
		}
	}
	if thread.Format == formatHTML {
		for i, m := range thread.Messages {
			if matched[i] {
				continue
			}
			var filenames []string
			for _, a := range m.Attachments {
				filenames = append(filenames, a.Filename)
			}
			class := messageClass(thread.Format, m.SentAt, m.SenderName, m.Body, filenames)
			candidates := legacyHTML[class]
			if len(candidates) > 0 && (len(candidates) != 1 || legacyCounts[class] != 1 || used[candidates[0]] || slices.Contains(filenames, "")) {
				return nil, fmt.Errorf("ambiguous Messenger messages at %s", class)
			}
			if len(candidates) == 1 {
				keys[i] = candidates[0]
				used[keys[i]] = true
			}
		}
	}
	if thread.Format != formatHTML {
		if err := matchReactionGroups(ctx, st, threadKey, prefix, thread, keys, groups); err != nil {
			return nil, err
		}
	}
	return keys, nil
}

type keyReactionEntry struct {
	id                 int64
	key                string
	reactions          []string
	body               string
	sender             string
	attachments        []string
	snippet            string
	unknownAttachments bool
}

func messageEvidence(sender, body string, attachments []string) string {
	return fmt.Sprintf("%q %q %q", sender, stripReactionSuffix(body), attachments)
}

// matchReactionGroups keeps reactions on their message when a timestamp group changes.
func matchReactionGroups(ctx context.Context, st *store.Store, threadKey, prefix string, thread *Thread, keys []string, groups map[string][]keyReactionEntry) error {
	incoming := map[string][]int{}
	for i, m := range thread.Messages {
		class := messageClass(thread.Format, m.SentAt, "", "", nil)
		incoming[class] = append(incoming[class], i)
	}
	for class, indexes := range incoming {
		old := groups[class]
		if len(old) == 0 {
			continue
		}
		if len(old) == 1 && len(indexes) == 1 {
			body, err := st.GetMessageBodyText(ctx, old[0].id)
			if err != nil {
				return fmt.Errorf("read stored message body: %w", err)
			}
			m := thread.Messages[indexes[0]]
			var attachments []string
			for _, a := range m.Attachments {
				attachments = append(attachments, a.URI)
			}
			var bodyExists bool
			if err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT EXISTS (SELECT 1 FROM message_bodies WHERE message_id = ?)`), old[0].id).Scan(&bodyExists); err != nil {
				return fmt.Errorf("check stored message body: %w", err)
			}
			if (bodyExists && stripReactionSuffix(body) != stripReactionSuffix(m.Body)) || (!bodyExists && old[0].snippet != buildSnippet(m.Body)) || (m.SenderName != "" && old[0].sender != "" && old[0].sender != m.SenderName) || (!old[0].unknownAttachments && !slices.Equal(old[0].attachments, attachments)) {
				return fmt.Errorf("ambiguous Messenger messages at %s", class)
			}
			keys[indexes[0]] = old[0].key
			continue
		}
		allOld := old
		oldEvidence, newEvidence := map[string][]int{}, map[string][]int{}
		for i := range old {
			body, err := st.GetMessageBodyText(ctx, old[i].id)
			if err != nil {
				return fmt.Errorf("read stored message body: %w", err)
			}
			old[i].body = body
			evidence := messageEvidence(old[i].sender, body, old[i].attachments)
			oldEvidence[evidence] = append(oldEvidence[evidence], i)
		}
		for _, i := range indexes {
			m := thread.Messages[i]
			var attachments []string
			for _, attachment := range m.Attachments {
				attachments = append(attachments, attachment.URI)
			}
			evidence := messageEvidence(m.SenderName, m.Body, attachments)
			newEvidence[evidence] = append(newEvidence[evidence], i)
		}
		usedOld, usedNew := map[int]bool{}, map[int]bool{}
		for evidence, newIndexes := range newEvidence {
			oldIndexes := oldEvidence[evidence]
			if len(oldIndexes) == 1 && len(newIndexes) == 1 {
				i, j := newIndexes[0], oldIndexes[0]
				keys[i], usedNew[i], usedOld[j] = old[j].key, true, true
			}
		}
		var unmatchedOld []keyReactionEntry
		for i, m := range old {
			if !usedOld[i] {
				unmatchedOld = append(unmatchedOld, m)
			}
		}
		var unmatchedNew []int
		for _, i := range indexes {
			if !usedNew[i] {
				unmatchedNew = append(unmatchedNew, i)
			}
		}
		old, indexes = unmatchedOld, unmatchedNew
		if len(old) > 0 && len(indexes) > 0 {
			// Reactions can distinguish duplicates only when the message evidence agrees.
			var evidence string
			for _, m := range old {
				next := messageEvidence(m.sender, m.body, m.attachments)
				if evidence != "" && evidence != next {
					return fmt.Errorf("ambiguous Messenger messages at %s", class)
				}
				evidence = next
			}
			for _, i := range indexes {
				m := thread.Messages[i]
				var attachments []string
				for _, attachment := range m.Attachments {
					attachments = append(attachments, attachment.URI)
				}
				if messageEvidence(m.SenderName, m.Body, attachments) != evidence {
					return fmt.Errorf("ambiguous Messenger messages at %s", class)
				}
			}
		}
		oldByReaction, newByReaction := map[string][]int{}, map[string][]int{}
		for i, m := range old {
			if len(m.reactions) == 0 && m.body != stripReactionSuffix(m.body) {
				continue
			}
			slices.Sort(m.reactions)
			signature := fmt.Sprint(m.reactions)
			oldByReaction[signature] = append(oldByReaction[signature], i)
		}
		for _, i := range indexes {
			var reactions []string
			for _, r := range thread.Messages[i].Reactions {
				reactions = append(reactions, fmt.Sprintf("%q %q", Address(r.Actor).Email, r.Reaction))
			}
			slices.Sort(reactions)
			signature := fmt.Sprint(reactions)
			newByReaction[signature] = append(newByReaction[signature], i)
		}
		used, matched := map[int]bool{}, map[int]bool{}
		for signature, indexes := range newByReaction {
			candidates := oldByReaction[signature]
			if len(indexes) == 1 && len(candidates) == 1 {
				i, j := indexes[0], candidates[0]
				keys[i], matched[i], used[j] = old[j].key, true, true
			}
		}
		// A body written before its reactions records which message was interrupted.
		for j, m := range old {
			if used[j] || len(m.reactions) != 0 || m.body == stripReactionSuffix(m.body) {
				continue
			}
			duplicates := 0
			for k, other := range old {
				if !used[k] && other.body == m.body {
					duplicates++
				}
			}
			if duplicates != 1 {
				continue
			}
			var candidate, count int
			for _, i := range indexes {
				if !matched[i] && thread.Messages[i].Body == m.body {
					candidate, count = i, count+1
				}
			}
			if count == 1 {
				keys[candidate], matched[candidate], used[j] = m.key, true, true
			}
		}
		var remainingOld, remainingNew []int
		for i := range old {
			if !used[i] {
				remainingOld = append(remainingOld, i)
			}
		}
		for _, i := range indexes {
			if !matched[i] {
				remainingNew = append(remainingNew, i)
			}
		}
		// Equal-size replays can finish interrupted rows or retain identical reactions.
		if len(old) == len(indexes) && len(remainingOld) > 1 && len(oldByReaction) == 1 && len(newByReaction) == 1 && len(newByReaction[fmt.Sprint(old[0].reactions)]) > 0 {
			for i, j := range remainingOld {
				keys[remainingNew[i]] = old[j].key
			}
			continue
		}
		if len(remainingOld) == 1 && len(remainingNew) == 1 {
			keys[remainingNew[0]] = old[remainingOld[0]].key
			continue
		}
		if len(remainingOld) > 0 && len(remainingNew) > 0 {
			return fmt.Errorf("ambiguous Messenger messages at %s", class)
		}
		reserved := map[string]bool{}
		for _, m := range allOld {
			reserved[m.key] = true
		}
		for _, i := range remainingNew {
			for n := 0; ; n++ {
				key := fmt.Sprintf("%s__%sv1-%x-%d", threadKey, prefix, sha256.Sum256([]byte(class)), n)
				if !reserved[key] {
					keys[i] = key
					reserved[key] = true
					break
				}
			}
		}
	}
	return nil
}
