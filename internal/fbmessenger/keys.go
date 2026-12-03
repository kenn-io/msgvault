package fbmessenger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

var messageKeySuffix = regexp.MustCompile(`^(?:[0-9]+|m-?[0-9]+-[0-9]+)$`)

type archivedMessage struct {
	id                          int64
	key                         string
	stamp                       int64
	sender, body, base, snippet string
	bodyFound, baseFound        bool
	attachmentCount             int
	paths, reactions            []string
}

type messageBucket struct {
	stamp int64
	body  string
}

func messageStamp(sentAt time.Time) int64 {
	if sentAt.IsZero() {
		return 0
	}
	return sentAt.UnixMilli()
}

func normalizeAttachmentPath(path, threadDir string) string {
	path = filepath.ToSlash(path)
	if threadDir != "" {
		for _, root := range messagesRootCandidates("") {
			if relative, ok := strings.CutPrefix(path, filepath.ToSlash(filepath.Join(root, threadDir))+"/"); ok {
				return relative
			}
		}
	}
	return path
}

func messagePaths(m Message, threadDir string) []string {
	var paths []string
	for _, attachment := range m.Attachments {
		paths = append(paths, normalizeAttachmentPath(attachment.URI, threadDir))
	}
	slices.Sort(paths)
	return paths
}

func loadArchivedMessages(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, threadDir string, messages []Message) ([]archivedMessage, map[string]bool, error) {
	stamps := make(map[int64]bool)
	for _, message := range messages {
		stamps[messageStamp(message.SentAt)] = true
	}
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT id, source_message_id, sent_at, COALESCE(snippet, ''), COALESCE(attachment_count, 0) FROM messages WHERE source_id = ? AND conversation_id = ?`), sourceID, convID)
	if err != nil {
		return nil, nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var old []archivedMessage
	occupied := make(map[string]bool)
	for rows.Next() {
		var o archivedMessage
		var sent sql.NullTime
		if err := rows.Scan(&o.id, &o.key, &sent, &o.snippet, &o.attachmentCount); err != nil {
			return nil, nil, fmt.Errorf("scan message key: %w", err)
		}
		suffix, ok := strings.CutPrefix(o.key, prefix)
		if !ok || !messageKeySuffix.MatchString(suffix) {
			continue
		}
		occupied[o.key] = true
		if sent.Valid {
			o.stamp = messageStamp(sent.Time)
		}
		if stamps[o.stamp] {
			old = append(old, o)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("read message keys: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close message keys: %w", err)
	}
	for i := range old {
		var body sql.NullString
		err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), old[i].id).Scan(&body)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("read message body: %w", err)
		}
		old[i].body, old[i].bodyFound = body.String, err == nil
	}
	for start := 0; start < len(old); start += 200 {
		if err := loadArchivedEvidence(ctx, st, old[start:min(start+200, len(old))], threadDir); err != nil {
			return nil, nil, err
		}
	}
	return old, occupied, nil
}

func loadArchivedEvidence(ctx context.Context, st *store.Store, old []archivedMessage, threadDir string) error {
	args := make([]any, 0, 3*len(old))
	byID := make(map[int64]*archivedMessage, len(old))
	for i := range old {
		byID[old[i].id] = &old[i]
	}
	for range 3 {
		for i := range old {
			args = append(args, old[i].id)
		}
	}
	ids := "(" + strings.TrimSuffix(strings.Repeat("?,", len(old)), ",") + ")"
	q := `SELECT m.id, 0, COALESCE(NULLIF((SELECT display_name FROM message_recipients WHERE message_id=m.id AND recipient_type='from' LIMIT 1), ''), p.display_name, ''), '', '', 0 FROM messages m LEFT JOIN participants p ON p.id=m.sender_id WHERE m.id IN ` + ids + `
		UNION ALL SELECT a.message_id, 1, COALESCE(a.source_attachment_id, ''), '', '', 0 FROM attachments a WHERE a.message_id IN ` + ids + `
		UNION ALL SELECT r.message_id, 2, r.reaction_value, COALESCE(p.email_address, ''), COALESCE(p.display_name, ''), r.id FROM reactions r JOIN participants p ON p.id=r.participant_id WHERE r.message_id IN ` + ids + ` ORDER BY 1, 2, 6`
	rows, err := st.DB().QueryContext(ctx, st.Rebind(q), args...)
	if err != nil {
		return fmt.Errorf("read archived evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	savedReactions := make(map[int64][]Reaction)
	for rows.Next() {
		var id, sequence int64
		var kind int
		var value, actor, actorName string
		if err := rows.Scan(&id, &kind, &value, &actor, &actorName, &sequence); err != nil {
			return fmt.Errorf("scan archived evidence: %w", err)
		}
		switch kind {
		case 0:
			byID[id].sender = value
		case 1:
			byID[id].paths = append(byID[id].paths, normalizeAttachmentPath(value, threadDir))
		case 2:
			byID[id].reactions = append(byID[id].reactions, value+"\x00"+actor)
			if actorName == "" {
				actorName = reactionActor(byID[id].body, value, actor)
			}
			savedReactions[id] = append(savedReactions[id], Reaction{Reaction: value, Actor: actorName})
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read archived evidence: %w", err)
	}
	for i := range old {
		slices.Sort(old[i].paths)
		slices.Sort(old[i].reactions)
		body := old[i].body
		if suffix := strings.LastIndex(body, "\n\n[reacted: "); suffix >= 0 {
			body = body[:suffix]
		}
		suffix := strings.TrimPrefix(old[i].body, body)
		var present []Reaction
		for _, r := range savedReactions[old[i].id] {
			if strings.Contains(suffix, fmt.Sprintf("%s (%s)", r.Reaction, r.Actor)) {
				present = append(present, r)
			}
		}
		if len(present) > 0 && appendReactionSummary(body, present) == old[i].body {
			old[i].base, old[i].baseFound = body, true
		}
	}
	return nil
}

func reactionActor(body, value, email string) string {
	if i := strings.LastIndex(body, "\n\n[reacted: "); i >= 0 {
		body = body[i:]
	} else {
		return ""
	}
	marker := value + " ("
	for body != "" {
		_, tail, ok := strings.Cut(body, marker)
		if !ok {
			break
		}
		for i := range len(tail) {
			if tail[i] == ')' && Address(tail[:i]).Email == email {
				return tail[:i]
			}
		}
		body = tail
	}
	return ""
}

func assignMessageKeys(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, threadDir string, messages []Message) ([]string, error) {
	old, occupied, err := loadArchivedMessages(ctx, st, sourceID, convID, prefix, threadDir, messages)
	if err != nil {
		return nil, err
	}
	keys := make([]string, len(messages))
	used := make([]bool, len(old))
	paths, reactions := make([][]string, len(messages)), make([][]string, len(messages))
	buckets := make(map[messageBucket][]int)
	incoming := make(map[messageBucket][]int)
	incomingByStamp := make(map[int64][]int)
	partialByStamp := make(map[int64][]int)
	for j, o := range old {
		if o.bodyFound {
			buckets[messageBucket{o.stamp, o.body}] = append(buckets[messageBucket{o.stamp, o.body}], j)
			if o.baseFound && o.base != o.body {
				buckets[messageBucket{o.stamp, o.base}] = append(buckets[messageBucket{o.stamp, o.base}], j)
			}
		} else {
			partialByStamp[o.stamp] = append(partialByStamp[o.stamp], j)
		}
	}
	for i, m := range messages {
		stamp := messageStamp(m.SentAt)
		bucket := messageBucket{stamp, m.IdentityBody}
		incoming[bucket] = append(incoming[bucket], i)
		incomingByStamp[stamp] = append(incomingByStamp[stamp], i)
		paths[i] = messagePaths(m, threadDir)
		for _, r := range m.Reactions {
			reactions[i] = append(reactions[i], r.Reaction+"\x00"+Address(r.Actor).Email)
		}
		slices.Sort(reactions[i])
	}
	match := func(i, j, pass int) bool {
		m, o := messages[i], old[j]
		mode, strength := pass/4, pass%4
		if mode == 0 && o.body != m.IdentityBody || mode == 1 && (!o.baseFound || o.base != m.IdentityBody) {
			return false
		}
		pathsMatch := slices.Equal(paths[i], o.paths) || strength == 3 && o.attachmentCount == len(m.Attachments) && pathsSubset(o.paths, paths[i])
		if !pathsMatch || (m.SenderName != o.sender && (strength == 0 || m.SenderName != "")) {
			return false
		}
		return strength == 2 || slices.Equal(reactions[i], o.reactions)
	}
	for pass := range 8 {
		for i, m := range messages {
			if keys[i] != "" {
				continue
			}
			bucket := messageBucket{messageStamp(m.SentAt), m.IdentityBody}
			best, count := -1, 0
			for _, j := range buckets[bucket] {
				if !used[j] && match(i, j, pass) {
					best, count = j, count+1
				}
			}
			if count != 1 {
				continue
			}
			for _, k := range incoming[bucket] {
				if k != i && keys[k] == "" && match(k, best, pass) {
					count++
				}
			}
			if count == 1 {
				keys[i], used[best] = old[best].key, true
			}
		}
	}
	nextOrdinal := make(map[int64]int)
	for i, m := range messages {
		if keys[i] != "" {
			continue
		}
		bucket := messageBucket{messageStamp(m.SentAt), m.IdentityBody}
		ambiguous := false
		for _, j := range buckets[bucket] {
			if !used[j] && (match(i, j, 2) || match(i, j, 6)) {
				ambiguous = true
			}
		}
		// An interrupted write has no body. Reuse it only when its other evidence identifies one message.
		partial := func(k, j int) bool {
			candidate, o := messages[k], old[j]
			suffix := strings.TrimPrefix(o.key, prefix)
			return !used[j] && !o.bodyFound && (strings.HasPrefix(suffix, "m") || o.key == fmt.Sprintf("%s%d", prefix, candidate.Index)) && o.stamp == messageStamp(candidate.SentAt) && o.attachmentCount == len(candidate.Attachments) && (o.sender == "" || candidate.SenderName == "" || o.sender == candidate.SenderName) && (o.snippet == "" || o.snippet == buildSnippet(candidate.Body)) && pathsSubset(o.paths, paths[k])
		}
		best, count := -1, 0
		for _, j := range partialByStamp[bucket.stamp] {
			if partial(i, j) {
				best, count = j, count+1
			}
		}
		if count == 1 {
			for _, k := range incomingByStamp[bucket.stamp] {
				if k != i && keys[k] == "" && partial(k, best) {
					count++
				}
			}
		}
		if count == 1 && !ambiguous {
			keys[i], used[best] = old[best].key, true
		} else if count > 0 {
			ambiguous = true
		}
		if keys[i] != "" || ambiguous {
			continue
		}
		for n := nextOrdinal[bucket.stamp]; ; n++ {
			key := fmt.Sprintf("%sm%d-%d", prefix, bucket.stamp, n)
			if !occupied[key] {
				keys[i], occupied[key] = key, true
				nextOrdinal[bucket.stamp] = n + 1
				break
			}
		}
	}
	return keys, nil
}

func pathsSubset(saved, incoming []string) bool {
	remaining := slices.Clone(incoming)
	for _, path := range saved {
		i := slices.Index(remaining, path)
		if i < 0 {
			return false
		}
		remaining = slices.Delete(remaining, i, i+1)
	}
	return true
}
