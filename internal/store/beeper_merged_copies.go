package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/store/rawmessage"
)

// BeeperMergedCopy identifies a candidate and explains its disposition.
type BeeperMergedCopy struct {
	MessageID      int64
	ConversationID int64
	Account        string
	Reason         string
}

// BeeperMergedCopies is a read-only report of cross-account candidates.
type BeeperMergedCopies struct {
	Hide []BeeperMergedCopy
	Keep []BeeperMergedCopy
}

type mergedRow struct {
	BeeperMergedCopy

	room, message string
	policyTier    string
	sent          sql.NullTime
	fromMe        bool
	sender        sql.NullInt64
	raw           any
	account       string
	text, html    sql.NullString
	media         map[mergedMedia]int
	reason        string
}

func mergedPolicyVisibility(tier string) int {
	switch tier {
	case "full":
		return 2
	case "cold", "stub", "skip":
		return 1
	default:
		return 0
	}
}

type mergedMedia struct {
	hash, filename, mime, role, contentID                                                               string
	size, width, height, duration, encryption                                                           sql.NullInt64
	mediaType, thumbnailHash, thumbnailPath, sourceID, metadata, state, skipReason, roleSource, partKey sql.NullString
}

// PreviewBeeperMergedCopies reads candidate evidence without changing the archive.
func (s *Store) PreviewBeeperMergedCopies(ctx context.Context) (BeeperMergedCopies, error) {
	var report BeeperMergedCopies
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		report, err = s.beeperMergedCopies(ctx, tx, 256)
		return err
	})
	return report, err
}

// ApplyBeeperMergedCopies revalidates the complete proof and hides copies atomically.
func (s *Store) ApplyBeeperMergedCopies(ctx context.Context) (string, int, error) {
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", 0, fmt.Errorf("generate repair batch token: %w", err)
	}
	batch := "beeper-merged-" + time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(token[:])
	var count int
	err := s.withTxLockedContext(ctx, nil, func(tx *loggedTx) error {
		if reset := s.dialect.MaintenanceTimeoutResetSQL(); reset != "" {
			if _, err := tx.ExecContext(ctx, reset); err != nil {
				return fmt.Errorf("disable repair statement timeout: %w", err)
			}
		}
		// Fence all proof inputs before the transaction takes its snapshot,
		// following the global PostgreSQL lock order: conversation policy,
		// identity revision, sync_runs maintenance gate, then tables with
		// sources/conversations/attachments preceding messages.
		if s.IsPostgreSQL() {
			if err := s.LockPostgresConversationPolicyTx(ctx, tx.callerTransaction(), ConversationPolicyShared); err != nil {
				return err
			}
			if err := s.shareIdentityLockTxContext(ctx, tx); err != nil {
				return err
			}
			if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `LOCK TABLE sources, conversations, conversation_policy, attachments, messages, message_recipients, message_labels, message_bodies, message_raw, voice_transcripts, labels, participant_identifiers, reactions, person_participants, source_settings, source_merge_archive_only_messages, loop_decisions IN SHARE ROW EXCLUSIVE MODE`)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE messages SET id=id WHERE 1=0`)
		return err
	}, func(tx *loggedTx) error {
		report, err := s.beeperMergedCopies(ctx, tx, 256)
		if err != nil {
			return err
		}
		conversations := make(map[int64]bool)
		for start := 0; start < len(report.Hide); start += 256 {
			end := min(start+256, len(report.Hide))
			args := []any{batch}
			for _, row := range report.Hide[start:end] {
				args = append(args, row.MessageID)
				conversations[row.ConversationID] = true
			}
			result, err := tx.ExecContext(ctx, `UPDATE messages SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = ? WHERE deleted_at IS NULL AND id IN (`+placeholders(end-start)+`)`, args...)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != int64(end-start) {
				return errors.New("archive changed during repair; rerun")
			}
			count += int(n)
		}
		convIDs := make([]int64, 0, len(conversations))
		for id := range conversations {
			convIDs = append(convIDs, id)
		}
		slices.Sort(convIDs)
		for _, id := range convIDs {
			if err := s.recomputeConversationStatsWith(boundQuerier{ctx: ctx, q: tx}, "id = ?", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", 0, err
	}
	if count == 0 {
		return "", 0, nil
	}
	return batch, count, nil
}

// UndoBeeperMergedCopies restores a batch made by this repair.
func (s *Store) UndoBeeperMergedCopies(ctx context.Context, batch string) (int, error) {
	if !strings.HasPrefix(batch, "beeper-merged-") {
		return 0, errors.New("invalid Beeper merged repair batch")
	}
	var count int
	err := s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		if reset := s.dialect.MaintenanceTimeoutResetSQL(); reset != "" {
			if _, err := tx.ExecContext(ctx, reset); err != nil {
				return fmt.Errorf("disable repair undo statement timeout: %w", err)
			}
		}
		if s.IsPostgreSQL() {
			// Lock conversations before messages so concurrent apply or
			// exclusive maintenance transactions see the same table order.
			if _, err := tx.ExecContext(ctx, `LOCK TABLE conversations, messages IN ROW EXCLUSIVE MODE`); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `UPDATE messages SET deleted_at = NULL, delete_batch_id = NULL WHERE deleted_at IS NOT NULL AND delete_batch_id = ? RETURNING conversation_id`, batch)
		if err != nil {
			return err
		}
		conversations := make(map[int64]bool)
		for rows.Next() {
			var conv int64
			if err := rows.Scan(&conv); err != nil {
				_ = rows.Close()
				return err
			}
			count++
			conversations[conv] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if count == 0 {
			return fmt.Errorf("no hidden messages found for batch %q", batch)
		}
		convIDs := make([]int64, 0, len(conversations))
		for id := range conversations {
			convIDs = append(convIDs, id)
		}
		slices.Sort(convIDs)
		for _, id := range convIDs {
			if err := s.recomputeConversationStatsWith(boundQuerier{ctx: ctx, q: tx}, "id = ?", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Store) beeperMergedCopies(ctx context.Context, q *loggedTx, pageSize int) (BeeperMergedCopies, error) {
	var report BeeperMergedCopies
	groups := map[[2]string][]mergedRow{}
	var last int64
	for {
		rows, err := q.QueryContext(ctx, `SELECT m.id,m.conversation_id,s.identifier,c.source_conversation_id,m.source_message_id,m.sent_at,m.sender_id,m.is_from_me,
   COALESCE((SELECT cp.effective_tier FROM conversation_policy cp WHERE cp.conversation_id=m.conversation_id),'')
   FROM messages m JOIN sources s ON s.id=m.source_id JOIN conversations c ON c.id=m.conversation_id
   WHERE m.id > ? AND s.source_type='beeper' AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
   AND c.source_conversation_id IS NOT NULL AND c.source_conversation_id <> '' AND m.source_message_id IS NOT NULL AND m.source_message_id <> ''
   AND NOT EXISTS (SELECT 1 FROM source_settings ss WHERE ss.source_id=s.id AND ss.merged_into_source_id IS NOT NULL)
   AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages a WHERE a.message_id=m.id)
   AND EXISTS (SELECT 1 FROM messages m2 JOIN conversations c2 ON c2.id=m2.conversation_id JOIN sources s2 ON s2.id=m2.source_id
    WHERE m2.source_id <> m.source_id AND s2.source_type='beeper' AND c2.source_conversation_id=c.source_conversation_id AND m2.source_message_id=m.source_message_id
    AND m2.deleted_at IS NULL AND m2.deleted_from_source_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM source_settings ss2 WHERE ss2.source_id=s2.id AND ss2.merged_into_source_id IS NOT NULL)
    AND NOT EXISTS (SELECT 1 FROM source_merge_archive_only_messages a2 WHERE a2.message_id=m2.id))
   ORDER BY m.id LIMIT ?`, last, pageSize)
		if err != nil {
			return report, err
		}
		var page []mergedRow
		for rows.Next() {
			var r mergedRow
			if err := rows.Scan(&r.MessageID, &r.ConversationID, &r.Account, &r.room, &r.message, &r.sent, &r.sender, &r.fromMe, &r.policyTier); err != nil {
				_ = rows.Close()
				return report, err
			}
			page = append(page, r)
			last = r.MessageID
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return report, err
		}
		if err := rows.Close(); err != nil {
			return report, err
		}
		if len(page) == 0 {
			break
		}
		for _, r := range page {
			key := [2]string{r.room, r.message}
			groups[key] = append(groups[key], r)
		}
	}
	for key, group := range groups {
		delete(groups, key)
		for i := range group {
			if err := readMergedEvidence(ctx, q, &group[i]); err != nil {
				return report, err
			}
		}
		owners := make(map[string]*mergedRow, len(group))
		for i := range group {
			owners[group[i].Account] = &group[i]
		}
		for i := range group {
			var err error
			r := &group[i]
			owner := owners[r.account]
			if owner == r {
				continue
			}
			reason := r.reason
			if reason == "" {
				switch {
				case owner == nil:
					reason = "owner_missing"
				case owner.reason != "":
					reason = owner.reason
				case mergedPolicyVisibility(owner.policyTier) < mergedPolicyVisibility(r.policyTier):
					reason = "policy_tier_mismatch"
				case !reflect.DeepEqual(owner.raw, r.raw):
					reason = "payload_mismatch"
				case !sameMergedTime(owner.sent, r.sent) || owner.fromMe != r.fromMe || owner.text != r.text || owner.html != r.html:
					reason = "content_mismatch"
				case !reflect.DeepEqual(owner.media, r.media):
					reason = "attachments_mismatch"
				default:
					reason, err = compareMergedDependents(ctx, q, owner, r)
					if err != nil {
						return report, err
					}
				}
			}
			entry := r.BeeperMergedCopy
			entry.Reason = reason
			if reason == "hide" {
				report.Hide = append(report.Hide, entry)
			} else {
				report.Keep = append(report.Keep, entry)
			}
		}
	}
	if err := guardMergedReplies(ctx, q, &report); err != nil {
		return report, err
	}
	sort.Slice(report.Hide, func(i, j int) bool { return report.Hide[i].MessageID < report.Hide[j].MessageID })
	sort.Slice(report.Keep, func(i, j int) bool { return report.Keep[i].MessageID < report.Keep[j].MessageID })
	return report, nil
}

func sameMergedTime(a, b sql.NullTime) bool {
	return a.Valid == b.Valid && (!a.Valid || a.Time.Equal(b.Time))
}

func readMergedEvidence(ctx context.Context, q *loggedTx, r *mergedRow) error {
	var raw []byte
	var compression sql.NullString
	var format string
	var encryption sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT raw_data,raw_format,compression,encryption_version FROM message_raw WHERE message_id = ?`, r.MessageID).Scan(&raw, &format, &compression, &encryption)
	if errors.Is(err, sql.ErrNoRows) {
		r.reason = "raw_missing"
		return nil
	}
	if err != nil {
		return err
	}
	if format != "beeper_json" || (compression.Valid && compression.String != "none" && compression.String != "zlib" && compression.String != "") || (encryption.Valid && encryption.Int64 != 0) {
		r.reason = "raw_unsupported"
		return nil
	}
	raw, err = rawmessage.Decode(raw, compression)
	if err != nil {
		r.reason = "raw_invalid"
		return nil
	}
	var fields map[string]jsontext.Value
	err = json.Unmarshal(raw, &fields)
	var payload map[string]any
	if err == nil && fields != nil {
		var value any
		value, err = mergedJSONValue(jsontext.Value(raw))
		if err == nil {
			payload, _ = value.(map[string]any)
		}
	}
	if err != nil || payload == nil {
		r.reason = "raw_invalid"
		return nil
	}
	r.raw = payload
	r.account, _ = payload["accountID"].(string)
	chat, _ := payload["chatID"].(string)
	rawID, _ := payload["id"].(string)
	if r.account == "" {
		r.reason = "account_missing"
		return nil
	}
	if chat == "" || rawID == "" {
		r.reason = "raw_identity_missing"
		return nil
	}
	if rawID != r.message {
		r.reason = "message_id_mismatch"
		return nil
	}
	sender, _ := payload["senderID"].(string)
	if sender == "" || !r.sender.Valid {
		r.reason = "sender_missing"
		return nil
	}
	var matches bool
	err = q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM participant_identifiers WHERE participant_id = ? AND identifier_type = 'beeper' AND identifier_value IN (?, ?))`, r.sender.Int64, sender, beeperidentity.Fallback(r.Account, sender)).Scan(&matches)
	if err != nil {
		return err
	}
	if !matches {
		r.reason = "sender_unverified"
		return nil
	}
	err = q.QueryRowContext(ctx, `SELECT body_text,body_html FROM message_bodies WHERE message_id = ?`, r.MessageID).Scan(&r.text, &r.html)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(content_hash,''),COALESCE(filename,''),COALESCE(mime_type,''),attachment_role,COALESCE(content_id,''),storage_path,size,width,height,duration_ms,encryption_version,media_type,thumbnail_hash,thumbnail_path,source_attachment_id,CAST(attachment_metadata AS TEXT),attachment_state,attachment_skip_reason,role_source,source_part_key FROM attachments WHERE message_id = ?`, r.MessageID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	r.media = map[mergedMedia]int{}
	for rows.Next() {
		var m mergedMedia
		var path string
		if err := rows.Scan(&m.hash, &m.filename, &m.mime, &m.role, &m.contentID, &path, &m.size, &m.width, &m.height, &m.duration, &m.encryption, &m.mediaType, &m.thumbnailHash, &m.thumbnailPath, &m.sourceID, &m.metadata, &m.state, &m.skipReason, &m.roleSource, &m.partKey); err != nil {
			return err
		}
		if strings.TrimSpace(m.hash) == "" {
			r.reason = "attachment_hash_missing"
		} else if path == "" {
			r.reason = "media_unavailable"
		}
		r.media[m]++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if value := payload["attachments"]; value != nil {
		attachments, ok := value.([]any)
		if !ok {
			r.reason = "media_unavailable"
			return nil
		}
		if len(attachments) == 0 {
			return nil
		}
		count := 0
		for _, n := range r.media {
			count += n
		}
		if count < len(attachments) {
			r.reason = "media_unavailable"
		}
	}
	return nil
}

// Preserve number literals exactly; decoding through float64 could equate distinct IDs.
func mergedJSONValue(raw jsontext.Value) (any, error) {
	switch raw.Kind() {
	case '{':
		var fields map[string]jsontext.Value
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		result := make(map[string]any, len(fields))
		for key, field := range fields {
			value, err := mergedJSONValue(field)
			if err != nil {
				return nil, err
			}
			result[key] = value
		}
		return result, nil
	case '[':
		var fields []jsontext.Value
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		result := make([]any, len(fields))
		for i, field := range fields {
			value, err := mergedJSONValue(field)
			if err != nil {
				return nil, err
			}
			result[i] = value
		}
		return result, nil
	case '0':
		return mergedJSONNumber(string(raw)), nil
	default:
		var value any
		err := json.Unmarshal(raw, &value)
		return value, err
	}
}

type mergedJSONNumber string

// Compare stored dependent evidence as well as raw payloads: individual importer
// writes can fail independently. Participant IDs are intentionally conservative;
// different scoped IDs are kept unless their equality is established elsewhere.
func compareMergedDependents(ctx context.Context, q *loggedTx, owner, copyRow *mergedRow) (string, error) {
	// A different or unresolved parent may be the only recorded reply link.
	// Defer even equivalent-looking cross-account parents unless they are the
	// same resolved row; raw payloads alone cannot prove the relationship.
	var ownerParent, copyParent sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT reply_to_message_id FROM messages WHERE id=?`, owner.MessageID).Scan(&ownerParent); err != nil {
		return "", err
	}
	if err := q.QueryRowContext(ctx, `SELECT reply_to_message_id FROM messages WHERE id=?`, copyRow.MessageID).Scan(&copyParent); err != nil {
		return "", err
	}
	if ownerParent != copyParent {
		return "reply_mismatch", nil
	}
	if owner.sender != copyRow.sender {
		var copyPerson, ownerPerson sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT person_id FROM person_participants WHERE participant_id=?`, copyRow.sender.Int64).Scan(&copyPerson); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if copyPerson.Valid {
			if err := q.QueryRowContext(ctx, `SELECT person_id FROM person_participants WHERE participant_id=?`, owner.sender.Int64).Scan(&ownerPerson); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
			if !ownerPerson.Valid || ownerPerson.Int64 != copyPerson.Int64 {
				return "sender_person_mismatch", nil
			}
		}
	}
	var hasDecision bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM loop_decisions WHERE message_id=?)`, copyRow.MessageID).Scan(&hasDecision); err != nil {
		return "", err
	}
	if hasDecision {
		return "loop_decision", nil
	}
	checks := []struct{ reason, query string }{
		{"labels_differ", `SELECT EXISTS (SELECT 1 FROM message_labels cm JOIN labels cl ON cl.id=cm.label_id WHERE cm.message_id=? AND NOT EXISTS (SELECT 1 FROM message_labels om JOIN labels ol ON ol.id=om.label_id WHERE om.message_id=? AND ol.name=cl.name))`},
		{"reactions_mismatch", `SELECT EXISTS (SELECT participant_id,reaction_type,reaction_value,removed_at FROM reactions WHERE message_id=? EXCEPT SELECT participant_id,reaction_type,reaction_value,removed_at FROM reactions WHERE message_id=?)`},
		{"mentions_mismatch", `SELECT EXISTS (SELECT participant_id,COUNT(*) FROM message_recipients WHERE message_id=? AND recipient_type='mention' GROUP BY participant_id EXCEPT SELECT participant_id,COUNT(*) FROM message_recipients WHERE message_id=? AND recipient_type='mention' GROUP BY participant_id)`},
		{"transcripts_mismatch", `SELECT EXISTS (SELECT transcript_text,COUNT(*) FROM voice_transcripts WHERE message_id=? GROUP BY transcript_text EXCEPT SELECT transcript_text,COUNT(*) FROM voice_transcripts WHERE message_id=? GROUP BY transcript_text)`},
		{"raw_history_mismatch", `SELECT EXISTS (SELECT raw_data,raw_format,compression,COUNT(*) FROM message_raw_history WHERE message_id=? GROUP BY raw_data,raw_format,compression EXCEPT SELECT raw_data,raw_format,compression,COUNT(*) FROM message_raw_history WHERE message_id=? GROUP BY raw_data,raw_format,compression)`},
	}
	for _, check := range checks {
		args := []any{copyRow.MessageID, owner.MessageID}
		var differs bool
		if err := q.QueryRowContext(ctx, check.query, args...).Scan(&differs); err != nil {
			return "", err
		}
		if differs {
			return check.reason, nil
		}
	}
	return "hide", nil
}

// A retained reply, including one deleted upstream, must not point at a hidden
// parent. Removing one candidate can retain its parent, so compute the closure.
func guardMergedReplies(ctx context.Context, q *loggedTx, report *BeeperMergedCopies) error {
	candidates := make(map[int64]BeeperMergedCopy, len(report.Hide))
	for _, row := range report.Hide {
		candidates[row.MessageID] = row
	}
	ids := make([]int64, 0, len(candidates))
	for id := range candidates {
		ids = append(ids, id)
	}
	parents := make(map[int64][]int64)
	var queue []int64
	for start := 0; start < len(ids); start += 500 {
		chunk := ids[start:min(start+500, len(ids))]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := q.QueryContext(ctx, `SELECT id,reply_to_message_id FROM messages WHERE reply_to_message_id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var child, parent int64
			if err := rows.Scan(&child, &parent); err != nil {
				_ = rows.Close()
				return err
			}
			if _, ok := candidates[child]; !ok {
				queue = append(queue, parent)
			} else {
				parents[child] = append(parents[child], parent)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		row, ok := candidates[id]
		if !ok {
			continue
		}
		row.Reason = "reply_target"
		report.Keep = append(report.Keep, row)
		delete(candidates, id)
		queue = append(queue, parents[id]...)
	}
	report.Hide = report.Hide[:0]
	for _, row := range candidates {
		report.Hide = append(report.Hide, row)
	}
	return nil
}
