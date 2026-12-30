package store

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

func validAttachmentSHA256(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// AttachmentContentHashesEqual compares valid SHA-256 hex without changing
// historical casing. Invalid hashes never match, including each other.
func AttachmentContentHashesEqual(left, right string) bool {
	return validAttachmentSHA256(left) && validAttachmentSHA256(right) && strings.EqualFold(left, right)
}

func clearAttachmentRepairDeferrals(q boundQuerier, messageID int64) error {
	if _, err := q.Exec(`DELETE FROM sync_run_items WHERE id IN (
		SELECT i.id FROM sync_run_items i JOIN sync_runs r ON r.id = i.sync_run_id
		JOIN messages m ON m.id = ? WHERE i.phase = ? AND i.status = ? AND `+attachmentRepairIdentityMatch+`)
	`, messageID, SyncRunItemPhaseAttachmentRepair, SyncRunItemStatusSkipped); err != nil {
		return fmt.Errorf("clear repair message deferrals: %w", err)
	}
	return nil
}

// RestoreMIMEAttachmentRecordsContext adds missing MIME occurrences without
// replacing existing attachment metadata or provider-owned references. Blobs
// must already be published. Conflicting evidence leaves every row untouched.
// Incomplete MIME retains any larger expected attachment count.
func (s *Store) RestoreMIMEAttachmentRecordsContext(ctx context.Context, expected MessageIdentityGuard, writes []AttachmentWrite, incomplete bool) error {
	return s.withTxContext(withSQLiteWriter(ctx), func(tx *loggedTx) error {
		if err := s.requireSyncMessageSourceTx(tx, expected.ID); err != nil {
			return err
		}
		var actual MessageIdentityGuard
		if err := tx.QueryRow(`SELECT id, source_id, source_message_id FROM messages WHERE id = ?`+s.dialect.SelectForUpdate(), expected.ID).
			Scan(&actual.ID, &actual.SourceID, &actual.SourceMessageID); err != nil {
			return err
		}
		if actual != expected {
			return errors.New("attachment repair identity guard mismatch")
		}
		var oldCount int
		var oldHas bool
		if err := tx.QueryRow(`SELECT has_attachments, attachment_count FROM messages WHERE id = ?`, expected.ID).Scan(&oldHas, &oldCount); err != nil {
			return err
		}
		changed := false
		for _, write := range writes {
			write = write.Normalized()
			if err := write.validate(); err != nil {
				return err
			}
			if write.SourcePartKey == "" || write.ContentHash == "" || write.SourceAttachmentID != "" {
				return errors.New("attachment repair requires a MIME part key and content hash")
			}
			if !validAttachmentSHA256(write.ContentHash) {
				return errors.New("attachment repair requires a valid SHA-256 content hash")
			}
			var hash string
			var provider sql.NullString
			var size int64
			err := tx.QueryRow(`SELECT COALESCE(content_hash, ''), source_attachment_id, COALESCE(size, 0)
				FROM attachments WHERE message_id = ? AND source_part_key = ?`, expected.ID, write.SourcePartKey).Scan(&hash, &provider, &size)
			if err == nil {
				if provider.Valid || !AttachmentContentHashesEqual(hash, write.ContentHash) || size != write.Size {
					return fmt.Errorf("conflicting metadata for attachment %q", write.Filename)
				}
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			// Upgrade only the missing provenance on one matching legacy row.
			// Keep its ID, path, metadata and references intact.
			result, err := tx.Exec(`UPDATE attachments SET source_part_key = ?
				WHERE id = (SELECT legacy.id FROM attachments legacy
				WHERE legacy.message_id = ? AND legacy.source_part_key IS NULL AND LOWER(legacy.content_hash) = ?
				AND legacy.size = ? AND legacy.source_attachment_id IS NULL
				AND NOT EXISTS (SELECT 1 FROM source_merge_preserved_attachments spa WHERE spa.attachment_id = legacy.id)
				ORDER BY legacy.id LIMIT 1)`,
				write.SourcePartKey, expected.ID, strings.ToLower(write.ContentHash), write.Size)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				if err := s.upsertAttachmentRecordWithPolicy(tx, expected.ID, write, preserveLegacyAttachmentRows); err != nil {
					return err
				}
			}
			changed = true
		}
		var count int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`, expected.ID).Scan(&count); err != nil {
			return err
		}
		hasAttachments := count > 0
		if incomplete {
			count = max(count, oldCount)
			hasAttachments = hasAttachments || oldHas
		} else if err := clearAttachmentRepairDeferrals(boundQuerier{ctx: ctx, q: tx}, expected.ID); err != nil {
			return err
		}
		if oldHas != hasAttachments || count != oldCount {
			if _, err := tx.Exec(`UPDATE messages SET has_attachments = ?, attachment_count = ? WHERE id = ?`,
				hasAttachments, count, expected.ID); err != nil {
				return err
			}
			changed = true
		}
		if changed {
			return s.bumpDerivedDataRevision(tx)
		}
		return nil
	})
}
