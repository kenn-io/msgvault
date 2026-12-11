package store

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/msgvault/internal/mime"
)

var (
	pgBatchOwnerSendersSQL = (&PostgreSQLDialect{}).Rebind(
		`SELECT outer_p.id FROM participants outer_p WHERE outer_p.id = ANY(?::bigint[]) AND (` + senderOwnerFallback("outer_p.id", "?") + `)`,
	)
	pgBatchInsertMessagesSQL = `
		INSERT INTO messages (
			conversation_id, source_id, source_message_id, rfc822_message_id, list_id, message_type,
			sent_at, received_at, internal_date, sender_id, reply_to_message_id,
			is_from_me, source_is_from_me, identity_is_from_me,
			subject, snippet, size_estimate, has_attachments, attachment_count,
			archived_at, last_modified, is_sent, is_edited, hidden_text_present, embedding_revision,
			search_fts, search_fts_fields, indexing_version
		)
		SELECT
			u.conversation_id, u.source_id, u.source_message_id, u.rfc822_message_id, u.list_id, u.message_type,
			u.sent_at, u.received_at, u.internal_date, u.sender_id, u.reply_to_message_id,
			u.is_from_me, u.source_is_from_me, u.identity_is_from_me,
			u.subject, u.snippet, u.size_estimate, u.has_attachments, u.attachment_count,
			NOW(), NOW(), COALESCE(u.is_sent, TRUE), u.is_edited, u.hidden_text_present, u.embedding_revision,
			CASE WHEN u.has_fts THEN ` + pgFTSVectorFields("u.fts_subj", "u.fts_body", "u.fts_from", "u.fts_to", "u.fts_cc", "''") + ` ELSE NULL END,
			CASE WHEN u.has_fts AND u.fts_saturated THEN ARRAY[u.fts_subj, u.fts_from, u.fts_to, u.fts_cc, u.fts_body, '']::text[] ELSE NULL END,
			CASE WHEN u.has_fts THEN ` + strconv.Itoa(CurrentFTSIndexingVersion) + ` ELSE NULL END
		FROM UNNEST(
			$1::bigint[], $2::bigint[], $3::text[], $4::text[], $5::text[], $6::text[],
			$7::timestamptz[], $8::timestamptz[], $9::timestamptz[], $10::bigint[], $11::bigint[],
			$12::boolean[], $13::boolean[], $14::boolean[],
			$15::text[], $16::text[], $17::bigint[], $18::boolean[], $19::bigint[], $20::boolean[],
			$21::boolean[], $22::boolean[], $23::bigint[],
			$24::boolean[], $25::boolean[], $26::text[], $27::text[], $28::text[], $29::text[], $30::text[]
		) AS u(
			conversation_id, source_id, source_message_id, rfc822_message_id, list_id, message_type,
			sent_at, received_at, internal_date, sender_id, reply_to_message_id,
			is_from_me, source_is_from_me, identity_is_from_me,
			subject, snippet, size_estimate, has_attachments, attachment_count, is_sent,
			is_edited, hidden_text_present, embedding_revision,
			has_fts, fts_saturated, fts_subj, fts_body, fts_from, fts_to, fts_cc
		)
		RETURNING source_message_id, id`
)

// canBatchPersistMessagesPG reports whether batch can use the insert-only
// PostgreSQL UNNEST path for newly inserted rows.
func canBatchPersistMessagesPG(batch []*MessagePersistData) bool {
	if len(batch) < 2 {
		return false
	}
	sourceID := batch[0].Message.SourceID
	seen := make(map[string]struct{}, len(batch))
	for _, d := range batch {
		if d == nil || d.Message == nil {
			return false
		}
		m := d.Message
		if m.SourceID != sourceID {
			return false
		}
		if _, dup := seen[m.SourceMessageID]; dup {
			return false
		}
		seen[m.SourceMessageID] = struct{}{}
		if d.Conversation != nil || d.Delivery != nil || d.Metadata != nil ||
			d.SyncRunItem != nil || d.MIMEAttachmentReplacement != nil ||
			len(d.Attachments) > 0 || !d.PreserveLabels || d.IndexStoredFTS ||
			m.DeletedAt.Valid || m.IdentityDerivedIsFromMe ||
			IsEmailMessageType(m.MessageType) || IsMeetingMessageType(m.MessageType) ||
			m.MessageType == messageTypeCalendarEvent ||
			hasUsableFromEnvelope(d.Recipients) ||
			(d.FTS != nil && ftsDocMayOverflowPG(*d.FTS)) {
			return false
		}
	}
	return true
}

// persistMessagesBatchPG persists newly inserted rows in batch with multi-row
// UNNEST statements pipelined over pgx.Batch, and delegates any already-present
// rows to persistMessageWithParticipantsTx so update semantics stay in one
// place. It returns handled=false when no manual connection is active or fewer
// than two rows are new.
func (s *Store) persistMessagesBatchPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
) ([]int64, bool, error) {
	if tx.manualConn == nil {
		return nil, false, nil
	}
	sourceID := batch[0].Message.SourceID
	if err := s.requireSyncSource(sourceID); err != nil {
		return nil, true, err
	}

	sourceMsgIDs := make([]string, len(batch))
	senderSeen := make(map[int64]struct{}, len(batch))
	uniqueSenders := make([]int64, 0, len(batch))
	for i, d := range batch {
		sourceMsgIDs[i] = d.Message.SourceMessageID
		if d.Message.SenderID.Valid {
			sid := d.Message.SenderID.Int64
			if _, ok := senderSeen[sid]; !ok {
				senderSeen[sid] = struct{}{}
				uniqueSenders = append(uniqueSenders, sid)
			}
		}
	}

	// Wave 1: identify existing rows and owner senders in one round-trip.
	existing := make(map[string]struct{})
	ownerSenders := make(map[int64]bool)
	if err := tx.withPGXConn(func(conn *pgx.Conn) error {
		var b pgx.Batch
		b.Queue(`SELECT source_message_id FROM messages WHERE source_id = $1 AND source_message_id = ANY($2::text[])`, sourceID, sourceMsgIDs)
		if len(uniqueSenders) > 0 {
			b.Queue(pgBatchOwnerSendersSQL, uniqueSenders, sourceID, sourceID)
		}
		br := conn.SendBatch(ctx, &b)
		defer func() { _ = br.Close() }()
		if err := scanPGXRows(br, func(rows pgx.Rows) error {
			var smid string
			if err := rows.Scan(&smid); err != nil {
				return fmt.Errorf("scan existing source message id: %w", err)
			}
			existing[smid] = struct{}{}
			return nil
		}); err != nil {
			return fmt.Errorf("check existing batch messages: %w", err)
		}
		if len(uniqueSenders) > 0 {
			if err := scanPGXRows(br, func(rows pgx.Rows) error {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return fmt.Errorf("scan batch owner sender: %w", err)
				}
				ownerSenders[id] = true
				return nil
			}); err != nil {
				return fmt.Errorf("resolve batch owner senders: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			return fmt.Errorf("close batch preload: %w", err)
		}
		return nil
	}); err != nil {
		return nil, true, err
	}

	var newIdx, existIdx []int
	for i, d := range batch {
		if _, ok := existing[d.Message.SourceMessageID]; ok {
			existIdx = append(existIdx, i)
		} else {
			newIdx = append(newIdx, i)
		}
	}
	if len(newIdx) < 2 {
		return nil, false, nil
	}

	// Wave 2: insert all new messages in one UNNEST statement with inline FTS
	// and embedding metadata.
	n := len(newIdx)
	convIDsCol, sourceIDsCol, sizeEsts, attCounts, embedRevs := make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n)
	newSMIDs, msgTypes := make([]string, n), make([]string, n)
	rfcIDs, listIDs, subjects, snippets := make([]sql.NullString, n), make([]sql.NullString, n), make([]sql.NullString, n), make([]sql.NullString, n)
	sentAts, recvAts, internalDates := make([]sql.NullTime, n), make([]sql.NullTime, n), make([]sql.NullTime, n)
	senderIDs, replyToIDs := make([]sql.NullInt64, n), make([]sql.NullInt64, n)
	isFromMes, srcFromMes, idFromMes, hasAtts, isEditeds, hiddenTexts, hasFTS, ftsSaturated :=
		make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n)
	isSents := make([]sql.NullBool, n)
	ftsSubj, ftsBody, ftsFrom, ftsTo, ftsCc := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)

	ftsAvailable := s.FTS5Available()
	emptyBodyVal := embeddingRevisionBodyValue(sql.NullString{}, sql.NullString{})
	idxBySMID := make(map[string]int, n)
	for k, idx := range newIdx {
		d := batch[idx]
		m := d.Message
		idxBySMID[m.SourceMessageID] = idx
		convIDsCol[k], sourceIDsCol[k], newSMIDs[k] = m.ConversationID, m.SourceID, m.SourceMessageID
		rfcIDs[k], listIDs[k], msgTypes[k] = m.RFC822MessageID, m.ListID, m.MessageType
		sentAts[k], recvAts[k], internalDates[k] = m.SentAt, m.ReceivedAt, m.InternalDate
		senderIDs[k], replyToIDs[k] = m.SenderID, m.ReplyToMessageID
		srcFrom := m.IsFromMe && !m.IdentityDerivedIsFromMe
		idFrom := m.SenderID.Valid && ownerSenders[m.SenderID.Int64]
		isFromMes[k], srcFromMes[k], idFromMes[k] = srcFrom || idFrom, srcFrom, idFrom
		subjects[k], snippets[k], sizeEsts[k], isSents[k] = m.Subject, m.Snippet, m.SizeEstimate, m.IsSent
		hasAtts[k], attCounts[k], isEditeds[k] = m.HasAttachments, int64(m.AttachmentCount), d.Edited
		hiddenTexts[k] = d.BodyHTML.Valid && mime.HTMLHasHiddenText(d.BodyHTML.String)
		if embeddingRevisionBodyValue(d.BodyText, d.BodyHTML) != emptyBodyVal {
			embedRevs[k] = 1
		}
		if ftsAvailable && d.FTS != nil {
			prepared, fields := preparePostgresFTSDoc(*d.FTS)
			hasFTS[k], ftsSaturated[k] = true, len(fields) > 0
			ftsSubj[k], ftsBody[k], ftsFrom[k], ftsTo[k], ftsCc[k] =
				prepared.Subject, prepared.Body, prepared.FromAddr, prepared.ToAddrs, prepared.CcAddrs
		}
	}

	ids := make([]int64, len(batch))
	newIDs := make([]int64, 0, n)
	if err := tx.withPGXConn(func(conn *pgx.Conn) error {
		rows, err := conn.Query(ctx, pgBatchInsertMessagesSQL,
			convIDsCol, sourceIDsCol, newSMIDs, rfcIDs, listIDs, msgTypes,
			sentAts, recvAts, internalDates, senderIDs, replyToIDs,
			isFromMes, srcFromMes, idFromMes,
			subjects, snippets, sizeEsts, hasAtts, attCounts, isSents,
			isEditeds, hiddenTexts, embedRevs,
			hasFTS, ftsSaturated, ftsSubj, ftsBody, ftsFrom, ftsTo, ftsCc,
		)
		if err != nil {
			return fmt.Errorf("batch insert messages: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var smid string
			var id int64
			if err := rows.Scan(&smid, &id); err != nil {
				return fmt.Errorf("scan inserted message id: %w", err)
			}
			if idx, ok := idxBySMID[smid]; ok {
				ids[idx] = id
				newIDs = append(newIDs, id)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate inserted message ids: %w", err)
		}
		return nil
	}); err != nil {
		return nil, true, err
	}

	// Wave 3: pipeline bodies, raw payloads, recipients, reactions, activity
	// queue, and chat-members markers for newly inserted rows.
	type reactKey struct {
		msgID, participant int64
		kind, value        string
	}
	if err := tx.withPGXConn(func(conn *pgx.Conn) error {
		var b pgx.Batch
		var execCount int
		var probeReactions bool

		bodyIDs := make([]int64, 0, n)
		bodyTexts := make([]sql.NullString, 0, n)
		bodyHTMLs := make([]sql.NullString, 0, n)
		var rawIDs, recMsgIDs, recPartIDs, reactProbeIDs []int64
		var rawDatas [][]byte
		var rawFormats, recTypes, recNames []string
		var recEmails []sql.NullString
		var recRelayed []bool
		var anyReactions bool

		var compressed bytes.Buffer
		var zw *zlib.Writer
		defer func() {
			if zw != nil {
				zw.Reset(io.Discard)
				rawZlibWriterPool.Put(zw)
			}
		}()

		convSeen := make(map[int64]struct{}, 4)
		convIDs := make([]int64, 0, 4)
		seenReacts := make(map[reactKey]bool)

		for _, idx := range newIdx {
			d := batch[idx]
			id := ids[idx]
			cid := d.Message.ConversationID
			if _, ok := convSeen[cid]; !ok {
				convSeen[cid] = struct{}{}
				convIDs = append(convIDs, cid)
			}
			bodyIDs = append(bodyIDs, id)
			bodyTexts = append(bodyTexts, d.BodyText)
			bodyHTMLs = append(bodyHTMLs, d.BodyHTML)

			if len(d.RawMIME) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := compressRawPayload(&compressed, &zw, d.RawMIME); err != nil {
					return err
				}
				rawFormat := d.RawFormat
				if rawFormat == "" {
					rawFormat = emailLinkageRawFormat
				}
				rawIDs = append(rawIDs, id)
				rawDatas = append(rawDatas, bytes.Clone(compressed.Bytes()))
				rawFormats = append(rawFormats, rawFormat)
			}
			for _, rs := range d.Recipients {
				for _, r := range normalizedMessageRecipients(rs) {
					recMsgIDs = append(recMsgIDs, id)
					recPartIDs = append(recPartIDs, r.participantID)
					recTypes = append(recTypes, rs.Type)
					recNames = append(recNames, r.displayName)
					recEmails = append(recEmails, sql.NullString{String: r.email, Valid: r.email != ""})
					recRelayed = append(recRelayed, r.isRelayed)
				}
			}
			if d.Reactions != nil {
				reactProbeIDs = append(reactProbeIDs, id)
				var added int64
				for _, r := range *d.Reactions {
					k := reactKey{id, r.ParticipantID, r.Type, r.Value}
					if r.ParticipantID == 0 || seenReacts[k] {
						continue
					}
					seenReacts[k] = true
					anyReactions = true
					b.Queue(
						`INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value, created_at)
						 VALUES ($1, $2, $3, $4, $5)
						 ON CONFLICT (message_id, participant_id, reaction_type, reaction_value) DO NOTHING`,
						id, r.ParticipantID, r.Type, r.Value, sql.NullTime{Time: r.CreatedAt, Valid: !r.CreatedAt.IsZero()},
					)
					execCount++
					added++
				}
				d.ReactionsAdded = added
			}
		}

		b.Queue(
			`INSERT INTO message_bodies (message_id, body_text, body_html)
			 SELECT u.id, u.body_text, u.body_html
			 FROM UNNEST($1::bigint[], $2::text[], $3::text[]) AS u(id, body_text, body_html)`,
			bodyIDs, bodyTexts, bodyHTMLs,
		)
		execCount++
		if len(rawIDs) > 0 {
			b.Queue(
				`INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
				 SELECT u.id, u.raw_data, u.raw_format, 'zlib'
				 FROM UNNEST($1::bigint[], $2::bytea[], $3::text[]) AS u(id, raw_data, raw_format)`,
				rawIDs, rawDatas, rawFormats,
			)
			execCount++
		}
		if len(recMsgIDs) > 0 {
			b.Queue(
				`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed)
				 SELECT u.message_id, u.participant_id, u.recipient_type, u.display_name, u.email_address, u.is_relayed
				 FROM UNNEST($1::bigint[], $2::bigint[], $3::text[], $4::text[], $5::text[], $6::boolean[])
				 AS u(message_id, participant_id, recipient_type, display_name, email_address, is_relayed)`,
				recMsgIDs, recPartIDs, recTypes, recNames, recEmails, recRelayed,
			)
			execCount++
		}
		b.Queue(
			`INSERT INTO activity_projection_queue (message_id, revision, processed_revision)
			 SELECT u.id, 1, 0 FROM UNNEST($1::bigint[]) AS u(id) ON CONFLICT DO NOTHING`, newIDs,
		)
		execCount++
		if len(convIDs) > 0 {
			b.Queue(
				`INSERT INTO chat_members_dirty (conversation_id)
				 SELECT id FROM conversations WHERE id = ANY($1::bigint[]) AND conversation_type IN `+chatConversationTypesSQL+`
				 ON CONFLICT (conversation_id) DO UPDATE SET conversation_id = excluded.conversation_id`, convIDs,
			)
			execCount++
		}
		if len(reactProbeIDs) > 0 && !anyReactions {
			b.Queue(`SELECT 1 FROM reactions WHERE message_id = ANY($1::bigint[]) LIMIT 1`, reactProbeIDs)
			probeReactions = true
		}

		br := conn.SendBatch(ctx, &b)
		defer func() { _ = br.Close() }()
		for range execCount {
			if _, err := br.Exec(); err != nil {
				return fmt.Errorf("batch insert message children: %w", err)
			}
		}
		if probeReactions {
			var dummy int
			if err := br.QueryRow().Scan(&dummy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("probe reactions table: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			return fmt.Errorf("close batch insert: %w", err)
		}
		return nil
	}); err != nil {
		return nil, true, err
	}

	q := boundQuerier{ctx: ctx, q: tx}
	minInsertedByConv := make(map[int64]int64, 4)
	for _, idx := range newIdx {
		cid := batch[idx].Message.ConversationID
		if cur, ok := minInsertedByConv[cid]; !ok || ids[idx] < cur {
			minInsertedByConv[cid] = ids[idx]
		}
	}
	for cid, minID := range minInsertedByConv {
		if err := markConversationPolicyActivitySinceWith(q, cid, minID); err != nil {
			return nil, true, err
		}
	}

	// Delegate any already-existing rows in a mixed batch to the single-message
	// path so update semantics stay in persistMessageWith.
	for _, idx := range existIdx {
		data := batch[idx]
		id, err := s.persistMessageWithParticipantsTx(
			ctx, tx, nil, nil, func([]int64) *MessagePersistData { return data }, nil, s.persistMessageSnapshotAfter,
		)
		if err != nil {
			return nil, true, fmt.Errorf("persist message %s: %w", data.Message.SourceMessageID, err)
		}
		ids[idx] = id
	}
	return ids, true, nil
}

func scanPGXRows(br pgx.BatchResults, scan func(pgx.Rows) error) error {
	rows, err := br.Query()
	if err != nil {
		return fmt.Errorf("query batch rows: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate batch rows: %w", err)
	}
	return nil
}
