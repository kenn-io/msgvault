package store

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/mailrecords"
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
// whether more may be left.
func (s *Store) CheckMessageCodesContext(ctx context.Context, limit int) (checked int, more bool, err error) {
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
	if err := s.checkMessageCodes(ctx, ids); err != nil {
		return 0, false, err
	}
	if next != saved {
		id, _ := next.AfterID()
		value := messageCodeCheckVersion + "|" + next.At().UTC().Format(time.RFC3339Nano) + "|" + strconv.FormatInt(id, 10)
		if err := s.withTxContext(ctx, func(tx *loggedTx) error {
			return setArchiveMetadataValueTx(ctx, tx, messageCodeCheckKey, value)
		}); err != nil {
			return 0, false, err
		}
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

func (s *Store) checkMessageCodes(ctx context.Context, ids []int64) error {
	// The row must exist before the message is read. A change after that raises
	// its revision or moves the stamp of the message, and the result is not saved.
	if err := s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		return execInChunksContext(ctx, tx, ids, nil, `INSERT INTO message_code_checks (message_id)
			SELECT id FROM messages WHERE id IN (%s) ON CONFLICT (message_id) DO NOTHING`)
	}); err != nil {
		return fmt.Errorf("start message code checks: %w", err)
	}
	type version struct {
		revision int64
		stamp    string
	}
	versions := make(map[int64]version, len(ids))
	var messages []APIMessage
	if err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT k.message_id, k.revision, COALESCE(CAST(m.content_changed_at AS TEXT), '')
		FROM message_code_checks k JOIN messages m ON m.id = k.message_id WHERE k.message_id IN (%s)`, func(rows *loggedRows) error {
		var id int64
		var v version
		if err := rows.Scan(&id, &v.revision, &v.stamp); err != nil {
			return err
		}
		versions[id] = v
		messages = append(messages, APIMessage{ID: id})
		return nil
	}); err != nil {
		return fmt.Errorf("read message code check versions: %w", err)
	}
	if err := s.PopulateMessageBodiesContext(ctx, messages); err != nil {
		return err
	}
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
	return s.withSourceMaintenanceGateContext(ctx, func(tx *loggedTx) error {
		for i, message := range messages {
			v := versions[message.ID]
			if _, err := tx.ExecContext(ctx, `UPDATE message_code_checks SET has_code = ?,
				content_changed_at = (SELECT m.content_changed_at FROM messages m WHERE m.id = message_code_checks.message_id)
				WHERE message_id = ? AND revision = ? AND EXISTS (SELECT 1 FROM messages m
					WHERE m.id = message_code_checks.message_id AND CAST(m.content_changed_at AS TEXT) = ?)`,
				found[i], message.ID, v.revision, v.stamp); err != nil {
				return fmt.Errorf("save message code check %d: %w", message.ID, err)
			}
		}
		return nil
	})
}

// messageCodeCheckSQLiteTriggers mark a message for another check after changes
// that do not move its content_changed_at.
func messageCodeCheckSQLiteTriggers() []string {
	var statements []string
	add := func(name, event, messages string) {
		name = "trg_message_code_checks_" + name
		statements = append(statements, "DROP TRIGGER IF EXISTS "+name, "CREATE TRIGGER "+name+" AFTER "+event+`
		    BEGIN
		        UPDATE message_code_checks SET revision = revision + 1, content_changed_at = NULL WHERE message_id `+messages+`;
		    END`)
	}
	add("title", "UPDATE OF title ON conversations FOR EACH ROW WHEN OLD.title IS NOT NEW.title",
		"IN (SELECT id FROM messages WHERE conversation_id = NEW.id)")
	for _, table := range []struct{ name, column string }{{"attachments", "filename"}, {"voice_transcripts", "transcript_text"}} {
		add(table.name+"_insert", "INSERT ON "+table.name+" FOR EACH ROW", "= NEW.message_id")
		add(table.name+"_update", "UPDATE OF "+table.column+", message_id ON "+table.name+" FOR EACH ROW", "IN (OLD.message_id, NEW.message_id)")
		add(table.name+"_delete", "DELETE ON "+table.name+" FOR EACH ROW", "= OLD.message_id")
	}
	return statements
}
