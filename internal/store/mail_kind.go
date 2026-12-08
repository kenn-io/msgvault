package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mailkind"
	"go.kenn.io/msgvault/internal/sourcescope"
)

var (
	ErrMailKindIneligible = errors.New("message is not eligible for mail kind classification")
	ErrMailKindStale      = errors.New("mail kind message evidence changed")
)

const mailKindLabelPrefix = "mv:kind/"

// mailKindOutboundSQL is true for mail the account wrote, sent or drafted,
// including IMAP mail moved out of Sent, even when its sender is not
// recognized as the owner.
func mailKindOutboundSQL(dialect Dialect) string {
	return `(` + outboundEvidenceExistsSQL("m", "src") + ` OR ` + sentConfirmedSQL(dialect, "", "m", "src") + `)`
}

// mailKindCandidatesSQL leaves out outbound mail and untyped messages that
// belong to a chat conversation.
func mailKindCandidatesSQL(dialect Dialect) string {
	return `SELECT m.id FROM messages m JOIN sources src ON src.id = m.source_id
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		AND COALESCE(m.message_type, '') IN ('', 'email') AND COALESCE(m.is_from_me, FALSE) = FALSE
		AND NOT (` + identityindex.IsChatSQL("COALESCE(m.message_type, '')", "COALESCE(c.conversation_type, '')") + `)
		AND NOT ` + mailKindOutboundSQL(dialect) + `
		AND NOT EXISTS (SELECT 1 FROM message_labels ml JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = m.id AND l.source_id IS NULL AND l.label_type = 'auto' AND l.name LIKE 'mv:kind/%')`
}

// BeginMailKindBatchContext keeps overlapping batches from sending the same
// mail twice. This is separate from archive admission: provider I/O must not
// hold the archive's mutation gate.
func (s *Store) BeginMailKindBatchContext(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	mu := &s.withoutSyncScope().mailKindRunMu
	if !mu.TryLock() {
		return nil, errors.New("mail kind batch already running")
	}
	return mu.Unlock, nil
}

// ListMailKindCandidatesContext reads metadata only. Body hydration is always
// a separate primary-key read, bounded to one explicit batch.
func (s *Store) ListMailKindCandidatesContext(ctx context.Context, limit int, ids []int64) ([]int64, error) {
	if limit < 1 || limit > 100 || len(ids) == 0 || len(ids) > limit {
		return nil, errors.New("mail kind batch must contain between 1 and 100 messages")
	}
	predicate, args := messageExportInClause("m.id", ids)
	return s.mailKindCandidatePageContext(ctx, predicate, "DESC", append(args, limit)...)
}

// NextMailKindCandidatesContext selects metadata without acknowledging work.
// A scan resumes after the highest ID with a recorded outcome for this
// disclosure and source scope, so failed or interrupted work comes first.
func (s *Store) NextMailKindCandidatesContext(ctx context.Context, fingerprint string, limit int) ([]int64, error) {
	if limit < 1 || limit > 100 || !validLowerSHA256(fingerprint) {
		return nil, errors.New("mail kind automatic batch is invalid")
	}
	key, err := mailKindScanKey(ctx, fingerprint)
	if err != nil {
		return nil, err
	}
	return s.mailKindCandidatePageContext(ctx, `m.id > (SELECT COALESCE(MAX(o.message_id), 0)
		FROM mail_kind_outcomes o WHERE o.scan_key = ?)`, "ASC", key, limit)
}

// CompleteMailKindCandidateContext records one final outcome, including a
// deterministic skip or a successful below-threshold decision. The record is
// deleted with its message, so the scan moves back below a message ID that a
// later message may reuse.
func (s *Store) CompleteMailKindCandidateContext(ctx context.Context, fingerprint string, id int64, token string, mutationGate func(context.Context) (func(), error)) error {
	if !validLowerSHA256(fingerprint) || id < 1 {
		return errors.New("invalid mail kind completion")
	}
	if mutationGate != nil {
		release, err := mutationGate(ctx)
		if err != nil {
			return err
		}
		defer release()
	}
	key, err := mailKindScanKey(ctx, fingerprint)
	if err != nil {
		return err
	}
	return s.withMessageAttributionTxContext(ctx, id, func(tx *loggedTx) error {
		if token != "" {
			if err := s.lockMeetingEvidenceWith(ctx, tx, id); err != nil {
				return err
			}
			_, current, err := s.mailKindInputWith(ctx, tx, id)
			if err != nil && !errors.Is(err, ErrMailKindIneligible) {
				return err
			}
			if current != token {
				return ErrMailKindStale
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO mail_kind_outcomes (scan_key, message_id) VALUES (?, ?)
			ON CONFLICT (scan_key, message_id) DO NOTHING`, key, id)
		return err
	})
}

// mailKindCandidatePageContext shares one eligibility predicate; args bind the
// clause and then the trailing LIMIT.
func (s *Store) mailKindCandidatePageContext(ctx context.Context, clause, order string, args ...any) ([]int64, error) {
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	rows, err := s.db.QueryContext(ctx, mailKindCandidatesSQL(s.dialect)+scope+` AND `+clause+` ORDER BY m.id `+order+` LIMIT ?`, append(scopeArgs, args...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanInt64Rows(rows)
}

// mailKindScanKey separates progress by disclosure and source scope, so one
// scope's finished mail never moves another scope's scan.
func mailKindScanKey(ctx context.Context, fingerprint string) (string, error) {
	sourceIDs := sourcescope.IDs(ctx) // An owned copy, safe to sort.
	if sourceIDs != nil {
		slices.Sort(sourceIDs)
		sourceIDs = slices.Compact(sourceIDs)
	}
	scope, err := json.Marshal(struct {
		Restricted bool
		IDs        []int64
	}{sourceIDs != nil, sourceIDs}, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append(append([]byte(fingerprint), 0), scope...))
	return hex.EncodeToString(sum[:]), nil
}

// MailKindInputContext returns local evidence plus an opaque snapshot token.
// Every evidence read shares one read snapshot, released before the caller
// contacts a provider; the token is checked again under the message write
// lock before labeling.
func (s *Store) MailKindInputContext(ctx context.Context, id int64) (in mailkind.Input, token string, err error) {
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		in, token, err = s.mailKindInputWith(ctx, tx, id)
		return err
	})
	return in, token, err
}

func (s *Store) mailKindInputWith(ctx context.Context, q identityMatchReviewQuerier, id int64) (mailkind.Input, string, error) {
	var in mailkind.Input
	var sourceID int64
	var sourceMessageID string
	var outbound bool

	// A relayed From row keeps the address the mail arrived from, even when
	// the message is linked to a known author with another address.
	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	err := q.QueryRowContext(ctx, `SELECT m.source_id, COALESCE(m.source_message_id, ''),
		COALESCE(m.message_type, ''), COALESCE(c.conversation_type, ''), COALESCE(m.subject, ''), COALESCE(m.snippet, ''),
		COALESCE(c.title, ''), COALESCE(m.list_id, ''), COALESCE(m.is_from_me, FALSE),
		COALESCE(NULLIF(mr.display_name, ''), p.display_name, ''),
		COALESCE(`+identityindex.SenderAddressExpr("mr", "p")+`, ''), COALESCE(p.phone_number, ''), `+mailKindOutboundSQL(s.dialect)+`
		FROM messages m JOIN sources src ON src.id = m.source_id
		LEFT JOIN message_recipients mr ON mr.id = (SELECT mr2.id FROM message_recipients mr2
		WHERE mr2.message_id = m.id AND mr2.recipient_type = 'from' ORDER BY mr2.id LIMIT 1)
		LEFT JOIN participants p ON p.id = COALESCE(m.sender_id, mr.participant_id)
		LEFT JOIN conversations c ON c.id = m.conversation_id
		WHERE m.id = ? AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL`+scope,
		append([]any{id}, scopeArgs...)...).Scan(&sourceID, &sourceMessageID, &in.MessageType, &in.ConversationType, &in.Subject, &in.Snippet,
		&in.ConversationTitle, &in.ListID, &in.IsFromMe, &in.SenderName, &in.SenderEmail, &in.SenderPhone, &outbound)
	if errors.Is(err, sql.ErrNoRows) {
		return in, "", ErrMessageNotFound
	}
	if err != nil {
		return in, "", err
	}
	var textLength, htmlLength int64
	var bodyAvailable bool
	textBytes, htmlBytes := "LENGTH(CAST(body_text AS BLOB))", "LENGTH(CAST(body_html AS BLOB))"
	if s.dialect.DriverName() == postgresDriverName {
		textBytes, htmlBytes = "OCTET_LENGTH(body_text)", "OCTET_LENGTH(body_html)"
	}
	err = q.QueryRowContext(ctx, `SELECT COALESCE(`+textBytes+`, 0), COALESCE(`+htmlBytes+`, 0),
 (body_text IS NOT NULL OR body_html IS NOT NULL),
		CASE WHEN `+textBytes+` <= 1048576 THEN COALESCE(body_text, '') ELSE '' END,
		CASE WHEN `+htmlBytes+` <= 1048576 THEN COALESCE(body_html, '') ELSE '' END
		FROM message_bodies WHERE message_id = ?`, id).Scan(&textLength, &htmlLength, &bodyAvailable, &in.BodyText, &in.BodyHTML)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return in, "", err
	}
	// Sent mail and drafts stay local even when selection admitted them, so
	// evidence that arrives after selection is honored before any request.
	truncated := false
	ineligible := outbound || identityindex.IsChat(in.MessageType, in.ConversationType) || !bodyAvailable || errors.Is(err, sql.ErrNoRows) || textLength > 1<<20 || htmlLength > 1<<20
	if !ineligible {
		// Every list is read by message ID and bounded. A query that reaches
		// its row limit leaves rows unscreened, so the message is ineligible
		// however few distinct values the screened rows held.
		lists := []struct {
			target *[]string
			query  string
		}{
			{&in.AttachmentMIMETypes, `SELECT COALESCE(mime_type, '') FROM attachments WHERE message_id = ? ORDER BY id LIMIT ?`},
			{&in.AttachmentNames, `SELECT COALESCE(filename, '') FROM attachments WHERE message_id = ? ORDER BY id LIMIT ?`},
			{&in.Senders, mailKindParticipantsSQL("= 'from'")},
			{&in.Recipients, mailKindParticipantsSQL("<> 'from'")},
			{&in.Labels, `SELECT l.name FROM message_labels ml JOIN labels l ON l.id = ml.label_id
				WHERE ml.message_id = ? AND NOT (l.source_id IS NULL AND l.label_type = 'auto' AND l.name LIKE 'mv:kind/%')
				ORDER BY l.id LIMIT ?`},
		}
		for _, list := range lists {
			var complete bool
			if *list.target, complete, err = mailKindStrings(ctx, q, list.query, id, s.mailKindListRows()); err != nil {
				return in, "", err
			}
			truncated = truncated || !complete
		}
		ineligible = truncated
	}
	encoded, err := json.Marshal(struct {
		Input                   mailkind.Input
		SourceID, MessageID     int64
		SourceMessageID         string
		BodyAvailable, Outbound bool
		Truncated               bool
		TextBytes, HTMLBytes    int64
	}{in, sourceID, id, sourceMessageID, bodyAvailable, outbound, truncated, textLength, htmlLength}, json.Deterministic(true))
	if err != nil {
		return in, "", err
	}
	sum := sha256.Sum256(encoded)
	token := hex.EncodeToString(sum[:])
	if ineligible {
		return in, token, ErrMailKindIneligible
	}
	return in, token, nil
}

// mailKindParticipantsSQL reads names and addresses for one message's
// recipient rows of the given type.
func mailKindParticipantsSQL(recipientType string) string {
	return `SELECT COALESCE(mr.display_name, ''), COALESCE(mr.email_address, ''), COALESCE(p.display_name, ''),
		COALESCE(p.email_address, ''), COALESCE(p.phone_number, '')
		FROM message_recipients mr LEFT JOIN participants p ON p.id = mr.participant_id
		WHERE mr.message_id = ? AND mr.recipient_type ` + recipientType + ` ORDER BY mr.id LIMIT ?`
}

// defaultMailKindListRows is the most rows an evidence list query may return
// and still count as complete; each query asks for one more.
const defaultMailKindListRows = 1000

func (s *Store) mailKindListRows() int {
	if s.mailKindListRowsOverride > 0 {
		return s.mailKindListRowsOverride
	}
	return defaultMailKindListRows
}

// SetMailKindListRowsForTest lowers the evidence list row limit in tests.
func (s *Store) SetMailKindListRowsForTest(rows int) {
	s.mailKindListRowsOverride = rows
}

// mailKindStrings reads one message's values for an evidence list. A
// one-column list keeps every row; wider rows contribute each nonblank column
// once, as a separate value. complete counts rows, not values, so repeated
// rows cannot hide a truncated query.
func mailKindStrings(ctx context.Context, q identityMatchReviewQuerier, query string, id int64, limit int) (values []string, complete bool, err error) {
	rows, err := q.QueryContext(ctx, query, id, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, false, err
	}
	row := make([]string, len(columns))
	dest := make([]any, len(columns))
	for i := range row {
		dest[i] = &row[i]
	}
	values = []string{}
	count := 0
	for rows.Next() {
		count++
		if err := rows.Scan(dest...); err != nil {
			return nil, false, err
		}
		for _, value := range row {
			if len(columns) == 1 || value != "" && !slices.Contains(values, value) {
				values = append(values, value)
			}
		}
	}
	return values, count <= limit, rows.Err()
}

// ApplyMailKindLabelContext changes local labels only. It rechecks consent,
// message scope, current evidence and deterministic coverage before writing.
func (s *Store) ApplyMailKindLabelContext(ctx context.Context, fingerprint string, id int64, token, kind string, mutationGate func(context.Context) (func(), error)) (bool, error) {
	if !mailkind.KindAllowed(kind) || len(token) != 64 {
		return false, errors.New("invalid mail kind decision")
	}
	mu := &s.withoutSyncScope().mailKindConsentMu
	mu.RLock()
	defer mu.RUnlock()
	active, err := s.HasMailKindConsentContext(ctx, fingerprint)
	if err != nil {
		return false, err
	}
	if !active {
		return false, mailkind.ErrConsentRevoked
	}
	if mutationGate != nil {
		release, err := mutationGate(ctx)
		if err != nil {
			return false, err
		}
		defer release()
	}
	changed := false
	err = s.withMessageAttributionTxContext(ctx, id, func(tx *loggedTx) error {
		if err := s.lockMeetingEvidenceWith(ctx, tx, id); err != nil {
			return err
		}
		_, current, err := s.mailKindInputWith(ctx, tx, id)
		if err != nil {
			return err
		}
		if current != token {
			return ErrMailKindStale
		}
		// SQLite already reserves the writer. PostgreSQL needs a global
		// transaction lock because NULL-source label names have no unique key.
		if s.dialect.DriverName() == postgresDriverName {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('msgvault.mail-kind.labels', 0))`); err != nil {
				return err
			}
		}
		var exists int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM message_labels ml JOIN labels l ON l.id = ml.label_id
			WHERE ml.message_id = ? AND l.source_id IS NULL AND l.label_type = 'auto' AND l.name LIKE 'mv:kind/%' LIMIT 1`, id).Scan(&exists)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var labelID int64
		name := mailKindLabelPrefix + kind
		err = tx.QueryRowContext(ctx, `SELECT id FROM labels WHERE source_id IS NULL AND label_type = 'auto' AND name = ? ORDER BY id LIMIT 1`, name).Scan(&labelID)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `INSERT INTO labels (source_id, name, label_type) VALUES (NULL, ?, 'auto') RETURNING id`, name).Scan(&labelID)
		}
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO message_labels (message_id, label_id) VALUES (?, ?) ON CONFLICT (message_id, label_id) DO NOTHING`, id, labelID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		changed = count > 0
		if !changed {
			return nil
		}
		return s.bumpDerivedDataRevision(tx, true)
	})
	return changed, err
}

// MailKindLabelContext accepts only a local auto label from the closed enum.
// A provider tag or a user label with a similar name is not model evidence.
func (s *Store) MailKindLabelContext(ctx context.Context, id int64) (string, error) {
	scope, args := sourceScopeClause(ctx, "m.source_id")
	rows, err := s.db.QueryContext(ctx, `SELECT l.name FROM messages m
		JOIN message_labels ml ON ml.message_id = m.id JOIN labels l ON l.id = ml.label_id
		WHERE m.id = ? AND COALESCE(m.message_type, '') IN ('', 'email')
		AND l.source_id IS NULL AND l.label_type = 'auto' AND l.name LIKE 'mv:kind/%'`+scope,
		append([]any{id}, args...)...)
	if err != nil {
		return "", fmt.Errorf("read local mail kind: %w", err)
	}
	defer func() { _ = rows.Close() }()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		names = append(names, name)
	}
	return mailkind.KindFromLocalLabelNames(names), rows.Err()
}
