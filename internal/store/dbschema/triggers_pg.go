package dbschema

import (
	"fmt"
)

// PostgreSQLTriggers installs the archive change tracking triggers for PostgreSQL.
type PostgreSQLTriggers struct{}

// ContentChangedNow returns the PostgreSQL expression that stamps
// content_changed_at. clock_timestamp() reads the wall clock at the moment of
// the call, so — unlike NOW(), which is fixed for the duration of a transaction
// — rows written by one transaction get microsecond-resolution stamps that can
// be told apart, rather than one shared instant.
//
// It is a clock, not a sequence: PostgreSQL guarantees neither that successive
// readings differ nor that they only move forward. Ties the
// (content_changed_at, id) cursor breaks by id. Backward movement it cannot
// repair — a cursor only advances — and what that costs a consumer is written
// up with the feed's other exceptions in docs/api-server.md, rather than
// restated here.
func (d *PostgreSQLTriggers) ContentChangedNow() string { return "clock_timestamp()" }

func (d *PostgreSQLTriggers) ValidateMessageWatermarks(TriggerDB) error { return nil }

// EnsureTriggers creates the maintenance triggers for BOTH message watermarks
// idempotently. The two answer different questions and are deliberately scoped
// differently.
//
// messages.last_modified is a TRUE row-level watermark: blanket by design, it
// moves on ANY change to a message row or its body, because the embed worker
// uses it as an optimistic-CAS token and must not miss a content edit that
// lands between its read and its stamp. Two triggers feed it:
//
//   - trg_messages_last_modified (BEFORE UPDATE on messages): sets
//     NEW.last_modified in-row. BEFORE → no secondary write → no recursion.
//     The WHEN guard (OLD.last_modified IS NOT DISTINCT FROM NEW.last_modified)
//     yields to an explicit last_modified write in the UPDATE rather than
//     overriding it, mirroring the SQLite trigger's guard.
//   - trg_message_bodies_last_modified (AFTER INSERT OR UPDATE on
//     message_bodies): bumps the parent message's last_modified so body
//     edits move the worker's CAS token too.
//
// messages.content_changed_at is the opposite: both COLUMN-scoped and
// VALUE-scoped, so an external consumer maintaining an incremental copy of the
// archive is woken only when the message's own content, routing, or lifecycle
// actually changed — never by bookkeeping such as embed_gen or
// indexing_version. Four triggers feed it here, built from
// MessagesContentColumns so the SQLite and PostgreSQL definitions cannot drift
// (a fresh SQLite database runs three of them — see the first entry):
//
//   - trg_messages_content_changed_ins (BEFORE INSERT on messages): stamps new
//     rows. PostgreSQL's column carries no DEFAULT — neither in schema_pg.sql
//     nor on the ALTER TABLE upgrade path — so on this backend the trigger is
//     the single writer for new rows. SQLite is where that stops being true: a
//     database created from schema.sql gives the column a DEFAULT
//     byte-identical to SQLiteDialect.ContentChangedNow, and EnsureTriggers
//     there detects it (contentChangedAtDefaultStamps) and creates no INSERT
//     trigger at all, because a SQLite trigger cannot assign to NEW and merely
//     having a row trigger on messages costs every INSERT a statement journal.
//     So the single writer for new rows is this trigger on PostgreSQL, the
//     column DEFAULT on a fresh SQLite database, and SQLite's AFTER INSERT
//     trigger of the same name on a SQLite database upgraded by ALTER TABLE ADD
//     COLUMN, which cannot carry a non-constant DEFAULT. The WHEN guard yields
//     to an explicit write in the INSERT in every version.
//   - trg_messages_content_changed_at (BEFORE UPDATE OF <content columns> on
//     messages): UPDATE OF scopes it to the columns a statement NAMES, which
//     is not enough on its own — UpsertMessage's ON CONFLICT DO UPDATE
//     re-assigns ten content columns on every re-sync of a known message — so
//     contentChangedValueGuard additionally requires one of them to have
//     actually changed value. IS DISTINCT FROM makes that comparison null-safe
//     in both directions.
//   - trg_message_bodies_content_changed_ins / _upd (AFTER INSERT / AFTER
//     UPDATE on message_bodies): a body edit must reach the parent's
//     watermark. They stay two triggers rather than one AFTER INSERT OR
//     UPDATE because only the UPDATE half can carry a value guard (a WHEN
//     clause on an INSERT trigger cannot reference OLD), and the guard is
//     required: upsertMessageBody always executes its ON CONFLICT DO UPDATE,
//     even when messageBodyChanges reports nothing changed.
//
// CREATE TRIGGER is not idempotent before PG14, so each trigger is dropped
// (IF EXISTS) and recreated; the functions use CREATE OR REPLACE. Re-running
// InitSchema is therefore safe, and DROP + CREATE also lets a later change to
// the content-column list actually reach an already-deployed archive. Runs on
// the querier so InitSchema can route it through the maintenance transaction
// (consistent with EnsureFTSIndex).
func (d *PostgreSQLTriggers) EnsureTriggers(q TriggerDB) error {
	cols := contentChangedTriggerColumnList()
	guard := contentChangedValueGuard("IS DISTINCT FROM")
	now := d.ContentChangedNow()
	stmts := []string{
		`CREATE OR REPLACE FUNCTION set_messages_last_modified() RETURNS trigger AS $$
		 BEGIN
		     NEW.last_modified := CURRENT_TIMESTAMP;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_messages_last_modified ON messages`,
		`CREATE TRIGGER trg_messages_last_modified
		     BEFORE UPDATE ON messages FOR EACH ROW
		     WHEN (OLD.last_modified IS NOT DISTINCT FROM NEW.last_modified)
		     EXECUTE FUNCTION set_messages_last_modified()`,
		`CREATE OR REPLACE FUNCTION bump_message_last_modified() RETURNS trigger AS $$
		 BEGIN
		     UPDATE messages SET last_modified = CURRENT_TIMESTAMP WHERE id = NEW.message_id;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_message_bodies_last_modified ON message_bodies`,
		`CREATE TRIGGER trg_message_bodies_last_modified
		     AFTER INSERT OR UPDATE ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION bump_message_last_modified()`,
		// content_changed_at, from here down. BEFORE on messages so the stamp
		// lands in-row with no secondary write and therefore no recursion —
		// the same shape the last_modified message trigger uses, and the
		// reason the PostgreSQL definitions differ from their AFTER-trigger
		// SQLite counterparts.
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION set_messages_content_changed_at() RETURNS trigger AS $$
		 BEGIN
		     NEW.content_changed_at := %s;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`, now),
		`DROP TRIGGER IF EXISTS trg_messages_content_changed_ins ON messages`,
		`CREATE TRIGGER trg_messages_content_changed_ins
		     BEFORE INSERT ON messages FOR EACH ROW
		     WHEN (NEW.content_changed_at IS NULL)
		     EXECUTE FUNCTION set_messages_content_changed_at()`,
		`DROP TRIGGER IF EXISTS trg_messages_content_changed_at ON messages`,
		fmt.Sprintf(`CREATE TRIGGER trg_messages_content_changed_at
		     BEFORE UPDATE OF %s ON messages FOR EACH ROW
		     WHEN (OLD.content_changed_at IS NOT DISTINCT FROM NEW.content_changed_at AND %s)
		     EXECUTE FUNCTION set_messages_content_changed_at()`, cols, guard),
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION bump_message_content_changed_at() RETURNS trigger AS $$
		 BEGIN
		     UPDATE messages SET content_changed_at = %s WHERE id = NEW.message_id;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`, now),
		`DROP TRIGGER IF EXISTS trg_message_bodies_content_changed_ins ON message_bodies`,
		`CREATE TRIGGER trg_message_bodies_content_changed_ins
		     AFTER INSERT ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION bump_message_content_changed_at()`,
		`DROP TRIGGER IF EXISTS trg_message_bodies_content_changed_upd ON message_bodies`,
		`CREATE TRIGGER trg_message_bodies_content_changed_upd
		     AFTER UPDATE ON message_bodies FOR EACH ROW
		     WHEN (OLD.body_text IS DISTINCT FROM NEW.body_text
		           OR OLD.body_html IS DISTINCT FROM NEW.body_html)
		     EXECUTE FUNCTION bump_message_content_changed_at()`,
		// Deletion is a content change: without the bump, a body deleted
		// between a visual context snapshot and its claim passes the
		// content-stamp CAS and publishes an embedding of the deleted text.
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION bump_message_content_changed_at_del() RETURNS trigger AS $$
		 BEGIN
		     UPDATE messages SET content_changed_at = %s WHERE id = OLD.message_id;
		     RETURN OLD;
		 END;
		 $$ LANGUAGE plpgsql`, now),
		`DROP TRIGGER IF EXISTS trg_message_bodies_content_changed_del ON message_bodies`,
		`CREATE TRIGGER trg_message_bodies_content_changed_del
		     AFTER DELETE ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION bump_message_content_changed_at_del()`,
		// Changes that a sign-in code check must see, but that do not move
		// content_changed_at.
		`CREATE OR REPLACE FUNCTION recheck_message_codes() RETURNS trigger AS $$
		 BEGIN
		     IF TG_TABLE_NAME = 'conversations' THEN
		         UPDATE message_code_checks SET content_changed_at = NULL
		          WHERE message_id IN (SELECT id FROM messages WHERE conversation_id = NEW.id);
		         RETURN NULL;
		     END IF;
		     IF TG_OP <> 'INSERT' THEN
		         UPDATE message_code_checks SET content_changed_at = NULL
		          WHERE message_id = OLD.message_id;
		     END IF;
		     IF TG_OP <> 'DELETE' THEN
		         UPDATE message_code_checks SET content_changed_at = NULL
		          WHERE message_id = NEW.message_id;
		     END IF;
		     RETURN NULL;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_message_code_checks_title ON conversations`,
		`CREATE TRIGGER trg_message_code_checks_title
		     AFTER UPDATE OF title ON conversations FOR EACH ROW
		     WHEN (OLD.title IS DISTINCT FROM NEW.title)
		     EXECUTE FUNCTION recheck_message_codes()`,
		`DROP TRIGGER IF EXISTS trg_message_code_checks_attachments ON attachments`,
		`CREATE TRIGGER trg_message_code_checks_attachments
		     AFTER INSERT OR UPDATE OF filename, message_id OR DELETE ON attachments FOR EACH ROW
		     EXECUTE FUNCTION recheck_message_codes()`,
		`DROP TRIGGER IF EXISTS trg_message_code_checks_voice ON voice_transcripts`,
		`CREATE TRIGGER trg_message_code_checks_voice
		     AFTER INSERT OR UPDATE OF transcript_text, message_id OR DELETE ON voice_transcripts FOR EACH ROW
		     EXECUTE FUNCTION recheck_message_codes()`,
		// Source mutations share this transaction-level advisory lock. Contextual
		// activation takes its exclusive form before reading the journal clock, so
		// neither side can hold a source row while waiting for the other side.
		`CREATE OR REPLACE FUNCTION lock_embedding_change_clock() RETURNS trigger AS $$
		 BEGIN
		     PERFORM pg_advisory_xact_lock_shared(
		         hashtextextended('msgvault.embedding_change_clock', 0));
		     RETURN NULL;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_embedding_clock_messages ON messages`,
		`CREATE TRIGGER trg_embedding_clock_messages
		     BEFORE INSERT OR UPDATE OR DELETE ON messages FOR EACH STATEMENT
		     EXECUTE FUNCTION lock_embedding_change_clock()`,
		`DROP TRIGGER IF EXISTS trg_embedding_clock_bodies ON message_bodies`,
		`CREATE TRIGGER trg_embedding_clock_bodies
		     BEFORE INSERT OR UPDATE OR DELETE ON message_bodies FOR EACH STATEMENT
		     EXECUTE FUNCTION lock_embedding_change_clock()`,
		`DROP TRIGGER IF EXISTS trg_embedding_clock_conversations ON conversations`,
		`CREATE TRIGGER trg_embedding_clock_conversations
		     BEFORE UPDATE OF title ON conversations FOR EACH STATEMENT
		     EXECUTE FUNCTION lock_embedding_change_clock()`,
		`DROP TRIGGER IF EXISTS trg_embedding_clock_membership ON conversation_participants`,
		`CREATE TRIGGER trg_embedding_clock_membership
		     BEFORE INSERT OR UPDATE OR DELETE ON conversation_participants FOR EACH STATEMENT
		     EXECUTE FUNCTION lock_embedding_change_clock()`,
		`DROP TRIGGER IF EXISTS trg_embedding_clock_participants ON participants`,
		`CREATE TRIGGER trg_embedding_clock_participants
		     BEFORE UPDATE OF display_name, email_address, phone_number ON participants FOR EACH STATEMENT
		     EXECUTE FUNCTION lock_embedding_change_clock()`,
		`DROP FUNCTION IF EXISTS append_embedding_change(TEXT, BIGINT, BIGINT, BIGINT, TIMESTAMPTZ, TIMESTAMPTZ, BIGINT)`,
		`CREATE OR REPLACE FUNCTION append_embedding_change(
		     p_kind TEXT,
		     p_message_id BIGINT,
		     p_old_message_type TEXT,
		     p_new_message_type TEXT,
		     p_old_conversation_id BIGINT,
		     p_new_conversation_id BIGINT,
		     p_old_sent_at TIMESTAMPTZ,
		     p_new_sent_at TIMESTAMPTZ,
		     p_participant_id BIGINT
		 ) RETURNS VOID AS $$
		 DECLARE
		     next_sequence BIGINT;
		 BEGIN
		     UPDATE embedding_change_clock
		        SET sequence = sequence + 1
		      WHERE singleton = 1 AND enabled
		      RETURNING sequence INTO next_sequence;
		     IF next_sequence IS NULL THEN
		         RETURN;
		     END IF;
		     INSERT INTO embedding_changes (
		         sequence, kind, message_id, old_message_type, new_message_type, old_conversation_id,
		         new_conversation_id, old_sent_at, new_sent_at, participant_id
		     ) VALUES (
		         next_sequence, p_kind, p_message_id,
		         p_old_message_type, p_new_message_type,
		         p_old_conversation_id, p_new_conversation_id,
		         p_old_sent_at, p_new_sent_at, p_participant_id
		     );
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION journal_contextual_message_change() RETURNS trigger AS $$
		 BEGIN
		     IF TG_OP = 'DELETE' THEN
		         IF OLD.deleted_at IS NULL
		            AND OLD.deleted_from_source_at IS NULL
		            AND (
		                COALESCE(OLD.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		                OR EXISTS (SELECT 1 FROM message_bodies WHERE message_id = OLD.id)
		            ) THEN
		             PERFORM append_embedding_change(
		                 'message_delete', OLD.id, OLD.message_type, NULL,
		                 OLD.conversation_id, NULL,
		                 COALESCE(OLD.sent_at, OLD.received_at, OLD.internal_date), NULL, NULL);
		         END IF;
		         RETURN OLD;
		     END IF;

		     IF (EXISTS (
		         SELECT 1 FROM message_bodies WHERE message_id = NEW.id
		     ) AND (
		         (
		             (
		                 (OLD.message_type IN ('beeper', 'meeting_transcript') AND OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                 OR (NEW.message_type IN ('beeper', 'meeting_transcript') AND NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		                 OR (
		                     OLD.message_type IS DISTINCT FROM NEW.message_type
		                     AND (
		                         (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                         OR (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		                     )
		                 )
		             ) AND (
		                 OLD.message_type IS DISTINCT FROM NEW.message_type
		                 OR OLD.source_id IS DISTINCT FROM NEW.source_id
		                OR OLD.conversation_id IS DISTINCT FROM NEW.conversation_id
		                 OR OLD.sent_at IS DISTINCT FROM NEW.sent_at
		                 OR OLD.received_at IS DISTINCT FROM NEW.received_at
		                 OR OLD.internal_date IS DISTINCT FROM NEW.internal_date
		                 OR OLD.sender_id IS DISTINCT FROM NEW.sender_id
		                 OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
		                 OR OLD.deleted_from_source_at IS DISTINCT FROM NEW.deleted_from_source_at
		             )
		         ) OR (
		             COALESCE(OLD.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		             AND COALESCE(NEW.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		             AND (
		                 (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                 OR (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		             ) AND (
		                 OLD.message_type IS DISTINCT FROM NEW.message_type
		                 OR OLD.source_id IS DISTINCT FROM NEW.source_id
		                OR OLD.conversation_id IS DISTINCT FROM NEW.conversation_id
		                 OR OLD.subject IS DISTINCT FROM NEW.subject
		                 OR OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
		                 OR OLD.deleted_from_source_at IS DISTINCT FROM NEW.deleted_from_source_at
		             )
		         )
		     )) OR (
		         OLD.message_type IS DISTINCT FROM NEW.message_type
		         AND (
		             (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		             OR (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		         )
		     ) OR (
		         COALESCE(OLD.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		         AND COALESCE(NEW.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		         AND (
		             OLD.deleted_at IS DISTINCT FROM NEW.deleted_at
		             OR OLD.deleted_from_source_at IS DISTINCT FROM NEW.deleted_from_source_at
		         )
		     ) OR (
		         OLD.embed_gen IS NOT NULL
		         AND NEW.embed_gen IS NULL
		         AND COALESCE(NEW.message_type, '') NOT IN ('beeper', 'meeting_transcript')
		         AND NEW.deleted_at IS NULL
		         AND NEW.deleted_from_source_at IS NULL
		         AND NOT EXISTS (SELECT 1 FROM message_bodies WHERE message_id = NEW.id)
		     ) THEN
		         PERFORM append_embedding_change(
		             'message_update', NEW.id,
		             CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                  THEN OLD.message_type END,
		             CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                  THEN NEW.message_type END,
		             CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                  THEN OLD.conversation_id END,
		             CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                  THEN NEW.conversation_id END,
		             CASE WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                  THEN COALESCE(OLD.sent_at, OLD.received_at, OLD.internal_date) END,
		             CASE WHEN NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                  THEN COALESCE(NEW.sent_at, NEW.received_at, NEW.internal_date) END,
		             NULL);
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_messages ON messages`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_message_insert ON messages`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_message_delete ON messages`,
		`CREATE TRIGGER trg_embedding_changes_messages
		     AFTER UPDATE ON messages FOR EACH ROW
		     EXECUTE FUNCTION journal_contextual_message_change()`,
		`CREATE TRIGGER trg_embedding_changes_message_delete
		     BEFORE DELETE ON messages FOR EACH ROW
		     EXECUTE FUNCTION journal_contextual_message_change()`,
		`CREATE OR REPLACE FUNCTION journal_contextual_body_change() RETURNS trigger AS $$
		 DECLARE
		     change_message_id BIGINT;
		     change_message_type TEXT;
		     change_conversation_id BIGINT;
		     change_sent_at TIMESTAMPTZ;
		     body_message_id BIGINT;
		 BEGIN
		     IF TG_OP = 'DELETE' THEN
		         body_message_id := OLD.message_id;
		     ELSE
		         body_message_id := NEW.message_id;
		     END IF;
		     IF TG_OP = 'UPDATE'
		        AND OLD.body_text IS NOT DISTINCT FROM NEW.body_text
		        AND OLD.body_html IS NOT DISTINCT FROM NEW.body_html THEN
		         RETURN NEW;
		     END IF;
		     SELECT id, message_type, conversation_id, COALESCE(sent_at, received_at, internal_date)
		       INTO change_message_id, change_message_type, change_conversation_id, change_sent_at
		       FROM messages
		      WHERE id = body_message_id
		        AND deleted_at IS NULL
		        AND deleted_from_source_at IS NULL;
		     IF FOUND THEN
		         IF TG_OP = 'INSERT' THEN
		             PERFORM append_embedding_change(
		                 'message_insert', change_message_id, NULL, change_message_type,
		                 NULL, change_conversation_id,
		                 NULL, change_sent_at, NULL);
		         ELSIF TG_OP = 'DELETE' THEN
		             PERFORM append_embedding_change(
		                 'message_body', change_message_id, change_message_type, NULL,
		                 change_conversation_id, NULL,
		                 change_sent_at, NULL, NULL);
		         ELSE
		             PERFORM append_embedding_change(
		                 'message_body', change_message_id, change_message_type, change_message_type,
		                 change_conversation_id, change_conversation_id,
		                 change_sent_at, change_sent_at, NULL);
		         END IF;
		     END IF;
		     IF TG_OP = 'DELETE' THEN
		         RETURN OLD;
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_bodies ON message_bodies`,
		`CREATE TRIGGER trg_embedding_changes_bodies
		     AFTER INSERT OR UPDATE OR DELETE ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION journal_contextual_body_change()`,
		`CREATE OR REPLACE FUNCTION journal_beeper_conversation_title() RETURNS trigger AS $$
		 BEGIN
		     IF OLD.title IS DISTINCT FROM NEW.title
		        AND EXISTS (
		            SELECT 1 FROM messages m
		            JOIN message_bodies mb ON mb.message_id = m.id
		             WHERE m.conversation_id = NEW.id
		               AND m.message_type = 'beeper'
		               AND m.deleted_at IS NULL
		               AND m.deleted_from_source_at IS NULL
		        ) THEN
		         PERFORM append_embedding_change(
		             'conversation_title', NULL, NULL, NULL,
		             OLD.id, NEW.id, NULL, NULL, NULL);
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_conversation_title ON conversations`,
		`CREATE TRIGGER trg_embedding_changes_conversation_title
		     AFTER UPDATE OF title ON conversations FOR EACH ROW
		     EXECUTE FUNCTION journal_beeper_conversation_title()`,
		`CREATE OR REPLACE FUNCTION journal_beeper_membership_change() RETURNS trigger AS $$
		 DECLARE
		     old_conversation BIGINT;
		     new_conversation BIGINT;
		     change_participant BIGINT;
		     affects_context BOOLEAN;
		 BEGIN
		     IF TG_OP = 'INSERT' THEN
		         old_conversation := NEW.conversation_id;
		         new_conversation := NEW.conversation_id;
		         change_participant := NEW.participant_id;
		     ELSIF TG_OP = 'DELETE' THEN
		         old_conversation := OLD.conversation_id;
		         new_conversation := OLD.conversation_id;
		         change_participant := OLD.participant_id;
		     ELSE
		         IF OLD.conversation_id IS NOT DISTINCT FROM NEW.conversation_id
		            AND OLD.participant_id IS NOT DISTINCT FROM NEW.participant_id
		            AND OLD.role IS NOT DISTINCT FROM NEW.role
		            AND OLD.joined_at IS NOT DISTINCT FROM NEW.joined_at
		            AND OLD.left_at IS NOT DISTINCT FROM NEW.left_at THEN
		             RETURN NEW;
		         END IF;
		         old_conversation := OLD.conversation_id;
		         new_conversation := NEW.conversation_id;
		         change_participant := NEW.participant_id;
		     END IF;
		     SELECT EXISTS (
		         SELECT 1 FROM messages m
		         JOIN message_bodies mb ON mb.message_id = m.id
		          WHERE m.conversation_id IN (old_conversation, new_conversation)
		            AND m.message_type = 'beeper'
		            AND m.deleted_at IS NULL
		     ) INTO affects_context;
		     IF affects_context THEN
		         PERFORM append_embedding_change(
		             'conversation_participant', NULL, NULL, NULL,
		             old_conversation, new_conversation,
		             NULL, NULL, change_participant);
		     END IF;
		     IF TG_OP = 'DELETE' THEN
		         RETURN OLD;
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_membership ON conversation_participants`,
		`CREATE TRIGGER trg_embedding_changes_membership
		     AFTER INSERT OR UPDATE OR DELETE ON conversation_participants FOR EACH ROW
		     EXECUTE FUNCTION journal_beeper_membership_change()`,
		`CREATE OR REPLACE FUNCTION journal_beeper_participant_display_name() RETURNS trigger AS $$
		 BEGIN
		     IF COALESCE(NULLIF(TRIM(OLD.display_name), ''),
		                 NULLIF(OLD.email_address, ''), NULLIF(OLD.phone_number, ''), '')
		        IS DISTINCT FROM COALESCE(NULLIF(TRIM(NEW.display_name), ''),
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
		        ) THEN
		         PERFORM append_embedding_change(
		             'participant_display_name', NULL, NULL, NULL,
		             NULL, NULL, NULL, NULL, NEW.id);
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_participant_display_name ON participants`,
		`CREATE TRIGGER trg_embedding_changes_participant_display_name
		     AFTER UPDATE OF display_name, email_address, phone_number ON participants FOR EACH ROW
		     EXECUTE FUNCTION journal_beeper_participant_display_name()`,
		`CREATE OR REPLACE FUNCTION capture_attachment_change() RETURNS trigger AS $$
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM attachment_change_consumers) THEN
		         IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		     END IF;
		     IF TG_OP = 'INSERT' THEN
		         INSERT INTO attachment_change_log
		             (event_kind, new_message_id, new_attachment_id,
		              new_content_hash, new_source_part_key, new_role)
		         VALUES ('attachment_insert', NEW.message_id, NEW.id,
		                 NEW.content_hash, NEW.source_part_key, NEW.attachment_role);
		         RETURN NEW;
		     ELSIF TG_OP = 'UPDATE' THEN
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
		         RETURN NEW;
		     ELSE
		         INSERT INTO attachment_change_log
		             (event_kind, old_message_id, old_attachment_id,
		              old_content_hash, old_source_part_key, old_role)
		         VALUES ('attachment_delete', OLD.message_id, OLD.id,
		                 OLD.content_hash, OLD.source_part_key, OLD.attachment_role);
		         RETURN OLD;
		     END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_attachment_change_insert ON attachments`,
		`CREATE TRIGGER trg_attachment_change_insert
		     AFTER INSERT ON attachments FOR EACH ROW
		     EXECUTE FUNCTION capture_attachment_change()`,
		`DROP TRIGGER IF EXISTS trg_attachment_change_update ON attachments`,
		`CREATE TRIGGER trg_attachment_change_update
		     AFTER UPDATE OF message_id, filename, mime_type, size, content_hash,
		         storage_path, media_type, width, height, duration_ms,
		         source_attachment_id, attachment_metadata, attachment_role,
		         role_source, source_part_key, content_id, encryption_version, attachment_state
		     ON attachments FOR EACH ROW
		     WHEN (OLD.message_id IS DISTINCT FROM NEW.message_id
		        OR OLD.filename IS DISTINCT FROM NEW.filename
		        OR OLD.mime_type IS DISTINCT FROM NEW.mime_type
		        OR OLD.size IS DISTINCT FROM NEW.size
		        OR OLD.content_hash IS DISTINCT FROM NEW.content_hash
		        OR OLD.storage_path IS DISTINCT FROM NEW.storage_path
		        OR OLD.media_type IS DISTINCT FROM NEW.media_type
		        OR OLD.width IS DISTINCT FROM NEW.width
		        OR OLD.height IS DISTINCT FROM NEW.height
		        OR OLD.duration_ms IS DISTINCT FROM NEW.duration_ms
		        OR OLD.source_attachment_id IS DISTINCT FROM NEW.source_attachment_id
		        OR OLD.attachment_metadata IS DISTINCT FROM NEW.attachment_metadata
		        OR OLD.attachment_role IS DISTINCT FROM NEW.attachment_role
		        OR OLD.role_source IS DISTINCT FROM NEW.role_source
		        OR OLD.source_part_key IS DISTINCT FROM NEW.source_part_key
		        OR OLD.content_id IS DISTINCT FROM NEW.content_id
		        OR OLD.encryption_version IS DISTINCT FROM NEW.encryption_version
		        OR OLD.attachment_state IS DISTINCT FROM NEW.attachment_state)
		     EXECUTE FUNCTION capture_attachment_change()`,
		`DROP TRIGGER IF EXISTS trg_attachment_change_delete ON attachments`,
		`CREATE TRIGGER trg_attachment_change_delete
		     AFTER DELETE ON attachments FOR EACH ROW
		     EXECUTE FUNCTION capture_attachment_change()`,
		`CREATE OR REPLACE FUNCTION capture_attachment_message_live_change() RETURNS trigger AS $$
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM attachment_change_consumers) THEN
		         RETURN NEW;
		     END IF;
		     INSERT INTO attachment_change_log
		         (event_kind, old_message_id, new_message_id,
		          old_attachment_id, new_attachment_id,
		          old_content_hash, new_content_hash,
		          old_source_part_key, new_source_part_key,
		          old_role, new_role)
		     SELECT
		         CASE WHEN (OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		                    IS DISTINCT FROM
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
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_attachment_message_live_change ON messages`,
		`CREATE TRIGGER trg_attachment_message_live_change
		     AFTER UPDATE OF source_id, conversation_id, deleted_at, deleted_from_source_at ON messages FOR EACH ROW
		     WHEN (
		         ((OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		          IS DISTINCT FROM
		          (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL))
		         OR ((OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		             AND (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL)
		             AND (OLD.source_id IS DISTINCT FROM NEW.source_id
		               OR OLD.conversation_id IS DISTINCT FROM NEW.conversation_id))
		     )
		     EXECUTE FUNCTION capture_attachment_message_live_change()`,
		`CREATE OR REPLACE FUNCTION invalidate_visual_publication_attachment() RETURNS trigger AS $$
		 BEGIN
		     IF TG_OP <> 'INSERT' THEN
		         INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		         SELECT vp.generation_id, vp.pending_vector_token FROM visual_publications vp
		         WHERE vp.pending_vector_token IS NOT NULL
		           AND vp.message_id = OLD.message_id
		           AND (vp.blob_hash = LOWER(COALESCE(OLD.content_hash, ''))
		                OR ((OLD.content_hash IS NULL OR OLD.content_hash = '')
		                    AND LOWER(OLD.storage_path) =
		                        SUBSTRING(vp.blob_hash FROM 1 FOR 2) || '/' || vp.blob_hash))
		         ON CONFLICT (generation_id, vector_token) DO NOTHING;
		         UPDATE visual_publications vp
		         SET state = CASE WHEN EXISTS (
		                 SELECT 1 FROM attachments a
		                 JOIN messages m ON m.id = a.message_id
		                 WHERE a.message_id = vp.message_id
		                   AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		                   AND ` + VisualRoleWhere("a") + `
		                   AND (LOWER(COALESCE(a.content_hash, '')) = vp.blob_hash
		                        OR ((a.content_hash IS NULL OR a.content_hash = '')
		                            AND LOWER(a.storage_path) =
		                                SUBSTRING(vp.blob_hash FROM 1 FOR 2) || '/' || vp.blob_hash))
		             ) THEN 'stale' ELSE 'tombstoned' END,
		             pending_vector_token = NULL,
		             updated_at = CURRENT_TIMESTAMP
		         WHERE vp.message_id = OLD.message_id
		           AND (vp.blob_hash = LOWER(COALESCE(OLD.content_hash, ''))
		                OR ((OLD.content_hash IS NULL OR OLD.content_hash = '')
		                    AND LOWER(OLD.storage_path) =
		                        SUBSTRING(vp.blob_hash FROM 1 FOR 2) || '/' || vp.blob_hash));
		     END IF;
		     IF TG_OP <> 'DELETE'
		        AND ` + VisualRoleWhere("NEW") + `
		        AND EXISTS (SELECT 1 FROM messages m WHERE m.id = NEW.message_id
		                    AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL) THEN
		         INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		         SELECT vp.generation_id, vp.pending_vector_token FROM visual_publications vp
		         WHERE vp.pending_vector_token IS NOT NULL
		           AND vp.message_id = NEW.message_id
		           AND (vp.blob_hash = LOWER(COALESCE(NEW.content_hash, ''))
		                OR ((NEW.content_hash IS NULL OR NEW.content_hash = '')
		                    AND LOWER(NEW.storage_path) =
		                        SUBSTRING(vp.blob_hash FROM 1 FOR 2) || '/' || vp.blob_hash))
		         ON CONFLICT (generation_id, vector_token) DO NOTHING;
		         UPDATE visual_publications vp
		         SET state = 'stale', pending_vector_token = NULL, updated_at = CURRENT_TIMESTAMP
		         WHERE vp.message_id = NEW.message_id
		           AND (vp.blob_hash = LOWER(COALESCE(NEW.content_hash, ''))
		                OR ((NEW.content_hash IS NULL OR NEW.content_hash = '')
		                    AND LOWER(NEW.storage_path) =
		                        SUBSTRING(vp.blob_hash FROM 1 FOR 2) || '/' || vp.blob_hash));
		     END IF;
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_attachment_insert ON attachments`,
		`CREATE TRIGGER trg_visual_publication_attachment_insert
		     AFTER INSERT ON attachments FOR EACH ROW
		     EXECUTE FUNCTION invalidate_visual_publication_attachment()`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_attachment_update ON attachments`,
		`CREATE TRIGGER trg_visual_publication_attachment_update
		     AFTER UPDATE OF message_id, filename, mime_type, size, content_hash,
		         storage_path, media_type, width, height, duration_ms,
		         source_attachment_id, attachment_metadata, attachment_role,
		         role_source, source_part_key, content_id, encryption_version
		     ON attachments FOR EACH ROW
		     WHEN (OLD.message_id IS DISTINCT FROM NEW.message_id
		        OR OLD.filename IS DISTINCT FROM NEW.filename
		        OR OLD.mime_type IS DISTINCT FROM NEW.mime_type
		        OR OLD.size IS DISTINCT FROM NEW.size
		        OR OLD.content_hash IS DISTINCT FROM NEW.content_hash
		        OR OLD.storage_path IS DISTINCT FROM NEW.storage_path
		        OR OLD.media_type IS DISTINCT FROM NEW.media_type
		        OR OLD.width IS DISTINCT FROM NEW.width
		        OR OLD.height IS DISTINCT FROM NEW.height
		        OR OLD.duration_ms IS DISTINCT FROM NEW.duration_ms
		        OR OLD.source_attachment_id IS DISTINCT FROM NEW.source_attachment_id
		        OR OLD.attachment_metadata IS DISTINCT FROM NEW.attachment_metadata
		        OR OLD.attachment_role IS DISTINCT FROM NEW.attachment_role
		        OR OLD.role_source IS DISTINCT FROM NEW.role_source
		        OR OLD.source_part_key IS DISTINCT FROM NEW.source_part_key
		        OR OLD.content_id IS DISTINCT FROM NEW.content_id
		        OR OLD.encryption_version IS DISTINCT FROM NEW.encryption_version)
		     EXECUTE FUNCTION invalidate_visual_publication_attachment()`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_attachment_delete ON attachments`,
		`CREATE TRIGGER trg_visual_publication_attachment_delete
		     AFTER DELETE ON attachments FOR EACH ROW
		     EXECUTE FUNCTION invalidate_visual_publication_attachment()`,
		`CREATE OR REPLACE FUNCTION ledger_visual_publication_tokens() RETURNS trigger AS $$
		 BEGIN
		     IF OLD.current_vector_token IS NOT NULL THEN
		         INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		         VALUES (OLD.generation_id, OLD.current_vector_token)
		         ON CONFLICT (generation_id, vector_token) DO NOTHING;
		     END IF;
		     IF OLD.pending_vector_token IS NOT NULL THEN
		         INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		         VALUES (OLD.generation_id, OLD.pending_vector_token)
		         ON CONFLICT (generation_id, vector_token) DO NOTHING;
		     END IF;
		     RETURN OLD;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_delete_ledger ON visual_publications`,
		`CREATE TRIGGER trg_visual_publication_delete_ledger
		     BEFORE DELETE ON visual_publications FOR EACH ROW
		     EXECUTE FUNCTION ledger_visual_publication_tokens()`,
		`CREATE OR REPLACE FUNCTION invalidate_visual_publication_message_live() RETURNS trigger AS $$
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
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_live_change ON messages`,
		`CREATE TRIGGER trg_visual_publication_message_live_change
		     AFTER UPDATE OF deleted_at, deleted_from_source_at ON messages FOR EACH ROW
		     WHEN ((OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL)
		           IS DISTINCT FROM
		           (NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL))
		     EXECUTE FUNCTION invalidate_visual_publication_message_live()`,
		`CREATE OR REPLACE FUNCTION invalidate_visual_publication_message_content() RETURNS trigger AS $$
		 BEGIN
		     INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		     SELECT generation_id, pending_vector_token FROM visual_publications
		     WHERE pending_vector_token IS NOT NULL AND message_id = NEW.id
		     ON CONFLICT (generation_id, vector_token) DO NOTHING;
		     UPDATE visual_publications
		     SET state = CASE WHEN state = 'current' THEN 'stale' ELSE state END,
		         prepared_revision = NULL, outcome_kind = NULL, outcome_reason = NULL,
		         pending_vector_token = NULL,
		         updated_at = CURRENT_TIMESTAMP
		     WHERE message_id = NEW.id AND state <> 'tombstoned'
		       AND (state = 'current' OR prepared_revision IS NOT NULL
		            OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL);
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_content_change ON messages`,
		`CREATE TRIGGER trg_visual_publication_message_content_change
		     AFTER UPDATE OF subject, message_type ON messages FOR EACH ROW
		     WHEN (OLD.subject IS DISTINCT FROM NEW.subject
		           OR OLD.message_type IS DISTINCT FROM NEW.message_type)
		     EXECUTE FUNCTION invalidate_visual_publication_message_content()`,
		`CREATE OR REPLACE FUNCTION seed_visual_publication_scope_entry() RETURNS trigger AS $$
		 BEGIN
		     INSERT INTO visual_publications
		         (generation_id, message_id, blob_hash, media_input_key,
		          source_fence, attachment_role, role_source, state)
		     SELECT DISTINCT vg.id, a.message_id,
		            CASE WHEN LOWER(COALESCE(a.content_hash, '')) ~ '^[0-9a-f]{64}$'
		                 THEN LOWER(a.content_hash)
		                 ELSE SUBSTRING(a.storage_path FROM 4) END,
		            'original', 0, 'unknown', 'unknown', 'stale'
		     FROM attachments a JOIN visual_generations vg
		          ON vg.state IN ('building', 'active')
		     WHERE a.message_id = NEW.id
		       AND ` + VisualRoleWhere("a") + `
		       AND (LOWER(COALESCE(a.content_hash, '')) ~ '^[0-9a-f]{64}$'
		            OR (COALESCE(a.content_hash, '') = ''
		                AND COALESCE(a.storage_path, '') ~ '^[0-9a-f]{2}/[0-9a-f]{64}$'
		                AND SUBSTRING(a.storage_path FROM 1 FOR 2) = SUBSTRING(a.storage_path FROM 4 FOR 2)))
		     ON CONFLICT (generation_id, message_id, blob_hash, media_input_key) DO UPDATE SET
		         state = 'stale',
		         outcome_kind = NULL, outcome_reason = NULL,
		         prepared_revision = NULL,
		         updated_at = CURRENT_TIMESTAMP
		     WHERE visual_publications.state = 'tombstoned';
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_type_scope ON messages`,
		`CREATE TRIGGER trg_visual_publication_message_type_scope
		     AFTER UPDATE OF message_type ON messages FOR EACH ROW
		     WHEN (OLD.message_type IS DISTINCT FROM NEW.message_type)
		     EXECUTE FUNCTION seed_visual_publication_scope_entry()`,
		`CREATE OR REPLACE FUNCTION invalidate_visual_publication_message_body() RETURNS trigger AS $$
		 DECLARE target_message_id BIGINT;
		 BEGIN
		     IF TG_OP = 'DELETE' THEN
		         target_message_id := OLD.message_id;
		     ELSE
		         target_message_id := NEW.message_id;
		     END IF;
		     INSERT INTO visual_obsolete_tokens (generation_id, vector_token)
		     SELECT generation_id, pending_vector_token FROM visual_publications
		     WHERE pending_vector_token IS NOT NULL AND message_id = target_message_id
		     ON CONFLICT (generation_id, vector_token) DO NOTHING;
		     UPDATE visual_publications
		     SET state = CASE WHEN state = 'current' THEN 'stale' ELSE state END,
		         prepared_revision = NULL, outcome_kind = NULL, outcome_reason = NULL,
		         pending_vector_token = NULL,
		         updated_at = CURRENT_TIMESTAMP
		     WHERE message_id = target_message_id AND state <> 'tombstoned'
		       AND (state = 'current' OR prepared_revision IS NOT NULL
		            OR pending_vector_token IS NOT NULL OR outcome_kind IS NOT NULL);
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_body_insert ON message_bodies`,
		`CREATE TRIGGER trg_visual_publication_message_body_insert
		     AFTER INSERT ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION invalidate_visual_publication_message_body()`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_body_delete ON message_bodies`,
		`CREATE TRIGGER trg_visual_publication_message_body_delete
		     AFTER DELETE ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION invalidate_visual_publication_message_body()`,
		`DROP TRIGGER IF EXISTS trg_visual_publication_message_body_update ON message_bodies`,
		`CREATE TRIGGER trg_visual_publication_message_body_update
		     AFTER UPDATE OF body_text, body_html ON message_bodies FOR EACH ROW
		     WHEN (OLD.body_text IS DISTINCT FROM NEW.body_text
		           OR OLD.body_html IS DISTINCT FROM NEW.body_html)
		     EXECUTE FUNCTION invalidate_visual_publication_message_body()`,
	}
	stmts = append(stmts, personSweepPostgreSQLTriggerStatements()...)
	for _, stmt := range stmts {
		if _, err := q.Exec(stmt); err != nil {
			return fmt.Errorf("ensure message watermark triggers: %w", err)
		}
	}
	return nil
}

func personSweepPostgreSQLTriggerStatements() []string {
	recipientRole := PersonSweepRecipientRolePredicate("mr.recipient_type")
	messageRoster := personSweepRosterPredicateValuesSQL(
		"_message_id", "_is_from_me", "_sender_id",
		"c.conversation_type", "pp.person_id",
	)
	rosterScope := PersonSweepRosterPredicateSQL("pp.person_id")
	bindingRoster := PersonSweepRosterPredicateSQL("_person_id")
	oldRecipientRole := PersonSweepRecipientRolePredicate("OLD.recipient_type")
	newRecipientRole := PersonSweepRecipientRolePredicate("NEW.recipient_type")
	recipientRoleChangeKind := personSweepRecipientRoleChangeKindSQL(
		"OLD.recipient_type", "NEW.recipient_type")
	recipientRoleChangeEffect := personSweepRecipientRoleChangeEffectSQL(
		"OLD.recipient_type", "NEW.recipient_type")
	return []string{
		`CREATE OR REPLACE FUNCTION msgvault_append_person_sweep_change(
		     _person_id BIGINT, _source_lane TEXT, _change_kind TEXT,
		     _evidence_effect TEXT, _source_id BIGINT, _message_id BIGINT)
		 RETURNS VOID AS $$
		 DECLARE next_sequence BIGINT;
		 BEGIN
		     UPDATE person_sweep_change_clock
		        SET sequence = sequence + 1
		      WHERE singleton = TRUE AND enabled = TRUE
		      RETURNING sequence INTO next_sequence;
		     IF next_sequence IS NOT NULL THEN
		         INSERT INTO person_sweep_changes
		             (sequence, person_id, source_lane, change_kind,
		              evidence_effect, source_id, message_id, recorded_at)
		         VALUES (next_sequence, _person_id, _source_lane, _change_kind,
		                 _evidence_effect, _source_id, _message_id, CURRENT_TIMESTAMP);
		     END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP FUNCTION IF EXISTS msgvault_person_sweep_message_scope(BIGINT, BIGINT, BIGINT, TEXT, BIGINT)`,
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION msgvault_person_sweep_message_scope(
		     _message_id BIGINT, _conversation_id BIGINT, _sender_id BIGINT,
		     _is_from_me BOOLEAN, _message_type TEXT, _source_id BIGINT)
		 RETURNS TABLE(person_id BIGINT, source_lane TEXT, source_id BIGINT, message_id BIGINT)
		 AS $$
		     SELECT pp.person_id,
		            CASE WHEN _message_type = 'meeting_transcript'
		                 THEN 'meeting_text' ELSE 'conversation_text' END,
		            _source_id, _message_id
		       FROM person_participants pp
		       JOIN person_tracking pt ON pt.person_id = pp.person_id
		      WHERE pp.participant_id = _sender_id
		     UNION
		     SELECT pp.person_id,
		            CASE WHEN _message_type = 'meeting_transcript'
		                 THEN 'meeting_text' ELSE 'conversation_text' END,
		            _source_id, _message_id
		       FROM message_recipients mr
		       JOIN person_participants pp ON pp.participant_id = mr.participant_id
		       JOIN person_tracking pt ON pt.person_id = pp.person_id
		      WHERE mr.message_id = _message_id AND %s
		     UNION
		     SELECT pp.person_id,
		            CASE WHEN _message_type = 'meeting_transcript'
		                 THEN 'meeting_text' ELSE 'conversation_text' END,
		            _source_id, _message_id
		       FROM conversations c
		       JOIN conversation_participants cp ON cp.conversation_id = c.id
		       JOIN person_participants pp ON pp.participant_id = cp.participant_id
		       JOIN person_tracking pt ON pt.person_id = pp.person_id
		      WHERE c.id = _conversation_id AND %s
		 $$ LANGUAGE sql STABLE`, recipientRole, messageRoster),
		`CREATE OR REPLACE FUNCTION msgvault_person_sweep_participant_message_scope(
		     _message_id BIGINT, _participant_id BIGINT)
		 RETURNS TABLE(person_id BIGINT, source_lane TEXT, source_id BIGINT, message_id BIGINT)
		 AS $$
		     SELECT pp.person_id,
		            CASE WHEN m.message_type = 'meeting_transcript'
		                 THEN 'meeting_text' ELSE 'conversation_text' END,
		            m.source_id, m.id
		       FROM messages m
		       JOIN person_participants pp ON pp.participant_id = _participant_id
		       JOIN person_tracking pt ON pt.person_id = pp.person_id
		      WHERE m.id = _message_id AND m.deleted_at IS NULL
		        AND m.deleted_from_source_at IS NULL
		 $$ LANGUAGE sql STABLE`,
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION msgvault_person_sweep_roster_scope(
		     _conversation_id BIGINT, _participant_id BIGINT)
		 RETURNS TABLE(person_id BIGINT, source_lane TEXT, source_id BIGINT, message_id BIGINT)
		 AS $$
		     SELECT pp.person_id,
		            CASE WHEN m.message_type = 'meeting_transcript'
		                 THEN 'meeting_text' ELSE 'conversation_text' END,
		            m.source_id, m.id
		       FROM conversations c
		       JOIN messages m ON m.conversation_id = c.id
		       JOIN person_participants pp ON pp.participant_id = _participant_id
		       JOIN person_tracking pt ON pt.person_id = pp.person_id
		      WHERE c.id = _conversation_id AND %s
		        AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		 $$ LANGUAGE sql STABLE`, rosterScope),
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION msgvault_person_sweep_binding_scope(
		     _person_id BIGINT, _participant_id BIGINT)
		 RETURNS TABLE(person_id BIGINT, source_lane TEXT, source_id BIGINT, message_id BIGINT)
		 AS $$
		     SELECT _person_id,
		            CASE WHEN m.message_type = 'meeting_transcript'
		                 THEN 'meeting_text' ELSE 'conversation_text' END,
		            m.source_id, m.id
		       FROM messages m
		       JOIN person_tracking pt ON pt.person_id = _person_id
		      WHERE m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		        AND (m.sender_id = _participant_id
		             OR EXISTS (SELECT 1 FROM message_recipients mr
		                         WHERE mr.message_id = m.id
		                           AND mr.participant_id = _participant_id
		                           AND %s)
		             OR EXISTS (SELECT 1 FROM conversations c
		                         JOIN conversation_participants cp
		                           ON cp.conversation_id = c.id
		                         WHERE c.id = m.conversation_id
		                           AND %s
		                           AND cp.participant_id = _participant_id))
		 $$ LANGUAGE sql STABLE`, recipientRole, bindingRoster),
		`CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_messages() RETURNS trigger AS $$
		 DECLARE affected RECORD;
		 DECLARE kind TEXT;
		 DECLARE effect TEXT;
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM person_tracking) THEN
		         IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		     END IF;
		     IF TG_OP = 'INSERT' THEN
		         IF NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL THEN
		             FOR affected IN SELECT * FROM msgvault_person_sweep_message_scope(
		                 NEW.id, NEW.conversation_id, NEW.sender_id, NEW.is_from_me,
		                 NEW.message_type, NEW.source_id)
		             LOOP
		                 PERFORM msgvault_append_person_sweep_change(
		                     affected.person_id, affected.source_lane, 'upsert', '',
		                     affected.source_id, affected.message_id);
		             END LOOP;
		         END IF;
		     ELSIF TG_OP = 'DELETE' THEN
		         IF OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL THEN
		             FOR affected IN SELECT * FROM msgvault_person_sweep_message_scope(
		                 OLD.id, OLD.conversation_id, OLD.sender_id, OLD.is_from_me,
		                 OLD.message_type, OLD.source_id)
		             LOOP
			         PERFORM msgvault_append_person_sweep_change(
			             affected.person_id, affected.source_lane, 'delete', 'source-deleted',
			             affected.source_id, affected.message_id);
		             END LOOP;
		         END IF;
		     ELSE
		         kind := CASE
		             WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                  AND (NEW.deleted_at IS NOT NULL OR NEW.deleted_from_source_at IS NOT NULL)
		                 THEN 'delete'
		             WHEN OLD.sender_id IS DISTINCT FROM NEW.sender_id
		               OR OLD.conversation_id IS DISTINCT FROM NEW.conversation_id THEN 'scope'
		             ELSE 'upsert' END;
		         effect := CASE
		             WHEN OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		                  AND (NEW.deleted_at IS NOT NULL OR NEW.deleted_from_source_at IS NOT NULL)
		                 THEN 'source-deleted'
		             WHEN (OLD.deleted_at IS NOT NULL OR OLD.deleted_from_source_at IS NOT NULL)
		                  AND NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		                 THEN 'source-reimported'
		             WHEN OLD.sender_id IS DISTINCT FROM NEW.sender_id
		               OR OLD.conversation_id IS DISTINCT FROM NEW.conversation_id THEN 'identity-reassigned'
		             ELSE 'source-edited' END;
		         FOR affected IN
		             SELECT * FROM msgvault_person_sweep_message_scope(
		                 OLD.id, OLD.conversation_id, OLD.sender_id, OLD.is_from_me,
		                 OLD.message_type, OLD.source_id)
		              WHERE OLD.deleted_at IS NULL AND OLD.deleted_from_source_at IS NULL
		             UNION
		             SELECT * FROM msgvault_person_sweep_message_scope(
		                 NEW.id, NEW.conversation_id, NEW.sender_id, NEW.is_from_me,
		                 NEW.message_type, NEW.source_id)
		              WHERE NEW.deleted_at IS NULL AND NEW.deleted_from_source_at IS NULL
		         LOOP
			     PERFORM msgvault_append_person_sweep_change(
			         affected.person_id, affected.source_lane, kind, effect,
			         affected.source_id, affected.message_id);
		         END LOOP;
		     END IF;
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_bodies() RETURNS trigger AS $$
		 DECLARE affected RECORD;
		 DECLARE target_message_id BIGINT;
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM person_tracking) THEN
		         IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		     END IF;
		     target_message_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.message_id ELSE NEW.message_id END;
		     IF TG_OP <> 'UPDATE' OR OLD.body_text IS DISTINCT FROM NEW.body_text
		                           OR OLD.body_html IS DISTINCT FROM NEW.body_html THEN
		         FOR affected IN
		             SELECT scope.* FROM messages m
		             CROSS JOIN LATERAL msgvault_person_sweep_message_scope(
		                 m.id, m.conversation_id, m.sender_id, m.is_from_me,
		                 m.message_type, m.source_id) scope
		             WHERE m.id = target_message_id AND m.deleted_at IS NULL
		               AND m.deleted_from_source_at IS NULL
		         LOOP
		             PERFORM msgvault_append_person_sweep_change(
		                 affected.person_id, affected.source_lane, 'upsert',
		                 CASE WHEN TG_OP = 'INSERT' THEN '' ELSE 'source-edited' END,
		                 affected.source_id, affected.message_id);
		         END LOOP;
		     END IF;
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_recipients() RETURNS trigger AS $$
		 DECLARE affected RECORD;
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM person_tracking) THEN
		         IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		     END IF;
		     IF TG_OP = 'INSERT' AND %s THEN
		         FOR affected IN SELECT * FROM msgvault_person_sweep_participant_message_scope(
		             NEW.message_id, NEW.participant_id) LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'scope-relinked', affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF TG_OP = 'DELETE' AND %s THEN
		         FOR affected IN SELECT * FROM msgvault_person_sweep_participant_message_scope(
		             OLD.message_id, OLD.participant_id) LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'scope-unlinked', affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF TG_OP = 'UPDATE' AND (
		        OLD.message_id IS DISTINCT FROM NEW.message_id
		        OR OLD.participant_id IS DISTINCT FROM NEW.participant_id) THEN
		         FOR affected IN
		             SELECT * FROM msgvault_person_sweep_participant_message_scope(OLD.message_id, OLD.participant_id)
		              WHERE %s
		             UNION
		             SELECT * FROM msgvault_person_sweep_participant_message_scope(NEW.message_id, NEW.participant_id)
		              WHERE %s
		         LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'identity-reassigned',
			         affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF TG_OP = 'UPDATE' AND OLD.recipient_type IS DISTINCT FROM NEW.recipient_type THEN
		         FOR affected IN
		             SELECT * FROM msgvault_person_sweep_participant_message_scope(OLD.message_id, OLD.participant_id)
		              WHERE %s
		             UNION
		             SELECT * FROM msgvault_person_sweep_participant_message_scope(NEW.message_id, NEW.participant_id)
		              WHERE %s
		         LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, %s, %s, affected.source_id, affected.message_id);
		         END LOOP;
		     END IF;
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`, newRecipientRole, oldRecipientRole,
			oldRecipientRole, newRecipientRole, oldRecipientRole, newRecipientRole,
			recipientRoleChangeKind, recipientRoleChangeEffect),
		`CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_roster() RETURNS trigger AS $$
		 DECLARE affected RECORD;
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM person_tracking) THEN
		         IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		     END IF;
		     IF TG_OP = 'INSERT' THEN
		         FOR affected IN SELECT * FROM msgvault_person_sweep_roster_scope(
		             NEW.conversation_id, NEW.participant_id) LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'scope-relinked', affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF TG_OP = 'DELETE' THEN
		         FOR affected IN SELECT * FROM msgvault_person_sweep_roster_scope(
		             OLD.conversation_id, OLD.participant_id) LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'scope-unlinked', affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF OLD.conversation_id IS DISTINCT FROM NEW.conversation_id
		        OR OLD.participant_id IS DISTINCT FROM NEW.participant_id
		        OR OLD.role IS DISTINCT FROM NEW.role OR OLD.joined_at IS DISTINCT FROM NEW.joined_at
		        OR OLD.left_at IS DISTINCT FROM NEW.left_at THEN
		         FOR affected IN
		             SELECT * FROM msgvault_person_sweep_roster_scope(OLD.conversation_id, OLD.participant_id)
		             UNION
		             SELECT * FROM msgvault_person_sweep_roster_scope(NEW.conversation_id, NEW.participant_id)
		         LOOP
		             PERFORM msgvault_append_person_sweep_change(affected.person_id,
		                 affected.source_lane,
		                 CASE WHEN OLD.conversation_id IS DISTINCT FROM NEW.conversation_id
		                            OR OLD.participant_id IS DISTINCT FROM NEW.participant_id
		                      THEN 'scope' ELSE 'upsert' END,
		                 CASE WHEN OLD.conversation_id IS DISTINCT FROM NEW.conversation_id
		                            OR OLD.participant_id IS DISTINCT FROM NEW.participant_id
		                      THEN 'identity-reassigned' ELSE 'source-edited' END,
			         affected.source_id, affected.message_id);
		         END LOOP;
		     END IF;
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_bindings() RETURNS trigger AS $$
		 DECLARE affected RECORD;
		 BEGIN
		     IF NOT EXISTS (SELECT 1 FROM person_tracking) THEN
		         IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		     END IF;
		     IF TG_OP = 'INSERT' THEN
		         FOR affected IN SELECT * FROM msgvault_person_sweep_binding_scope(
		             NEW.person_id, NEW.participant_id) LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'scope-relinked', affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF TG_OP = 'DELETE' THEN
		         FOR affected IN SELECT * FROM msgvault_person_sweep_binding_scope(
		             OLD.person_id, OLD.participant_id) LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'scope-unlinked', affected.source_id, affected.message_id);
		         END LOOP;
		     ELSIF OLD.person_id IS DISTINCT FROM NEW.person_id
		        OR OLD.participant_id IS DISTINCT FROM NEW.participant_id THEN
		         FOR affected IN
		             SELECT * FROM msgvault_person_sweep_binding_scope(OLD.person_id, OLD.participant_id)
		             UNION
		             SELECT * FROM msgvault_person_sweep_binding_scope(NEW.person_id, NEW.participant_id)
		         LOOP
			     PERFORM msgvault_append_person_sweep_change(affected.person_id,
			         affected.source_lane, 'scope', 'identity-reassigned', affected.source_id, affected.message_id);
		         END LOOP;
		     END IF;
		     IF TG_OP = 'DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF;
		 END;
		 $$ LANGUAGE plpgsql`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_messages ON messages`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_message_insert ON messages`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_message_update ON messages`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_message_delete ON messages`,
		// INSERT and UPDATE publication must fire AFTER the row operation:
		// PostgreSQL fires row-level BEFORE INSERT triggers even when an
		// INSERT ... ON CONFLICT DO UPDATE takes the update path, so a BEFORE
		// trigger double-publishes (once as INSERT, once as UPDATE) for every
		// conflict upsert. AFTER INSERT does not fire on the conflict path,
		// which matches SQLite's conflict-update semantics exactly. DELETE
		// stays BEFORE because the scope functions resolve the doomed row.
		`CREATE TRIGGER trg_person_sweep_changes_message_insert
		     AFTER INSERT ON messages FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_messages()`,
		fmt.Sprintf(`CREATE TRIGGER trg_person_sweep_changes_message_update
		     AFTER UPDATE OF %s ON messages FOR EACH ROW
		     WHEN (%s)
		     EXECUTE FUNCTION msgvault_person_sweep_changes_messages()`,
			contentChangedTriggerColumnList(), contentChangedValueGuard("IS DISTINCT FROM")),
		`CREATE TRIGGER trg_person_sweep_changes_message_delete
		     BEFORE DELETE ON messages FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_messages()`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_bodies ON message_bodies`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_bodies_delete ON message_bodies`,
		`CREATE TRIGGER trg_person_sweep_changes_bodies
		     AFTER INSERT OR UPDATE ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_bodies()`,
		`CREATE TRIGGER trg_person_sweep_changes_bodies_delete
		     BEFORE DELETE ON message_bodies FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_bodies()`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_recipients ON message_recipients`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_recipients_delete ON message_recipients`,
		`CREATE TRIGGER trg_person_sweep_changes_recipients
		     AFTER INSERT OR UPDATE ON message_recipients FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_recipients()`,
		`CREATE TRIGGER trg_person_sweep_changes_recipients_delete
		     BEFORE DELETE ON message_recipients FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_recipients()`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_roster ON conversation_participants`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_roster_delete ON conversation_participants`,
		`CREATE TRIGGER trg_person_sweep_changes_roster
		     AFTER INSERT OR UPDATE ON conversation_participants FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_roster()`,
		`CREATE TRIGGER trg_person_sweep_changes_roster_delete
		     BEFORE DELETE ON conversation_participants FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_roster()`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_bindings ON person_participants`,
		`DROP TRIGGER IF EXISTS trg_person_sweep_changes_bindings_delete ON person_participants`,
		`CREATE TRIGGER trg_person_sweep_changes_bindings
		     AFTER INSERT OR UPDATE ON person_participants FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_bindings()`,
		`CREATE TRIGGER trg_person_sweep_changes_bindings_delete
		     BEFORE DELETE ON person_participants FOR EACH ROW
		     EXECUTE FUNCTION msgvault_person_sweep_changes_bindings()`,
	}
}

// EnsureActivityProjectionTriggers installs the PostgreSQL triggers that keep
// the dated-activity projection queue current. They live in a separate
// migration from EnsureTriggers because the message watermark migration is
// already recorded on upgraded archives and must not be rerun just to add
// activity support.
func (d *PostgreSQLTriggers) EnsureActivityProjectionTriggers(q TriggerDB) error {
	stmts := []string{
		`DROP TRIGGER IF EXISTS trg_activity_queue_messages_insert ON messages`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_messages_update ON messages`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_recipients_insert ON message_recipients`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_recipients_update ON message_recipients`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_recipients_delete ON message_recipients`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_people_insert ON conversation_participants`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_people_update ON conversation_participants`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_people_delete ON conversation_participants`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_type_update ON conversations`,
		`DROP TRIGGER IF EXISTS trg_activity_direct_link_delete_dirty ON activity_event_persons`,
		`CREATE OR REPLACE FUNCTION enqueue_activity_projection_message(p_message_id BIGINT) RETURNS VOID AS $$
		 BEGIN
		     IF p_message_id IS NULL OR NOT EXISTS (
		         SELECT 1 FROM messages WHERE id = p_message_id
		     ) THEN
		         RETURN;
		     END IF;
		     INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		     VALUES (p_message_id, 1, CURRENT_TIMESTAMP)
		     ON CONFLICT (message_id) DO UPDATE SET
		         revision = activity_projection_queue.revision + 1,
		         queued_at = CURRENT_TIMESTAMP;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION enqueue_activity_projection_conversation(p_conversation_id BIGINT) RETURNS VOID AS $$
		 DECLARE
		     message_record RECORD;
		 BEGIN
		     FOR message_record IN
		         SELECT id FROM messages WHERE conversation_id = p_conversation_id
		     LOOP
		         PERFORM enqueue_activity_projection_message(message_record.id);
		     END LOOP;
		 END;
		 $$ LANGUAGE plpgsql`,
		fmt.Sprintf(`CREATE OR REPLACE FUNCTION queue_activity_messages() RETURNS trigger AS $$
		 BEGIN
		     IF %s THEN
		         PERFORM enqueue_activity_projection_message(NEW.id);
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`, activityValueGuard("IS DISTINCT FROM")),
		`CREATE OR REPLACE FUNCTION queue_activity_recipient_insert() RETURNS trigger AS $$
		 BEGIN
		     PERFORM enqueue_activity_projection_message(NEW.message_id);
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION queue_activity_recipient_update() RETURNS trigger AS $$
		 BEGIN
		     PERFORM enqueue_activity_projection_message(OLD.message_id);
		     PERFORM enqueue_activity_projection_message(NEW.message_id);
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION queue_activity_recipient_delete() RETURNS trigger AS $$
		 BEGIN
		     PERFORM enqueue_activity_projection_message(OLD.message_id);
		     RETURN OLD;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION mark_activity_projection_conversation(p_conversation_id BIGINT) RETURNS VOID AS $$
		 BEGIN
		     INSERT INTO activity_projection_conversation_queue (conversation_id)
		     VALUES (p_conversation_id)
		     ON CONFLICT (conversation_id) DO UPDATE SET after_message_id = 0;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION queue_activity_conversation_people_insert() RETURNS trigger AS $$
		 BEGIN
		     PERFORM mark_activity_projection_conversation(NEW.conversation_id);
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION queue_activity_conversation_people_update() RETURNS trigger AS $$
		 BEGIN
		     PERFORM mark_activity_projection_conversation(OLD.conversation_id);
		     PERFORM mark_activity_projection_conversation(NEW.conversation_id);
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION queue_activity_conversation_people_delete() RETURNS trigger AS $$
		 BEGIN
		     PERFORM mark_activity_projection_conversation(OLD.conversation_id);
		     RETURN OLD;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION queue_activity_conversation_type_update() RETURNS trigger AS $$
		 BEGIN
		     IF OLD.conversation_type IS DISTINCT FROM NEW.conversation_type THEN
		         PERFORM enqueue_activity_projection_conversation(NEW.id);
		     END IF;
		     RETURN NEW;
		 END;
		 $$ LANGUAGE plpgsql`,
		`CREATE OR REPLACE FUNCTION dirty_activity_direct_link_delete() RETURNS trigger AS $$
		 BEGIN
		     IF OLD.evidence = 'direct' THEN
		         UPDATE person_contact_state
		         SET dirty_at = CURRENT_TIMESTAMP
		         WHERE person_id = OLD.person_id;
		     END IF;
		     RETURN OLD;
		 END;
		 $$ LANGUAGE plpgsql`,
		fmt.Sprintf(`CREATE TRIGGER trg_activity_queue_messages_update
		     AFTER UPDATE OF %s ON messages FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_messages()`, activityTriggerColumnList()),
		`CREATE TRIGGER trg_activity_queue_recipients_insert
		     AFTER INSERT ON message_recipients FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_recipient_insert()`,
		`CREATE TRIGGER trg_activity_queue_recipients_update
		     AFTER UPDATE ON message_recipients FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_recipient_update()`,
		`CREATE TRIGGER trg_activity_queue_recipients_delete
		     AFTER DELETE ON message_recipients FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_recipient_delete()`,
		`CREATE TRIGGER trg_activity_queue_conversation_people_insert
		     AFTER INSERT ON conversation_participants FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_conversation_people_insert()`,
		`CREATE TRIGGER trg_activity_queue_conversation_people_update
		     AFTER UPDATE ON conversation_participants FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_conversation_people_update()`,
		`CREATE TRIGGER trg_activity_queue_conversation_people_delete
		     AFTER DELETE ON conversation_participants FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_conversation_people_delete()`,
		`CREATE TRIGGER trg_activity_queue_conversation_type_update
		     AFTER UPDATE OF conversation_type ON conversations FOR EACH ROW
		     EXECUTE FUNCTION queue_activity_conversation_type_update()`,
		`CREATE TRIGGER trg_activity_direct_link_delete_dirty
		     AFTER DELETE ON activity_event_persons FOR EACH ROW
		     EXECUTE FUNCTION dirty_activity_direct_link_delete()`,
	}
	for _, stmt := range stmts {
		if _, err := q.Exec(stmt); err != nil {
			return fmt.Errorf("ensure activity projection triggers: %w", err)
		}
	}
	return nil
}
