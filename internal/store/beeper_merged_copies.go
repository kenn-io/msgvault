package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/beeperidentity"
)

// BeeperMergedCopy identifies a candidate and explains its disposition.
type BeeperMergedCopy struct {
	MessageID           int64
	ConversationID      int64
	OwnerConversationID int64
	Account             string
	Reason              string
}

// BeeperMergedCopies is a read-only report of cross-account candidates.
type BeeperMergedCopies struct {
	Hide []BeeperMergedCopy
	Keep []BeeperMergedCopy
}

type mergedQuerier interface {
	contextStatementQuerier
	QueryContext(context.Context, string, ...any) (*loggedRows, error)
}

type mergedRow struct {
	BeeperMergedCopy
	sourceID             int64
	room, message        string
	sent                 sql.NullTime
	fromMe               bool
	sender               sql.NullInt64
	raw                  any
	account, chat, rawID string
	text, html           sql.NullString
	media                map[mergedMedia]int
	reason               string
}

type mergedMedia struct{ hash, filename, mime, role, contentID string }

// PreviewBeeperMergedCopies reads candidate evidence without changing the archive.
func (s *Store) PreviewBeeperMergedCopies(ctx context.Context) (BeeperMergedCopies, error) {
	var report BeeperMergedCopies
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		report, err = s.beeperMergedCopies(ctx, tx)
		return err
	})
	return report, err
}

// ApplyBeeperMergedCopies revalidates the complete proof and hides copies atomically.
func (s *Store) ApplyBeeperMergedCopies(ctx context.Context) (string, int, error) {
	var token [12]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", 0, err
	}
	batch := "beeper-merged-" + time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(token[:])
	var count int
	err := s.withTxLockedContext(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable}, func(tx *loggedTx) error {
		// Fence all proof inputs before the transaction takes its snapshot. A
		// concurrent writer must not invalidate the owner or add a live reply.
		if s.IsPostgreSQL() {
			_, err := tx.ExecContext(ctx, `LOCK TABLE messages, sources, conversations, source_settings, source_merge_archive_only_messages, message_raw, message_bodies, attachments, participant_identifiers, labels, message_labels, reactions, message_recipients IN SHARE ROW EXCLUSIVE MODE`)
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE messages SET id=id WHERE 1=0`)
		return err
	}, func(tx *loggedTx) error {
		report, err := s.beeperMergedCopies(ctx, tx)
		if err != nil {
			return err
		}
		conversations := make(map[int64]bool)
		for _, row := range report.Hide {
			result, err := tx.ExecContext(ctx, `UPDATE messages SET deleted_at = CURRENT_TIMESTAMP, delete_batch_id = ? WHERE id = ? AND deleted_at IS NULL`, batch, row.MessageID)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("candidate %d changed during repair", row.MessageID)
			}
			count++
			conversations[row.ConversationID] = true
			conversations[row.OwnerConversationID] = true
		}
		for id := range conversations {
			if err := s.recomputeConversationStatsWith(boundQuerier{ctx: ctx, q: tx}, "id = ?", id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if s.dialect.IsSerializationFailureError(err) {
			return "", 0, fmt.Errorf("archive changed during repair; rerun: %w", err)
		}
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
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT id, conversation_id FROM messages WHERE delete_batch_id = ? AND deleted_at IS NOT NULL`, batch)
		if err != nil {
			return err
		}
		var ids []int64
		conversations := make(map[int64]bool)
		for rows.Next() {
			var id, conv int64
			if err := rows.Scan(&id, &conv); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
			conversations[conv] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return fmt.Errorf("no hidden messages found for batch %q", batch)
		}
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET deleted_at = NULL, delete_batch_id = NULL WHERE id = ? AND delete_batch_id = ?`, id, batch); err != nil {
				return err
			}
			count++
		}
		for id := range conversations {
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

func (s *Store) beeperMergedCopies(ctx context.Context, q mergedQuerier) (BeeperMergedCopies, error) {
	var report BeeperMergedCopies
	groups := map[[2]string][]mergedRow{}
	var last int64
	for {
		rows, err := q.QueryContext(ctx, `SELECT m.id,m.conversation_id,m.source_id,s.identifier,c.source_conversation_id,m.source_message_id,m.sent_at,m.sender_id,m.is_from_me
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
   ORDER BY m.id LIMIT 256`, last)
		if err != nil {
			return report, err
		}
		var page []mergedRow
		for rows.Next() {
			var r mergedRow
			if err := rows.Scan(&r.MessageID, &r.ConversationID, &r.sourceID, &r.Account, &r.room, &r.message, &r.sent, &r.sender, &r.fromMe); err != nil {
				rows.Close()
				return report, err
			}
			page = append(page, r)
			last = r.MessageID
		}
		if err := rows.Err(); err != nil {
			rows.Close()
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
	for _, group := range groups {
		for i := range group {
			if err := readMergedEvidence(ctx, q, &group[i]); err != nil {
				return report, err
			}
		}
		for i := range group {
			var err error
			r := &group[i]
			reason := r.reason
			if reason == "" {
				owners := 0
				var owner *mergedRow
				for j := range group {
					other := &group[j]
					if other.Account == r.account {
						owners++
						owner = other
					}
				}
				switch {
				case owners == 0:
					reason = "owner_missing"
				case owners > 1:
					reason = "owner_ambiguous"
				case owner == r:
					reason = "owner"
				case owner.reason != "":
					reason = owner.reason
				case !reflect.DeepEqual(owner.raw, r.raw):
					reason = "payload_mismatch"
				case !sameMergedTime(owner.sent, r.sent) || owner.fromMe != r.fromMe || owner.text != r.text || owner.html != r.html:
					reason = "content_mismatch"
				case !reflect.DeepEqual(owner.media, r.media):
					reason = "attachments_mismatch"
				default:
					reason, err = compareMergedDependents(ctx, q, owner.MessageID, r.MessageID)
					if err != nil {
						return report, err
					}
				}
			}
			entry := r.BeeperMergedCopy
			entry.Reason = reason
			if reason == "hide" {
				for j := range group {
					if group[j].Account == r.account {
						entry.OwnerConversationID = group[j].ConversationID
						break
					}
				}
			}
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

func readMergedEvidence(ctx context.Context, q mergedQuerier, r *mergedRow) error {
	var raw []byte
	var compression sql.NullString
	err := q.QueryRowContext(ctx, `SELECT raw_data,compression FROM message_raw WHERE message_id = ?`, r.MessageID).Scan(&raw, &compression)
	if errors.Is(err, sql.ErrNoRows) {
		r.reason = "raw_missing"
		return nil
	}
	if err != nil {
		return err
	}
	raw, err = decodeMessageRaw(raw, compression)
	if err != nil {
		r.reason = "raw_invalid"
		return nil
	}
	var payload map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	err = decoder.Decode(&payload)
	if err == nil {
		var extra any
		if next := decoder.Decode(&extra); next != io.EOF {
			err = errors.New("trailing JSON")
		}
	}
	if err != nil || payload == nil {
		r.reason = "raw_invalid"
		return nil
	}
	r.raw = payload
	r.account, _ = payload["accountID"].(string)
	r.chat, _ = payload["chatID"].(string)
	r.rawID, _ = payload["id"].(string)
	if r.account == "" {
		r.reason = "account_missing"
		return nil
	}
	if r.chat == "" || r.rawID == "" {
		r.reason = "raw_identity_missing"
		return nil
	}
	if r.rawID != r.message {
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
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(content_hash,''),COALESCE(filename,''),COALESCE(mime_type,''),attachment_role,COALESCE(content_id,''),storage_path FROM attachments WHERE message_id = ?`, r.MessageID)
	if err != nil {
		return err
	}
	defer rows.Close()
	r.media = map[mergedMedia]int{}
	for rows.Next() {
		var m mergedMedia
		var path string
		if err := rows.Scan(&m.hash, &m.filename, &m.mime, &m.role, &m.contentID, &path); err != nil {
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

// Compare stored dependent evidence as well as raw payloads: individual importer
// writes can fail independently. Participant IDs are intentionally conservative;
// different scoped IDs are kept unless their equality is established elsewhere.
func compareMergedDependents(ctx context.Context, q mergedQuerier, owner, copyID int64) (string, error) {
	checks := []struct{ reason, query string }{
		{"labels_differ", `SELECT EXISTS (SELECT 1 FROM message_labels cm JOIN labels cl ON cl.id=cm.label_id WHERE cm.message_id=? AND NOT EXISTS (SELECT 1 FROM message_labels om JOIN labels ol ON ol.id=om.label_id WHERE om.message_id=? AND ol.name=cl.name))`},
		{"reactions_mismatch", `SELECT EXISTS (SELECT participant_id,reaction_type,reaction_value,removed_at FROM reactions WHERE message_id=? EXCEPT SELECT participant_id,reaction_type,reaction_value,removed_at FROM reactions WHERE message_id=?) OR EXISTS (SELECT participant_id,reaction_type,reaction_value,removed_at FROM reactions WHERE message_id=? EXCEPT SELECT participant_id,reaction_type,reaction_value,removed_at FROM reactions WHERE message_id=?)`},
		{"mentions_mismatch", `SELECT EXISTS (SELECT participant_id,COUNT(*) FROM message_recipients WHERE message_id=? AND recipient_type='mention' GROUP BY participant_id EXCEPT SELECT participant_id,COUNT(*) FROM message_recipients WHERE message_id=? AND recipient_type='mention' GROUP BY participant_id) OR EXISTS (SELECT participant_id,COUNT(*) FROM message_recipients WHERE message_id=? AND recipient_type='mention' GROUP BY participant_id EXCEPT SELECT participant_id,COUNT(*) FROM message_recipients WHERE message_id=? AND recipient_type='mention' GROUP BY participant_id)`},
	}
	for i, check := range checks {
		args := []any{copyID, owner}
		if i > 0 {
			args = append(args, owner, copyID)
		}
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

// A retained live reply must never point at a hidden parent. Removing one
// candidate can retain its own parent, so compute the closure to a fixed point.
func guardMergedReplies(ctx context.Context, q mergedQuerier, report *BeeperMergedCopies) error {
	candidates := make(map[int64]BeeperMergedCopy, len(report.Hide))
	for _, row := range report.Hide {
		candidates[row.MessageID] = row
	}
	for {
		ids := make([]int64, 0, len(candidates))
		for id := range candidates {
			ids = append(ids, id)
		}
		drop := map[int64]bool{}
		for start := 0; start < len(ids); start += 500 {
			chunk := ids[start:min(start+500, len(ids))]
			args := make([]any, len(chunk))
			for i, id := range chunk {
				args[i] = id
			}
			rows, err := q.QueryContext(ctx, `SELECT id,reply_to_message_id FROM messages WHERE deleted_at IS NULL AND deleted_from_source_at IS NULL AND reply_to_message_id IN (`+placeholders(len(chunk))+`)`, args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var child, parent int64
				if err := rows.Scan(&child, &parent); err != nil {
					rows.Close()
					return err
				}
				if _, ok := candidates[child]; !ok {
					drop[parent] = true
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
		}
		if len(drop) == 0 {
			break
		}
		for id := range drop {
			row := candidates[id]
			row.Reason = "reply_target"
			report.Keep = append(report.Keep, row)
			delete(candidates, id)
		}
	}
	report.Hide = report.Hide[:0]
	for _, row := range candidates {
		report.Hide = append(report.Hide, row)
	}
	return nil
}
