package dbschema

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
)

// SQLiteTriggers installs the archive change tracking triggers for SQLite.
type SQLiteTriggers struct{}

// ContentChangedNow returns the SQLite expression that stamps
// content_changed_at at millisecond resolution. strftime's %f gives
// milliseconds as a floor on collision spacing, not a guarantee of
// distinctness, but it is the finest resolution SQLite's DATETIME text
// format supports, and the trigger's WHEN guard plus the (content_changed_at,
// id) cursor tolerate ties.
func (d *SQLiteTriggers) ContentChangedNow() string {
	return `strftime('%Y-%m-%d %H:%M:%f','now')`
}

func (d *SQLiteTriggers) ValidateMessageWatermarks(q TriggerDB) error {
	_, err := d.contentChangedAtDefaultStamps(q)
	return err
}

// EnsureTriggers creates the content_changed_at maintenance triggers and
// re-scopes the messages last_modified trigger (see lastModifiedUpdateOfColumns
// for why the latter cannot stay a blanket AFTER UPDATE in schema.sql).
//
// The message_bodies last_modified triggers ARE still schema.sql's: they write
// messages.last_modified directly rather than reacting to a messages UPDATE, so
// no trigger of ours can re-enter them.
//
// content_changed_at's triggers are built here because their column list comes
// from MessagesContentColumns, shared with the PostgreSQL dialect so the two
// backends cannot drift, and because DROP + CREATE can replace a definition on
// an existing archive where CREATE TRIGGER IF NOT EXISTS silently would not.
// The same DROP + CREATE is what lets the re-scoped last_modified trigger reach
// an archive that already carries schema.sql's older, blanket definition.
func (d *SQLiteTriggers) EnsureTriggers(q TriggerDB) error {
	cols := contentChangedTriggerColumnList()
	guard := contentChangedValueGuard("IS NOT")
	now := d.ContentChangedNow()
	insertStampedByDefault, err := d.contentChangedAtDefaultStamps(q)
	if err != nil {
		return err
	}
	lastModifiedCols, err := d.lastModifiedUpdateOfColumns(q)
	if err != nil {
		return err
	}
	stmts := []string{
		`DROP TRIGGER IF EXISTS trg_messages_content_changed_ins`,
	}
	if !insertStampedByDefault {
		// Every new row gets a watermark. On a database upgraded by ALTER TABLE
		// ADD COLUMN this trigger is the only writer, because SQLite forbids a
		// non-constant DEFAULT there. A fresh database has the DEFAULT
		// (schema.sql) instead and this trigger is NOT created at all: SQLite
		// triggers cannot assign to NEW, so the stamp has to be a second
		// UPDATE of the row just inserted, and merely HAVING a row trigger on
		// messages makes SQLite compile a trigger subprogram into every INSERT
		// and open a statement journal for it whether or not the body runs.
		// That cost lands on inserts that SHARE a transaction, and only on
		// those. Measured on this project's schema with the trigger present and
		// its WHEN guard never once satisfied (verified: the body never ran),
		// Linux, WAL, synchronous=FULL and again at synchronous=OFF with the
		// same result: 100k rows inserted inside ONE transaction took 7.3s with
		// the trigger against 1.4s without, while 20k messages persisted one
		// transaction each (PersistMessage, the per-message path) showed no
		// measurable difference at all -- 12.9s with against 13.2s without.
		// The paths that pay are therefore the bulk ones: internal/fakevault's
		// INSERT ... SELECT generator and subset.go's message copy. The WHEN
		// guard yields to an explicit write in the INSERT rather than
		// clobbering it.
		stmts = append(stmts, fmt.Sprintf(`CREATE TRIGGER trg_messages_content_changed_ins
		    AFTER INSERT ON messages FOR EACH ROW
		    WHEN NEW.content_changed_at IS NULL
		    BEGIN
		        UPDATE messages SET content_changed_at = %s WHERE id = NEW.id;
		    END`, now))
	}
	stmts = append(stmts, messageCodeCheckSQLiteTriggers()...)
	stmts = append(stmts,
		`DROP TRIGGER IF EXISTS trg_messages_content_changed_at`,
		// UPDATE OF scopes to the columns the statement names; the value guard
		// then requires one of them to have actually changed. Recursion is
		// impossible: the trigger's own UPDATE touches only content_changed_at,
		// which is not in the column list. The IS guard is null-safe -- with
		// `=`, a NULL watermark is never stamped (measured).
		fmt.Sprintf(`CREATE TRIGGER trg_messages_content_changed_at
		    AFTER UPDATE OF %s ON messages FOR EACH ROW
		    WHEN OLD.content_changed_at IS NEW.content_changed_at AND %s
		    BEGIN
		        UPDATE messages SET content_changed_at = %s WHERE id = NEW.id;
		    END`, cols, guard, now),
		`DROP TRIGGER IF EXISTS trg_message_bodies_content_changed_ins`,
		fmt.Sprintf(`CREATE TRIGGER trg_message_bodies_content_changed_ins
		    AFTER INSERT ON message_bodies FOR EACH ROW
		    BEGIN
		        UPDATE messages SET content_changed_at = %s WHERE id = NEW.message_id;
		    END`, now),
		`DROP TRIGGER IF EXISTS trg_message_bodies_content_changed_upd`,
		// Value-guarded like the messages trigger: upsertMessageBody always
		// runs its ON CONFLICT DO UPDATE, even when messageBodyChanges reports
		// nothing changed, and PersistMessage calls it for every persisted
		// message. Unguarded, every resync would bump.
		fmt.Sprintf(`CREATE TRIGGER trg_message_bodies_content_changed_upd
		    AFTER UPDATE ON message_bodies FOR EACH ROW
		    WHEN OLD.body_text IS NOT NEW.body_text OR OLD.body_html IS NOT NEW.body_html
		    BEGIN
		        UPDATE messages SET content_changed_at = %s WHERE id = NEW.message_id;
		    END`, now),
		`DROP TRIGGER IF EXISTS trg_message_bodies_content_changed_del`,
		// Deletion is a content change: without the bump, a body deleted
		// between a visual context snapshot and its claim passes the
		// content-stamp CAS and publishes an embedding of the deleted text.
		fmt.Sprintf(`CREATE TRIGGER trg_message_bodies_content_changed_del
		    AFTER DELETE ON message_bodies FOR EACH ROW
		    BEGIN
		        UPDATE messages SET content_changed_at = %s WHERE id = OLD.message_id;
		    END`, now),
		`DROP TRIGGER IF EXISTS trg_messages_last_modified`,
		// Identical to schema.sql's definition except for the UPDATE OF scope,
		// which is what keeps the stamp above from re-entering it.
		fmt.Sprintf(`CREATE TRIGGER trg_messages_last_modified
		    AFTER UPDATE OF %s ON messages FOR EACH ROW
		    WHEN OLD.last_modified = NEW.last_modified
		    BEGIN
		        UPDATE messages SET last_modified = CURRENT_TIMESTAMP WHERE id = NEW.id;
		    END`, lastModifiedCols),
		`DROP TRIGGER IF EXISTS trg_embedding_changes_message_insert`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_message_update`,
		`CREATE TRIGGER trg_embedding_changes_message_update
		    AFTER UPDATE OF source_id, message_type, conversation_id, subject, sent_at, received_at, internal_date, sender_id, deleted_at, deleted_from_source_at, embed_gen
		    ON messages FOR EACH ROW
		    WHEN (EXISTS (
		        SELECT 1 FROM message_bodies WHERE message_id = NEW.id
		    ) AND (
		        (
		            (
		                (OLD.message_type IN ('beeper', 'meeting_transcript') AND OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                OR (NEW.message_type IN ('beeper', 'meeting_transcript') AND NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		                OR (
		                    OLD.message_type IS NOT NEW.message_type
		                    AND (
		                        (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                        OR (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		                    )
		                )
		            ) AND (
		                OLD.message_type IS NOT NEW.message_type
		                OR OLD.source_id IS NOT NEW.source_id
		                OR OLD.conversation_id IS NOT NEW.conversation_id
		                OR OLD.sent_at IS NOT NEW.sent_at
		                OR OLD.received_at IS NOT NEW.received_at
		                OR OLD.internal_date IS NOT NEW.internal_date
		                OR OLD.sender_id IS NOT NEW.sender_id
		                OR OLD.deleted_at IS NOT NEW.deleted_at
		                OR OLD.deleted_from_source_at IS NOT NEW.deleted_from_source_at
		            )
		        ) OR (
		            COALESCE(OLD.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		            AND COALESCE(NEW.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		            AND (
		                (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                OR (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		            ) AND (
		                OLD.message_type IS NOT NEW.message_type
		                OR OLD.source_id IS NOT NEW.source_id
		                OR OLD.conversation_id IS NOT NEW.conversation_id
		                OR OLD.subject IS NOT NEW.subject
		                OR OLD.deleted_at IS NOT NEW.deleted_at
		                OR OLD.deleted_from_source_at IS NOT NEW.deleted_from_source_at
		            )
		        )
		    )) OR (
		        OLD.message_type IS NOT NEW.message_type
		        AND (
		            (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		            OR (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		        )
		    ) OR (
		        COALESCE(OLD.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		        AND COALESCE(NEW.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		        AND (
		            OLD.deleted_at IS NOT NEW.deleted_at
		            OR OLD.deleted_from_source_at IS NOT NEW.deleted_from_source_at
		        )
		    ) OR (
		        OLD.embed_gen IS NOT NULL
		        AND NEW.embed_gen IS NULL
		        AND COALESCE(NEW.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		        AND NEW.deleted_at IS NULL
		        AND NEW.deleted_from_source_at IS NULL
		        AND NOT EXISTS (SELECT 1 FROM message_bodies WHERE message_id = NEW.id)
		    )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'message_update', NEW.id,
		               CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                    THEN OLD.message_type END,
		               CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                    THEN NEW.message_type END,
		               CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                    THEN OLD.conversation_id END,
		               CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                    THEN NEW.conversation_id END,
		               CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                    THEN strftime('%Y-%m-%d %H:%M:%f', COALESCE(OLD.sent_at, OLD.received_at, OLD.internal_date)) END,
		               CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                    THEN strftime('%Y-%m-%d %H:%M:%f', COALESCE(NEW.sent_at, NEW.received_at, NEW.internal_date)) END,
		               NULL
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_message_delete`,
		`CREATE TRIGGER trg_embedding_changes_message_delete
		    BEFORE DELETE ON messages FOR EACH ROW
		    WHEN OLD.deleted_at IS NULL
		         AND OLD.deleted_from_source_at IS NULL
		         AND (
		             COALESCE(OLD.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		             OR EXISTS (SELECT 1 FROM message_bodies WHERE message_id = OLD.id)
		         )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'message_delete', OLD.id,
		               OLD.message_type, NULL,
		               OLD.conversation_id, NULL,
		               strftime('%Y-%m-%d %H:%M:%f', COALESCE(OLD.sent_at, OLD.received_at, OLD.internal_date)), NULL, NULL
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_body_insert`,
		`CREATE TRIGGER trg_embedding_changes_body_insert
		    AFTER INSERT ON message_bodies FOR EACH ROW
		    WHEN EXISTS (
		        SELECT 1 FROM messages
		         WHERE id = NEW.message_id
		           AND deleted_at IS NULL
		           AND deleted_from_source_at IS NULL
		    )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT c.sequence, 'message_insert', m.id,
		               NULL, m.message_type,
		               NULL, m.conversation_id,
		               NULL,
		               strftime('%Y-%m-%d %H:%M:%f', COALESCE(m.sent_at, m.received_at, m.internal_date)), NULL
		          FROM embedding_change_clock c
		          JOIN messages m ON m.id = NEW.message_id
		         WHERE c.singleton = 1 AND c.enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_body_update`,
		`CREATE TRIGGER trg_embedding_changes_body_update
		    AFTER UPDATE ON message_bodies FOR EACH ROW
		    WHEN (OLD.body_text IS NOT NEW.body_text OR OLD.body_html IS NOT NEW.body_html)
		         AND EXISTS (
		             SELECT 1 FROM messages
		              WHERE id = NEW.message_id
		                AND deleted_at IS NULL
		                AND deleted_from_source_at IS NULL
		         )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT c.sequence, 'message_body', m.id,
		               m.message_type, m.message_type,
		               m.conversation_id, m.conversation_id,
		               strftime('%Y-%m-%d %H:%M:%f', COALESCE(m.sent_at, m.received_at, m.internal_date)),
		               strftime('%Y-%m-%d %H:%M:%f', COALESCE(m.sent_at, m.received_at, m.internal_date)), NULL
		          FROM embedding_change_clock c
		          JOIN messages m ON m.id = NEW.message_id
		         WHERE c.singleton = 1 AND c.enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_body_delete`,
		`CREATE TRIGGER trg_embedding_changes_body_delete
		    AFTER DELETE ON message_bodies FOR EACH ROW
		    WHEN EXISTS (
		        SELECT 1 FROM messages
		         WHERE id = OLD.message_id
		           AND deleted_at IS NULL
		           AND deleted_from_source_at IS NULL
		    )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT c.sequence, 'message_body', m.id,
		               m.message_type, NULL,
		               m.conversation_id, NULL,
		               strftime('%Y-%m-%d %H:%M:%f', COALESCE(m.sent_at, m.received_at, m.internal_date)),
		               NULL, NULL
		          FROM embedding_change_clock c
		          JOIN messages m ON m.id = OLD.message_id
		         WHERE c.singleton = 1 AND c.enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_conversation_title`,
		`CREATE TRIGGER trg_embedding_changes_conversation_title
		    AFTER UPDATE OF title ON conversations FOR EACH ROW
		    WHEN OLD.title IS NOT NEW.title
		         AND EXISTS (
		             SELECT 1 FROM messages m
		             JOIN message_bodies mb ON mb.message_id = m.id
		              WHERE m.conversation_id = NEW.id
		                AND m.message_type = 'beeper'
		                AND m.deleted_at IS NULL
		                AND m.deleted_from_source_at IS NULL
		         )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'conversation_title', NULL, NULL, NULL,
		               OLD.id, NEW.id, NULL, NULL, NULL
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_membership_insert`,
		`CREATE TRIGGER trg_embedding_changes_membership_insert
		    AFTER INSERT ON conversation_participants FOR EACH ROW
		    WHEN EXISTS (
		        SELECT 1 FROM messages m
		        JOIN message_bodies mb ON mb.message_id = m.id
		         WHERE m.conversation_id = NEW.conversation_id
		           AND m.message_type = 'beeper'
		           AND m.deleted_at IS NULL
		    )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'conversation_participant', NULL, NULL, NULL,
		               NEW.conversation_id, NEW.conversation_id,
		               NULL, NULL, NEW.participant_id
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_membership_update`,
		`CREATE TRIGGER trg_embedding_changes_membership_update
		    AFTER UPDATE ON conversation_participants FOR EACH ROW
		    WHEN (
		        OLD.conversation_id IS NOT NEW.conversation_id
		        OR OLD.participant_id IS NOT NEW.participant_id
		        OR OLD.role IS NOT NEW.role
		        OR OLD.joined_at IS NOT NEW.joined_at
		        OR OLD.left_at IS NOT NEW.left_at
		    ) AND (
		        EXISTS (
		            SELECT 1 FROM messages m
		            JOIN message_bodies mb ON mb.message_id = m.id
		             WHERE m.conversation_id = OLD.conversation_id
		               AND m.message_type = 'beeper'
		               AND m.deleted_at IS NULL
		        ) OR EXISTS (
		            SELECT 1 FROM messages m
		            JOIN message_bodies mb ON mb.message_id = m.id
		             WHERE m.conversation_id = NEW.conversation_id
		               AND m.message_type = 'beeper'
		               AND m.deleted_at IS NULL
		        )
		    )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'conversation_participant', NULL, NULL, NULL,
		               OLD.conversation_id, NEW.conversation_id,
		               NULL, NULL, NEW.participant_id
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_membership_delete`,
		`CREATE TRIGGER trg_embedding_changes_membership_delete
		    AFTER DELETE ON conversation_participants FOR EACH ROW
		    WHEN EXISTS (
		        SELECT 1 FROM messages m
		        JOIN message_bodies mb ON mb.message_id = m.id
		         WHERE m.conversation_id = OLD.conversation_id
		           AND m.message_type = 'beeper'
		           AND m.deleted_at IS NULL
		    )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'conversation_participant', NULL, NULL, NULL,
		               OLD.conversation_id, OLD.conversation_id,
		               NULL, NULL, OLD.participant_id
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_participant_display_name`,
		`CREATE TRIGGER trg_embedding_changes_participant_display_name
		    AFTER UPDATE OF display_name, email_address, phone_number ON participants FOR EACH ROW
		    WHEN COALESCE(NULLIF(TRIM(OLD.display_name), ''),
		                  NULLIF(OLD.email_address, ''), NULLIF(OLD.phone_number, ''), '')
		         IS NOT COALESCE(NULLIF(TRIM(NEW.display_name), ''),
		                        NULLIF(NEW.email_address, ''), NULLIF(NEW.phone_number, ''), '')
		         AND (
		             EXISTS (
		                 SELECT 1
		                   FROM conversation_participants cp
		                   JOIN messages m ON m.conversation_id = cp.conversation_id
		                   JOIN message_bodies mb ON mb.message_id = m.id
		                  WHERE cp.participant_id = NEW.id
		                    AND m.message_type = 'beeper'
		                    AND m.deleted_at IS NULL
		             ) OR EXISTS (
		                 SELECT 1
		                   FROM messages m
		                   JOIN message_bodies mb ON mb.message_id = m.id
		                  WHERE m.sender_id = NEW.id
		                    AND m.message_type = 'beeper'
		                    AND m.deleted_at IS NULL
		             )
		         )
		    BEGIN
		        UPDATE embedding_change_clock
		           SET sequence = sequence + 1 WHERE singleton = 1 AND enabled = TRUE;
		        INSERT INTO embedding_changes (
		            sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		            new_conversation_id, old_sent_at, new_sent_at, participant_id
		        )
		        SELECT sequence, 'participant_display_name', NULL, NULL, NULL,
		               NULL, NULL, NULL, NULL, NEW.id
		          FROM embedding_change_clock WHERE singleton = 1 AND enabled = TRUE;
		    END`,
		`DROP TRIGGER IF EXISTS trg_attachment_change_insert`,
		`CREATE TRIGGER trg_attachment_change_insert
		    AFTER INSERT ON attachments FOR EACH ROW
		    WHEN EXISTS (SELECT 1 FROM attachment_change_consumers)
		    BEGIN
		        INSERT INTO attachment_change_log
		            (event_kind, new_message_id, new_attachment_id,
		             new_content_hash, new_source_part_key, new_role)
		        VALUES ('attachment_insert', NEW.message_id, NEW.id,
		                NEW.content_hash, NEW.source_part_key, NEW.attachment_role);
		    END`,
		`DROP TRIGGER IF EXISTS trg_attachment_change_update`,
		`CREATE TRIGGER trg_attachment_change_update
		    AFTER UPDATE OF message_id, filename, mime_type, size, content_hash,
		        storage_path, media_type, width, height, duration_ms,
		        source_attachment_id, attachment_metadata, attachment_role,
		        role_source, source_part_key, content_id, encryption_version, attachment_state
		    ON attachments FOR EACH ROW
		    WHEN EXISTS (SELECT 1 FROM attachment_change_consumers)
		      AND (OLD.message_id IS NOT NEW.message_id
		        OR OLD.filename IS NOT NEW.filename
		        OR OLD.mime_type IS NOT NEW.mime_type
		        OR OLD.size IS NOT NEW.size
		        OR OLD.content_hash IS NOT NEW.content_hash
		        OR OLD.storage_path IS NOT NEW.storage_path
		        OR OLD.media_type IS NOT NEW.media_type
		        OR OLD.width IS NOT NEW.width
		        OR OLD.height IS NOT NEW.height
		        OR OLD.duration_ms IS NOT NEW.duration_ms
		        OR OLD.source_attachment_id IS NOT NEW.source_attachment_id
		        OR OLD.attachment_metadata IS NOT NEW.attachment_metadata
		        OR OLD.attachment_role IS NOT NEW.attachment_role
		        OR OLD.role_source IS NOT NEW.role_source
		        OR OLD.source_part_key IS NOT NEW.source_part_key
		        OR OLD.content_id IS NOT NEW.content_id
		        OR OLD.encryption_version IS NOT NEW.encryption_version
		        OR OLD.attachment_state IS NOT NEW.attachment_state)
		    BEGIN
		        INSERT INTO attachment_change_log
		            (event_kind, old_message_id, new_message_id,
		             old_attachment_id, new_attachment_id,
		             old_content_hash, new_content_hash,
		             old_source_part_key, new_source_part_key,
		             old_role, new_role)
		        VALUES ('attachment_update', OLD.message_id, NEW.message_id,
		                OLD.id, NEW.id, OLD.content_hash, NEW.content_hash,
		                OLD.source_part_key, NEW.source_part_key,
		                OLD.attachment_role, NEW.attachment_role);
		    END`,
		`DROP TRIGGER IF EXISTS trg_attachment_change_delete`,
		`CREATE TRIGGER trg_attachment_change_delete
		    AFTER DELETE ON attachments FOR EACH ROW
		    WHEN EXISTS (SELECT 1 FROM attachment_change_consumers)
		    BEGIN
		        INSERT INTO attachment_change_log
		            (event_kind, old_message_id, old_attachment_id,
		             old_content_hash, old_source_part_key, old_role)
		        VALUES ('attachment_delete', OLD.message_id, OLD.id,
		                OLD.content_hash, OLD.source_part_key, OLD.attachment_role);
		    END`,
		`DROP TRIGGER IF EXISTS trg_attachment_message_live_change`,
		`CREATE TRIGGER trg_attachment_message_live_change
		    AFTER UPDATE OF source_id, conversation_id, deleted_at, deleted_from_source_at ON messages FOR EACH ROW
		    WHEN EXISTS (SELECT 1 FROM attachment_change_consumers)
		      AND (((OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		            IS NOT
		            (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL))
		        OR ((OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		            AND (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		            AND (OLD.source_id IS NOT NEW.source_id
		              OR OLD.conversation_id IS NOT NEW.conversation_id)))
		    BEGIN
		        INSERT INTO attachment_change_log
		            (event_kind, old_message_id, new_message_id,
		             old_attachment_id, new_attachment_id,
		             old_content_hash, new_content_hash,
		             old_source_part_key, new_source_part_key,
		             old_role, new_role)
		        SELECT
		            CASE WHEN (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                       IS NOT
		                       (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		                 THEN CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                           THEN 'message_live_enter' ELSE 'message_live_exit' END
		                 ELSE 'attachment_update' END,
		            CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                 THEN OLD.id END,
		            CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                 THEN NEW.id END,
		            CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                 THEN a.id END,
		            CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                 THEN a.id END,
		            CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                 THEN a.content_hash END,
		            CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                 THEN a.content_hash END,
		            CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                 THEN a.source_part_key END,
		            CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                 THEN a.source_part_key END,
		            CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                 THEN a.attachment_role END,
		            CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                 THEN a.attachment_role END
		        FROM attachments a WHERE a.message_id = NEW.id;
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_attachment_insert`,
		`CREATE TRIGGER trg_visual_publication_attachment_insert
		    AFTER INSERT ON attachments FOR EACH ROW
		    WHEN `+VisualRoleWhere("NEW")+`
		      AND EXISTS (SELECT 1 FROM messages m WHERE m.id = NEW.message_id
		                  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL)
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND message_id = NEW.message_id
		          AND (blob_hash = LOWER(COALESCE(NEW.content_hash, ''))
		               OR ((NEW.content_hash IS NULL OR NEW.content_hash = '')
		                   AND LOWER(NEW.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash))
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = 'stale', pending_vector_token = NULL, updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = NEW.message_id
		          AND (blob_hash = LOWER(COALESCE(NEW.content_hash, ''))
		               OR ((NEW.content_hash IS NULL OR NEW.content_hash = '')
		                   AND LOWER(NEW.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash));
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_attachment_update`,
		`CREATE TRIGGER trg_visual_publication_attachment_update
		    AFTER UPDATE OF message_id, filename, mime_type, size, content_hash,
		        storage_path, media_type, width, height, duration_ms,
		        source_attachment_id, attachment_metadata, attachment_role,
		        role_source, source_part_key, content_id, encryption_version
		    ON attachments FOR EACH ROW
		    WHEN OLD.message_id IS NOT NEW.message_id
		      OR OLD.filename IS NOT NEW.filename
		      OR OLD.mime_type IS NOT NEW.mime_type
		      OR OLD.size IS NOT NEW.size
		      OR OLD.content_hash IS NOT NEW.content_hash
		      OR OLD.storage_path IS NOT NEW.storage_path
		      OR OLD.media_type IS NOT NEW.media_type
		      OR OLD.width IS NOT NEW.width
		      OR OLD.height IS NOT NEW.height
		      OR OLD.duration_ms IS NOT NEW.duration_ms
		      OR OLD.source_attachment_id IS NOT NEW.source_attachment_id
		      OR OLD.attachment_metadata IS NOT NEW.attachment_metadata
		      OR OLD.attachment_role IS NOT NEW.attachment_role
		      OR OLD.role_source IS NOT NEW.role_source
		      OR OLD.source_part_key IS NOT NEW.source_part_key
		      OR OLD.content_id IS NOT NEW.content_id
		      OR OLD.encryption_version IS NOT NEW.encryption_version
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL
		          AND message_id = OLD.message_id
		          AND (blob_hash = LOWER(COALESCE(OLD.content_hash, ''))
		               OR ((OLD.content_hash IS NULL OR OLD.content_hash = '')
		                   AND LOWER(OLD.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash))
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN EXISTS (
		                SELECT 1 FROM attachments a
		                JOIN messages m ON m.id = a.message_id
		                WHERE a.message_id = visual_publications.message_id
		                  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		                  AND `+VisualRoleWhere("a")+`
		                  AND (LOWER(COALESCE(a.content_hash, '')) = visual_publications.blob_hash
		                       OR ((a.content_hash IS NULL OR a.content_hash = '')
		                           AND LOWER(a.storage_path) =
		                               SUBSTR(visual_publications.blob_hash, 1, 2) || '/' ||
		                               visual_publications.blob_hash))
		            ) THEN 'stale' ELSE 'tombstoned' END,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = OLD.message_id
		          AND (blob_hash = LOWER(COALESCE(OLD.content_hash, ''))
		               OR ((OLD.content_hash IS NULL OR OLD.content_hash = '')
		                   AND LOWER(OLD.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash));

		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND `+VisualRoleWhere("NEW")+`
		          AND message_id = NEW.message_id
		          AND EXISTS (SELECT 1 FROM messages m WHERE m.id = NEW.message_id
		                      AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL)
		          AND (blob_hash = LOWER(COALESCE(NEW.content_hash, ''))
		               OR ((NEW.content_hash IS NULL OR NEW.content_hash = '')
		                   AND LOWER(NEW.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash))
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = 'stale', pending_vector_token = NULL, updated_at = CURRENT_TIMESTAMP
		        WHERE `+VisualRoleWhere("NEW")+`
		          AND message_id = NEW.message_id
		          AND EXISTS (SELECT 1 FROM messages m WHERE m.id = NEW.message_id
		                      AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL)
		          AND (blob_hash = LOWER(COALESCE(NEW.content_hash, ''))
		               OR ((NEW.content_hash IS NULL OR NEW.content_hash = '')
		                   AND LOWER(NEW.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash));
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_attachment_delete`,
		`CREATE TRIGGER trg_visual_publication_attachment_delete
		    AFTER DELETE ON attachments FOR EACH ROW
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL
		          AND message_id = OLD.message_id
		          AND (blob_hash = LOWER(COALESCE(OLD.content_hash, ''))
		               OR ((OLD.content_hash IS NULL OR OLD.content_hash = '')
		                   AND LOWER(OLD.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash))
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN EXISTS (
		                SELECT 1 FROM attachments a
		                JOIN messages m ON m.id = a.message_id
		                WHERE a.message_id = visual_publications.message_id
		                  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		                  AND `+VisualRoleWhere("a")+`
		                  AND (LOWER(COALESCE(a.content_hash, '')) = visual_publications.blob_hash
		                       OR ((a.content_hash IS NULL OR a.content_hash = '')
		                           AND LOWER(a.storage_path) =
		                               SUBSTR(visual_publications.blob_hash, 1, 2) || '/' ||
		                               visual_publications.blob_hash))
		            ) THEN 'stale' ELSE 'tombstoned' END,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = OLD.message_id
		          AND (blob_hash = LOWER(COALESCE(OLD.content_hash, ''))
		               OR ((OLD.content_hash IS NULL OR OLD.content_hash = '')
		                   AND LOWER(OLD.storage_path) =
		                       SUBSTR(blob_hash, 1, 2) || '/' || blob_hash));
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_delete_ledger`,
		`CREATE TRIGGER trg_visual_publication_delete_ledger
		    BEFORE DELETE ON visual_publications FOR EACH ROW
		    WHEN OLD.current_vector_token IS NOT NULL OR OLD.pending_vector_token IS NOT NULL
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT OLD.generation_id, OLD.current_vector_token
		        WHERE OLD.current_vector_token IS NOT NULL
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT OLD.generation_id, OLD.pending_vector_token
		        WHERE OLD.pending_vector_token IS NOT NULL
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_live_change`,
		`CREATE TRIGGER trg_visual_publication_message_live_change
		    AFTER UPDATE OF deleted_at, deleted_from_source_at ON messages FOR EACH ROW
		    WHEN ((OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		          IS NOT
		          (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL))
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND message_id = NEW.id
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN NEW.deleted_at IS NULL
		                              AND NEW.deleted_from_source_at IS NULL
		                         THEN 'stale' ELSE 'tombstoned' END,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = NEW.id;
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_content_change`,
		`CREATE TRIGGER trg_visual_publication_message_content_change
		    AFTER UPDATE OF subject, message_type ON messages FOR EACH ROW
		    WHEN OLD.subject IS NOT NEW.subject OR OLD.message_type IS NOT NEW.message_type
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND message_id = NEW.id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL)
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN state = 'current' THEN 'stale' ELSE state END,
		            prepared_revision = NULL, outcome_kind = NULL, outcome_reason = NULL,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = NEW.id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL);
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_type_scope`,
		// Seed only canonical owners, mirroring canonicalVisualBlobHash: a
		// 64-hex content hash, or (when the hash is absent) a strict CAS
		// storage path. Hashless URLs or malformed legacy values would
		// otherwise create owners validateVisualOwner rejects, wedging every
		// tombstone sweep.
		fmt.Sprintf(`CREATE TRIGGER trg_visual_publication_message_type_scope
		    AFTER UPDATE OF message_type ON messages FOR EACH ROW
		    WHEN OLD.message_type IS NOT NEW.message_type
		    BEGIN
		        INSERT INTO visual_publications
		            (generation_id, message_id, blob_hash, media_input_key,
		             source_fence, attachment_role, role_source, state)
		        SELECT vg.id, a.message_id,
		               CASE WHEN LOWER(COALESCE(a.content_hash, '')) GLOB '%[1]s'
		                    THEN LOWER(a.content_hash)
		                    ELSE SUBSTR(a.storage_path, 4) END,
		               'original', 0, 'unknown', 'unknown', 'stale'
		        FROM attachments a JOIN visual_generations vg
		             ON vg.state IN ('building', 'active')
		        WHERE a.message_id = NEW.id
		          AND `+VisualRoleWhere("a")+`
		          AND (LOWER(COALESCE(a.content_hash, '')) GLOB '%[1]s'
		               OR (COALESCE(a.content_hash, '') = ''
		                   AND COALESCE(a.storage_path, '') GLOB '[0-9a-f][0-9a-f]/%[1]s'
		                   AND SUBSTR(a.storage_path, 1, 2) = SUBSTR(a.storage_path, 4, 2)))
		        ON CONFLICT (generation_id, message_id, blob_hash, media_input_key) DO UPDATE SET
		            state = 'stale',
		            outcome_kind = NULL, outcome_reason = NULL,
		            prepared_revision = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE visual_publications.state = 'tombstoned';
		    END`, strings.Repeat("[0-9a-f]", 64)),
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_body_insert`,
		`CREATE TRIGGER trg_visual_publication_message_body_insert
		    AFTER INSERT ON message_bodies FOR EACH ROW
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND message_id = NEW.message_id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL)
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN state = 'current' THEN 'stale' ELSE state END,
		            prepared_revision = NULL, outcome_kind = NULL, outcome_reason = NULL,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = NEW.message_id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL);
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_body_delete`,
		`CREATE TRIGGER trg_visual_publication_message_body_delete
		    AFTER DELETE ON message_bodies FOR EACH ROW
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND message_id = OLD.message_id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL)
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN state = 'current' THEN 'stale' ELSE state END,
		            prepared_revision = NULL, outcome_kind = NULL, outcome_reason = NULL,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = OLD.message_id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL);
		    END`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_body_update`,
		`CREATE TRIGGER trg_visual_publication_message_body_update
		    AFTER UPDATE OF body_text, body_html ON message_bodies FOR EACH ROW
		    WHEN OLD.body_text IS NOT NEW.body_text OR OLD.body_html IS NOT NEW.body_html
		    BEGIN
		        INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		        SELECT generation_id, pending_vector_token FROM visual_publications
		        WHERE pending_vector_token IS NOT NULL AND message_id = NEW.message_id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL)
		        ON CONFLICT (generation_id, vector_token) DO NOTHING;

		        UPDATE visual_publications
		        SET state = CASE WHEN state = 'current' THEN 'stale' ELSE state END,
		            prepared_revision = NULL, outcome_kind = NULL, outcome_reason = NULL,
		            pending_vector_token = NULL,
		            updated_at = CURRENT_TIMESTAMP
		        WHERE message_id = NEW.message_id AND state <> 'tombstoned'
		          AND (state = 'current' OR prepared_revision IS NOT NULL
		               OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL);
		    END`,
	)
	stmts = append(stmts, PersonSweepSQLiteTriggerStatements()...)
	for _, stmt := range stmts {
		if _, err := q.Exec(stmt); err != nil {
			return fmt.Errorf("ensure content_changed_at triggers: %w", err)
		}
	}
	return nil
}

// PersonSweepSQLiteTriggerStatements returns the sweep journal definitions in installation order.
func PersonSweepSQLiteTriggerStatements() []string {
	messageScope := func(row string) string {
		recipientRole := PersonSweepRecipientRolePredicate("mr.recipient_type")
		roster := personSweepRosterPredicateValuesSQL(
			row+".id", row+".is_from_me", row+".sender_id",
			"c.conversation_type", "pp.person_id",
		)
		return fmt.Sprintf(`
			SELECT pp.person_id,
			       CASE WHEN %[1]s.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END AS source_lane,
			       %[1]s.source_id AS source_id, %[1]s.id AS message_id
			FROM person_participants pp
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE pp.participant_id = %[1]s.sender_id
			UNION
			SELECT pp.person_id,
			       CASE WHEN %[1]s.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END,
			       %[1]s.source_id, %[1]s.id
			FROM message_recipients mr
			JOIN person_participants pp ON pp.participant_id = mr.participant_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE mr.message_id = %[1]s.id AND %[2]s
			UNION
			SELECT pp.person_id,
			       CASE WHEN %[1]s.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END,
			       %[1]s.source_id, %[1]s.id
			FROM conversations c
			JOIN conversation_participants cp ON cp.conversation_id = c.id
			JOIN person_participants pp ON pp.participant_id = cp.participant_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE c.id = %[1]s.conversation_id AND %[3]s`, row, recipientRole, roster)
	}
	currentMessageForParticipant := func(message, participant, recipientType string) string {
		return fmt.Sprintf(`
			SELECT pp.person_id,
			       CASE WHEN m.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END AS source_lane,
			       m.source_id AS source_id, m.id AS message_id
			FROM messages m
			JOIN person_participants pp ON pp.participant_id = %[2]s
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE m.id = %[1]s AND m.deleted_at IS NULL
			  AND m.deleted_from_source_at IS NULL AND %[3]s`, message, participant,
			PersonSweepRecipientRolePredicate(recipientType))
	}
	currentMessageScope := func(message string) string {
		recipientRole := PersonSweepRecipientRolePredicate("mr.recipient_type")
		roster := PersonSweepRosterPredicateSQL("pp.person_id")
		return fmt.Sprintf(`
			SELECT pp.person_id,
			       CASE WHEN m.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END AS source_lane,
			       m.source_id AS source_id, m.id AS message_id
			FROM messages m
			JOIN person_participants pp ON pp.participant_id = m.sender_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE m.id = %[1]s AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
			UNION
			SELECT pp.person_id,
			       CASE WHEN m.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END,
			       m.source_id, m.id
			FROM messages m
			JOIN message_recipients mr ON mr.message_id = m.id
			JOIN person_participants pp ON pp.participant_id = mr.participant_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE m.id = %[1]s AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
			  AND %[2]s
			UNION
			SELECT pp.person_id,
			       CASE WHEN m.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END,
			       m.source_id, m.id
			FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			JOIN conversation_participants cp ON cp.conversation_id = c.id
			JOIN person_participants pp ON pp.participant_id = cp.participant_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE m.id = %[1]s AND %[3]s
			  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL`,
			message, recipientRole, roster)
	}
	currentConversationForParticipant := func(conversation, participant string) string {
		return fmt.Sprintf(`
			SELECT pp.person_id,
			       CASE WHEN m.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END AS source_lane,
			       m.source_id AS source_id, m.id AS message_id
			FROM conversations c
			JOIN messages m ON m.conversation_id = c.id
			JOIN person_participants pp ON pp.participant_id = %[2]s
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE c.id = %[1]s AND %[3]s
			  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL`,
			conversation, participant, PersonSweepRosterPredicateSQL("pp.person_id"))
	}
	currentMessagesForBinding := func(person, participant string) string {
		return fmt.Sprintf(`
			SELECT %[1]s AS person_id,
			       CASE WHEN m.message_type = 'meeting_transcript'
			            THEN 'meeting_text' ELSE 'conversation_text' END AS source_lane,
			       m.source_id AS source_id, m.id AS message_id
			FROM messages m
			JOIN person_tracking pt ON pt.person_id = %[1]s
			WHERE m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
			  AND (m.sender_id = %[2]s
			       OR EXISTS (SELECT 1 FROM message_recipients mr
			                  WHERE mr.message_id = m.id AND mr.participant_id = %[2]s
			                    AND %[3]s)
			       OR EXISTS (SELECT 1 FROM conversations c
			                  JOIN conversation_participants cp ON cp.conversation_id = c.id
			                  WHERE c.id = m.conversation_id
			                    AND %[4]s
			                    AND cp.participant_id = %[2]s))`, person, participant,
			PersonSweepRecipientRolePredicate("mr.recipient_type"),
			PersonSweepRosterPredicateSQL(person))
	}

	appendTrigger := func(
		name, timing, action, table, when, scope, kind, effect string,
	) []string {
		whenClause := " WHEN EXISTS (SELECT 1 FROM person_tracking)"
		if when != "" {
			whenClause = " WHEN EXISTS (SELECT 1 FROM person_tracking) AND (" + when + ")"
		}
		messageRows := `SELECT affected.person_id,affected.source_lane,
			affected.source_id,affected.message_id,0 AS attachment_id,'' AS occurrence_key
			FROM (` + scope + `) affected`
		scope = messageRows
		return []string{
			"DROP TRIGGER IF EXISTS " + name,
			fmt.Sprintf(`CREATE TRIGGER %s
			    %s %s ON %s FOR EACH ROW%s
			    BEGIN
			        UPDATE person_sweep_change_clock
			           SET sequence = sequence + (SELECT COUNT(*) FROM (%s) affected)
			         WHERE singleton = TRUE AND enabled = TRUE;
			        INSERT INTO person_sweep_changes
			            (sequence, person_id, source_lane, change_kind, evidence_effect,
			             source_id, message_id, attachment_id, occurrence_key, recorded_at)
			        SELECT c.sequence - totals.total +
			                   ROW_NUMBER() OVER (ORDER BY affected.person_id,
			                                                affected.source_id,
			                                                affected.message_id,
			                                                affected.attachment_id,
			                                                affected.occurrence_key),
			               affected.person_id, affected.source_lane, %s, %s,
			               affected.source_id, affected.message_id,
			               NULLIF(affected.attachment_id,0),affected.occurrence_key,CURRENT_TIMESTAMP
			          FROM (%s) affected
			          CROSS JOIN (SELECT COUNT(*) AS total FROM (%s)) totals
			          JOIN person_sweep_change_clock c ON c.singleton = TRUE
			         WHERE c.enabled = TRUE;
			    END`, name, timing, action, table, whenClause, scope, kind, effect, scope, scope),
		}
	}

	stmts := make([]string, 0, 40)
	add := func(parts []string) { stmts = append(stmts, parts...) }
	// Fresh message INSERTs publish from upsertMessageWith. Retaining even an
	// inert SQLite row trigger here adds a trigger subprogram and statement
	// journal to the hottest bulk-ingest path.
	stmts = append(stmts, "DROP TRIGGER IF EXISTS trg_person_sweep_messages_insert")
	add(appendTrigger("trg_person_sweep_messages_update", "AFTER",
		"UPDATE OF "+contentChangedTriggerColumnList(), "messages",
		contentChangedValueGuard("IS NOT"),
		`SELECT * FROM (`+messageScope("OLD")+`)
		 WHERE OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		 UNION
		 SELECT * FROM (`+messageScope("NEW")+`)
		 WHERE NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL`,
		`CASE WHEN (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		            AND (NEW.deleted_at IS NOT NULL OR NEW.deleted_from_source_at IS NOT NULL)
		       THEN 'delete'
		       WHEN OLD.sender_id IS NOT NEW.sender_id
		         OR OLD.conversation_id IS NOT NEW.conversation_id THEN 'scope'
		       ELSE 'upsert' END`,
		`CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		            AND (NEW.deleted_at IS NOT NULL OR NEW.deleted_from_source_at IS NOT NULL)
		       THEN 'source-deleted'
		       WHEN (OLD.deleted_at IS NOT NULL OR OLD.deleted_from_source_at IS NOT NULL)
		            AND NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		       THEN 'source-reimported'
		       WHEN OLD.sender_id IS NOT NEW.sender_id
		         OR OLD.conversation_id IS NOT NEW.conversation_id THEN 'identity-reassigned'
		       ELSE 'source-edited' END`))
	add(appendTrigger("trg_person_sweep_messages_delete", "BEFORE", "DELETE", "messages",
		"OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL",
		messageScope("OLD"), "'delete'", "'source-deleted'"))

	add(appendTrigger("trg_person_sweep_bodies_insert", "AFTER", "INSERT", "message_bodies", "",
		currentMessageScope("NEW.message_id"),
		"'upsert'", "''"))
	add(appendTrigger("trg_person_sweep_bodies_update", "AFTER", "UPDATE", "message_bodies",
		"OLD.body_text IS NOT NEW.body_text OR OLD.body_html IS NOT NEW.body_html",
		currentMessageScope("NEW.message_id"),
		"'upsert'", "'source-edited'"))
	add(appendTrigger("trg_person_sweep_bodies_delete", "BEFORE", "DELETE", "message_bodies", "",
		currentMessageScope("OLD.message_id"),
		"'upsert'", "'source-edited'"))

	add(appendTrigger("trg_person_sweep_recipients_insert", "AFTER", "INSERT", "message_recipients", "",
		currentMessageForParticipant("NEW.message_id", "NEW.participant_id", "NEW.recipient_type"),
		"'scope'", "'scope-relinked'"))
	add(appendTrigger("trg_person_sweep_recipients_update", "AFTER", "UPDATE", "message_recipients",
		"OLD.message_id IS NOT NEW.message_id OR OLD.participant_id IS NOT NEW.participant_id OR OLD.recipient_type IS NOT NEW.recipient_type",
		currentMessageForParticipant("OLD.message_id", "OLD.participant_id", "OLD.recipient_type")+" UNION "+
			currentMessageForParticipant("NEW.message_id", "NEW.participant_id", "NEW.recipient_type"),
		`CASE WHEN OLD.message_id IS NOT NEW.message_id
		            OR OLD.participant_id IS NOT NEW.participant_id
		       THEN 'scope' ELSE `+personSweepRecipientRoleChangeKindSQL(
			"OLD.recipient_type", "NEW.recipient_type")+` END`,
		`CASE WHEN OLD.message_id IS NOT NEW.message_id
		            OR OLD.participant_id IS NOT NEW.participant_id
		       THEN 'identity-reassigned' ELSE `+personSweepRecipientRoleChangeEffectSQL(
			"OLD.recipient_type", "NEW.recipient_type")+` END`))
	add(appendTrigger("trg_person_sweep_recipients_delete", "BEFORE", "DELETE", "message_recipients", "",
		currentMessageForParticipant("OLD.message_id", "OLD.participant_id", "OLD.recipient_type"),
		"'scope'", "'scope-unlinked'"))

	add(appendTrigger("trg_person_sweep_roster_insert", "AFTER", "INSERT", "conversation_participants", "",
		currentConversationForParticipant("NEW.conversation_id", "NEW.participant_id"),
		"'scope'", "'scope-relinked'"))
	add(appendTrigger("trg_person_sweep_roster_update", "AFTER", "UPDATE", "conversation_participants",
		"OLD.conversation_id IS NOT NEW.conversation_id OR OLD.participant_id IS NOT NEW.participant_id OR OLD.role IS NOT NEW.role OR OLD.joined_at IS NOT NEW.joined_at OR OLD.left_at IS NOT NEW.left_at",
		currentConversationForParticipant("OLD.conversation_id", "OLD.participant_id")+" UNION "+
			currentConversationForParticipant("NEW.conversation_id", "NEW.participant_id"),
		`CASE WHEN OLD.conversation_id IS NOT NEW.conversation_id
		            OR OLD.participant_id IS NOT NEW.participant_id
		       THEN 'scope' ELSE 'upsert' END`,
		`CASE WHEN OLD.conversation_id IS NOT NEW.conversation_id
		            OR OLD.participant_id IS NOT NEW.participant_id
		       THEN 'identity-reassigned' ELSE 'source-edited' END`))
	add(appendTrigger("trg_person_sweep_roster_delete", "BEFORE", "DELETE", "conversation_participants", "",
		currentConversationForParticipant("OLD.conversation_id", "OLD.participant_id"),
		"'scope'", "'scope-unlinked'"))

	add(appendTrigger("trg_person_sweep_bindings_insert", "AFTER", "INSERT", "person_participants", "",
		currentMessagesForBinding("NEW.person_id", "NEW.participant_id"),
		"'scope'", "'scope-relinked'"))
	add(appendTrigger("trg_person_sweep_bindings_update", "AFTER", "UPDATE", "person_participants",
		"OLD.person_id IS NOT NEW.person_id OR OLD.participant_id IS NOT NEW.participant_id",
		currentMessagesForBinding("OLD.person_id", "OLD.participant_id")+" UNION "+
			currentMessagesForBinding("NEW.person_id", "NEW.participant_id"),
		"'scope'", "'identity-reassigned'"))
	add(appendTrigger("trg_person_sweep_bindings_delete", "BEFORE", "DELETE", "person_participants", "",
		currentMessagesForBinding("OLD.person_id", "OLD.participant_id"),
		"'scope'", "'scope-unlinked'"))
	return stmts
}

// DropPersonSweepSQLiteTriggers removes the journal triggers before rebuilding the recipient table.
func DropPersonSweepSQLiteTriggers(q TriggerDB) error {
	for _, stmt := range PersonSweepSQLiteTriggerStatements() {
		if !strings.HasPrefix(stmt, "DROP TRIGGER IF EXISTS ") {
			continue
		}
		if _, err := q.Exec(stmt); err != nil {
			return fmt.Errorf("drop person sweep trigger for recipient table rebuild: %w", err)
		}
	}
	return nil
}

// EnsureActivityProjectionTriggers repairs activity trigger definitions on
// archives created before the activity projection queue became part of the
// production write path. Message INSERTs are intentionally not trigger-backed:
// even a trigger that does no work adds a compiled trigger subprogram and a
// statement journal to every fresh message INSERT. The conversation trigger
// is scoped to real conversation_type changes — a blanket AFTER UPDATE
// trigger requeued whole archives on routine statistics recomputation. SQLite
// resolves the column reference at fire time, so the definition is valid even
// before the conversation_type ADD COLUMN migration has run.
//
// The messages trigger is built here rather than in schema.sql because its
// column list comes from MessagesActivityColumns, shared with the PostgreSQL
// dialect so the two backends cannot drift, and because DROP + CREATE replaces
// the blanket definition an earlier build left on an existing archive where
// CREATE TRIGGER IF NOT EXISTS silently would not. The recipient triggers are
// repaired here in addition to their fresh-schema bootstrap definitions
// because the legacy envelope migration rebuilds their table and must restore
// them inside the same transaction. This installer runs after
// LegacyColumnMigrations, so every column it names already exists.
func (d *SQLiteTriggers) EnsureActivityProjectionTriggers(q TriggerDB) error {
	stmts := []string{
		`DROP TRIGGER IF EXISTS trg_activity_queue_messages_insert`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_messages_update`,
		fmt.Sprintf(`CREATE TRIGGER trg_activity_queue_messages_update
		     AFTER UPDATE OF %s ON messages FOR EACH ROW
		     WHEN %s
		     BEGIN
		         INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		         VALUES (NEW.id, 1, CURRENT_TIMESTAMP)
		         ON CONFLICT(message_id) DO UPDATE SET
			         revision = activity_projection_queue.revision + 1,
			         queued_at = CURRENT_TIMESTAMP;
			 END`, activityTriggerColumnList(), activityValueGuard("IS NOT")),
		`DROP TRIGGER IF EXISTS trg_activity_queue_recipients_insert`,
		`CREATE TRIGGER trg_activity_queue_recipients_insert
		     AFTER INSERT ON message_recipients FOR EACH ROW
		     BEGIN
		         INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		         VALUES (NEW.message_id, 1, CURRENT_TIMESTAMP)
		         ON CONFLICT(message_id) DO UPDATE SET
		             revision = activity_projection_queue.revision + 1,
		             queued_at = CURRENT_TIMESTAMP;
		     END`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_recipients_update`,
		`CREATE TRIGGER trg_activity_queue_recipients_update
		     AFTER UPDATE ON message_recipients FOR EACH ROW
		     BEGIN
		         INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		         SELECT id, 1, CURRENT_TIMESTAMP
		         FROM messages
		         WHERE id = OLD.message_id
		         ON CONFLICT(message_id) DO UPDATE SET
		             revision = activity_projection_queue.revision + 1,
		             queued_at = CURRENT_TIMESTAMP;
		         INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		         VALUES (NEW.message_id, 1, CURRENT_TIMESTAMP)
		         ON CONFLICT(message_id) DO UPDATE SET
		             revision = activity_projection_queue.revision + 1,
		             queued_at = CURRENT_TIMESTAMP;
		     END`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_recipients_delete`,
		`CREATE TRIGGER trg_activity_queue_recipients_delete
		     AFTER DELETE ON message_recipients FOR EACH ROW
		     BEGIN
		         INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		         SELECT id, 1, CURRENT_TIMESTAMP
		         FROM messages
		         WHERE id = OLD.message_id
		         ON CONFLICT(message_id) DO UPDATE SET
		             revision = activity_projection_queue.revision + 1,
		             queued_at = CURRENT_TIMESTAMP;
		     END`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_people_insert`,
		`CREATE TRIGGER trg_activity_queue_conversation_people_insert
		     AFTER INSERT ON conversation_participants FOR EACH ROW
		     BEGIN
		         INSERT INTO activity_projection_conversation_queue (conversation_id)
		         VALUES (NEW.conversation_id)
		         ON CONFLICT(conversation_id) DO UPDATE SET after_message_id = 0;
		     END`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_people_update`,
		`CREATE TRIGGER trg_activity_queue_conversation_people_update
		     AFTER UPDATE ON conversation_participants FOR EACH ROW
		     BEGIN
		         INSERT INTO activity_projection_conversation_queue (conversation_id)
		         VALUES (OLD.conversation_id)
		         ON CONFLICT(conversation_id) DO UPDATE SET after_message_id = 0;
		         INSERT INTO activity_projection_conversation_queue (conversation_id)
		         VALUES (NEW.conversation_id)
		         ON CONFLICT(conversation_id) DO UPDATE SET after_message_id = 0;
		     END`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_people_delete`,
		`CREATE TRIGGER trg_activity_queue_conversation_people_delete
		     AFTER DELETE ON conversation_participants FOR EACH ROW
		     BEGIN
		         INSERT INTO activity_projection_conversation_queue (conversation_id)
		         VALUES (OLD.conversation_id)
		         ON CONFLICT(conversation_id) DO UPDATE SET after_message_id = 0;
		     END`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_type_update`,
		`CREATE TRIGGER trg_activity_queue_conversation_type_update
		     AFTER UPDATE OF conversation_type ON conversations FOR EACH ROW
		     WHEN OLD.conversation_type IS NOT NEW.conversation_type
		     BEGIN
		         INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		         SELECT id, 1, CURRENT_TIMESTAMP
		         FROM messages WHERE conversation_id = NEW.id
		         ON CONFLICT(message_id) DO UPDATE SET
		             revision = activity_projection_queue.revision + 1,
		             queued_at = CURRENT_TIMESTAMP;
		     END`,
	}
	for _, stmt := range stmts {
		if _, err := q.Exec(stmt); err != nil {
			return fmt.Errorf("ensure activity projection triggers: %w", err)
		}
	}
	return nil
}

// lastModifiedUpdateOfColumns renders every live column of `messages` EXCEPT
// content_changed_at, for the last_modified trigger's `UPDATE OF` clause.
//
// last_modified is a blanket row-level watermark: it must move whenever any
// real column changes, so the list is "everything except", not a curated set.
// The one exclusion exists because SQLite triggers cannot assign to NEW, so
// trg_messages_content_changed_at stamps the watermark with a SECOND UPDATE of
// the row. A blanket AFTER UPDATE last_modified trigger fires on that stamp
// too, and because the stamp does not name last_modified its WHEN guard
// (OLD.last_modified = NEW.last_modified) holds — so it overwrites whatever
// last_modified the caller's original statement had just set by hand. That
// silently disarms ApplyMessageDateRepairs, whose CAS compares against exactly
// that written token. `UPDATE OF` matches on the columns a statement NAMES, so
// excluding content_changed_at excludes the stamp and nothing else.
// PostgreSQL needs none of this: it stamps in a BEFORE trigger, in place.
//
// Read from the live table rather than MessagesContentColumns +
// MessagesNonContentColumns so it cannot drift from the real schema and so
// PostgreSQL-only columns (search_fts) are naturally absent. EnsureTriggers
// runs after LegacyColumnMigrations, so every column already exists.
//
// The names are read as SEPARATE VALUES and quoted individually, because they
// are interpolated into DDL and the ARCHIVE supplies them: SQLite accepts any
// text as a column name when it is quoted, so a name can itself be a second
// statement, and go-sqlite3 executes every statement in a string it is handed.
// A raw group_concat list therefore made any archive able to run arbitrary SQL
// at open. QuoteIdentifier is the same contract commonColumns applies to the
// subset copy's column list: render every name quoted, doubling any quote
// inside it. commonColumns itself is not reusable here — it takes
// a *sql.Tx with a second schema ATTACHed and returns the intersection of the
// two, and neither exists on this path.
//
// json_group_array rather than group_concat because the separator has to be one
// no column name can contain, and rather than a rows loop because querier
// deliberately exposes only QueryRow (its two implementations return different
// concrete row types and cannot be unified behind one interface). JSON1 is
// built into the bundled SQLite and this project already relies on it.
func (d *SQLiteTriggers) lastModifiedUpdateOfColumns(q TriggerDB) (string, error) {
	var encoded sql.NullString
	err := q.QueryRow(
		`SELECT json_group_array(name) FROM (
		     SELECT name FROM pragma_table_info('messages')
		     WHERE name <> 'content_changed_at' ORDER BY cid)`,
	).Scan(&encoded)
	if err != nil {
		return "", fmt.Errorf("read messages columns for last_modified trigger: %w", err)
	}
	var names []string
	if encoded.Valid {
		if err := json.Unmarshal([]byte(encoded.String), &names); err != nil {
			return "", fmt.Errorf("read messages columns for last_modified trigger: %w", err)
		}
	}
	if len(names) == 0 {
		return "", errors.New(
			"cannot scope the last_modified trigger: messages has no columns")
	}
	return strings.Join(QuoteIdentifiers(names), ", "), nil
}

// contentChangedAtDefaultStamps reports whether messages.content_changed_at
// carries exactly the DEFAULT that ContentChangedNow writes, which is the case
// on a database created from schema.sql. It returns false, and no error, when
// the column has NO default — the shape an ALTER TABLE ADD COLUMN upgrade
// produces, where the INSERT trigger is the only writer.
//
// A default that is neither of those is REJECTED: EnsureTriggers fails and the
// archive does not open.
//
// Rejecting rather than tolerating, because the INSERT trigger cannot rescue
// such an archive. The trigger fires only WHEN NEW.content_changed_at IS NULL,
// and SQLite applies a non-NULL column DEFAULT BEFORE the trigger runs, so a
// drifted default stays authoritative and goes on writing timestamps of its own
// SHAPE. The change feed compares SQLite timestamps LEXICALLY, so once two
// shapes are in the table ("2026-08-03 22:10:04" against
// "2026-08-03 22:10:04.731") a cursor sorts rows into the wrong place and
// silently skips or repeats changes, with nothing reporting it. An archive that
// refuses to open, naming the column and both defaults, is strictly better than
// a feed that quietly loses records.
//
// This costs no legitimate archive anything: SQLite has no ALTER COLUMN and
// refuses a non-constant DEFAULT in ADD COLUMN, so neither a fresh nor an
// upgraded archive can reach this state. Only a hand-rewritten schema can.
func (d *SQLiteTriggers) contentChangedAtDefaultStamps(q TriggerDB) (bool, error) {
	var dflt sql.NullString
	err := q.QueryRow(
		`SELECT dflt_value FROM pragma_table_info('messages') WHERE name = 'content_changed_at'`,
	).Scan(&dflt)
	if errors.Is(err, sql.ErrNoRows) {
		// The column migration has not run yet on this handle; the caller's
		// trigger is then the only possible writer.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read messages.content_changed_at default: %w", err)
	}
	switch {
	case !dflt.Valid || dflt.String == "":
		return false, nil
	case dflt.String == d.ContentChangedNow():
		return true, nil
	}
	return false, fmt.Errorf(
		"messages.content_changed_at carries the DEFAULT %s, but this build stamps "+
			"the change-feed watermark with %s. The two produce timestamps of "+
			"different shapes, and the feed orders them lexically, so mixing them "+
			"silently skips or repeats changes. Repair the column default to %s "+
			"before opening this archive",
		dflt.String, d.ContentChangedNow(), d.ContentChangedNow())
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
