package store

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"fmt"
	"io"
	"strconv"

	"go.kenn.io/msgvault/internal/mime"
)

type batchPriorMessageState struct {
	bodylessMessageJournalState

	bodyText          sql.NullString
	bodyHTML          sql.NullString
	hiddenTextPresent bool
}

// canBatchPersistMessagesPG reports whether batch can use the multi-row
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
			d.SyncRunItem != nil || d.MIMEAttachmentReplacement != nil ||
			len(d.Attachments) > 0 || !d.PreserveLabels || d.IndexStoredFTS ||
			m.DeletedAt.Valid || m.IdentityDerivedIsFromMe ||
			IsEmailMessageType(m.MessageType) || IsMeetingMessageType(m.MessageType) ||
			m.MessageType == messageTypeCalendarEvent ||
			hasUsableFromEnvelope(d.Recipients) {
			return false
		}
		if d.FTS != nil && ftsDocMayOverflowPG(*d.FTS) {
			return false
		}
	}
	return true
}

// persistMessagesBatchPG persists a homogeneous PostgreSQL batch using
// multi-row UNNEST statements. It returns handled=false when a preloaded prior
// row requires type-reclassification cleanup, letting the caller fall back to
// the per-message path with no writes performed.
func (s *Store) persistMessagesBatchPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
) ([]int64, bool, error) {
	sourceID := batch[0].Message.SourceID
	if err := s.requireSyncSource(sourceID); err != nil {
		return nil, true, err
	}
	q := boundQuerier{ctx: ctx, q: tx}

	// 1. Preload prior messages and bodies in one query.
	sourceMsgIDs := make([]string, len(batch))
	for i, d := range batch {
		sourceMsgIDs[i] = d.Message.SourceMessageID
	}
	priors, err := loadBatchPriorStatePG(ctx, tx, sourceID, sourceMsgIDs)
	if err != nil {
		return nil, true, err
	}
	for _, prior := range priors {
		pt := nullStringValue(prior.messageType)
		if IsEmailMessageType(pt) || IsMeetingMessageType(pt) || pt == messageTypeCalendarEvent {
			return nil, false, nil
		}
	}

	// 2. Resolve sender owner attribution for all unique senders in one query.
	ownerSenders, err := loadBatchOwnerSendersPG(ctx, tx, sourceID, batch)
	if err != nil {
		return nil, true, err
	}

	// Partition batch indices into newly inserted vs existing messages.
	var newIdx, existIdx []int
	for i, d := range batch {
		if _, ok := priors[d.Message.SourceMessageID]; ok {
			existIdx = append(existIdx, i)
		} else {
			newIdx = append(newIdx, i)
		}
	}

	ftsAvailable := s.FTS5Available()
	ids := make([]int64, len(batch))
	bodyWriteIdx := make([]int, 0, len(batch))
	var existingBodyEmbeddingChanged map[int]bool
	var existingBodyTextChanged map[int]bool
	var overflowFTS []FTSDoc

	// 3a. Multi-row INSERT for new messages (with inline FTS, embedding_revision,
	// hidden_text_present, and is_edited so each row is written once).
	if len(newIdx) > 0 {
		if err := batchInsertMessagesPG(ctx, tx, batch, newIdx, ownerSenders, ftsAvailable, ids); err != nil {
			return nil, true, err
		}
		bodyWriteIdx = append(bodyWriteIdx, newIdx...)
	}

	// 3b. Multi-row UPDATE for existing messages.
	if len(existIdx) > 0 {
		existingIDs := make([]int64, len(existIdx))
		for k, idx := range existIdx {
			prior := priors[batch[idx].Message.SourceMessageID]
			ids[idx] = prior.id
			existingIDs[k] = prior.id
		}
		var voiceByMsg map[int64]string
		if ftsAvailable {
			voiceByMsg, err = loadBatchVoiceTranscriptsPG(ctx, tx, existingIDs)
			if err != nil {
				return nil, true, err
			}
		}
		existingBodyEmbeddingChanged = make(map[int]bool, len(existIdx))
		existingBodyTextChanged = make(map[int]bool, len(existIdx))
		for _, idx := range existIdx {
			d := batch[idx]
			prior := priors[d.Message.SourceMessageID]
			if !prior.hasBody {
				existingBodyEmbeddingChanged[idx] = embeddingRevisionBodyValue(d.BodyText, d.BodyHTML) != embeddingRevisionBodyValue(sql.NullString{}, sql.NullString{})
				existingBodyTextChanged[idx] = nullStringValue(d.BodyText) != ""
				bodyWriteIdx = append(bodyWriteIdx, idx)
			} else {
				embChanged := embeddingRevisionBodyValue(prior.bodyText, prior.bodyHTML) != embeddingRevisionBodyValue(d.BodyText, d.BodyHTML)
				txtChanged := nullStringValue(prior.bodyText) != nullStringValue(d.BodyText)
				existingBodyEmbeddingChanged[idx] = embChanged
				existingBodyTextChanged[idx] = txtChanged
				if d.BodyText != prior.bodyText || d.BodyHTML != prior.bodyHTML {
					bodyWriteIdx = append(bodyWriteIdx, idx)
				}
			}
		}
		overflowFTS, err = batchUpdateMessagesPG(
			ctx, tx, batch, existIdx, ownerSenders, ftsAvailable,
			voiceByMsg, existingBodyTextChanged, ids,
		)
		if err != nil {
			return nil, true, err
		}
	}

	// 4. Multi-row upsert for message_bodies (new messages + changed existing bodies).
	if len(bodyWriteIdx) > 0 {
		if err := batchUpsertMessageBodiesPG(ctx, tx, batch, bodyWriteIdx, ids); err != nil {
			return nil, true, err
		}
	}
	if len(existingBodyEmbeddingChanged) > 0 {
		var changedIDs []int64
		for _, idx := range existIdx {
			if existingBodyEmbeddingChanged[idx] {
				changedIDs = append(changedIDs, ids[idx])
			}
		}
		if len(changedIDs) > 0 {
			if _, err := tx.ExecContext(ctx,
				`UPDATE messages SET embed_gen = NULL, embedding_revision = embedding_revision + 1 WHERE id = ANY(?::bigint[])`,
				changedIDs,
			); err != nil {
				return nil, true, fmt.Errorf("batch bump embedding revision: %w", err)
			}
		}
	}

	// 5. Multi-row upsert for message_raw.
	if err := batchUpsertMessageRawPG(ctx, tx, batch, ids); err != nil {
		return nil, true, err
	}

	// 6. Batch recipients.
	if err := batchPersistRecipientsPG(ctx, tx, q, batch, newIdx, existIdx, ids); err != nil {
		return nil, true, err
	}

	// 7. Batch reactions.
	if err := batchPersistReactionsPG(ctx, tx, batch, newIdx, existIdx, ids); err != nil {
		return nil, true, err
	}

	// 8. Activity projection queue, chat members, conversation policy hints,
	// and bodyless embedding-change journal for existing rows.
	if err := batchEnqueueActivityAndSideEffectsPG(
		ctx, tx, q, s.dialect, batch, newIdx, existIdx, priors, existingBodyEmbeddingChanged, ids,
	); err != nil {
		return nil, true, err
	}

	// 9. Any existing message whose combined voice+body FTS exceeded 16 KiB uses
	// the SAVEPOINT derived_fts overflow recovery path.
	for _, doc := range overflowFTS {
		if _, err := s.upsertFTSOrUnsearchable(q, doc); err != nil {
			return nil, true, fmt.Errorf("upsert fts: %w", err)
		}
	}

	return ids, true, nil
}

func loadBatchPriorStatePG(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	sourceMsgIDs []string,
) (map[string]batchPriorMessageState, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT m.source_message_id, m.id, m.message_type, m.conversation_id,
		       m.sent_at, m.received_at, m.internal_date,
		       m.sender_id, COALESCE(m.source_is_from_me, FALSE), m.subject,
		       EXISTS (SELECT 1 FROM embedding_changes ec WHERE ec.message_id = m.id),
		       (mb.message_id IS NOT NULL),
		       mb.body_text, mb.body_html,
		       (m.deleted_at IS NOT NULL OR m.deleted_from_source_at IS NOT NULL),
		       COALESCE(m.hidden_text_present, FALSE)
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.source_message_id = ANY(?::text[])`,
		sourceID, sourceMsgIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("preload batch message state: %w", err)
	}
	defer func() { _ = rows.Close() }()
	priors := make(map[string]batchPriorMessageState)
	for rows.Next() {
		var smid string
		var p batchPriorMessageState
		if err := rows.Scan(
			&smid, &p.id, &p.messageType, &p.conversationID,
			&p.sentAt, &p.receivedAt, &p.internalDate,
			&p.senderID, &p.sourceIsFromMe, &p.subject,
			&p.journaled, &p.hasBody,
			&p.bodyText, &p.bodyHTML,
			&p.deleted, &p.hiddenTextPresent,
		); err != nil {
			return nil, fmt.Errorf("scan batch message state: %w", err)
		}
		p.found = true
		priors[smid] = p
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch message state: %w", err)
	}
	return priors, nil
}

func loadBatchOwnerSendersPG(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	batch []*MessagePersistData,
) (map[int64]bool, error) {
	unique := make([]int64, 0, len(batch))
	seen := make(map[int64]struct{}, len(batch))
	for _, d := range batch {
		if d.Message.SenderID.Valid {
			sid := d.Message.SenderID.Int64
			if _, ok := seen[sid]; !ok {
				seen[sid] = struct{}{}
				unique = append(unique, sid)
			}
		}
	}
	if len(unique) == 0 {
		return map[int64]bool{}, nil
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT outer_p.id FROM participants outer_p WHERE outer_p.id = ANY(?::bigint[]) AND (`+senderOwnerFallback("outer_p.id", "?")+`)`,
		unique, sourceID, sourceID,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve batch owner senders: %w", err)
	}
	defer func() { _ = rows.Close() }()
	owners := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan batch owner sender: %w", err)
		}
		owners[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch owner senders: %w", err)
	}
	return owners, nil
}

func loadBatchVoiceTranscriptsPG(
	ctx context.Context,
	tx *loggedTx,
	messageIDs []int64,
) (map[int64]string, error) {
	if len(messageIDs) == 0 {
		return map[int64]string{}, nil
	}
	order := `attachment_id, vault_uid, source_id, source_version_id, content_version_id`
	rows, err := tx.QueryContext(ctx,
		`SELECT message_id, STRING_AGG(transcript_text, E'\n' ORDER BY `+order+`)
		 FROM voice_transcripts
		 WHERE message_id = ANY(?::bigint[])
		 GROUP BY message_id`,
		messageIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("load batch voice transcripts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64]string)
	for rows.Next() {
		var id int64
		var text sql.NullString
		if err := rows.Scan(&id, &text); err != nil {
			return nil, fmt.Errorf("scan batch voice transcript: %w", err)
		}
		if text.Valid && text.String != "" {
			out[id] = text.String
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate batch voice transcripts: %w", err)
	}
	return out, nil
}

func batchInsertMessagesPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
	newIdx []int,
	ownerSenders map[int64]bool,
	ftsAvailable bool,
	ids []int64,
) error {
	n := len(newIdx)
	convIDs := make([]int64, n)
	sourceIDs := make([]int64, n)
	smids := make([]string, n)
	rfcIDs := make([]sql.NullString, n)
	listIDs := make([]sql.NullString, n)
	msgTypes := make([]string, n)
	sentAts := make([]sql.NullTime, n)
	recvAts := make([]sql.NullTime, n)
	internalDates := make([]sql.NullTime, n)
	senderIDs := make([]sql.NullInt64, n)
	replyToIDs := make([]sql.NullInt64, n)
	isFromMes := make([]bool, n)
	srcFromMes := make([]bool, n)
	idFromMes := make([]bool, n)
	subjects := make([]sql.NullString, n)
	snippets := make([]sql.NullString, n)
	sizeEsts := make([]int64, n)
	hasAtts := make([]bool, n)
	attCounts := make([]int64, n)
	isSents := make([]sql.NullBool, n)
	isEditeds := make([]bool, n)
	hiddenTexts := make([]bool, n)
	embedRevs := make([]int64, n)
	hasFTS := make([]bool, n)
	ftsSaturated := make([]bool, n)
	ftsSubj := make([]string, n)
	ftsBody := make([]string, n)
	ftsFrom := make([]string, n)
	ftsTo := make([]string, n)
	ftsCc := make([]string, n)

	idxBySMID := make(map[string]int, n)
	for k, idx := range newIdx {
		d := batch[idx]
		m := d.Message
		idxBySMID[m.SourceMessageID] = idx
		convIDs[k] = m.ConversationID
		sourceIDs[k] = m.SourceID
		smids[k] = m.SourceMessageID
		rfcIDs[k] = m.RFC822MessageID
		listIDs[k] = m.ListID
		msgTypes[k] = m.MessageType
		sentAts[k] = m.SentAt
		recvAts[k] = m.ReceivedAt
		internalDates[k] = m.InternalDate
		senderIDs[k] = m.SenderID
		replyToIDs[k] = m.ReplyToMessageID
		srcFrom := m.IsFromMe && !m.IdentityDerivedIsFromMe
		idFrom := m.SenderID.Valid && ownerSenders[m.SenderID.Int64]
		isFromMes[k] = srcFrom || idFrom
		srcFromMes[k] = srcFrom
		idFromMes[k] = idFrom
		subjects[k] = m.Subject
		snippets[k] = m.Snippet
		sizeEsts[k] = m.SizeEstimate
		hasAtts[k] = m.HasAttachments
		attCounts[k] = int64(m.AttachmentCount)
		isSents[k] = m.IsSent
		isEditeds[k] = d.Edited
		hiddenTexts[k] = d.BodyHTML.Valid && mime.HTMLHasHiddenText(d.BodyHTML.String)
		if embeddingRevisionBodyValue(d.BodyText, d.BodyHTML) != embeddingRevisionBodyValue(sql.NullString{}, sql.NullString{}) {
			embedRevs[k] = 1
		}
		if ftsAvailable && d.FTS != nil {
			doc, fields := preparePostgresFTSDoc(*d.FTS)
			hasFTS[k] = true
			ftsSaturated[k] = len(fields) > 0
			ftsSubj[k] = doc.Subject
			ftsBody[k] = doc.Body
			ftsFrom[k] = doc.FromAddr
			ftsTo[k] = doc.ToAddrs
			ftsCc[k] = doc.CcAddrs
		}
	}

	ftsExpr := pgFTSVectorFields("u.fts_subj", "u.fts_body", "u.fts_from", "u.fts_to", "u.fts_cc", "''")
	ftsVer := strconv.Itoa(CurrentFTSIndexingVersion)
	rows, err := tx.QueryContext(ctx, `
		INSERT INTO messages (
			conversation_id, source_id, source_message_id,
			rfc822_message_id, list_id, message_type,
			sent_at, received_at, internal_date, sender_id,
			reply_to_message_id,
			is_from_me, source_is_from_me, identity_is_from_me,
			subject, snippet, size_estimate,
			has_attachments, attachment_count, archived_at, last_modified, is_sent,
			is_edited, hidden_text_present, embedding_revision,
			search_fts, search_fts_fields, indexing_version
		)
		SELECT
			u.conversation_id, u.source_id, u.source_message_id,
			u.rfc822_message_id, u.list_id, u.message_type,
			u.sent_at, u.received_at, u.internal_date, u.sender_id,
			u.reply_to_message_id,
			u.is_from_me, u.source_is_from_me, u.identity_is_from_me,
			u.subject, u.snippet, u.size_estimate,
			u.has_attachments, u.attachment_count, NOW(), NOW(), COALESCE(u.is_sent, TRUE),
			u.is_edited, u.hidden_text_present, u.embedding_revision,
			CASE WHEN u.has_fts THEN `+ftsExpr+` ELSE NULL END,
			CASE WHEN u.has_fts AND u.fts_saturated THEN ARRAY[u.fts_subj, u.fts_from, u.fts_to, u.fts_cc, u.fts_body, '']::text[] ELSE NULL END,
			CASE WHEN u.has_fts THEN `+ftsVer+` ELSE NULL END
		FROM UNNEST(
			?::bigint[], ?::bigint[], ?::text[],
			?::text[], ?::text[], ?::text[],
			?::timestamptz[], ?::timestamptz[], ?::timestamptz[], ?::bigint[],
			?::bigint[],
			?::boolean[], ?::boolean[], ?::boolean[],
			?::text[], ?::text[], ?::bigint[],
			?::boolean[], ?::bigint[], ?::boolean[],
			?::boolean[], ?::boolean[], ?::bigint[],
			?::boolean[], ?::boolean[], ?::text[], ?::text[], ?::text[], ?::text[], ?::text[]
		) AS u(
			conversation_id, source_id, source_message_id,
			rfc822_message_id, list_id, message_type,
			sent_at, received_at, internal_date, sender_id,
			reply_to_message_id,
			is_from_me, source_is_from_me, identity_is_from_me,
			subject, snippet, size_estimate,
			has_attachments, attachment_count, is_sent,
			is_edited, hidden_text_present, embedding_revision,
			has_fts, fts_saturated, fts_subj, fts_body, fts_from, fts_to, fts_cc
		)
		ON CONFLICT(source_id, source_message_id) DO UPDATE SET
			last_modified = excluded.last_modified,
			embed_gen = CASE
				WHEN COALESCE(messages.subject, '') <> COALESCE(excluded.subject, '')
					OR COALESCE(messages.message_type, '') <> COALESCE(excluded.message_type, '')
					OR messages.conversation_id <> excluded.conversation_id THEN NULL
				ELSE messages.embed_gen
			END,
			embedding_revision = messages.embedding_revision + CASE
				WHEN COALESCE(messages.subject, '') <> COALESCE(excluded.subject, '')
					OR COALESCE(messages.message_type, '') <> COALESCE(excluded.message_type, '')
					OR messages.conversation_id <> excluded.conversation_id THEN 1
				ELSE 0
			END,
			message_type = excluded.message_type,
			conversation_id = excluded.conversation_id,
			rfc822_message_id = COALESCE(NULLIF(messages.rfc822_message_id, ''), excluded.rfc822_message_id),
			list_id = excluded.list_id,
			sent_at = excluded.sent_at,
			received_at = excluded.received_at,
			internal_date = excluded.internal_date,
			sender_id = excluded.sender_id,
			is_from_me = excluded.is_from_me,
			source_is_from_me = excluded.source_is_from_me,
			identity_is_from_me = excluded.identity_is_from_me,
			subject = excluded.subject,
			snippet = excluded.snippet,
			size_estimate = excluded.size_estimate,
			has_attachments = excluded.has_attachments,
			attachment_count = excluded.attachment_count,
			is_sent = COALESCE(excluded.is_sent, messages.is_sent),
			is_edited = CASE WHEN excluded.is_edited THEN TRUE ELSE messages.is_edited END,
			hidden_text_present = excluded.hidden_text_present,
			search_fts = COALESCE(excluded.search_fts, messages.search_fts),
			search_fts_fields = CASE WHEN excluded.search_fts IS NOT NULL THEN excluded.search_fts_fields ELSE messages.search_fts_fields END,
			indexing_version = COALESCE(excluded.indexing_version, messages.indexing_version)
		RETURNING source_message_id, id`,
		convIDs, sourceIDs, smids,
		rfcIDs, listIDs, msgTypes,
		sentAts, recvAts, internalDates, senderIDs,
		replyToIDs,
		isFromMes, srcFromMes, idFromMes,
		subjects, snippets, sizeEsts,
		hasAtts, attCounts, isSents,
		isEditeds, hiddenTexts, embedRevs,
		hasFTS, ftsSaturated, ftsSubj, ftsBody, ftsFrom, ftsTo, ftsCc,
	)
	if err != nil {
		return fmt.Errorf("batch insert messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var smid string
		var id int64
		if err := rows.Scan(&smid, &id); err != nil {
			return fmt.Errorf("scan inserted message id: %w", err)
		}
		if idx, ok := idxBySMID[smid]; ok {
			ids[idx] = id
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate inserted message ids: %w", err)
	}
	return nil
}

func batchUpdateMessagesPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
	existIdx []int,
	ownerSenders map[int64]bool,
	ftsAvailable bool,
	voiceByMsg map[int64]string,
	bodyTextChanged map[int]bool,
	ids []int64,
) ([]FTSDoc, error) {
	n := len(existIdx)
	msgIDs := make([]int64, n)
	convIDs := make([]int64, n)
	rfcIDs := make([]sql.NullString, n)
	listIDs := make([]sql.NullString, n)
	msgTypes := make([]string, n)
	sentAts := make([]sql.NullTime, n)
	recvAts := make([]sql.NullTime, n)
	internalDates := make([]sql.NullTime, n)
	senderIDs := make([]sql.NullInt64, n)
	isFromMes := make([]bool, n)
	srcFromMes := make([]bool, n)
	idFromMes := make([]bool, n)
	subjects := make([]sql.NullString, n)
	snippets := make([]sql.NullString, n)
	sizeEsts := make([]int64, n)
	hasAtts := make([]bool, n)
	attCounts := make([]int64, n)
	preserveAtts := make([]bool, n)
	isSents := make([]sql.NullBool, n)
	isEditeds := make([]bool, n)
	hiddenTexts := make([]bool, n)
	hasFTS := make([]bool, n)
	invalidateFTS := make([]bool, n)
	ftsSaturated := make([]bool, n)
	ftsSubj := make([]string, n)
	ftsBody := make([]string, n)
	ftsFrom := make([]string, n)
	ftsTo := make([]string, n)
	ftsCc := make([]string, n)
	ftsVoice := make([]string, n)

	var overflowFTS []FTSDoc
	for k, idx := range existIdx {
		d := batch[idx]
		m := d.Message
		id := ids[idx]
		msgIDs[k] = id
		convIDs[k] = m.ConversationID
		rfcIDs[k] = m.RFC822MessageID
		listIDs[k] = m.ListID
		msgTypes[k] = m.MessageType
		sentAts[k] = m.SentAt
		recvAts[k] = m.ReceivedAt
		internalDates[k] = m.InternalDate
		senderIDs[k] = m.SenderID
		srcFrom := m.IsFromMe && !m.IdentityDerivedIsFromMe
		idFrom := m.SenderID.Valid && ownerSenders[m.SenderID.Int64]
		isFromMes[k] = srcFrom || idFrom
		srcFromMes[k] = srcFrom
		idFromMes[k] = idFrom
		subjects[k] = m.Subject
		snippets[k] = m.Snippet
		sizeEsts[k] = m.SizeEstimate
		hasAtts[k] = m.HasAttachments
		attCounts[k] = int64(m.AttachmentCount)
		preserveAtts[k] = m.PreserveAttachmentStats
		isSents[k] = m.IsSent
		isEditeds[k] = d.Edited
		hiddenTexts[k] = d.BodyHTML.Valid && mime.HTMLHasHiddenText(d.BodyHTML.String)
		if ftsAvailable {
			if d.FTS != nil {
				doc := *d.FTS
				doc.MessageID = id
				doc.voice = voiceByMsg[id]
				doc.voiceLoaded = true
				if ftsDocMayOverflowPG(doc) {
					overflowFTS = append(overflowFTS, doc)
					invalidateFTS[k] = bodyTextChanged[idx]
				} else {
					prepared, fields := preparePostgresFTSDoc(doc)
					hasFTS[k] = true
					ftsSaturated[k] = len(fields) > 0
					ftsSubj[k] = prepared.Subject
					ftsBody[k] = prepared.Body
					ftsFrom[k] = prepared.FromAddr
					ftsTo[k] = prepared.ToAddrs
					ftsCc[k] = prepared.CcAddrs
					ftsVoice[k] = prepared.voice
				}
			} else if bodyTextChanged[idx] {
				invalidateFTS[k] = true
			}
		}
	}

	ftsExpr := pgFTSVectorFields("u.fts_subj", "u.fts_body", "u.fts_from", "u.fts_to", "u.fts_cc", "u.fts_voice")
	ftsVer := strconv.Itoa(CurrentFTSIndexingVersion)
	_, err := tx.ExecContext(ctx, `
		UPDATE messages AS m
		SET
			last_modified = NOW(),
			embed_gen = CASE
				WHEN COALESCE(m.subject, '') <> COALESCE(u.subject, '')
					OR COALESCE(m.message_type, '') <> COALESCE(u.message_type, '')
					OR m.conversation_id <> u.conversation_id THEN NULL
				ELSE m.embed_gen
			END,
			embedding_revision = m.embedding_revision + CASE
				WHEN COALESCE(m.subject, '') <> COALESCE(u.subject, '')
					OR COALESCE(m.message_type, '') <> COALESCE(u.message_type, '')
					OR m.conversation_id <> u.conversation_id THEN 1
				ELSE 0
			END,
			message_type = u.message_type,
			conversation_id = u.conversation_id,
			rfc822_message_id = COALESCE(NULLIF(m.rfc822_message_id, ''), u.rfc822_message_id),
			list_id = u.list_id,
			sent_at = u.sent_at,
			received_at = u.received_at,
			internal_date = u.internal_date,
			sender_id = u.sender_id,
			is_from_me = u.is_from_me,
			source_is_from_me = u.source_is_from_me,
			identity_is_from_me = u.identity_is_from_me,
			subject = u.subject,
			snippet = u.snippet,
			size_estimate = u.size_estimate,
			has_attachments = CASE WHEN u.preserve_att THEN m.has_attachments ELSE u.has_attachments END,
			attachment_count = CASE WHEN u.preserve_att THEN m.attachment_count ELSE u.attachment_count END,
			is_sent = COALESCE(u.is_sent, m.is_sent),
			is_edited = CASE WHEN u.is_edited THEN TRUE ELSE m.is_edited END,
			hidden_text_present = u.hidden_text_present,
			search_fts = CASE
				WHEN u.has_fts THEN `+ftsExpr+`
				WHEN u.invalidate_fts THEN NULL
				ELSE m.search_fts
			END,
			search_fts_fields = CASE
				WHEN u.has_fts AND u.fts_saturated THEN ARRAY[u.fts_subj, u.fts_from, u.fts_to, u.fts_cc, u.fts_body, u.fts_voice]::text[]
				WHEN u.has_fts OR u.invalidate_fts THEN NULL
				ELSE m.search_fts_fields
			END,
			indexing_version = CASE
				WHEN u.has_fts THEN `+ftsVer+`
				WHEN u.invalidate_fts THEN NULL
				ELSE m.indexing_version
			END
		FROM UNNEST(
			?::bigint[], ?::bigint[], ?::text[], ?::text[], ?::text[],
			?::timestamptz[], ?::timestamptz[], ?::timestamptz[], ?::bigint[],
			?::boolean[], ?::boolean[], ?::boolean[],
			?::text[], ?::text[], ?::bigint[],
			?::boolean[], ?::bigint[], ?::boolean[], ?::boolean[],
			?::boolean[], ?::boolean[],
			?::boolean[], ?::boolean[], ?::boolean[],
			?::text[], ?::text[], ?::text[], ?::text[], ?::text[], ?::text[]
		) AS u(
			id, conversation_id, rfc822_message_id, list_id, message_type,
			sent_at, received_at, internal_date, sender_id,
			is_from_me, source_is_from_me, identity_is_from_me,
			subject, snippet, size_estimate,
			has_attachments, attachment_count, preserve_att, is_sent,
			is_edited, hidden_text_present,
			has_fts, invalidate_fts, fts_saturated,
			fts_subj, fts_body, fts_from, fts_to, fts_cc, fts_voice
		)
		WHERE m.id = u.id`,
		msgIDs, convIDs, rfcIDs, listIDs, msgTypes,
		sentAts, recvAts, internalDates, senderIDs,
		isFromMes, srcFromMes, idFromMes,
		subjects, snippets, sizeEsts,
		hasAtts, attCounts, preserveAtts, isSents,
		isEditeds, hiddenTexts,
		hasFTS, invalidateFTS, ftsSaturated,
		ftsSubj, ftsBody, ftsFrom, ftsTo, ftsCc, ftsVoice,
	)
	if err != nil {
		return nil, fmt.Errorf("batch update messages: %w", err)
	}
	return overflowFTS, nil
}

func batchUpsertMessageBodiesPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
	indices []int,
	ids []int64,
) error {
	n := len(indices)
	msgIDs := make([]int64, n)
	texts := make([]sql.NullString, n)
	htmls := make([]sql.NullString, n)
	for k, idx := range indices {
		msgIDs[k] = ids[idx]
		texts[k] = batch[idx].BodyText
		htmls[k] = batch[idx].BodyHTML
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO message_bodies (message_id, body_text, body_html)
		SELECT u.id, u.body_text, u.body_html
		FROM UNNEST(?::bigint[], ?::text[], ?::text[]) AS u(id, body_text, body_html)
		ON CONFLICT(message_id) DO UPDATE SET
			body_text = excluded.body_text,
			body_html = excluded.body_html`,
		msgIDs, texts, htmls,
	)
	if err != nil {
		return fmt.Errorf("batch upsert message bodies: %w", err)
	}
	return nil
}

func batchUpsertMessageRawPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
	ids []int64,
) error {
	var msgIDs []int64
	var rawDatas [][]byte
	var rawFormats []string

	var compressed bytes.Buffer
	var w *zlib.Writer
	defer func() {
		if w != nil {
			w.Reset(io.Discard)
			rawZlibWriterPool.Put(w)
		}
	}()

	for i, d := range batch {
		if len(d.RawMIME) == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if w == nil {
			if pooled, ok := rawZlibWriterPool.Get().(*zlib.Writer); ok {
				w = pooled
			} else {
				w = zlib.NewWriter(&compressed)
			}
		}
		compressed.Reset()
		w.Reset(&compressed)
		if _, err := w.Write(d.RawMIME); err != nil {
			return fmt.Errorf("compress: %w", err)
		}
		if err := w.Close(); err != nil {
			return fmt.Errorf("close compressor: %w", err)
		}
		format := d.RawFormat
		if format == "" {
			format = emailLinkageRawFormat
		}
		msgIDs = append(msgIDs, ids[i])
		rawDatas = append(rawDatas, bytes.Clone(compressed.Bytes()))
		rawFormats = append(rawFormats, format)
	}
	if len(msgIDs) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
		SELECT u.id, u.raw_data, u.raw_format, 'zlib'
		FROM UNNEST(?::bigint[], ?::bytea[], ?::text[]) AS u(id, raw_data, raw_format)
		ON CONFLICT(message_id) DO UPDATE SET
			raw_data = excluded.raw_data,
			raw_format = excluded.raw_format,
			compression = excluded.compression`,
		msgIDs, rawDatas, rawFormats,
	)
	if err != nil {
		return fmt.Errorf("batch upsert message raw: %w", err)
	}
	return nil
}

func batchPersistRecipientsPG(
	ctx context.Context,
	tx *loggedTx,
	q querier,
	batch []*MessagePersistData,
	newIdx, existIdx []int,
	ids []int64,
) error {
	var insMsgIDs []int64
	var insPartIDs []int64
	var insTypes []string
	var insNames []string
	var insEmails []sql.NullString
	var insRelayed []bool

	appendRows := func(msgID int64, recType string, rows []messageRecipientRow) {
		for _, r := range rows {
			insMsgIDs = append(insMsgIDs, msgID)
			insPartIDs = append(insPartIDs, r.participantID)
			insTypes = append(insTypes, recType)
			insNames = append(insNames, r.displayName)
			insEmails = append(insEmails, sql.NullString{String: r.email, Valid: r.email != ""})
			insRelayed = append(insRelayed, r.isRelayed)
		}
	}

	for _, idx := range newIdx {
		msgID := ids[idx]
		for _, rs := range batch[idx].Recipients {
			appendRows(msgID, rs.Type, normalizedMessageRecipients(rs))
		}
	}

	if len(existIdx) > 0 {
		existWithRecs := make([]int64, 0, len(existIdx))
		for _, idx := range existIdx {
			if len(batch[idx].Recipients) > 0 {
				existWithRecs = append(existWithRecs, ids[idx])
			}
		}
		if len(existWithRecs) > 0 {
			type recKey struct {
				msgID   int64
				recType string
			}
			existingByKey := make(map[recKey][]messageRecipientRow)
			rows, err := tx.QueryContext(ctx, `
				SELECT message_id, recipient_type, participant_id,
				       COALESCE(display_name, ''), COALESCE(email_address, ''),
				       COALESCE(is_relayed, FALSE)
				FROM message_recipients
				WHERE message_id = ANY(?::bigint[])
				ORDER BY message_id, recipient_type, id`,
				existWithRecs,
			)
			if err != nil {
				return fmt.Errorf("load batch message recipients: %w", err)
			}
			for rows.Next() {
				var msgID int64
				var recType string
				var r messageRecipientRow
				if err := rows.Scan(&msgID, &recType, &r.participantID, &r.displayName, &r.email, &r.isRelayed); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan batch message recipient: %w", err)
				}
				k := recKey{msgID: msgID, recType: recType}
				existingByKey[k] = append(existingByKey[k], r)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if err := rows.Err(); err != nil {
				return err
			}

			var delMsgIDs []int64
			var delTypes []string
			chatDirtyConvs := make(map[int64]struct{})
			for _, idx := range existIdx {
				d := batch[idx]
				msgID := ids[idx]
				for _, rs := range d.Recipients {
					desired := normalizedMessageRecipients(rs)
					k := recKey{msgID: msgID, recType: rs.Type}
					prev := existingByKey[k]
					if sameMessageRecipientRows(prev, desired) {
						continue
					}
					delMsgIDs = append(delMsgIDs, msgID)
					delTypes = append(delTypes, rs.Type)
					if len(desired) > 0 {
						chatDirtyConvs[d.Message.ConversationID] = struct{}{}
						appendRows(msgID, rs.Type, desired)
					}
					if rs.Type == recipientTypeFrom || rs.Type == "mention" {
						change := recipientActivityChangeOf(prev, desired)
						if err := markRecipientActivityChangeWith(q, d.Message.ConversationID, msgID, change); err != nil {
							return fmt.Errorf("mark conversation policy dirty after %s recipients: %w", rs.Type, err)
						}
					}
				}
			}
			if len(delMsgIDs) > 0 {
				if _, err := tx.ExecContext(ctx, `
					DELETE FROM message_recipients mr
					USING UNNEST(?::bigint[], ?::text[]) AS u(message_id, recipient_type)
					WHERE mr.message_id = u.message_id AND mr.recipient_type = u.recipient_type`,
					delMsgIDs, delTypes,
				); err != nil {
					return fmt.Errorf("batch delete message recipients: %w", err)
				}
			}
			if len(chatDirtyConvs) > 0 {
				convIDs := make([]int64, 0, len(chatDirtyConvs))
				for cid := range chatDirtyConvs {
					convIDs = append(convIDs, cid)
				}
				if err := batchEnqueueChatMembersPG(ctx, tx, convIDs); err != nil {
					return err
				}
			}
		}
	}

	if len(insMsgIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed)
			SELECT u.message_id, u.participant_id, u.recipient_type, u.display_name, u.email_address, u.is_relayed
			FROM UNNEST(?::bigint[], ?::bigint[], ?::text[], ?::text[], ?::text[], ?::boolean[])
				AS u(message_id, participant_id, recipient_type, display_name, email_address, is_relayed)`,
			insMsgIDs, insPartIDs, insTypes, insNames, insEmails, insRelayed,
		); err != nil {
			return fmt.Errorf("batch insert message recipients: %w", err)
		}
	}
	return nil
}

func batchPersistReactionsPG(
	ctx context.Context,
	tx *loggedTx,
	batch []*MessagePersistData,
	newIdx, existIdx []int,
	ids []int64,
) error {
	var checkNewIDs []int64
	var anyNewNonEmpty bool
	for _, idx := range newIdx {
		if batch[idx].Reactions != nil {
			checkNewIDs = append(checkNewIDs, ids[idx])
			if len(*batch[idx].Reactions) > 0 {
				anyNewNonEmpty = true
			}
		}
	}
	var existReactionIDs []int64
	for _, idx := range existIdx {
		if batch[idx].Reactions != nil {
			existReactionIDs = append(existReactionIDs, ids[idx])
		}
	}
	if len(checkNewIDs) == 0 && len(existReactionIDs) == 0 {
		return nil
	}
	// Fast path: all new messages with empty reaction snapshots. Still probe
	// reactions once so fault-injection tests dropping the table fail cleanly.
	if len(existReactionIDs) == 0 && !anyNewNonEmpty {
		var dummy int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM reactions WHERE message_id = ANY(?::bigint[]) LIMIT 1`,
			checkNewIDs,
		).Scan(&dummy)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		return nil
	}

	type reactionKey struct {
		msgID       int64
		participant int64
		kind, value string
	}
	existing := make(map[reactionKey]bool)
	if len(existReactionIDs) > 0 {
		rows, err := tx.QueryContext(ctx,
			`SELECT message_id, participant_id, reaction_type, reaction_value FROM reactions WHERE message_id = ANY(?::bigint[])`,
			existReactionIDs,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k reactionKey
			if err := rows.Scan(&k.msgID, &k.participant, &k.kind, &k.value); err != nil {
				_ = rows.Close()
				return err
			}
			existing[k] = true
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}

	seen := make(map[reactionKey]bool)
	var upMsgIDs, upPartIDs []int64
	var upTypes, upValues []string
	var upCreated []sql.NullTime

	for i, d := range batch {
		if d.Reactions == nil {
			continue
		}
		msgID := ids[i]
		var added int64
		for _, r := range *d.Reactions {
			k := reactionKey{msgID, r.ParticipantID, r.Type, r.Value}
			if r.ParticipantID == 0 || seen[k] {
				continue
			}
			seen[k] = true
			upMsgIDs = append(upMsgIDs, msgID)
			upPartIDs = append(upPartIDs, r.ParticipantID)
			upTypes = append(upTypes, r.Type)
			upValues = append(upValues, r.Value)
			upCreated = append(upCreated, sql.NullTime{Time: r.CreatedAt, Valid: !r.CreatedAt.IsZero()})
			if !existing[k] {
				added++
			}
		}
		d.ReactionsAdded = added
	}

	if len(upMsgIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value, created_at)
			SELECT u.message_id, u.participant_id, u.reaction_type, u.reaction_value, u.created_at
			FROM UNNEST(?::bigint[], ?::bigint[], ?::text[], ?::text[], ?::timestamptz[])
				AS u(message_id, participant_id, reaction_type, reaction_value, created_at)
			ON CONFLICT (message_id, participant_id, reaction_type, reaction_value)
			DO UPDATE SET created_at = excluded.created_at, removed_at = NULL
			WHERE reactions.created_at IS DISTINCT FROM excluded.created_at OR reactions.removed_at IS NOT NULL`,
			upMsgIDs, upPartIDs, upTypes, upValues, upCreated,
		); err != nil {
			return err
		}
	}

	var delMsgIDs, delPartIDs []int64
	var delTypes, delValues []string
	for k := range existing {
		if seen[k] {
			continue
		}
		delMsgIDs = append(delMsgIDs, k.msgID)
		delPartIDs = append(delPartIDs, k.participant)
		delTypes = append(delTypes, k.kind)
		delValues = append(delValues, k.value)
	}
	if len(delMsgIDs) > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM reactions r
			USING UNNEST(?::bigint[], ?::bigint[], ?::text[], ?::text[])
				AS u(message_id, participant_id, reaction_type, reaction_value)
			WHERE r.message_id = u.message_id
			  AND r.participant_id = u.participant_id
			  AND r.reaction_type = u.reaction_type
			  AND r.reaction_value = u.reaction_value`,
			delMsgIDs, delPartIDs, delTypes, delValues,
		); err != nil {
			return err
		}
	}
	return nil
}

func batchEnqueueChatMembersPG(ctx context.Context, tx *loggedTx, convIDs []int64) error {
	if len(convIDs) == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat_members_dirty (conversation_id)
		SELECT id FROM conversations
		WHERE id = ANY(?::bigint[]) AND conversation_type IN `+chatConversationTypesSQL+`
		ON CONFLICT (conversation_id) DO UPDATE SET conversation_id = excluded.conversation_id`,
		convIDs,
	); err != nil {
		return fmt.Errorf("batch enqueue chat members: %w", err)
	}
	return nil
}

func batchEnqueueActivityAndSideEffectsPG(
	ctx context.Context,
	tx *loggedTx,
	q querier,
	dialect Dialect,
	batch []*MessagePersistData,
	newIdx, existIdx []int,
	priors map[string]batchPriorMessageState,
	existingBodyEmbeddingChanged map[int]bool,
	ids []int64,
) error {
	// Activity projection queue for all messages in one UNNEST statement.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO activity_projection_queue (message_id, revision, processed_revision)
		SELECT u.id, 1, 0 FROM UNNEST(?::bigint[]) AS u(id)
		ON CONFLICT DO NOTHING`,
		ids,
	); err != nil {
		return fmt.Errorf("batch enqueue activity projection: %w", err)
	}

	// Deduplicated chat_members_dirty enqueue across all conversations in batch.
	convSeen := make(map[int64]struct{}, 4)
	convIDs := make([]int64, 0, 4)
	for _, d := range batch {
		cid := d.Message.ConversationID
		if _, ok := convSeen[cid]; !ok {
			convSeen[cid] = struct{}{}
			convIDs = append(convIDs, cid)
		}
	}
	if err := batchEnqueueChatMembersPG(ctx, tx, convIDs); err != nil {
		return err
	}

	// Conversation policy additive activity hint for newly inserted messages:
	// one call per unique conversation using the lowest inserted message ID.
	if len(newIdx) > 0 {
		minByConv := make(map[int64]int64, 4)
		for _, idx := range newIdx {
			cid := batch[idx].Message.ConversationID
			id := ids[idx]
			if cur, ok := minByConv[cid]; !ok || id < cur {
				minByConv[cid] = id
			}
		}
		for cid, minID := range minByConv {
			if err := markConversationPolicyActivitySinceWith(q, cid, minID); err != nil {
				return err
			}
		}
	}

	// Existing messages: conversation policy activity dirty markers and
	// bodyless embedding-change journaling only for rows that actually changed.
	if len(existIdx) > 0 {
		var dirtyConvs []int64
		for _, idx := range existIdx {
			d := batch[idx]
			m := d.Message
			prior := priors[m.SourceMessageID]
			srcFrom := m.IsFromMe && !m.IdentityDerivedIsFromMe
			if upsertMessageActivityChanged(prior.bodylessMessageJournalState, m, srcFrom) {
				dirtyConvs = append(dirtyConvs, prior.conversationID.Int64, m.ConversationID)
			}
			if needsBodylessMessageJournal(prior.bodylessMessageJournalState, m) {
				if err := appendBodylessMessageChange(q, dialect, ids[idx], prior.bodylessMessageJournalState, m); err != nil {
					return err
				}
				if err := coalesceLatestMessageChanges(q, dialect, ids[idx]); err != nil {
					return err
				}
			} else if existingBodyEmbeddingChanged[idx] {
				if err := coalesceLatestMessageChanges(q, dialect, ids[idx]); err != nil {
					return err
				}
			}
		}
		if len(dirtyConvs) > 0 {
			if err := markConversationPolicyActivitiesDirtyWith(q, dirtyConvs); err != nil {
				return err
			}
		}
	}
	return nil
}
