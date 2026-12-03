package fbmessenger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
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

func identityBody(m Message) string {
	if len(m.Reactions) == 0 {
		return m.Body
	}
	return strings.TrimSuffix(m.Body, appendReactionSummary("", m.Reactions))
}

type messageEvidence struct {
	id                          int64
	key, sender, body, identity string
	stamp                       int64
	paths, missing              []string
	incomplete                  bool
}

func incomingEvidence(m Message) messageEvidence {
	e := messageEvidence{sender: m.SenderName, body: m.Body, identity: identityBody(m), stamp: messageStamp(m.SentAt)}
	for _, a := range m.Attachments {
		e.paths = append(e.paths, a.URI)
	}
	sort.Strings(e.paths)
	e.paths = slices.Compact(e.paths)
	return e
}

// archivedEvidence loads only this format family and closes its cursor before reading details.
func archivedEvidence(ctx context.Context, st *store.Store, sourceID, convID int64, prefix, formatPrefix string, messages []Message, participants []Participant) ([]messageEvidence, map[string]bool, error) {
	stamps := make(map[int64]bool)
	for _, m := range messages {
		stamps[messageStamp(m.SentAt)] = true
	}
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT id, source_message_id, sent_at FROM messages WHERE source_id = ? AND conversation_id = ? ORDER BY id`), sourceID, convID)
	if err != nil {
		return nil, nil, fmt.Errorf("find message keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var old []messageEvidence
	reserved := make(map[string]bool)
	for rows.Next() {
		var e messageEvidence
		var sent sql.NullTime
		if err := rows.Scan(&e.id, &e.key, &sent); err != nil {
			_ = rows.Close()
			return nil, nil, fmt.Errorf("scan message key: %w", err)
		}
		suffix, ok := strings.CutPrefix(e.key, prefix)
		if !ok || suffix == "" || (formatPrefix == "" && strings.HasPrefix(suffix, "html_")) {
			continue
		}
		reserved[e.key] = true
		if sent.Valid {
			e.stamp = messageStamp(sent.Time)
		}
		if stamps[e.stamp] {
			old = append(old, e)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, nil, fmt.Errorf("read message keys: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("close message keys: %w", err)
	}
	actors := make(map[string]string)
	for _, p := range participants {
		actors[Address(p.Name).Email] = p.Name
	}
	for _, m := range messages {
		for _, r := range m.Reactions {
			actors[Address(r.Actor).Email] = r.Actor
		}
	}
	for i := range old {
		if err := loadEvidence(ctx, st, &old[i], actors); err != nil {
			return nil, nil, err
		}
	}
	return old, reserved, nil
}

func loadEvidence(ctx context.Context, st *store.Store, e *messageEvidence, actors map[string]string) error {
	var body sql.NullString
	err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), e.id).Scan(&body)
	missingBody := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missingBody {
		return fmt.Errorf("read message body: %w", err)
	}
	e.body, e.identity = body.String, body.String
	var sender sql.NullString
	err = st.DB().QueryRowContext(ctx, st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from' LIMIT 1`), e.id).Scan(&sender)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read message sender: %w", err)
	}
	e.incomplete = missingBody && errors.Is(err, sql.ErrNoRows)
	e.sender = sender.String
	if err := loadEvidenceAttachments(ctx, st, e); err != nil {
		return err
	}
	return loadEvidenceReactions(ctx, st, e, actors)
}

func loadEvidenceAttachments(ctx context.Context, st *store.Store, e *messageEvidence) error {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT COALESCE(source_attachment_id, ''), COALESCE(filename, '') FROM attachments WHERE message_id = ?`), e.id)
	if err != nil {
		return fmt.Errorf("read message attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path, name string
		if err := rows.Scan(&path, &name); err != nil {
			return fmt.Errorf("read message attachment: %w", err)
		}
		if path == "" {
			e.missing = append(e.missing, name)
		} else {
			e.paths = append(e.paths, path)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read message attachments: %w", err)
	}
	sort.Strings(e.paths)
	sort.Strings(e.missing)
	e.paths, e.missing = slices.Compact(e.paths), slices.Compact(e.missing)
	return nil
}

func loadEvidenceReactions(ctx context.Context, st *store.Store, e *messageEvidence, actors map[string]string) error {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT r.reaction_value, COALESCE(p.display_name, ''), COALESCE(p.email_address, '') FROM reactions r JOIN participants p ON p.id = r.participant_id WHERE r.message_id = ? ORDER BY r.id`), e.id)
	if err != nil {
		return fmt.Errorf("read message reactions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var reactions []Reaction
	for rows.Next() {
		var r Reaction
		var email string
		if err := rows.Scan(&r.Reaction, &r.Actor, &email); err != nil {
			return fmt.Errorf("read message reaction: %w", err)
		}
		if r.Actor == "" {
			r.Actor = actors[email]
		}
		if r.Actor == "" {
			return nil
		}
		reactions = append(reactions, r)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read message reactions: %w", err)
	}
	if len(reactions) > 0 {
		e.identity = strings.TrimSuffix(e.body, appendReactionSummary("", reactions))
	}
	return nil
}

func attachmentSubset(old, incoming messageEvidence) bool {
	for _, path := range old.paths {
		if !slices.Contains(incoming.paths, path) {
			return false
		}
	}
	for _, name := range old.missing {
		found := false
		for _, path := range incoming.paths {
			if filepath.Base(path) == name {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func samePaths(old, incoming messageEvidence) bool {
	return len(old.paths)+len(old.missing) == len(incoming.paths) && attachmentSubset(old, incoming)
}

func sameClass(old, incoming messageEvidence) bool {
	return !old.incomplete && old.stamp == incoming.stamp && old.sender == incoming.sender && old.identity == incoming.identity && samePaths(old, incoming)
}

// matchMessages keeps exact evidence first, then accepts only mutually unique changes.
func matchMessages(old []messageEvidence, messages []Message, prefix string, reserved map[string]bool) []string {
	incoming := make([]messageEvidence, len(messages))
	keys := make([]string, len(messages))
	oldGroups := make(map[int64][]messageEvidence)
	incomingGroups := make(map[int64][]int)
	senders := make(map[string]bool)
	for _, message := range old {
		oldGroups[message.stamp] = append(oldGroups[message.stamp], message)
	}
	for i, message := range messages {
		incoming[i] = incomingEvidence(message)
		incomingGroups[incoming[i].stamp] = append(incomingGroups[incoming[i].stamp], i)
		senders[message.SenderName] = true
	}
	for stamp, indexes := range incomingGroups {
		group := make([]messageEvidence, len(indexes))
		for i, index := range indexes {
			group[i] = incoming[index]
		}
		matched := matchTimestamp(oldGroups[stamp], group, senders)
		for i, index := range indexes {
			keys[index] = matched[i]
		}
	}
	for i, m := range incoming {
		if keys[i] != "" {
			continue
		}
		for ordinal := 0; ; ordinal++ {
			key := fmt.Sprintf("%sv1:%d-%d", prefix, m.stamp, ordinal)
			if !reserved[key] {
				keys[i], reserved[key] = key, true
				break
			}
		}
	}
	return keys
}

func matchTimestamp(old, incoming []messageEvidence, senders map[string]bool) []string {
	keys := make([]string, len(incoming))
	used := make([]bool, len(old))
	for i, m := range incoming {
		for j, o := range old {
			if !used[j] && !o.incomplete && m.stamp == o.stamp && m.sender == o.sender && m.body == o.body && samePaths(o, m) {
				keys[i], used[j] = o.key, true
				break
			}
		}
	}
	for i, m := range incoming {
		if keys[i] != "" {
			continue
		}
		var matches []int
		for j, o := range old {
			if sameClass(o, m) {
				matches = append(matches, j)
			}
		}
		if len(matches) != 1 || used[matches[0]] {
			continue
		}
		count := 0
		for _, other := range incoming {
			if sameClass(old[matches[0]], other) {
				count++
			}
		}
		if count == 1 {
			keys[i], used[matches[0]] = old[matches[0]].key, true
		}
	}
	matchUniqueChanges(old, incoming, keys, used, senders)
	return keys
}

func matchUniqueChanges(old, incoming []messageEvidence, keys []string, used []bool, senders map[string]bool) {
	candidates := make([][]int, len(incoming))
	uses := make([]int, len(old))
	for i, m := range incoming {
		if keys[i] != "" {
			continue
		}
		for j, o := range old {
			if used[j] || o.stamp != m.stamp || !attachmentSubset(o, m) {
				continue
			}
			if !o.incomplete && o.sender != m.sender && m.sender != "" && senders[o.sender] {
				continue
			}
			if !o.incomplete && o.sender != m.sender && o.identity != m.identity {
				continue
			}
			if ambiguousClass(old, incoming, o, m) {
				continue
			}
			candidates[i] = append(candidates[i], j)
			uses[j]++
		}
	}
	for i, choices := range candidates {
		if len(choices) == 1 && uses[choices[0]] == 1 {
			j := choices[0]
			keys[i], used[j] = old[j].key, true
		}
	}
}

func ambiguousClass(old, incoming []messageEvidence, o, m messageEvidence) bool {
	oldCount, incomingCount := 0, 0
	for _, item := range old {
		if item.stamp == o.stamp && item.sender == o.sender && item.identity == o.identity && slices.Equal(item.paths, o.paths) && slices.Equal(item.missing, o.missing) {
			oldCount++
		}
	}
	for _, item := range incoming {
		if item.stamp == m.stamp && item.sender == m.sender && item.identity == m.identity && slices.Equal(item.paths, m.paths) {
			incomingCount++
		}
	}
	return oldCount > 1 || incomingCount > 1
}
