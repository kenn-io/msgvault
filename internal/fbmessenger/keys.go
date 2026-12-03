package fbmessenger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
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

const contentKeyVersion = "v1:"

type archivedMessage struct {
	id              int64
	key             string
	index           uint64
	stamp           int64
	sender          string
	body            string
	legacy          bool
	paths           []string
	names           []string
	bodyFound       bool
	attachmentCount int
}

func archivedMessages(ctx context.Context, st *store.Store, sourceID, convID int64, prefix string) ([]archivedMessage, error) {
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
		} else if !contentKeySuffix(suffix) {
			if !strings.HasSuffix(prefix, "html_") && strings.HasPrefix(suffix, "html_") {
				continue
			}
			return nil, fmt.Errorf("unknown message key: %s", r.key)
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
		var body, sender sql.NullString
		err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), old[i].id).Scan(&body)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("read message body: %w", err)
		}
		old[i].body = body.String
		old[i].bodyFound = err == nil
		err = st.DB().QueryRowContext(ctx, st.Rebind(`SELECT display_name FROM message_recipients WHERE message_id = ? AND recipient_type = 'from' LIMIT 1`), old[i].id).Scan(&sender)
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

func loadArchivedAttachments(ctx context.Context, st *store.Store, message *archivedMessage) error {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT COALESCE(source_attachment_id, ''), COALESCE(filename, '') FROM attachments WHERE message_id = ? ORDER BY source_attachment_id, filename`), message.id)
	if err != nil {
		return fmt.Errorf("read archived attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var path, name string
		if err := rows.Scan(&path, &name); err != nil {
			return fmt.Errorf("scan archived attachment: %w", err)
		}
		if path == "" {
			message.names = append(message.names, name)
		} else {
			message.paths = append(message.paths, path)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read archived attachments: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close archived attachments: %w", err)
	}
	return nil
}

func contentKeySuffix(s string) bool {
	s, ok := strings.CutPrefix(s, contentKeyVersion)
	if !ok {
		return false
	}
	return len(s) > 33 && s[32] == '-' && strings.Trim(s[:32], "0123456789abcdef") == "" && strings.Trim(s[33:], "0123456789") == "" && s[33:] != ""
}

// assignMessageKeys first pairs exact evidence, then only mutually unique partial evidence.
func assignMessageKeys(ctx context.Context, messages []Message, old []archivedMessage, prefix string) ([]string, []string, error) {
	keys := make([]string, len(messages))
	legacy := make([]string, len(messages))
	used := make([]bool, len(old))
	type identity struct {
		stamp int64
		hash  string
	}
	occupied := make(map[string]bool)
	oldByIdentity := make(map[identity][]int)
	oldByBody := make(map[identity][]int)
	oldBySender := make(map[identity][]int)
	legacyByIdentity := make(map[identity][]int)
	for j, o := range old {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		occupied[o.key] = true
		oldBySender[identity{o.stamp, o.sender}] = append(oldBySender[identity{o.stamp, o.sender}], j)
		if o.legacy {
			id := identity{o.stamp, contentKey(o.stamp, o.sender, o.body)}
			legacyByIdentity[id] = append(legacyByIdentity[id], j)
		} else {
			suffix := strings.TrimPrefix(o.key, prefix)
			if contentKeySuffix(suffix) {
				id := identity{o.stamp, strings.TrimPrefix(suffix, contentKeyVersion)[:32]}
				oldByIdentity[id] = append(oldByIdentity[id], j)
				bodyID := identity{o.stamp, o.body}
				oldByBody[bodyID] = append(oldByBody[bodyID], j)
			}
		}
	}
	paths := make([][]string, len(messages))
	hashes := make([]string, len(messages))
	incomingByIdentity := make(map[identity][]int)
	incomingByBody := make(map[identity][]int)
	unnamedByBody := make(map[identity][]int)
	incomingBySender := make(map[identity][]int)
	incomingByStamp := make(map[int64]bool)
	for i, m := range messages {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		stamp := messageStamp(m.SentAt)
		incomingBySender[identity{stamp, m.SenderName}] = append(incomingBySender[identity{stamp, m.SenderName}], i)
		incomingByStamp[stamp] = true
		hashes[i] = contentKey(stamp, m.SenderName, m.IdentityBody)
		id := identity{stamp, hashes[i]}
		incomingByIdentity[id] = append(incomingByIdentity[id], i)
		bodyID := identity{stamp, contentKey(stamp, m.SenderName, m.Body)}
		incomingByBody[bodyID] = append(incomingByBody[bodyID], i)
		if m.SenderName == "" {
			id := identity{stamp, m.Body}
			unnamedByBody[id] = append(unnamedByBody[id], i)
		}
		for _, a := range m.Attachments {
			paths[i] = append(paths[i], a.URI)
		}
		slices.Sort(paths[i])
		paths[i] = slices.Compact(paths[i])
	}
	for _, o := range old {
		if o.legacy && !o.bodyFound && (len(incomingBySender[identity{o.stamp, o.sender}]) > 0 || o.sender == "" && incomingByStamp[o.stamp]) {
			return nil, nil, errors.New("incomplete positional message")
		}
	}
	candidate := func(i, j, mode int) bool {
		m, o := messages[i], old[j]
		if used[j] || o.stamp != messageStamp(m.SentAt) {
			return false
		}
		if o.legacy {
			if !o.bodyFound || o.sender != m.SenderName || o.body != m.Body {
				return false
			}
		} else if !strings.HasPrefix(o.key, prefix+contentKeyVersion+hashes[i]+"-") && (m.SenderName != "" || o.body != m.Body) {
			return false
		}
		switch mode {
		case 0:
			return o.bodyFound && o.body == m.Body && len(o.names) == 0 && slices.Equal(o.paths, paths[i])
		case 1:
			return !o.legacy && o.bodyFound && len(o.names) == 0 && slices.Equal(o.paths, paths[i])
		case 2:
			if len(o.names) == 0 {
				return false
			}
			names := append([]string(nil), o.names...)
			for _, path := range o.paths {
				names = append(names, filepath.Base(path))
			}
			incoming := make([]string, 0, len(paths[i]))
			for _, path := range paths[i] {
				incoming = append(incoming, filepath.Base(path))
			}
			slices.Sort(names)
			slices.Sort(incoming)
			return slices.Equal(slices.Compact(names), slices.Compact(incoming))
		case 3:
			if !o.bodyFound || len(o.names) != 0 || o.attachmentCount != len(m.Attachments) || len(o.paths) >= len(paths[i]) || o.body != m.Body {
				return false
			}
			for _, path := range o.paths {
				if !slices.Contains(paths[i], path) {
					return false
				}
			}
			return true
		default:
			return !o.legacy && !o.bodyFound && o.attachmentCount == len(m.Attachments) && len(o.names) == 0 && len(o.paths) == 0
		}
	}
	type exactIdentity struct {
		stamp             int64
		hash, body, paths string
	}
	nextExact := make(map[exactIdentity]int)
	exactCandidates := make(map[exactIdentity][]int)
	ambiguous := make([]bool, len(messages))
	for senderless := range 2 {
		for mode := range 5 {
			for i := range messages {
				if err := ctx.Err(); err != nil {
					return nil, nil, err
				}
				if (messages[i].SenderName == "") != (senderless == 1) {
					continue
				}
				if keys[i] != "" || legacy[i] != "" {
					continue
				}
				matches := []int{}
				stamp := messageStamp(messages[i].SentAt)
				exact := exactIdentity{stamp, hashes[i], messages[i].Body, fmt.Sprintf("%q", paths[i])}
				candidates, cached := exactCandidates[exact]
				if !cached || mode != 0 || senderless != 0 {
					candidates = append([]int(nil), oldByIdentity[identity{stamp, hashes[i]}]...)
					bodyHash := contentKey(stamp, messages[i].SenderName, messages[i].Body)
					candidates = append(candidates, legacyByIdentity[identity{stamp, bodyHash}]...)
					if senderless == 1 {
						candidates = append(candidates, oldByBody[identity{stamp, messages[i].Body}]...)
					}
					slices.Sort(candidates)
					candidates = slices.Compact(candidates)
					if mode == 0 && senderless == 0 {
						exactCandidates[exact] = candidates
					}
				}
				start := 0
				if mode == 0 && senderless == 0 {
					start = nextExact[exact]
				}
				for pos := start; pos < len(candidates); pos++ {
					j := candidates[pos]
					if err := ctx.Err(); err != nil {
						return nil, nil, err
					}
					if candidate(i, j, mode) {
						matches = append(matches, j)
						if mode == 0 && senderless == 0 {
							nextExact[exact] = pos + 1
							break
						}
					}
				}
				if len(matches) == 0 {
					continue
				}
				if mode > 0 || senderless == 1 {
					if len(matches) != 1 {
						ambiguous[i] = true
						continue
					}
					count := 0
					o := old[matches[0]]
					var reverse []int
					if o.legacy {
						reverse = incomingByBody[identity{o.stamp, contentKey(o.stamp, o.sender, o.body)}]
					} else {
						suffix := strings.TrimPrefix(o.key, prefix)
						if contentKeySuffix(suffix) {
							reverse = append([]int(nil), incomingByIdentity[identity{o.stamp, strings.TrimPrefix(suffix, contentKeyVersion)[:32]}]...)
							reverse = append(reverse, unnamedByBody[identity{o.stamp, o.body}]...)
							slices.Sort(reverse)
							reverse = slices.Compact(reverse)
						}
					}
					for _, k := range reverse {
						if err := ctx.Err(); err != nil {
							return nil, nil, err
						}
						if keys[k] == "" && legacy[k] == "" && (senderless == 1 || messages[k].SenderName != "") && candidate(k, matches[0], mode) {
							count++
						}
					}
					if count != 1 {
						ambiguous[i] = true
						continue
					}
				}
				j := matches[0]
				used[j] = true
				if old[j].legacy {
					legacy[i] = old[j].key
				} else {
					keys[i] = old[j].key
				}
			}
		}
	}
	for i, m := range messages {
		if keys[i] != "" || legacy[i] != "" || ambiguous[i] || m.SenderName == "" {
			continue
		}
		id := identity{messageStamp(m.SentAt), m.SenderName}
		matches := oldBySender[id]
		if len(matches) != 1 || len(incomingBySender[id]) != 1 {
			continue
		}
		j := matches[0]
		if !used[j] && old[j].bodyFound && len(old[j].names) == 0 && slices.Equal(old[j].paths, paths[i]) {
			used[j] = true
			if old[j].legacy {
				legacy[i] = old[j].key
			} else {
				keys[i] = old[j].key
			}
		}
	}
	nextOrdinal := make(map[string]int)
	for i := range messages {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if keys[i] != "" || ambiguous[i] && legacy[i] == "" {
			continue
		}
		for n := nextOrdinal[hashes[i]]; ; n++ {
			key := fmt.Sprintf("%s%s%s-%d", prefix, contentKeyVersion, hashes[i], n)
			if !occupied[key] {
				keys[i] = key
				occupied[key] = true
				nextOrdinal[hashes[i]] = n + 1
				break
			}
		}
	}
	return keys, legacy, nil
}
