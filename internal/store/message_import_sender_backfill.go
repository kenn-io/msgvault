package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store/rawmessage"
)

// backfillMessageImportSenderEvidenceContext records the phone number of each
// API-imported sender as that source's evidence, as imports now do when they
// store a message. The message's sender row already supports the sender's
// name, but nothing else supports the number. Messages imported earlier have
// no such evidence, and an unchanged retry stores nothing, so only the stored
// request can restore it.
func (s *Store) backfillMessageImportSenderEvidenceContext(ctx context.Context) error {
	const batchSize = 256
	errTooLarge := errors.New("message import payload too large")
	type evidence struct {
		participant, source int64
		phone               string
	}
	recorded := make(map[evidence]struct{})
	var after int64
	for {
		rows, err := s.db.QueryContext(ctx, `SELECT m.id, m.source_id, m.sender_id, r.raw_data, r.compression
   FROM messages m
   JOIN sources source ON source.id = m.source_id
   JOIN message_raw r ON r.message_id = m.id
   WHERE m.id > ? AND source.source_type = 'message_import' AND r.raw_format = 'message_json'
     AND m.sender_id IS NOT NULL
   ORDER BY m.id LIMIT ?`, after, batchSize)
		if err != nil {
			return fmt.Errorf("read message import senders: %w", err)
		}
		var found []evidence
		count := 0
		for rows.Next() {
			var source, participant int64
			var compressed []byte
			var compression sql.NullString
			if err := rows.Scan(&after, &source, &participant, &compressed, &compression); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan message import sender: %w", err)
			}
			count++
			raw, _, err := rawmessage.DecodeBounded(compressed, compression, 64<<20, errTooLarge)
			if err != nil {
				continue
			}
			var payload struct {
				Sender struct {
					Email string `json:"email"`
					Phone string `json:"phone"`
				} `json:"sender"`
			}
			// An email resolves the sender, so only a phone-only sender's
			// number is the import's evidence.
			if json.Unmarshal(raw, &payload) != nil || payload.Sender.Email != "" || payload.Sender.Phone == "" {
				continue
			}
			found = append(found, evidence{participant, source, payload.Sender.Phone})
		}
		readErr := rows.Err()
		closeErr := rows.Close()
		if readErr != nil {
			return fmt.Errorf("iterate message import senders: %w", readErr)
		}
		if closeErr != nil {
			return closeErr
		}
		for _, item := range found {
			if _, done := recorded[item]; done {
				continue
			}
			sourceRef := "message_sender"
			if _, err := s.RecordContactObservationContext(ctx, item.participant, ParticipantContactObservationInput{
				SourceID: &item.source, AddressKind: ContactAddressPhone, OriginalValue: item.phone,
				Envelope: ValueEnvelopeInput{Source: ProvenanceArchiveObservation, SourceRef: &sourceRef},
			}); err != nil {
				return fmt.Errorf("backfill message import sender evidence: %w", err)
			}
			recorded[item] = struct{}{}
		}
		if count < batchSize {
			return nil
		}
	}
}
