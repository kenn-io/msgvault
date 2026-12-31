package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
)

const voiceSearchSetting = "voice_transcript_search_enabled"

func voiceSearchSQL(pg bool, messageID string) string {
	order := `attachment_id, vault_uid, source_id, source_version_id, content_version_id`
	aggregate := `GROUP_CONCAT(transcript_text, char(10))`
	if pg {
		aggregate = `STRING_AGG(transcript_text, E'\n' ORDER BY ` + order + `)`
	}
	return `COALESCE((SELECT ` + aggregate + ` FROM (SELECT transcript_text, ` + order + ` FROM voice_transcripts WHERE message_id=` + messageID + ` ORDER BY ` + order + `)),'')`
}

// SetVoiceTranscriptSearch changes the search setting and removes saved speech when disabled.
func (s *Store) SetVoiceTranscriptSearch(ctx context.Context, enabled bool) error {
	return s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		value := "0"
		if enabled {
			value = "1"
		}
		if err := dbcore.SetArchiveMetadataValue(ctx, tx, voiceSearchSetting, value); err != nil {
			return err
		}
		if enabled {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `DELETE FROM voice_transcripts RETURNING message_id`)
		if err != nil {
			return err
		}
		var ids []int64
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		return s.reindexVoiceMessages(ctx, tx, ids)
	})
}

// VoiceTranscriptMappings returns a bounded page of retained Beeper recordings.
func (s *Store) VoiceTranscriptMappings(ctx context.Context, destination string, after int64, limit int) ([]mediadelivery.Mapping, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT `+ledger.OccurrenceColumns("o")+` FROM beeper_media_occurrences o`+ledger.CurrentJoin+`
		AND o.destination_key=? AND o.source_type='beeper' AND a.media_type='voice_note' AND o.retention_state='retained'
		AND o.transcript_sha256='' AND o.attachment_id>?
		AND NOT EXISTS (SELECT 1 FROM voice_transcripts v WHERE v.message_id=o.message_id AND v.attachment_id=o.attachment_id
			AND v.vault_uid=o.vault_uid AND v.source_id=o.source_id AND v.source_version_id=o.source_version_id AND v.content_version_id=o.content_version_id) ORDER BY o.attachment_id LIMIT ?`), destination, after, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var result []mediadelivery.Mapping
	for rows.Next() {
		var m mediadelivery.Mapping
		var next sql.NullTime
		targets := ledger.OccurrenceScanTargets(&m)
		targets[ledger.NextActionIndex] = &next
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		result = append(result, m)
	}
	return result, rows.Err()
}

// SaveVoiceTranscript checks the setting and retained version in the same transaction as the index update.
func (s *Store) SaveVoiceTranscript(ctx context.Context, m mediadelivery.Mapping, text string) error {
	return s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		result, err := tx.ExecContext(ctx, `UPDATE archive_metadata SET value=value WHERE key=? AND value='1'`, voiceSearchSetting)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if err := s.lockMeetingEvidenceWith(ctx, tx, m.MessageID); err != nil {
			return err
		}
		var current int
		err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM beeper_media_occurrences o`+ledger.CurrentJoin+`
			AND o.destination_key=? AND o.occurrence_ref=? AND o.revision=? AND o.retention_state='retained'
			AND o.transcript_sha256='' AND o.message_id=? AND o.attachment_id=? AND a.id=o.attachment_id AND m.id=o.message_id
			AND o.vault_uid=? AND o.source_id=? AND o.source_version_id=? AND o.content_version_id=?`, m.DestinationKey, m.OccurrenceRef, m.Revision, m.MessageID, m.AttachmentID, m.VaultUID, m.DocbankSourceID, m.SourceVersionID, m.ContentVersionID).Scan(&current)
		if err != nil || current != 1 {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO voice_transcripts(message_id,attachment_id,vault_uid,source_id,source_version_id,content_version_id,transcript_text) VALUES(?,?,?,?,?,?,?)
			ON CONFLICT(message_id,attachment_id,vault_uid,source_id,source_version_id,content_version_id) DO UPDATE SET transcript_text=excluded.transcript_text`, m.MessageID, m.AttachmentID, m.VaultUID, m.DocbankSourceID, m.SourceVersionID, m.ContentVersionID, text)
		if err != nil {
			return err
		}
		return s.reindexVoiceMessages(ctx, tx, []int64{m.MessageID})
	})
}

func (s *Store) reindexVoiceMessages(ctx context.Context, tx *loggedTx, ids []int64) error {
	if !s.FTS5Available() {
		return nil
	}
	q := boundQuerier{ctx: ctx, q: tx}
	for _, id := range ids {
		row, err := s.loadDerivedEmailText(q, id)
		if err != nil {
			return fmt.Errorf("load voice transcript message: %w", err)
		}
		var raw []byte
		var compression sql.NullString
		err = q.QueryRow(`SELECT raw_data, compression FROM message_raw WHERE message_id=? AND raw_format='beeper_json'`, id).Scan(&raw, &compression)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load voice message sender: %w", err)
		}
		row.fts.FromAddr = beeperFTSSender(raw, compression, row.fts.FromAddr)
		row.fts.Body = row.body
		if _, err := s.upsertFTSOrUnsearchable(q, row.fts); err != nil {
			return fmt.Errorf("index voice transcript: %w", err)
		}
	}
	return nil
}
