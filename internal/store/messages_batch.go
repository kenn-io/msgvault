package store

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/rawmessage"
)

var (
	pgBatchOwnerSendersSQL = (&PostgreSQLDialect{}).Rebind(
		`SELECT outer_p.id FROM participants outer_p WHERE outer_p.id = ANY(?::bigint[]) AND (` + senderOwnerFallback("outer_p.id", "?") + `)`,
	)
	pgReactionUpsertSQL      = (&PostgreSQLDialect{}).Rebind(reactionUpsertSQL)
	pgReactionDeleteSQL      = (&PostgreSQLDialect{}).Rebind(reactionDeleteSQL)
	pgBatchUpsertMessagesSQL = `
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
			CASE WHEN u.has_fts THEN ` + pgFTSVectorFields("u.fts_subj", "u.fts_body", "u.fts_from", "u.fts_to", "u.fts_cc", "u.fts_voice") + ` ELSE NULL END,
			CASE WHEN u.has_fts AND u.fts_saturated THEN ARRAY[u.fts_subj, u.fts_from, u.fts_to, u.fts_cc, u.fts_body, u.fts_voice]::text[] ELSE NULL END,
			CASE WHEN u.has_fts THEN ` + strconv.Itoa(CurrentFTSIndexingVersion) + ` ELSE NULL END
		FROM UNNEST(
			$1::bigint[], $2::bigint[], $3::text[], $4::text[], $5::text[], $6::text[],
			$7::timestamptz[], $8::timestamptz[], $9::timestamptz[], $10::bigint[], $11::bigint[],
			$12::boolean[], $13::boolean[], $14::boolean[],
			$15::text[], $16::text[], $17::bigint[], $18::boolean[], $19::bigint[], $20::boolean[],
			$21::boolean[], $22::boolean[], $23::bigint[],
			$24::boolean[], $25::boolean[], $26::text[], $27::text[], $28::text[], $29::text[], $30::text[], $31::text[]
		) AS u(
			conversation_id, source_id, source_message_id, rfc822_message_id, list_id, message_type,
			sent_at, received_at, internal_date, sender_id, reply_to_message_id,
			is_from_me, source_is_from_me, identity_is_from_me,
			subject, snippet, size_estimate, has_attachments, attachment_count, is_sent,
			is_edited, hidden_text_present, embedding_revision,
			has_fts, fts_saturated, fts_subj, fts_body, fts_from, fts_to, fts_cc, fts_voice
		)` + messageUpsertConflictCoreSQL + `
		rfc822_message_id = CASE
			WHEN NOT COALESCE(messages.is_sent, TRUE)
				AND NULLIF(excluded.rfc822_message_id, '') IS NOT NULL
				THEN excluded.rfc822_message_id
			ELSE COALESCE(NULLIF(messages.rfc822_message_id, ''), excluded.rfc822_message_id)
		END,
		has_attachments = excluded.has_attachments,
		attachment_count = excluded.attachment_count,
		is_sent = COALESCE(excluded.is_sent, messages.is_sent),
		is_edited = CASE WHEN excluded.is_edited THEN TRUE ELSE messages.is_edited END,
		hidden_text_present = excluded.hidden_text_present,
		search_fts = COALESCE(excluded.search_fts, messages.search_fts),
		search_fts_fields = CASE WHEN excluded.search_fts IS NOT NULL THEN excluded.search_fts_fields ELSE messages.search_fts_fields END,
		indexing_version = COALESCE(excluded.indexing_version, messages.indexing_version)
		RETURNING source_message_id, id`
)

type batchPriorMessageState struct {
	bodylessMessageJournalState

	bodyText              sql.NullString
	bodyHTML              sql.NullString
	hasAttachments        bool
	attachmentCount       int64
	hasStoredFromEnvelope bool
}

// CanBatchPersistMessages reports whether batch can use the pipelined
// PostgreSQL UNNEST path inside PersistMessagesContext.
func (s *Store) CanBatchPersistMessages(batch []*MessagePersistData) bool {
	return s.IsPostgreSQL() && canBatchPersistMessagesPG(batch)
}

// canBatchPersistMessagesPG reports whether batch can use the pipelined
// PostgreSQL UNNEST path with identical semantics to per-message persistence.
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
			d.SyncRunItem != nil || d.MIMEAttachmentReplacement != nil || d.ClearRawHistory ||
			len(d.Attachments) > 0 || !d.PreserveLabels || d.IndexStoredFTS ||
			m.DeletedAt.Valid || m.IdentityDerivedIsFromMe || m.ReplaceRFC822MessageID ||
			IsEmailMessageType(m.MessageType) || activityrecord.IsMeetingMessageType(m.MessageType) ||
			m.MessageType == messageTypeCalendarEvent ||
			hasUsableFromEnvelope(d.Recipients) ||
			(d.FTS != nil && ftsDocMayOverflowPG(*d.FTS)) {
			return false
		}
	}
	return true
}

// persistMessagesBatchPG persists a homogeneous PostgreSQL batch using one
// unified UNNEST message upsert plus pipelined pgx.Batch child writes, sharing
// conflict SQL, body/reaction diffing, raw compression, and post-upsert hooks
// with messages.go. It returns handled=false when no manual connection is
// active or a prior row needs reclassification or stored-envelope attribution.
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

	// Wave 1: preload prior message/body state and owner senders in one round-trip.
	priors := make(map[string]batchPriorMessageState)
	ownerSenders := make(map[int64]bool)
	if err := tx.withPGXConn(func(conn *pgx.Conn) error {
		var b pgx.Batch
		b.Queue(`
			SELECT m.source_message_id, m.id, m.message_type, m.conversation_id,
			       m.sent_at, m.received_at, m.internal_date,
			       m.sender_id, COALESCE(m.source_is_from_me, FALSE), m.subject,
			       EXISTS (SELECT 1 FROM embedding_changes ec WHERE ec.message_id = m.id),
			       (mb.message_id IS NOT NULL), mb.body_text, mb.body_html,
			       (m.deleted_at IS NOT NULL OR m.deleted_from_source_at IS NOT NULL),
			       COALESCE(m.has_attachments, FALSE), COALESCE(m.attachment_count, 0),
			       COALESCE(m.is_sent, TRUE),
			       EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id = m.id AND `+usableFromEnvelope+`)
			FROM messages m LEFT JOIN message_bodies mb ON mb.message_id = m.id
			WHERE m.source_id = $1 AND m.source_message_id = ANY($2::text[])`,
			sourceID, sourceMsgIDs,
		)
		if len(uniqueSenders) > 0 {
			b.Queue(pgBatchOwnerSendersSQL, uniqueSenders, sourceID, sourceID)
		}
		br := conn.SendBatch(ctx, &b)
		defer func() { _ = br.Close() }()
		if err := scanPGXRows(br, func(rows pgx.Rows) error {
			var smid string
			var p batchPriorMessageState
			if err := rows.Scan(
				&smid, &p.id, &p.messageType, &p.conversationID,
				&p.sentAt, &p.receivedAt, &p.internalDate,
				&p.senderID, &p.sourceIsFromMe, &p.subject,
				&p.journaled, &p.hasBody, &p.bodyText, &p.bodyHTML,
				&p.deleted, &p.hasAttachments, &p.attachmentCount,
				&p.isSent, &p.hasStoredFromEnvelope,
			); err != nil {
				return fmt.Errorf("scan batch message state: %w", err)
			}
			p.found = true
			priors[smid] = p
			return nil
		}); err != nil {
			return fmt.Errorf("preload batch message state: %w", err)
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
	for _, prior := range priors {
		pt := nullStringValue(prior.messageType)
		if IsEmailMessageType(pt) || activityrecord.IsMeetingMessageType(pt) || pt == messageTypeCalendarEvent || prior.hasStoredFromEnvelope {
			return nil, false, nil
		}
	}
	var movedRooms []movedMessageRoom
	for _, d := range batch {
		if prior, ok := priors[d.Message.SourceMessageID]; ok &&
			prior.conversationID.Valid && prior.conversationID.Int64 != d.Message.ConversationID {
			movedRooms = append(movedRooms, movedMessageRoom{
				from: prior.conversationID.Int64,
				to:   d.Message.ConversationID,
			})
		}
	}
	if len(movedRooms) > 0 {
		if err := s.carryMovedMessageOverridesTx(ctx, tx, movedRooms); err != nil {
			return nil, true, err
		}
	}

	type recKey struct {
		msgID   int64
		recType string
	}
	type recActivity struct {
		convID, msgID int64
		recType       string
		change        recipientActivityChange
	}

	ftsAvailable := s.FTS5Available()
	var existIDs, existRecIDs, existReactIDs []int64
	var anyNewReactNonEmpty bool
	for _, d := range batch {
		if prior, ok := priors[d.Message.SourceMessageID]; ok {
			existIDs = append(existIDs, prior.id)
			if len(d.Recipients) > 0 {
				existRecIDs = append(existRecIDs, prior.id)
			}
			if d.Reactions != nil {
				existReactIDs = append(existReactIDs, prior.id)
			}
		} else if d.Reactions != nil && len(*d.Reactions) > 0 {
			anyNewReactNonEmpty = true
		}
	}

	voiceByMsg := make(map[int64]string)
	existingRecs := make(map[recKey][]messageRecipientRow)
	existingReactsByMsg := make(map[int64]map[reactionIdentity]bool)
	loadVoice := ftsAvailable && len(existIDs) > 0
	if loadVoice || len(existRecIDs) > 0 || len(existReactIDs) > 0 {
		if err := tx.withPGXConn(func(conn *pgx.Conn) error {
			var b pgx.Batch
			if loadVoice {
				b.Queue(
					`SELECT message_id, STRING_AGG(transcript_text, E'\n' ORDER BY attachment_id, vault_uid, source_id, source_version_id, content_version_id)
					 FROM voice_transcripts WHERE message_id = ANY($1::bigint[]) GROUP BY message_id`, existIDs,
				)
			}
			if len(existRecIDs) > 0 {
				b.Queue(
					`SELECT message_id, recipient_type, participant_id, COALESCE(display_name, ''), COALESCE(email_address, ''), COALESCE(is_relayed, FALSE)
					 FROM message_recipients WHERE message_id = ANY($1::bigint[]) ORDER BY message_id, recipient_type, id`, existRecIDs,
				)
			}
			if len(existReactIDs) > 0 {
				b.Queue(`SELECT message_id, participant_id, reaction_type, reaction_value FROM reactions WHERE message_id = ANY($1::bigint[])`, existReactIDs)
			}
			br := conn.SendBatch(ctx, &b)
			defer func() { _ = br.Close() }()
			if loadVoice {
				if err := scanPGXRows(br, func(rows pgx.Rows) error {
					var id int64
					var text sql.NullString
					if err := rows.Scan(&id, &text); err != nil {
						return fmt.Errorf("scan batch voice transcript: %w", err)
					}
					if text.Valid && text.String != "" {
						voiceByMsg[id] = text.String
					}
					return nil
				}); err != nil {
					return fmt.Errorf("load batch voice transcripts: %w", err)
				}
			}
			if len(existRecIDs) > 0 {
				if err := scanPGXRows(br, func(rows pgx.Rows) error {
					var msgID int64
					var recType string
					var r messageRecipientRow
					if err := rows.Scan(&msgID, &recType, &r.participantID, &r.displayName, &r.email, &r.isRelayed); err != nil {
						return fmt.Errorf("scan batch message recipient: %w", err)
					}
					k := recKey{msgID: msgID, recType: recType}
					existingRecs[k] = append(existingRecs[k], r)
					return nil
				}); err != nil {
					return fmt.Errorf("load batch message recipients: %w", err)
				}
			}
			if len(existReactIDs) > 0 {
				if err := scanPGXRows(br, func(rows pgx.Rows) error {
					var msgID int64
					var k reactionIdentity
					if err := rows.Scan(&msgID, &k.participant, &k.kind, &k.value); err != nil {
						return fmt.Errorf("scan batch reaction: %w", err)
					}
					m := existingReactsByMsg[msgID]
					if m == nil {
						m = make(map[reactionIdentity]bool)
						existingReactsByMsg[msgID] = m
					}
					m[k] = true
					return nil
				}); err != nil {
					return fmt.Errorf("load batch reactions: %w", err)
				}
			}
			if err := br.Close(); err != nil {
				return fmt.Errorf("close existing batch preload: %w", err)
			}
			return nil
		}); err != nil {
			return nil, true, err
		}
	}

	// Wave 2: unified multi-row UNNEST upsert for both new and existing messages.
	n := len(batch)
	convIDsCol, sourceIDsCol, sizeEsts, attCounts, embedRevs := make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n)
	rfcIDs, listIDs, subjects, snippets := make([]sql.NullString, n), make([]sql.NullString, n), make([]sql.NullString, n), make([]sql.NullString, n)
	msgTypes := make([]string, n)
	sentAts, recvAts, internalDates := make([]sql.NullTime, n), make([]sql.NullTime, n), make([]sql.NullTime, n)
	senderIDs, replyToIDs := make([]sql.NullInt64, n), make([]sql.NullInt64, n)
	isFromMes, srcFromMes, idFromMes, hasAtts, isEditeds, hiddenTexts, hasFTS, ftsSaturated :=
		make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n), make([]bool, n)
	isSents := make([]sql.NullBool, n)
	ftsSubj, ftsBody, ftsFrom, ftsTo, ftsCc, ftsVoice := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)

	idxBySMID := make(map[string]int, n)
	bodyWrite := make([]bool, n)
	existEmbChanged := make([]bool, n)
	var invalidateFTSIdx, overflowFTSIdx []int

	for i, d := range batch {
		m := d.Message
		prior := priors[m.SourceMessageID]
		idxBySMID[m.SourceMessageID] = i
		convIDsCol[i], sourceIDsCol[i] = m.ConversationID, m.SourceID
		rfcIDs[i], listIDs[i], msgTypes[i] = m.RFC822MessageID, m.ListID, m.MessageType
		sentAts[i], recvAts[i], internalDates[i] = m.SentAt, m.ReceivedAt, m.InternalDate
		senderIDs[i], replyToIDs[i] = m.SenderID, m.ReplyToMessageID
		srcFrom := m.IsFromMe && !m.IdentityDerivedIsFromMe
		idFrom := m.SenderID.Valid && ownerSenders[m.SenderID.Int64]
		isFromMes[i], srcFromMes[i], idFromMes[i] = srcFrom || idFrom, srcFrom, idFrom
		subjects[i], snippets[i], sizeEsts[i] = m.Subject, m.Snippet, m.SizeEstimate
		if prior.found && !m.IsSent.Valid {
			isSents[i] = sql.NullBool{Bool: prior.isSent, Valid: true}
		} else {
			isSents[i] = m.IsSent
		}
		if prior.found && m.PreserveAttachmentStats {
			hasAtts[i], attCounts[i] = prior.hasAttachments, prior.attachmentCount
		} else {
			hasAtts[i], attCounts[i] = m.HasAttachments, int64(m.AttachmentCount)
		}
		isEditeds[i] = d.Edited
		hiddenTexts[i] = d.BodyHTML.Valid && mime.HTMLHasHiddenText(d.BodyHTML.String)

		writeB, embChanged, txtChanged := diffMessageBody(prior.found && prior.hasBody, prior.bodyText, prior.bodyHTML, d.BodyText, d.BodyHTML)
		bodyWrite[i] = writeB
		if !prior.found {
			if embChanged {
				embedRevs[i] = 1
			}
		} else {
			existEmbChanged[i] = embChanged
		}
		if ftsAvailable {
			if d.FTS != nil {
				doc := *d.FTS
				if prior.found {
					doc.voice, doc.voiceLoaded = voiceByMsg[prior.id], true
				}
				if ftsDocMayOverflowPG(doc) {
					overflowFTSIdx = append(overflowFTSIdx, i)
					if prior.found && txtChanged {
						invalidateFTSIdx = append(invalidateFTSIdx, i)
					}
				} else {
					prepared, fields := preparePostgresFTSDoc(doc)
					hasFTS[i], ftsSaturated[i] = true, len(fields) > 0
					ftsSubj[i], ftsBody[i], ftsFrom[i], ftsTo[i], ftsCc[i], ftsVoice[i] =
						prepared.Subject, prepared.Body, prepared.FromAddr, prepared.ToAddrs, prepared.CcAddrs, prepared.voice
				}
			} else if prior.found && txtChanged {
				invalidateFTSIdx = append(invalidateFTSIdx, i)
			}
		}
	}

	ids := make([]int64, n)
	if err := tx.withPGXConn(func(conn *pgx.Conn) error {
		rows, err := conn.Query(ctx, pgBatchUpsertMessagesSQL,
			convIDsCol, sourceIDsCol, sourceMsgIDs, rfcIDs, listIDs, msgTypes,
			sentAts, recvAts, internalDates, senderIDs, replyToIDs,
			isFromMes, srcFromMes, idFromMes,
			subjects, snippets, sizeEsts, hasAtts, attCounts, isSents,
			isEditeds, hiddenTexts, embedRevs,
			hasFTS, ftsSaturated, ftsSubj, ftsBody, ftsFrom, ftsTo, ftsCc, ftsVoice,
		)
		if err != nil {
			return fmt.Errorf("batch upsert messages: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var smid string
			var id int64
			if err := rows.Scan(&smid, &id); err != nil {
				return fmt.Errorf("scan upserted message id: %w", err)
			}
			if idx, ok := idxBySMID[smid]; ok {
				ids[idx] = id
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate upserted message ids: %w", err)
		}
		return nil
	}); err != nil {
		return nil, true, err
	}

	// Wave 3: pipeline bodies, changed-body embedding bumps, raw payloads,
	// recipients, reactions, activity queue, and chat-members markers.
	var recActivities []recActivity
	removedRecipients, err := s.invalidateAddedRecipientEvidence(ctx, tx, batch, ids, func(id int64, recType string) []messageRecipientRow {
		return existingRecs[recKey{msgID: id, recType: recType}]
	})
	if err != nil {
		return nil, true, err
	}
	if err := tx.withPGXConn(func(conn *pgx.Conn) error {
		var b pgx.Batch
		var execCount int
		var probeReactions bool

		var bodyIDs, embBumpIDs, rawIDs, newReactIDs []int64
		var bodyTexts, bodyHTMLs []sql.NullString
		var rawDatas, rawPlain [][]byte
		var rawFormats []string
		var recCols batchRecipientColumns

		var compressed bytes.Buffer
		var encoder rawmessage.Encoder
		defer encoder.Release()

		convSeen := make(map[int64]struct{}, 4)
		convIDs := make([]int64, 0, 4)

		for i, d := range batch {
			id := ids[i]
			m := d.Message
			prior := priors[m.SourceMessageID]
			if _, ok := convSeen[m.ConversationID]; !ok {
				convSeen[m.ConversationID] = struct{}{}
				convIDs = append(convIDs, m.ConversationID)
			}
			if bodyWrite[i] {
				bodyIDs = append(bodyIDs, id)
				bodyTexts = append(bodyTexts, d.BodyText)
				bodyHTMLs = append(bodyHTMLs, d.BodyHTML)
			}
			if existEmbChanged[i] {
				embBumpIDs = append(embBumpIDs, id)
			}
			if len(d.RawMIME) > 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
				if err := encoder.Compress(&compressed, d.RawMIME); err != nil {
					return err
				}
				rawFormat := d.RawFormat
				if rawFormat == "" {
					rawFormat = emailLinkageRawFormat
				}
				rawIDs = append(rawIDs, id)
				rawPlain = append(rawPlain, d.RawMIME)
				rawDatas = append(rawDatas, bytes.Clone(compressed.Bytes()))
				rawFormats = append(rawFormats, rawFormat)
			}
			for _, rs := range d.Recipients {
				desired := normalizedMessageRecipients(rs)
				if prior.found {
					prev := existingRecs[recKey{msgID: id, recType: rs.Type}]
					if sameMessageRecipientRows(prev, desired) {
						continue
					}
					b.Queue(`DELETE FROM message_recipients WHERE message_id = $1 AND recipient_type = $2`, id, rs.Type)
					execCount++
					if rs.Type == recipientTypeFrom || rs.Type == "mention" {
						recActivities = append(recActivities, recActivity{
							convID: m.ConversationID, msgID: id, recType: rs.Type,
							change: recipientActivityChangeOf(prev, desired),
						})
					}
				}
				recCols.add(id, rs.Type, desired)
			}
			if d.Reactions != nil {
				if !prior.found {
					newReactIDs = append(newReactIDs, id)
				}
				if len(existReactIDs) > 0 || anyNewReactNonEmpty {
					upserts, deletes, added := diffReactions(existingReactsByMsg[id], *d.Reactions)
					d.ReactionsAdded = added
					for _, r := range upserts {
						b.Queue(pgReactionUpsertSQL, id, r.ParticipantID, r.Type, r.Value, sql.NullTime{Time: r.CreatedAt, Valid: !r.CreatedAt.IsZero()})
						execCount++
					}
					for _, key := range deletes {
						b.Queue(pgReactionDeleteSQL, id, key.participant, key.kind, key.value)
						execCount++
					}
				}
			}
		}

		if len(bodyIDs) > 0 {
			b.Queue(
				`INSERT INTO message_bodies (message_id, body_text, body_html)
				 SELECT u.id, u.body_text, u.body_html
				 FROM UNNEST($1::bigint[], $2::text[], $3::text[]) AS u(id, body_text, body_html)
				 ON CONFLICT(message_id) DO UPDATE SET body_text = excluded.body_text, body_html = excluded.body_html`,
				bodyIDs, bodyTexts, bodyHTMLs,
			)
			execCount++
		}
		if len(embBumpIDs) > 0 {
			b.Queue(`UPDATE messages SET embed_gen = NULL, embedding_revision = embedding_revision + 1 WHERE id = ANY($1::bigint[])`, embBumpIDs)
			execCount++
		}
		if len(invalidateFTSIdx) > 0 {
			invIDs := make([]int64, len(invalidateFTSIdx))
			for k, idx := range invalidateFTSIdx {
				invIDs[k] = ids[idx]
			}
			b.Queue(`UPDATE messages SET search_fts = NULL, search_fts_fields = NULL, indexing_version = NULL WHERE id = ANY($1::bigint[])`, invIDs)
			execCount++
		}
		if len(rawIDs) > 0 {
			// Wave 2 has locked the messages. A Wave 1 preload could be stale.
			changed, err := changedRawIDsPG(ctx, conn, rawIDs, rawDatas, rawPlain, rawFormats)
			if err != nil {
				return fmt.Errorf("compare previous raw payloads: %w", err)
			}
			if len(changed) > 0 {
				b.Queue(archiveRawSQL+"ANY($1::bigint[])", changed)
				execCount++
			}
			b.Queue(
				`INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
				 SELECT u.id, u.raw_data, u.raw_format, 'zlib'
				 FROM UNNEST($1::bigint[], $2::bytea[], $3::text[]) AS u(id, raw_data, raw_format)
				 ON CONFLICT(message_id) DO UPDATE SET raw_data = excluded.raw_data, raw_format = excluded.raw_format, compression = excluded.compression`,
				rawIDs, rawDatas, rawFormats,
			)
			execCount++
		}
		if len(recCols.msgIDs) > 0 {
			b.Queue(
				`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed)
				 SELECT u.message_id, u.participant_id, u.recipient_type, u.display_name, u.email_address, u.is_relayed
				 FROM UNNEST($1::bigint[], $2::bigint[], $3::text[], $4::text[], $5::text[], $6::boolean[])
				 AS u(message_id, participant_id, recipient_type, display_name, email_address, is_relayed)`,
				recCols.msgIDs, recCols.partIDs, recCols.types, recCols.names, recCols.emails, recCols.relayed,
			)
			execCount++
		}
		b.Queue(
			`INSERT INTO activity_projection_queue (message_id, revision, processed_revision)
			 SELECT u.id, 1, 0 FROM UNNEST($1::bigint[]) AS u(id) ON CONFLICT DO NOTHING`, ids,
		)
		execCount++
		if len(convIDs) > 0 {
			b.Queue(
				`INSERT INTO chat_members_dirty (conversation_id)
				 SELECT id FROM conversations WHERE id = ANY($1::bigint[]) AND conversation_type IN `+identityindex.ChatConversationTypesSQL+`
				 ON CONFLICT (conversation_id) DO UPDATE SET conversation_id = excluded.conversation_id`, convIDs,
			)
			execCount++
		}
		if len(newReactIDs) > 0 && len(existReactIDs) == 0 && !anyNewReactNonEmpty {
			b.Queue(`SELECT 1 FROM reactions WHERE message_id = ANY($1::bigint[]) LIMIT 1`, newReactIDs)
			probeReactions = true
		}

		br := conn.SendBatch(ctx, &b)
		defer func() { _ = br.Close() }()
		for range execCount {
			if _, err := br.Exec(); err != nil {
				return fmt.Errorf("batch persist messages: %w", err)
			}
		}
		if probeReactions {
			var dummy int
			if err := br.QueryRow().Scan(&dummy); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("probe reactions table: %w", err)
			}
		}
		if err := br.Close(); err != nil {
			return fmt.Errorf("close batch persist: %w", err)
		}
		return nil
	}); err != nil {
		return nil, true, err
	}

	if err := s.invalidateRecipientEvidenceTx(ctx, tx, removedRecipients, nil); err != nil {
		return nil, true, err
	}

	// Post-batch deduplicated policy hints, existing-row journals, and FTS overflow.
	q := boundQuerier{ctx: ctx, q: tx}
	minInsertedByConv := make(map[int64]int64, 4)
	var dirtyConvs []int64
	for i, d := range batch {
		m := d.Message
		prior := priors[m.SourceMessageID]
		if !prior.found {
			if cur, ok := minInsertedByConv[m.ConversationID]; !ok || ids[i] < cur {
				minInsertedByConv[m.ConversationID] = ids[i]
			}
			continue
		}
		dirty, err := applyExistingMessagePostEffects(q, s.dialect, ids[i], prior.bodylessMessageJournalState, m, true, existEmbChanged[i])
		if err != nil {
			return nil, true, err
		}
		dirtyConvs = append(dirtyConvs, dirty...)
	}
	for cid, minID := range minInsertedByConv {
		if err := markConversationPolicyActivitySinceWith(q, cid, minID); err != nil {
			return nil, true, err
		}
	}
	for _, ra := range recActivities {
		if err := markRecipientActivityChangeWith(q, ra.convID, ra.msgID, ra.change); err != nil {
			return nil, true, fmt.Errorf("mark conversation policy dirty after %s recipients: %w", ra.recType, err)
		}
	}
	if len(dirtyConvs) > 0 {
		if err := markConversationPolicyActivitiesDirtyWith(q, dirtyConvs); err != nil {
			return nil, true, err
		}
	}
	for _, idx := range overflowFTSIdx {
		doc := *batch[idx].FTS
		doc.MessageID, doc.voice, doc.voiceLoaded = ids[idx], voiceByMsg[ids[idx]], true
		if _, err := s.upsertFTSOrUnsearchable(q, doc); err != nil {
			return nil, true, fmt.Errorf("upsert fts: %w", err)
		}
	}
	return ids, true, nil
}

// batchRecipientColumns holds the parallel UNNEST columns of one recipient insert.
type batchRecipientColumns struct {
	msgIDs, partIDs []int64
	types, names    []string
	emails          []sql.NullString
	relayed         []bool
}

func (c *batchRecipientColumns) add(msgID int64, recType string, rows []messageRecipientRow) {
	for _, r := range rows {
		c.msgIDs = append(c.msgIDs, msgID)
		c.partIDs = append(c.partIDs, r.participantID)
		c.types = append(c.types, recType)
		c.names = append(c.names, r.displayName)
		c.emails = append(c.emails, sql.NullString{String: r.email, Valid: r.email != ""})
		c.relayed = append(c.relayed, r.isRelayed)
	}
}

// invalidateAddedRecipientEvidence runs the recipient-support check for rows
// the batch adds to live Full messages. It must run before the batch writes,
// while the new support is still absent. It returns the rows the batch removes, for the same check
// after the batch's deletes land.
func (s *Store) invalidateAddedRecipientEvidence(
	ctx context.Context, tx *loggedTx, batch []*MessagePersistData, ids []int64,
	existing func(msgID int64, recType string) []messageRecipientRow,
) ([]messageRecipientRow, error) {
	visible, err := s.liveFullMessageIDs(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	added, removed := make(map[messageRecipientRow]struct{}), make(map[messageRecipientRow]struct{})
	for i, d := range batch {
		if _, ok := visible[ids[i]]; !ok {
			continue
		}
		for _, rs := range d.Recipients {
			diffRecipientRows(recipientRowSet(existing(ids[i], rs.Type)), recipientRowSet(normalizedMessageRecipients(rs)), added, removed)
		}
	}
	return slices.Collect(maps.Keys(removed)), s.invalidateRecipientEvidenceTx(ctx, tx, nil, slices.Collect(maps.Keys(added)))
}

// diffRecipientRows adds the rows only in want to added and those only in have to removed.
func diffRecipientRows(have, want, added, removed map[messageRecipientRow]struct{}) {
	for row := range want {
		if _, ok := have[row]; !ok {
			added[row] = struct{}{}
		}
	}
	for row := range have {
		if _, ok := want[row]; !ok {
			removed[row] = struct{}{}
		}
	}
}

// recipientRowSet keys rows by what a context shows, ignoring the relay flag.
func recipientRowSet(rows []messageRecipientRow) map[messageRecipientRow]struct{} {
	set := make(map[messageRecipientRow]struct{}, len(rows))
	for _, r := range rows {
		r.isRelayed = false
		set[r] = struct{}{}
	}
	return set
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

func changedRawIDsPG(ctx context.Context, conn *pgx.Conn, ids []int64, compressed, plain [][]byte, formats []string) ([]int64, error) {
	// Ordinality maps candidates back to the input even if the join reorders rows.
	rows, err := conn.Query(ctx, `
		SELECT u.pos, r.raw_data, r.compression FROM message_raw r
		JOIN UNNEST($1::bigint[], $2::bytea[]) WITH ORDINALITY AS u(id, raw_data, pos)
		  ON u.id = r.message_id
		WHERE r.raw_data <> u.raw_data OR COALESCE(r.compression, '') <> 'zlib'`, ids, compressed)
	if err != nil {
		return nil, fmt.Errorf("query stored raw payloads: %w", err)
	}
	defer rows.Close()
	var changed []int64
	for rows.Next() {
		var pos int
		var stored []byte
		var compression sql.NullString
		if err := rows.Scan(&pos, &stored, &compression); err != nil {
			return nil, fmt.Errorf("scan stored raw payload: %w", err)
		}
		if rawmessage.Changed(stored, compression, plain[pos-1], formats[pos-1]) {
			changed = append(changed, ids[pos-1])
		}
	}
	return changed, rows.Err()
}
