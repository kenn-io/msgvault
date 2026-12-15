package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type chatQuerier interface {
	contextStatementQuerier
	QueryContext(ctx context.Context, query string, args ...any) (*loggedRows, error)
}

// ChatPairSelection binds an explicit reviewed pair to the evidence in its preview.
type ChatPairSelection struct {
	ArchiveConversationID, LiveConversationID int64
	Fingerprint                               string
}
type ChatDuplicatePair struct {
	ChatPairSelection

	ArchiveTitle, LiveTitle                             string
	Matched, Ambiguous, ArchiveUnmatched, LiveUnmatched int
	ArchiveAmbiguous, LiveAmbiguous                     int
	matches                                             []chatMatch
}
type ChatDuplicatePlan struct {
	Pairs                       []ChatDuplicatePair
	NeedsReview, SkippedDeleted int
}
type chatMatch struct {
	loser, survivor int64
	digest          string
}
type chatRow struct {
	id, conversation, sender int64
	parent                   sql.NullInt64
	sent                     time.Time
	fromMe, archive          bool
	kind, title              string
}
type chatInstant struct {
	when   time.Time
	fromMe bool
}
type chatBucket struct {
	when   time.Time
	fromMe bool
	sender string
}
type chatAttachment struct {
	Hash, Role, ContentID, Filename, MIME string
}
type chatPayload struct {
	Subject, Text, HTML string
	Attachments         []chatAttachment
	RoomMention         bool
	Discord             chatDiscordEvidence
	BeeperReactions     []chatBeeperReaction
}

type chatBeeperReaction struct {
	ParticipantID string `json:"participantID"`
	ReactionKey   string `json:"reactionKey"`
	Emoji         bool   `json:"emoji"`
}

type chatDiscordEvidence struct {
	MessageType     int      `json:"discord_message_type"`
	Flags           int      `json:"discord_message_flags"`
	AuthorKind      string   `json:"author_kind"`
	Automated       bool     `json:"automated"`
	MentionEveryone bool     `json:"mention_everyone"`
	RoleIDs         []string `json:"mentioned_role_ids"`
	Channels        []struct {
		ID      string `json:"id"`
		GuildID string `json:"guild_id"`
		Type    int    `json:"type"`
	} `json:"mentioned_channels"`
	ReferencedMessageID string `json:"referenced_message_id"`
	ReferencedChannelID string `json:"referenced_channel_id"`
	ReferencedGuildID   string `json:"referenced_guild_id"`
	Thread              *struct {
		ID              string `json:"id"`
		ParentChannelID string `json:"parent_channel_id"`
		Type            int    `json:"type"`
	} `json:"thread"`
	Reactions []struct {
		Emoji   string `json:"emoji"`
		EmojiID string `json:"emoji_id"`
		Count   int    `json:"count"`
	} `json:"reaction_summaries"`
}
type chatPairKey struct{ archive, live int64 }

// PlanChatDuplicates finds source-wide unambiguous archive-to-live chat copies.
func (s *Store) PlanChatDuplicates(ctx context.Context, sourceID int64) (*ChatDuplicatePlan, error) {
	var plan *ChatDuplicatePlan
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		plan, err = planChatDuplicates(ctx, tx, sourceID, nil)
		return err
	})
	return plan, err
}

func planChatDuplicates(ctx context.Context, q chatQuerier, sourceID int64, selected map[chatPairKey]bool) (*ChatDuplicatePlan, error) {
	plan := &ChatDuplicatePlan{}
	rows, err := q.QueryContext(ctx, `SELECT m.id, m.conversation_id, m.sent_at, COALESCE(m.is_from_me,FALSE),
 COALESCE(m.sender_id,0), EXISTS(SELECT 1 FROM source_merge_archive_only_messages a WHERE a.message_id=m.id),
 c.conversation_type, COALESCE(c.title,''), m.deleted_from_source_at, m.reply_to_message_id
 FROM messages m JOIN conversations c ON c.id=m.conversation_id
 WHERE m.source_id=? AND m.deleted_at IS NULL AND COALESCE(m.message_type,'') <> 'email'
 AND c.conversation_type IN `+chatConversationTypesSQL, sourceID)
	if err != nil {
		return nil, err
	}
	var all []chatRow
	byID := map[int64]int{}
	counts := map[int64]int{}
	for rows.Next() {
		var r chatRow
		var sent, removed sql.NullTime
		if err := rows.Scan(&r.id, &r.conversation, &sent, &r.fromMe, &r.sender, &r.archive, &r.kind, &r.title, &removed, &r.parent); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if removed.Valid {
			plan.SkippedDeleted++
			continue
		}
		counts[r.conversation]++
		if sent.Valid {
			r.sent = sent.Time
			byID[r.id] = len(all)
			all = append(all, r)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	buckets := map[chatBucket][]chatRow{}
	instants := map[chatInstant][]chatRow{}
	selectedConversations := map[int64]bool{}
	for k := range selected {
		selectedConversations[k.archive] = true
		selectedConversations[k.live] = true
	}
	relevant := func(rows []chatRow) bool {
		if selected == nil {
			return true
		}
		for _, r := range rows {
			if selectedConversations[r.conversation] {
				return true
			}
		}
		return false
	}
	unknownSender := map[chatInstant]bool{}
	for _, r := range all {
		key := chatInstant{r.sent.UTC().Round(0), r.fromMe}
		instants[key] = append(instants[key], r)
		if r.kind != string(MessageExportConversationDirectChat) && r.sender == 0 {
			unknownSender[key] = true
		}
	}
	relevantInstants := map[chatInstant]bool{}
	for key, rows := range instants {
		relevantInstants[key] = relevant(rows)
	}
	senderKeys := map[int64]string{}
	for _, r := range all {
		if !relevantInstants[chatInstant{r.sent.UTC().Round(0), r.fromMe}] {
			continue
		}
		key := ""
		if r.kind != string(MessageExportConversationDirectChat) {
			var ok bool
			key, ok = senderKeys[r.sender]
			if !ok {
				if r.sender == 0 {
					key = "missing-sender:" + strconv.FormatInt(r.id, 10)
				} else {
					ids, err := q.QueryContext(ctx, `SELECT identifier_type, identifier_value FROM participant_identifiers WHERE participant_id=? ORDER BY identifier_type, identifier_value`, r.sender)
					if err != nil {
						return nil, err
					}
					var values [][2]string
					for ids.Next() {
						var typ, val string
						if err := ids.Scan(&typ, &val); err != nil {
							_ = ids.Close()
							return nil, err
						}
						values = append(values, [2]string{typ, val})
					}
					if err := errors.Join(ids.Err(), ids.Close()); err != nil {
						return nil, err
					}
					if len(values) == 0 {
						key = "participant:" + strconv.FormatInt(r.sender, 10)
					} else {
						b, err := json.Marshal(values)
						if err != nil {
							return nil, err
						}
						key = string(b)
					}
				}
				senderKeys[r.sender] = key
			}
		}
		buckets[chatBucket{r.sent.UTC().Round(0), r.fromMe, key}] = append(buckets[chatBucket{r.sent.UTC().Round(0), r.fromMe, key}], r)
	}
	pairs := map[chatPairKey]*ChatDuplicatePair{}
	reviewRows := map[int64]map[int64]bool{}
	pairReviewRows := map[chatPairKey]map[int64]bool{}
	markPairReview := func(k chatPairKey, rows []chatRow) {
		if pairReviewRows[k] == nil {
			pairReviewRows[k] = map[int64]bool{}
		}
		for _, r := range rows {
			if r.conversation == k.archive || r.conversation == k.live {
				pairReviewRows[k][r.id] = true
			}
		}
	}
	markReview := func(rows []chatRow) {
		for _, r := range rows {
			if reviewRows[r.conversation] == nil {
				reviewRows[r.conversation] = map[int64]bool{}
			}
			reviewRows[r.conversation][r.id] = true
		}
	}
	pairFor := func(archive, live chatRow) *ChatDuplicatePair {
		k := chatPairKey{archive.conversation, live.conversation}
		if k.archive == k.live || (selected != nil && !selected[k]) {
			return nil
		}
		p := pairs[k]
		if p == nil {
			p = &ChatDuplicatePair{ArchiveTitle: archive.title, LiveTitle: live.title}
			p.ArchiveConversationID, p.LiveConversationID = k.archive, k.live
			pairs[k] = p
		}
		return p
	}
	markOverlap := func(rows []chatRow) {
		markReview(rows)
		type group struct {
			row   chatRow
			count int
		}
		archives, lives := map[int64]group{}, map[int64]group{}
		for _, r := range rows {
			groups := lives
			if r.archive {
				groups = archives
			}
			g := groups[r.conversation]
			g.row, g.count = r, g.count+1
			groups[r.conversation] = g
		}
		for _, a := range archives {
			for _, l := range lives {
				if p := pairFor(a.row, l.row); p != nil {
					markPairReview(chatPairKey{a.row.conversation, l.row.conversation}, rows)
					n := min(a.count, l.count)
					p.Matched += n
					p.Ambiguous += n
				}
			}
		}
	}
	for key, rows := range instants {
		if unknownSender[key] && relevantInstants[key] {
			markOverlap(rows)
		}
	}
	for key, bucket := range buckets {
		if unknownSender[chatInstant{key.when, key.fromMe}] {
			continue
		}
		if len(bucket) < 2 || !relevant(bucket) {
			continue
		}
		if selected != nil {
			archives, lives := map[int64]bool{}, map[int64]bool{}
			for _, r := range bucket {
				if r.archive {
					archives[r.conversation] = true
				} else {
					lives[r.conversation] = true
				}
			}
			needed := false
			for pair := range selected {
				needed = needed || (archives[pair.archive] && lives[pair.live])
			}
			if !needed {
				continue
			}
		}
		// Count all equivalent rows, including ineligible ones, before choosing a pair.
		byDigest := map[string][]chatRow{}
		uncertain := false
		for _, r := range bucket {
			payload, complete, err := chatMessagePayload(ctx, q, r.id)
			if err != nil {
				return nil, err
			}
			if !complete {
				uncertain = true
				continue
			}
			data, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(data)
			d := hex.EncodeToString(sum[:])
			byDigest[d] = append(byDigest[d], r)
		}
		if uncertain {
			markOverlap(bucket)
			continue
		}
		for digest, rs := range byDigest {
			if len(rs) != 2 || rs[0].archive == rs[1].archive || rs[0].conversation == rs[1].conversation {
				if len(rs) > 1 {
					markOverlap(rs)
				}
				continue
			}
			loser, survivor := rs[0], rs[1]
			if !loser.archive {
				loser, survivor = survivor, loser
			}
			p := pairFor(loser, survivor)
			if p == nil {
				continue
			}
			p.Matched++
			parentEvidence, safe, err := chatReplyEvidence(ctx, q, loser, survivor, all, byID, instants)
			if err == nil && safe {
				safe, err = chatDuplicateSafe(ctx, q, loser.id, survivor.id)
			}
			if err != nil {
				return nil, err
			}
			if !safe {
				p.Ambiguous++
				markReview(rs)
				markPairReview(chatPairKey{loser.conversation, survivor.conversation}, rs)
				continue
			}
			evidence, err := json.Marshal(struct {
				Payload, Sender, Timestamp, Parents string
				FromMe                              bool
			}{digest, key.sender, key.when.Format(time.RFC3339Nano), parentEvidence, key.fromMe})
			if err != nil {
				return nil, err
			}
			evidenceHash := sha256.Sum256(evidence)
			p.matches = append(p.matches, chatMatch{loser.id, survivor.id, hex.EncodeToString(evidenceHash[:])})
		}
	}
	for _, rows := range reviewRows {
		plan.NeedsReview += len(rows)
	}
	for k, p := range pairs {
		sort.Slice(p.matches, func(i, j int) bool { return p.matches[i].loser < p.matches[j].loser })
		for id := range pairReviewRows[k] {
			if reviewRows[k.archive][id] {
				p.ArchiveAmbiguous++
			} else {
				p.LiveAmbiguous++
			}
		}
		p.ArchiveUnmatched = counts[k.archive] - p.Matched - p.ArchiveAmbiguous + p.Ambiguous
		p.LiveUnmatched = counts[k.live] - p.Matched - p.LiveAmbiguous + p.Ambiguous
		if len(p.matches) == 0 {
			plan.Pairs = append(plan.Pairs, *p)
			continue
		}
		h := sha256.New()
		_, _ = fmt.Fprintf(h, "%d:%d\n", k.archive, k.live)
		for _, m := range p.matches {
			_, _ = fmt.Fprintf(h, "%d:%d:%s\n", m.loser, m.survivor, m.digest)
		}
		p.Fingerprint = hex.EncodeToString(h.Sum(nil))
		plan.Pairs = append(plan.Pairs, *p)
	}
	sort.Slice(plan.Pairs, func(i, j int) bool {
		a, b := plan.Pairs[i], plan.Pairs[j]
		if a.ArchiveConversationID != b.ArchiveConversationID {
			return a.ArchiveConversationID < b.ArchiveConversationID
		}
		return a.LiveConversationID < b.LiveConversationID
	})
	return plan, nil
}

func chatMessagePayload(ctx context.Context, q chatQuerier, id int64) (chatPayload, bool, error) {
	var p chatPayload
	var text, html sql.NullString
	var count int
	var parent sql.NullInt64
	var metadata sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(subject,''), COALESCE(attachment_count,0), reply_to_message_id, metadata FROM messages WHERE id=?`, id).Scan(&p.Subject, &count, &parent, &metadata); err != nil {
		return p, false, err
	}
	if metadata.String != "" {
		data := bytes.TrimSpace([]byte(metadata.String))
		readable := len(data) > 0 && data[0] == '{' && json.Unmarshal(data, &p.Discord) == nil
		if !readable {
			return p, false, nil
		}
	}
	if p.Discord.ReferencedMessageID != "" && !parent.Valid {
		return p, false, nil
	}
	sort.Strings(p.Discord.RoleIDs)
	slices.SortFunc(p.Discord.Channels, func(a, b struct {
		ID      string `json:"id"`
		GuildID string `json:"guild_id"`
		Type    int    `json:"type"`
	}) int {
		if c := strings.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		if c := strings.Compare(a.GuildID, b.GuildID); c != 0 {
			return c
		}
		return a.Type - b.Type
	})
	slices.SortFunc(p.Discord.Reactions, func(a, b struct {
		Emoji   string `json:"emoji"`
		EmojiID string `json:"emoji_id"`
		Count   int    `json:"count"`
	}) int {
		if c := strings.Compare(a.EmojiID, b.EmojiID); c != 0 {
			return c
		}
		if c := strings.Compare(a.Emoji, b.Emoji); c != 0 {
			return c
		}
		return a.Count - b.Count
	})
	err := q.QueryRowContext(ctx, `SELECT body_text,body_html FROM message_bodies WHERE message_id=?`, id).Scan(&text, &html)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, false, err
	}
	p.Text = text.String
	p.HTML = html.String
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(content_hash,''),COALESCE(attachment_role,''),COALESCE(content_id,''),COALESCE(filename,''),COALESCE(mime_type,'') FROM attachments WHERE message_id=? ORDER BY 1,2,3,4,5`, id)
	if err != nil {
		return p, false, err
	}
	complete := true
	for rows.Next() {
		var a chatAttachment
		if err := rows.Scan(&a.Hash, &a.Role, &a.ContentID, &a.Filename, &a.MIME); err != nil {
			_ = rows.Close()
			return p, false, err
		}
		if a.Hash == "" {
			complete = false
		}
		p.Attachments = append(p.Attachments, a)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return p, false, err
	}
	var raw []byte
	var compression sql.NullString
	var encryption sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT raw_data, compression, encryption_version FROM message_raw WHERE message_id=? AND raw_format='beeper_json'`, id).Scan(&raw, &compression, &encryption)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, false, err
	}
	if err == nil {
		if (compression.Valid && compression.String != "" && compression.String != "zlib") || (encryption.Valid && encryption.Int64 != 0) {
			return p, false, nil
		}
		decoded, _, decodeErr := decodeMessageRawBounded(raw, compression, 16<<20, errors.New("beeper raw too large"))
		var envelope struct {
			Attachments     []any                `json:"attachments"`
			LinkedMessageID string               `json:"linkedMessageID"`
			Mentions        []string             `json:"mentions"`
			Reactions       []chatBeeperReaction `json:"reactions"`
		}
		if decodeErr != nil || len(bytes.TrimSpace(decoded)) == 0 || bytes.TrimSpace(decoded)[0] != '{' || json.Unmarshal(decoded, &envelope) != nil || len(envelope.Attachments) > len(p.Attachments) {
			complete = false
		}
		if envelope.LinkedMessageID != "" && !parent.Valid {
			complete = false
		}
		p.RoomMention = slices.Contains(envelope.Mentions, "@room")
		p.BeeperReactions = envelope.Reactions
		slices.SortFunc(p.BeeperReactions, func(a, b chatBeeperReaction) int {
			if c := strings.Compare(a.ParticipantID, b.ParticipantID); c != 0 {
				return c
			}
			if c := strings.Compare(a.ReactionKey, b.ReactionKey); c != 0 {
				return c
			}
			if a.Emoji != b.Emoji {
				if !a.Emoji {
					return -1
				}
				return 1
			}
			return 0
		})
	}
	return p, complete && count == len(p.Attachments) && (p.Text != "" || p.HTML != "" || len(p.Attachments) > 0), nil
}

// chatReplyEvidence only accepts directly comparable parents in their respective
// conversations. Nested replies and uncertain parent payloads remain visible.
func chatReplyEvidence(ctx context.Context, q chatQuerier, loser, survivor chatRow, all []chatRow, byID map[int64]int, instants map[chatInstant][]chatRow) (string, bool, error) {
	if !loser.parent.Valid && !survivor.parent.Valid {
		return "", true, nil
	}
	xi, okX := byID[loser.parent.Int64]
	yi, okY := byID[survivor.parent.Int64]
	if !loser.parent.Valid || !survivor.parent.Valid || !okX || !okY {
		return "", false, nil
	}
	x, y := all[xi], all[yi]
	// Parents must be visible, unnested, in their child's conversation, and the
	// only two rows at their instant and direction anywhere in the source.
	if x.parent.Valid || y.parent.Valid || x.conversation != loser.conversation || y.conversation != survivor.conversation ||
		!x.sent.Equal(y.sent) || x.fromMe != y.fromMe || x.kind != y.kind ||
		(x.kind != string(MessageExportConversationDirectChat) && (x.sender == 0 || x.sender != y.sender)) ||
		len(instants[chatInstant{x.sent.UTC().Round(0), x.fromMe}]) != 2 {
		return "", false, nil
	}
	var payloads [2]chatPayload
	var encoded [2][]byte
	for i, id := range []int64{x.id, y.id} {
		payload, complete, err := chatMessagePayload(ctx, q, id)
		if err != nil || !complete {
			return "", false, err
		}
		payloads[i] = payload
		if encoded[i], err = json.Marshal(payload); err != nil {
			return "", false, err
		}
	}
	if !bytes.Equal(encoded[0], encoded[1]) {
		return "", false, nil
	}
	evidence, err := json.Marshal(struct {
		A, B    int64
		Time    string
		From    bool
		Sender  int64
		Kind    string
		Payload chatPayload
	}{x.id, y.id, x.sent.UTC().Format(time.RFC3339Nano), x.fromMe, x.sender, x.kind, payloads[0]})
	return string(evidence), true, err
}

func chatDuplicateSafe(ctx context.Context, q chatQuerier, loser, survivor int64) (bool, error) {
	// A direct hide transfers neither replies, loop decisions, nor MIME bytes.
	var unsafe bool
	err := q.QueryRowContext(ctx, `SELECT
 EXISTS(SELECT 1 FROM messages WHERE reply_to_message_id=?) OR
 EXISTS(SELECT 1 FROM messages a JOIN messages b ON b.id=? WHERE a.id=? AND a.reply_to_message_id IS NOT NULL AND b.reply_to_message_id IS NULL) OR
 EXISTS(SELECT 1 FROM loop_decisions l WHERE l.message_id=? AND NOT EXISTS
   (SELECT 1 FROM loop_decisions s WHERE s.message_id=? AND s.state=l.state AND (s.snoozed_until=l.snoozed_until OR (s.snoozed_until IS NULL AND l.snoozed_until IS NULL)))) OR
 EXISTS(SELECT 1 FROM message_labels l WHERE l.message_id=? AND NOT EXISTS
   (SELECT 1 FROM message_labels s WHERE s.message_id=? AND s.label_id=l.label_id)) OR
 EXISTS(SELECT 1 FROM reactions r WHERE r.message_id=? AND r.removed_at IS NULL AND NOT EXISTS
   (SELECT 1 FROM reactions s WHERE s.message_id=? AND s.removed_at IS NULL AND s.participant_id=r.participant_id AND s.reaction_type=r.reaction_type AND s.reaction_value=r.reaction_value)) OR
 EXISTS(SELECT 1 FROM message_recipients r WHERE r.message_id=? AND r.recipient_type='mention' AND
   (SELECT COUNT(*) FROM message_recipients x WHERE x.message_id=r.message_id AND x.recipient_type='mention' AND x.participant_id=r.participant_id) <>
   (SELECT COUNT(*) FROM message_recipients x WHERE x.message_id=? AND x.recipient_type='mention' AND x.participant_id=r.participant_id)) OR
 EXISTS(SELECT 1 FROM message_recipients r WHERE r.message_id=? AND r.recipient_type='mention' AND
   (SELECT COUNT(*) FROM message_recipients x WHERE x.message_id=r.message_id AND x.recipient_type='mention' AND x.participant_id=r.participant_id) <>
   (SELECT COUNT(*) FROM message_recipients x WHERE x.message_id=? AND x.recipient_type='mention' AND x.participant_id=r.participant_id))`, loser, survivor, loser, loser, survivor, loser, survivor, loser, survivor, loser, survivor, survivor, loser).Scan(&unsafe)
	if err != nil || unsafe {
		return false, err
	}
	var raw []byte
	var format, compression sql.NullString
	var encryption sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT raw_data,raw_format,compression,encryption_version FROM message_raw WHERE message_id=?`, loser).Scan(&raw, &format, &compression, &encryption)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if err == nil && format.String == emailLinkageRawFormat {
		var other []byte
		var otherFormat, otherCompression sql.NullString
		var otherEncryption sql.NullInt64
		err = q.QueryRowContext(ctx, `SELECT raw_data,raw_format,compression,encryption_version FROM message_raw WHERE message_id=?`, survivor).Scan(&other, &otherFormat, &otherCompression, &otherEncryption)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !bytes.Equal(raw, other) || otherFormat.String != format.String || otherCompression != compression || otherEncryption != encryption {
			return false, nil
		}
	}
	return duplicateMergeHistory(ctx, q, survivor, []int64{loser}, true)
}

// HideChatDuplicates revalidates every reviewed pair inside one transaction.
func (s *Store) HideChatDuplicates(ctx context.Context, sourceID int64, batchID string, selections []ChatPairSelection) (int, error) {
	if len(selections) == 0 || strings.TrimSpace(batchID) == "" {
		return 0, errors.New("a batch and reviewed pairs are required")
	}
	count := 0
	err := s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		selected := map[chatPairKey]bool{}
		for _, sel := range selections {
			key := chatPairKey{sel.ArchiveConversationID, sel.LiveConversationID}
			if selected[key] {
				return errors.New("chat duplicate plan changed; rerun dry-run")
			}
			selected[key] = true
		}
		plan, err := planChatDuplicates(ctx, tx, sourceID, selected)
		if err != nil {
			return err
		}
		current := map[chatPairKey]ChatDuplicatePair{}
		for _, p := range plan.Pairs {
			current[chatPairKey{p.ArchiveConversationID, p.LiveConversationID}] = p
		}
		var matches []chatMatch
		for _, sel := range selections {
			key := chatPairKey{sel.ArchiveConversationID, sel.LiveConversationID}
			p, ok := current[key]
			if !ok || len(p.matches) == 0 || sel.Fingerprint != p.Fingerprint {
				return errors.New("chat duplicate plan changed; rerun dry-run")
			}
			matches = append(matches, p.matches...)
		}
		for _, m := range matches {
			result, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE messages SET deleted_at=%s,delete_batch_id=? WHERE id=? AND source_id=? AND deleted_at IS NULL AND deleted_from_source_at IS NULL`, s.dialect.Now()), batchID, m.loser, sourceID)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("chat duplicate plan changed; rerun dry-run")
			}
			count++
		}
		if err := s.recomputeConversationStatsWith(boundQuerier{ctx: ctx, q: tx}, "id IN (SELECT conversation_id FROM messages WHERE delete_batch_id = ?)", batchID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
