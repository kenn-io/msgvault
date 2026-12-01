package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/mailkind"
	"go.kenn.io/msgvault/internal/sourcescope"
)

var (
	ErrMailKindIneligible = errors.New("message is not eligible for mail kind classification")
	ErrMailKindStale      = errors.New("mail kind message evidence changed")
)

const mailKindLabelPrefix = "mv:kind/"

const mailKindScanStatePrefix = "mail_kind_scan:"

const mailKindCandidatesSQL = `SELECT m.id FROM messages m WHERE m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		AND COALESCE(m.message_type, '') IN ('', 'email') AND COALESCE(m.is_from_me, FALSE) = FALSE
		AND NOT EXISTS (SELECT 1 FROM message_labels ml JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = m.id AND l.source_id IS NULL AND l.label_type = 'auto' AND l.name LIKE 'mv:kind/%')`

type mailKindScanState struct {
	Version int   `json:"version"`
	Cursor  int64 `json:"cursor"`
}

// BeginMailKindBatchContext prevents overlapping batches from acknowledging
// past each other's unfinished work. This is separate from archive admission:
// provider I/O must not hold the archive's mutation gate.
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

type mailKindQuerier interface {
	contextStatementQuerier
	QueryContext(ctx context.Context, query string, args ...any) (*loggedRows, error)
}

// ListMailKindCandidatesContext reads metadata only. Body hydration is always
// a separate primary-key read, bounded to one explicit batch.
func (s *Store) ListMailKindCandidatesContext(ctx context.Context, limit int, ids []int64) ([]int64, error) {
	if limit < 1 || limit > 100 || len(ids) > limit {
		return nil, errors.New("mail kind batch must contain between 1 and 100 messages")
	}
	for _, id := range ids {
		if id < 1 {
			return nil, errors.New("mail kind message IDs must be positive")
		}
	}
	scope, args := sourceScopeClause(ctx, "m.source_id")
	query := mailKindCandidatesSQL + scope
	if len(ids) > 0 {
		ids = slices.Clone(ids)
		slices.Sort(ids)
		ids = slices.Compact(ids)
		query += ` AND m.id IN (` + strings.TrimRight(strings.Repeat("?,", len(ids)), ",") + `)`
		for _, id := range ids {
			args = append(args, id)
		}
	}
	query += ` ORDER BY m.id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

// NextMailKindCandidatesContext selects metadata without acknowledging work.
// A scan walks IDs in ascending order; only durable final outcomes advance it.
func (s *Store) NextMailKindCandidatesContext(ctx context.Context, fingerprint string, limit int) ([]int64, error) {
	if limit < 1 || limit > 100 || !validLowerSHA256(fingerprint) {
		return nil, errors.New("mail kind automatic batch is invalid")
	}
	key, err := mailKindScanStateKey(ctx, fingerprint)
	if err != nil {
		return nil, err
	}
	var encoded string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`, key).Scan(&encoded)
	state := mailKindScanState{Version: 1}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		if err := json.Unmarshal([]byte(encoded), &state); err != nil || state.Version != 1 || state.Cursor < 0 {
			return nil, errors.New("unsupported or invalid mail kind scan state")
		}
	}
	return s.mailKindCandidatePageContext(ctx, s.db, limit, "m.id > ?", state.Cursor, "ASC")
}

// CompleteMailKindCandidateContext acknowledges one final outcome, including a
// deterministic skip or a successful below-threshold decision. Failed and
// interrupted work stays ahead of this cursor and is retried automatically.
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
	key, err := mailKindScanStateKey(ctx, fingerprint)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(mailKindScanState{Version: 1, Cursor: id}, json.Deterministic(true))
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
		_, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, string(encoded))
		return err
	})
}

func (s *Store) mailKindCandidatePageContext(ctx context.Context, q mailKindQuerier, limit int, cursorClause string, cursor int64, order string) ([]int64, error) {
	scope, args := sourceScopeClause(ctx, "m.source_id")
	args = append(args, cursor, limit)
	rows, err := q.QueryContext(ctx, mailKindCandidatesSQL+scope+` AND `+cursorClause+` ORDER BY m.id `+order+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		result = append(result, id)
	}
	return result, rows.Err()
}

func mailKindScanStateKey(ctx context.Context, fingerprint string) (string, error) {
	sourceIDs := sourcescope.IDs(ctx)
	if sourceIDs != nil {
		sourceIDs = slices.Clone(sourceIDs)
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
	return mailKindScanStatePrefix + hex.EncodeToString(sum[:]), nil
}

// MailKindInputContext returns local evidence plus an opaque snapshot token.
// The token is checked again under the message write lock before labeling.
func (s *Store) MailKindInputContext(ctx context.Context, id int64) (mailkind.Input, string, error) {
	return s.mailKindInputWith(ctx, s.db, id)
}

func (s *Store) mailKindInputWith(ctx context.Context, q mailKindQuerier, id int64) (mailkind.Input, string, error) {
	var in mailkind.Input
	var sourceID int64
	var sourceMessageID string

	scope, scopeArgs := sourceScopeClause(ctx, "m.source_id")
	err := q.QueryRowContext(ctx, `SELECT m.source_id, COALESCE(m.source_message_id, ''),
		COALESCE(m.message_type, ''), COALESCE(m.subject, ''), COALESCE(m.snippet, ''),
		COALESCE(m.list_id, ''), COALESCE(m.is_from_me, FALSE),
		COALESCE(p.email_address, ''), COALESCE(p.phone_number, '')
		FROM messages m LEFT JOIN participants p ON p.id = COALESCE(m.sender_id,
		(SELECT mr.participant_id FROM message_recipients mr WHERE mr.message_id = m.id AND mr.recipient_type = 'from' ORDER BY mr.id LIMIT 1))
		WHERE m.id = ? AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL`+scope,
		append([]any{id}, scopeArgs...)...).Scan(&sourceID, &sourceMessageID, &in.MessageType, &in.Subject, &in.Snippet,
		&in.ListID, &in.IsFromMe, &in.SenderEmail, &in.SenderPhone)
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
	ineligible := !bodyAvailable || errors.Is(err, sql.ErrNoRows) || textLength > 1<<20 || htmlLength > 1<<20
	if !ineligible {
		rows, err := q.QueryContext(ctx, `SELECT COALESCE(mime_type, '') FROM attachments WHERE message_id = ? ORDER BY id LIMIT 1001`, id)
		if err != nil {
			return in, "", err
		}
		defer func() { _ = rows.Close() }()
		in.AttachmentMIMETypes = []string{}
		for rows.Next() {
			var mediaType string
			if err := rows.Scan(&mediaType); err != nil {
				return in, "", err
			}
			in.AttachmentMIMETypes = append(in.AttachmentMIMETypes, mediaType)
		}
		if err := rows.Err(); err != nil {
			return in, "", err
		}
	}
	encoded, err := json.Marshal(struct {
		Input                mailkind.Input
		SourceID, MessageID  int64
		SourceMessageID      string
		BodyAvailable        bool
		TextBytes, HTMLBytes int64
	}{in, sourceID, id, sourceMessageID, bodyAvailable, textLength, htmlLength}, json.Deterministic(true))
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
