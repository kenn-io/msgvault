package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/verification"
)

const (
	// messageCodeCheckVersion must change with the rules that recognize sign-in
	// codes, so that every message is checked again.
	messageCodeCheckVersion = "1"
	messageCodeCheckKey     = "message_code_check"
)

// HasVerificationContent reports whether a message that
// PopulateMessageBodiesContext completed contains a sign-in code or link.
func HasVerificationContent(msg APIMessage) bool {
	names := make([]string, len(msg.Attachments))
	for i := range names {
		names[i] = msg.Attachments[i].Filename
	}
	content := verification.Content{
		Subject: msg.Subject, Snippet: msg.Snippet, Title: msg.ConversationTitle,
		Filenames: names, Text: msg.BodyText, HTML: msg.BodyHTML,
	}
	return verification.Is(content) || mailrecords.WithholdsImported(content, msg.ImportedRecords)
}

// CheckMessageCodesContext records for up to limit new or changed messages
// whether they contain a sign-in code. It reports how many it looked at, and
// whether more may be left. On a store opened for reading it does nothing.
func (s *Store) CheckMessageCodesContext(ctx context.Context, limit int) (checked int, more bool, err error) {
	if s.readOnly {
		return 0, false, nil
	}
	saved, err := s.messageCodeCursor(ctx)
	if err != nil {
		return 0, false, err
	}
	ids, err := s.pendingMessageCodeChecks(ctx, limit)
	if err != nil {
		return 0, false, err
	}
	more = len(ids) == limit
	next := saved
	if !more {
		page, err := s.ListChangedMessages(ctx, saved, limit-len(ids))
		if err != nil {
			return 0, false, fmt.Errorf("list messages to check for codes: %w", err)
		}
		more = len(page.Messages) == limit-len(ids)
		seen := make(map[int64]bool, limit)
		for _, id := range ids {
			seen[id] = true
		}
		for _, message := range page.Messages {
			if !seen[message.ID] {
				ids = append(ids, message.ID)
			}
			next = ChangedMessagesAfter(message.ContentChangedAt, message.ID)
		}
	}
	if len(ids) == 0 {
		return 0, false, nil
	}
	if err := s.checkMessageCodes(ctx, ids, next); err != nil {
		if s.IsPostgreSQL() && s.dialect.IsBusyError(err) && ctx.Err() == nil {
			return 0, false, nil // a writer is busy; the next run tries again
		}
		return 0, false, err
	}
	return len(ids), more, nil
}

// messageCodeCursor returns how far the change feed was checked. It starts over
// when the rules changed.
func (s *Store) messageCodeCursor(ctx context.Context) (ChangedMessagesCursor, error) {
	value, err := archiveMetadataValue(ctx, s.db, messageCodeCheckKey)
	if err != nil {
		return ChangedMessagesCursor{}, err
	}
	if version, position, ok := strings.Cut(value, "|"); ok && version == messageCodeCheckVersion {
		stamp, rowID, _ := strings.Cut(position, "|")
		at, timeErr := time.Parse(time.RFC3339Nano, stamp)
		id, idErr := strconv.ParseInt(rowID, 10, 64)
		if err := errors.Join(timeErr, idErr); err != nil {
			return ChangedMessagesCursor{}, fmt.Errorf("read message code check position: %w", err)
		}
		return ChangedMessagesAfter(at, id), nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM message_code_checks`); err != nil {
		return ChangedMessagesCursor{}, fmt.Errorf("reset message code checks: %w", err)
	}
	return ChangedMessagesFrom(time.Time{}), nil
}

func (s *Store) pendingMessageCodeChecks(ctx context.Context, limit int) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT message_id FROM message_code_checks WHERE content_changed_at IS NULL ORDER BY message_id LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list pending message code checks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan pending message code check: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// checkMessageCodes checks messages while nobody can change them, so that a
// change either is part of the result or comes after it and withdraws it.
func (s *Store) checkMessageCodes(ctx context.Context, ids []int64, next ChangedMessagesCursor) error {
	var opts *sql.TxOptions
	if s.IsPostgreSQL() {
		opts = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	return s.withTxLockedContext(ctx, opts, func(tx *loggedTx) error {
		if !s.IsPostgreSQL() {
			// Any write statement reserves SQLite's only writer slot.
			_, err := tx.ExecContext(ctx, `DELETE FROM message_code_checks WHERE message_id IS NULL`)
			return err
		}
		// Give up before PostgreSQL looks for a deadlock, which could cancel the
		// other writer instead.
		if _, err := tx.ExecContext(ctx, `SET LOCAL lock_timeout = '500ms'`); err != nil {
			return fmt.Errorf("set message code check lock timeout: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `LOCK TABLE messages, message_bodies, conversations, attachments, voice_transcripts IN SHARE MODE`); err != nil {
			return fmt.Errorf("wait for writers before message code checks: %w", err)
		}
		return nil
	}, func(tx *loggedTx) error {
		var messages []APIMessage
		if err := queryInChunksContext(ctx, tx, ids, nil, `SELECT id FROM messages WHERE id IN (%s)`, func(rows *sqltrace.Rows) error {
			var message APIMessage
			if err := rows.Scan(&message.ID); err != nil {
				return err
			}
			messages = append(messages, message)
			return nil
		}); err != nil {
			return fmt.Errorf("list messages for code checks: %w", err)
		}
		if err := s.PopulateMessageBodiesContext(withWritableSnapshot(ctx, s.db.DB, tx), messages); err != nil {
			return err
		}
		for i, hasCode := range classifyMessageCodes(messages) {
			if _, err := tx.ExecContext(ctx, `INSERT INTO message_code_checks (message_id, has_code, content_changed_at)
				SELECT id, ?, content_changed_at FROM messages WHERE id = ?
				ON CONFLICT (message_id) DO UPDATE SET has_code = excluded.has_code, content_changed_at = excluded.content_changed_at`,
				hasCode, messages[i].ID); err != nil {
				return fmt.Errorf("save message code check %d: %w", messages[i].ID, err)
			}
		}
		id, ok := next.AfterID()
		if !ok {
			return nil // nothing of the feed was read yet
		}
		return setArchiveMetadataValueTx(ctx, tx, messageCodeCheckKey,
			messageCodeCheckVersion+"|"+next.At().UTC().Format(time.RFC3339Nano)+"|"+strconv.FormatInt(id, 10))
	})
}

func classifyMessageCodes(messages []APIMessage) []bool {
	found := make([]bool, len(messages))
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	var wg sync.WaitGroup
	for i, message := range messages {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			found[i] = HasVerificationContent(message)
		})
	}
	wg.Wait()
	return found
}

// messageCodeCheckSQLiteTriggers mark a message for another check after its
// content changes. The time in content_changed_at is not enough, because a
// change in the same millisecond as the check does not move it.
func messageCodeCheckSQLiteTriggers() []string {
	var statements []string
	add := func(name, event, messages string) {
		name = "trg_message_code_checks_" + name
		statements = append(statements, "DROP TRIGGER IF EXISTS "+name, "CREATE TRIGGER "+name+" AFTER "+event+`
		    BEGIN
		        UPDATE message_code_checks SET content_changed_at = NULL WHERE message_id `+messages+`;
		    END`)
	}
	add("subject", "UPDATE OF subject, snippet ON messages FOR EACH ROW WHEN OLD.subject IS NOT NEW.subject OR OLD.snippet IS NOT NEW.snippet", "= NEW.id")
	add("body_insert", "INSERT ON message_bodies FOR EACH ROW", "= NEW.message_id")
	add("body_update", "UPDATE ON message_bodies FOR EACH ROW WHEN OLD.body_text IS NOT NEW.body_text OR OLD.body_html IS NOT NEW.body_html", "= NEW.message_id")
	add("title", "UPDATE OF title ON conversations FOR EACH ROW WHEN OLD.title IS NOT NEW.title",
		"IN (SELECT id FROM messages WHERE conversation_id = NEW.id)")
	for _, table := range []struct{ name, column string }{{"attachments", "filename"}, {"voice_transcripts", "transcript_text"}} {
		add(table.name+"_insert", "INSERT ON "+table.name+" FOR EACH ROW", "= NEW.message_id")
		add(table.name+"_update", "UPDATE OF "+table.column+", message_id ON "+table.name+" FOR EACH ROW", "IN (OLD.message_id, NEW.message_id)")
		add(table.name+"_delete", "DELETE ON "+table.name+" FOR EACH ROW", "= OLD.message_id")
	}
	return statements
}
