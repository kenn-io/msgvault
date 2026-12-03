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
	id                int64
	key               string
	index             uint64
	stamp             int64
	sender            string
	body              string
	rawBody           string
	attachments       []Attachment
	attachmentDetails duplicateDetails
	missingPath       bool
	legacy            bool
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
		return readLegacyIdentity(ctx, st, message)
	}
	return nil
}

func readLegacyIdentity(ctx context.Context, st *store.Store, message *archivedMessage) error {
	var err error
	message.body, err = legacyIdentityBody(ctx, st, message.id, message.body)
	if err != nil {
		return err
	}
	details, err := storedDuplicateDetails(ctx, st, message.id)
	message.attachmentDetails, message.missingPath = details, details.missingPath
	for _, path := range details.paths {
		message.attachments = append(message.attachments, Attachment{Filename: path})
	}
	return err
}

func legacyMatchKey(stamp int64, sender, body string, attachments []Attachment) string {
	text := identityText(Message{Body: "[photo]", Attachments: attachments})
	return contentKey(stamp, sender, body+strings.TrimPrefix(text, "[photo]"))
}

func legacyIdentityBody(ctx context.Context, st *store.Store, messageID int64, body string) (string, error) {
	index := strings.LastIndex(body, "\n\n[reacted: ")
	if index < 0 || !strings.HasSuffix(body, "]") {
		return body, nil
	}
	var reactions int
	if err := st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), messageID).Scan(&reactions); err != nil {
		return "", fmt.Errorf("count legacy reactions: %w", err)
	}
	if reactions > 0 {
		body = body[:index]
	}
	return body, nil
}

func contentKeySuffix(s string) bool {
	return len(s) > 33 && s[32] == '-' && strings.Trim(s[:32], "0123456789abcdef") == "" && strings.Trim(s[33:], "0123456789") == "" && s[33:] != ""
}

func senderlessMessageKey(ctx context.Context, st *store.Store, archived []archivedMessage, claimed map[string]bool, prefix string, message Message, identity, fallback string) (string, error) {
	return matchSenderlessDetails(ctx, st, archived, claimed, prefix, message, identity, fallback)
}

func matchSenderlessDetails(ctx context.Context, st *store.Store, archived []archivedMessage, claimed map[string]bool, prefix string, message Message, identity, fallback string) (string, error) {
	var match string
	incoming := incomingDuplicateDetails(message)
	for _, candidate := range archived {
		suffix := strings.TrimPrefix(candidate.key, prefix)
		key := contentKey(candidate.stamp, candidate.sender, identity)
		if claimed[candidate.key] || candidate.stamp != messageStamp(message.SentAt) || !strings.HasPrefix(suffix, key+"-") {
			continue
		}
		details, err := storedDuplicateDetails(ctx, st, candidate.id)
		if err != nil {
			return "", err
		}
		if !attachmentSubset(details, incoming.paths) {
			continue
		}
		if match != "" {
			return fallback, nil
		}
		match = candidate.key
	}
	if match == "" {
		match = fallback
	}
	return match, nil
}

// duplicateMessageKeys assigns existing rows only when their stored details match.
func duplicateMessageKeys(ctx context.Context, st *store.Store, prefix string, archived []archivedMessage, messages []Message, existing map[string]bool) (map[int]string, error) {
	oldGroups := groupArchivedKeys(archived, prefix)
	newGroups := groupIncomingKeys(messages)
	assigned := make(map[int]string)
	for key, indexes := range newGroups {
		old := oldGroups[key]
		if len(old) == 0 {
			continue
		}
		if len(old) == 1 && len(indexes) == 1 {
			id, err := singleMessageKey(ctx, st, old[0], messages[indexes[0]], prefix, key, existing)
			if err != nil {
				return nil, err
			}
			assigned[indexes[0]] = id
			continue
		}
		type candidate struct {
			key     string
			details duplicateDetails
		}
		var candidates []candidate
		for _, message := range old {
			details, err := storedDuplicateDetails(ctx, st, message.id)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, candidate{key: message.key, details: details})
		}
		used := make(map[int]bool)
		allocated := make(map[string]bool)
		// Prefer the exact stored body, including any reaction summary.
		for _, i := range indexes {
			details := incomingDuplicateDetails(messages[i])
			for j, candidate := range candidates {
				if !used[j] && candidate.details.body == details.body && slices.Equal(candidate.details.paths, details.paths) {
					assigned[i], allocated[candidate.key], used[j] = candidate.key, true, true
					break
				}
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
	return assignCrossPhotoKeys(ctx, st, prefix, archived, messages, existing, assigned)
}

func assignCrossPhotoKeys(ctx context.Context, st *store.Store, prefix string, archived []archivedMessage, messages []Message, existing map[string]bool, assigned map[int]string) (map[int]string, error) {
	claimed := preclaimMessageKeys(messages, prefix, existing, assigned)
	byStamp := make(map[int64][]archivedMessage)
	for _, candidate := range archived {
		if !candidate.legacy && !claimed[candidate.key] && contentKeySuffix(strings.TrimPrefix(candidate.key, prefix)) {
			byStamp[candidate.stamp] = append(byStamp[candidate.stamp], candidate)
		}
	}
	pairs := make(map[int][]string)
	uses := make(map[string]int)
	for i, message := range messages {
		if identityBody(message) != "[photo]" || existing[assigned[i]] {
			continue
		}
		for _, candidate := range byStamp[messageStamp(message.SentAt)] {
			if message.SenderName != "" && candidate.sender != message.SenderName {
				continue
			}
			details, err := storedDuplicateDetails(ctx, st, candidate.id)
			if err != nil {
				return nil, err
			}
			body, err := legacyIdentityBody(ctx, st, candidate.id, details.body)
			if err != nil {
				return nil, err
			}
			if body == "[photo]" && len(details.paths) > 0 && attachmentSubset(details, incomingDuplicateDetails(message).paths) {
				pairs[i] = append(pairs[i], candidate.key)
				uses[candidate.key]++
			}
		}
	}
	for i, candidates := range pairs {
		if len(candidates) == 1 && uses[candidates[0]] == 1 {
			assigned[i] = candidates[0]
		}
	}
	return assigned, nil
}

type duplicateDetails struct {
	body         string
	paths        []string
	knownPaths   []string
	missingNames []string
	missingPath  bool
}

func storedDuplicateDetails(ctx context.Context, st *store.Store, messageID int64) (duplicateDetails, error) {
	var details duplicateDetails
	body, err := st.GetMessageBodyText(ctx, messageID)
	if err != nil {
		return details, fmt.Errorf("read message body: %w", err)
	}
	details.body = body
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT COALESCE(filename, ''), COALESCE(source_attachment_id, '') FROM attachments WHERE message_id = ?`), messageID)
	if err != nil {
		return details, fmt.Errorf("read message attachments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name, path string
		if err := rows.Scan(&name, &path); err != nil {
			return details, fmt.Errorf("read message attachment: %w", err)
		}
		details.paths = append(details.paths, details.sourcePath(name, path))
	}
	if err := rows.Err(); err != nil {
		return details, fmt.Errorf("read message attachments: %w", err)
	}
	if err := rows.Close(); err != nil {
		return details, fmt.Errorf("close message attachments: %w", err)
	}
	sort.Strings(details.paths)
	return details, nil
}

func (details *duplicateDetails) sourcePath(name, path string) string {
	return details.recordPath(name, path)
}

func (details *duplicateDetails) recordPath(name, path string) string {
	if path == "" {
		details.missingPath = true
		details.missingNames = append(details.missingNames, name)
		return name
	}
	details.knownPaths = append(details.knownPaths, path)
	return path
}

func attachmentSubset(stored duplicateDetails, incoming []string) bool {
	for _, path := range stored.knownPaths {
		if !slices.Contains(incoming, path) {
			return false
		}
	}
	for _, name := range stored.missingNames {
		found := false
		for _, path := range incoming {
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

func groupArchivedKeys(archived []archivedMessage, prefix string) map[string][]archivedMessage {
	groups := make(map[string][]archivedMessage)
	for _, message := range archived {
		suffix, ok := strings.CutPrefix(message.key, prefix)
		if ok && contentKeySuffix(suffix) {
			groups[suffix[:32]] = append(groups[suffix[:32]], message)
		}
	}
	return groups
}

func groupIncomingKeys(messages []Message) map[string][]int {
	groups := make(map[string][]int)
	for i, message := range messages {
		key := contentKey(messageStamp(message.SentAt), message.SenderName, identityText(message))
		groups[key] = append(groups[key], i)
	}
	return groups
}

func singleMessageKey(ctx context.Context, st *store.Store, old archivedMessage, message Message, prefix, key string, existing map[string]bool) (string, error) {
	details, err := storedDuplicateDetails(ctx, st, old.id)
	if err != nil {
		return "", err
	}
	if attachmentSubset(details, incomingDuplicateDetails(message).paths) {
		return old.key, nil
	}
	for ordinal := 1; ; ordinal++ {
		id := fmt.Sprintf("%s%s-%d", prefix, key, ordinal)
		if !existing[id] {
			return id, nil
		}
	}
}

func incomingDuplicateDetails(message Message) duplicateDetails {
	details := duplicateDetails{body: message.Body}
	for _, attachment := range message.Attachments {
		details.paths = append(details.paths, attachment.URI)
	}
	sort.Strings(details.paths)
	details.paths = slices.Compact(details.paths)
	return details
}

type legacyKeyMatches struct {
	keys, exactKeys         map[string][]string
	fallback, fallbackExact map[string][]string
	ordinals, exactOrdinals map[string]int
	claimed                 map[string]bool
	subsetGroups            map[string][]archivedMessage
	incomingCounts          map[string]int
}

func newLegacyKeyMatches(archived []archivedMessage, incoming []Message) *legacyKeyMatches {
	return buildLegacyKeyMatches(archived, incoming)
}

func buildLegacyKeyMatches(archived []archivedMessage, incoming []Message) *legacyKeyMatches {
	matches := &legacyKeyMatches{
		keys: make(map[string][]string), exactKeys: make(map[string][]string),
		fallback: make(map[string][]string), fallbackExact: make(map[string][]string),
		ordinals: make(map[string]int), exactOrdinals: make(map[string]int), claimed: make(map[string]bool),
		subsetGroups: make(map[string][]archivedMessage), incomingCounts: make(map[string]int),
	}
	for _, message := range archived {
		if message.legacy {
			matches.add(message)
			key := contentKey(message.stamp, message.sender, message.body)
			matches.subsetGroups[key] = append(matches.subsetGroups[key], message)
		}
	}
	for _, message := range incoming {
		key := contentKey(messageStamp(message.SentAt), message.SenderName, identityBody(message))
		matches.incomingCounts[key]++
	}
	return matches
}

func (matches *legacyKeyMatches) add(message archivedMessage) {
	keys, exactKeys := matches.keys, matches.exactKeys
	if message.missingPath {
		keys, exactKeys = matches.fallback, matches.fallbackExact
	}
	key := legacyMatchKey(message.stamp, message.sender, message.body, message.attachments)
	keys[key] = append(keys[key], message.key)
	key = legacyMatchKey(message.stamp, message.sender, message.rawBody, message.attachments)
	exactKeys[key] = append(exactKeys[key], message.key)
}

type legacyMatchGroup struct {
	key      string
	keys     map[string][]string
	ordinals map[string]int
	unique   bool
}

func (matches *legacyKeyMatches) candidate(message Message) string {
	identity := identityBody(message)
	var paths []Attachment
	for _, attachment := range message.Attachments {
		if attachment.URI != "" {
			attachment.Filename = attachment.URI
		}
		paths = append(paths, attachment)
	}
	stamp := messageStamp(message.SentAt)
	groups := []legacyMatchGroup{
		{legacyMatchKey(stamp, message.SenderName, message.Body, paths), matches.exactKeys, matches.exactOrdinals, false},
		{legacyMatchKey(stamp, message.SenderName, message.Body, message.Attachments), matches.fallbackExact, matches.exactOrdinals, true},
		{legacyMatchKey(stamp, message.SenderName, identity, paths), matches.keys, matches.ordinals, false},
		{legacyMatchKey(stamp, message.SenderName, identity, message.Attachments), matches.fallback, matches.ordinals, true},
	}
	for _, group := range groups {
		keys := group.keys[group.key]
		if group.unique && len(keys) != 1 {
			continue
		}
		for group.ordinals[group.key] < len(keys) && matches.claimed[keys[group.ordinals[group.key]]] {
			group.ordinals[group.key]++
		}
		if group.ordinals[group.key] == len(keys) {
			continue
		}
		oldKey := keys[group.ordinals[group.key]]
		group.ordinals[group.key]++
		return oldKey
	}
	return matches.subsetCandidate(message)
}

func (matches *legacyKeyMatches) subsetCandidate(message Message) string {
	key := contentKey(messageStamp(message.SentAt), message.SenderName, identityBody(message))
	group := matches.subsetGroups[key]
	if len(group) != 1 || matches.incomingCounts[key] != 1 || matches.claimed[group[0].key] {
		return ""
	}
	if !attachmentSubset(group[0].attachmentDetails, incomingDuplicateDetails(message).paths) {
		return ""
	}
	return group[0].key
}

func (matches *legacyKeyMatches) migrate(ctx context.Context, st *store.Store, sourceID, convID int64, srcMsgID string, message Message) error {
	oldKey := matches.candidate(message)
	if oldKey == "" {
		return nil
	}
	if err := st.MigrateSourceMessageID(ctx, sourceID, convID, oldKey, srcMsgID); err != nil {
		return fmt.Errorf("migrate message key: %w", err)
	}
	matches.claimed[oldKey] = true
	return nil
}

func preclaimMessageKeys(messages []Message, prefix string, existing map[string]bool, assigned map[int]string) map[string]bool {
	claimed := make(map[string]bool)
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
