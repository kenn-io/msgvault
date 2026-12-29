package store

import (
	"context"
	"fmt"
	"strings"
)

// migrationChatMessageParticipants records that chat_message_participants
// covers the whole archive. The name carries the chat source types, so adding
// one makes existing archives reinstall the triggers and add its participants.
// Until then participantChatProvenanceWhere does not trust the table.
var migrationChatMessageParticipants = "chat_message_participants_v1:" +
	strings.ReplaceAll(chatProvenanceSources, "'", "")

// chat_message_participants holds the participants who sent or received a
// message in a chat source. It lets participantChatProvenanceWhere rule out a
// mail-only participant with one key lookup instead of walking every message
// that participant sent or received.
//
// A missing row would treat a chat participant as mail-only and show a name or
// address that conversation policy hides, so triggers add the row in the write
// that creates the link, for every writer. Nothing removes a row when its
// messages go away. A leftover row costs a walk but cannot change a result,
// because participantChatProvenanceWhere confirms it against the messages.
//
// A message cannot enter a chat source later: a source keeps its type, and
// accounts merge only with accounts of the same type.
const (
	insertChatMessageParticipants = `INSERT INTO chat_message_participants (participant_id) `
	isChatSource                  = `s.source_type IN (` + chatProvenanceSources + `)`

	newMessageSenderSQL = insertChatMessageParticipants + `
		SELECT NEW.sender_id FROM sources s
		WHERE s.id = NEW.source_id AND ` + isChatSource + ` AND NEW.sender_id IS NOT NULL
		ON CONFLICT DO NOTHING;`
	newRecipientSQL = insertChatMessageParticipants + `
		SELECT NEW.participant_id FROM messages m JOIN sources s ON s.id = m.source_id
		WHERE m.id = NEW.message_id AND ` + isChatSource + `
		ON CONFLICT DO NOTHING;`
)

// initChatMessageParticipantsContext installs the triggers in their own
// transaction, then adds the participants of messages stored before them.
// The committed triggers cover every later write, so the backfill needs no
// lock, and an interrupted run starts over without harm.
func (s *Store) initChatMessageParticipantsContext(ctx context.Context) error {
	if err := s.runMaintenance(ctx, s.installChatMessageParticipantTriggers); err != nil {
		return err
	}
	return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		// CROSS JOIN keeps SQLite starting from the chat sources without
		// ANALYZE statistics. Legacy archives can hold messages whose
		// participant is gone; those rows would fail the foreign key.
		for _, links := range []string{
			`SELECT m.sender_id FROM sources s CROSS JOIN messages m
			 WHERE ` + isChatSource + ` AND m.source_id = s.id`,
			`SELECT r.participant_id FROM sources s CROSS JOIN messages m CROSS JOIN message_recipients r
			 WHERE ` + isChatSource + ` AND m.source_id = s.id AND r.message_id = m.id`,
		} {
			if _, err := tx.ExecContext(ctx, insertChatMessageParticipants+`
				SELECT id FROM participants WHERE id IN (`+links+`)
				ON CONFLICT DO NOTHING`); err != nil {
				return fmt.Errorf("backfill chat message participants: %w", err)
			}
		}
		return nil
	})
}

func (s *Store) installChatMessageParticipantTriggers(ctx context.Context, tx *loggedTx) error {
	statements := sqliteChatMessageParticipantTriggers()
	if s.IsPostgreSQL() {
		statements = postgresChatMessageParticipantTriggers()
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("install chat message participant triggers: %w", err)
		}
	}
	return nil
}

func sqliteChatMessageParticipantTriggers() []string {
	return []string{
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_sender_insert`,
		`CREATE TRIGGER trg_chat_message_participants_sender_insert
			AFTER INSERT ON messages FOR EACH ROW WHEN NEW.sender_id IS NOT NULL
			BEGIN ` + newMessageSenderSQL + ` END`,
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_sender_update`,
		`CREATE TRIGGER trg_chat_message_participants_sender_update
			AFTER UPDATE OF sender_id ON messages FOR EACH ROW
			WHEN OLD.sender_id IS NOT NEW.sender_id
			BEGIN ` + newMessageSenderSQL + ` END`,
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_recipient_insert`,
		`CREATE TRIGGER trg_chat_message_participants_recipient_insert
			AFTER INSERT ON message_recipients FOR EACH ROW
			BEGIN ` + newRecipientSQL + ` END`,
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_recipient_update`,
		`CREATE TRIGGER trg_chat_message_participants_recipient_update
			AFTER UPDATE OF participant_id, message_id ON message_recipients FOR EACH ROW
			WHEN OLD.participant_id IS NOT NEW.participant_id OR OLD.message_id IS NOT NEW.message_id
			BEGIN ` + newRecipientSQL + ` END`,
	}
}

// postgresChatMessageParticipantTriggers handle inserts once per statement, so
// a multi-row import pays for one query instead of one per row.
func postgresChatMessageParticipantTriggers() []string {
	function := func(name, body string) string {
		return `CREATE OR REPLACE FUNCTION ` + name + `() RETURNS trigger AS $$
		 BEGIN ` + body + ` RETURN NULL; END;
		 $$ LANGUAGE plpgsql`
	}
	return []string{
		function("chat_message_participants_senders_inserted", insertChatMessageParticipants+`
			SELECT DISTINCT n.sender_id FROM new_rows n JOIN sources s ON s.id = n.source_id
			WHERE `+isChatSource+` AND n.sender_id IS NOT NULL
			ON CONFLICT DO NOTHING;`),
		function("chat_message_participants_recipients_inserted", insertChatMessageParticipants+`
			SELECT DISTINCT n.participant_id FROM new_rows n
			JOIN messages m ON m.id = n.message_id JOIN sources s ON s.id = m.source_id
			WHERE `+isChatSource+`
			ON CONFLICT DO NOTHING;`),
		function("chat_message_participants_sender_changed", newMessageSenderSQL),
		function("chat_message_participants_recipient_changed", newRecipientSQL),
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_sender_insert ON messages`,
		`CREATE TRIGGER trg_chat_message_participants_sender_insert
		     AFTER INSERT ON messages REFERENCING NEW TABLE AS new_rows
		     FOR EACH STATEMENT EXECUTE FUNCTION chat_message_participants_senders_inserted()`,
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_sender_update ON messages`,
		`CREATE TRIGGER trg_chat_message_participants_sender_update
		     AFTER UPDATE OF sender_id ON messages FOR EACH ROW
		     WHEN (OLD.sender_id IS DISTINCT FROM NEW.sender_id)
		     EXECUTE FUNCTION chat_message_participants_sender_changed()`,
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_recipient_insert ON message_recipients`,
		`CREATE TRIGGER trg_chat_message_participants_recipient_insert
		     AFTER INSERT ON message_recipients REFERENCING NEW TABLE AS new_rows
		     FOR EACH STATEMENT EXECUTE FUNCTION chat_message_participants_recipients_inserted()`,
		`DROP TRIGGER IF EXISTS trg_chat_message_participants_recipient_update ON message_recipients`,
		`CREATE TRIGGER trg_chat_message_participants_recipient_update
		     AFTER UPDATE OF participant_id, message_id ON message_recipients FOR EACH ROW
		     WHEN (OLD.participant_id IS DISTINCT FROM NEW.participant_id OR OLD.message_id IS DISTINCT FROM NEW.message_id)
		     EXECUTE FUNCTION chat_message_participants_recipient_changed()`,
	}
}
