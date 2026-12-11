package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonSweepTriggerMigrationRepairsOldDefinition(t *testing.T) {
	requirements := require.New(t)
	f := newPersonSweepJournalFixture(t, true, false)
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(
		`DELETE FROM applied_migrations WHERE name = ?`), "person_sweep_change_triggers_v7")
	requirements.NoError(err)
	if f.store.IsPostgreSQL() {
		_, err = f.store.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS trg_person_sweep_changes_recipients ON message_recipients`)
		requirements.NoError(err)
		_, err = f.store.DB().ExecContext(t.Context(), `
			CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_recipients() RETURNS trigger AS $$
			BEGIN RETURN NEW; END $$ LANGUAGE plpgsql;
			CREATE TRIGGER trg_person_sweep_changes_recipients
			AFTER INSERT OR UPDATE OR DELETE ON message_recipients
			FOR EACH ROW EXECUTE FUNCTION msgvault_person_sweep_changes_recipients()`)
		requirements.NoError(err)
	} else {
		_, err = f.store.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS trg_person_sweep_recipients_insert`)
		requirements.NoError(err)
		_, err = f.store.DB().ExecContext(t.Context(), `
			CREATE TRIGGER trg_person_sweep_recipients_insert
			AFTER INSERT ON message_recipients FOR EACH ROW BEGIN SELECT 1; END`)
		requirements.NoError(err)
	}
	requirements.NoError(f.store.InitSchema())

	messageID := f.insertMessage(t, "trigger-repair", "email", f.bobID,
		time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC))
	before := latestPersonSweepSequence(t, f.store)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address)
		VALUES (?, ?, 'to', ?)`), messageID, f.aliceID, "alice@example.test")
	requirements.NoError(err)

	changes := personSweepChangesAfter(t, f.store, f.alicePersonID, before)
	requirements.Len(changes, 1)
	assert.Equal(t, messageID, changes[0].MessageID)
}

func TestPersonSweepTriggerMigrationRepairsIsSentUpdate(t *testing.T) {
	requirements := require.New(t)
	ctx := t.Context()
	f := newPersonSweepJournalFixture(t, true, false)

	// Simulate an archive that ran v6 (before is_sent was added to the message
	// update trigger) and has not yet applied v7.
	_, err := f.store.DB().ExecContext(ctx, f.store.Rebind(
		`DELETE FROM applied_migrations WHERE name = ?`), "person_sweep_change_triggers_v7")
	requirements.NoError(err)
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(
		`INSERT INTO applied_migrations (name, version) VALUES (?, 1) ON CONFLICT (name) DO NOTHING`), "person_sweep_change_triggers_v6")
	requirements.NoError(err)
	if f.store.IsPostgreSQL() {
		_, err = f.store.DB().ExecContext(ctx, `DROP TRIGGER IF EXISTS trg_person_sweep_changes_message_update ON messages`)
		requirements.NoError(err)
		_, err = f.store.DB().ExecContext(ctx, `
			CREATE OR REPLACE FUNCTION msgvault_person_sweep_changes_message_update() RETURNS trigger AS $$
			BEGIN RETURN NEW; END $$ LANGUAGE plpgsql;
			CREATE TRIGGER trg_person_sweep_changes_message_update
			AFTER UPDATE ON messages
			FOR EACH ROW EXECUTE FUNCTION msgvault_person_sweep_changes_message_update()`)
		requirements.NoError(err)
	} else {
		_, err = f.store.DB().ExecContext(ctx, `DROP TRIGGER IF EXISTS trg_person_sweep_messages_update`)
		requirements.NoError(err)
		_, err = f.store.DB().ExecContext(ctx, `
			CREATE TRIGGER trg_person_sweep_messages_update
			AFTER UPDATE OF subject ON messages FOR EACH ROW BEGIN SELECT 1; END`)
		requirements.NoError(err)
	}

	requirements.NoError(f.store.InitSchema())

	messageID := f.insertMessage(t, "trigger-repair-is-sent", "email", f.aliceID,
		time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC))
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(`UPDATE messages SET is_sent = FALSE WHERE id = ?`), messageID)
	requirements.NoError(err)

	before := latestPersonSweepSequence(t, f.store)
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(`UPDATE messages SET is_sent = TRUE WHERE id = ?`), messageID)
	requirements.NoError(err)

	changes := personSweepChangesAfter(t, f.store, f.alicePersonID, before)
	requirements.Len(changes, 1)
	assert.Equal(t, messageID, changes[0].MessageID)

	beforeFromMe := latestPersonSweepSequence(t, f.store)
	_, err = f.store.DB().ExecContext(ctx, f.store.Rebind(`UPDATE messages SET source_is_from_me = TRUE WHERE id = ?`), messageID)
	requirements.NoError(err)

	fromMeChanges := personSweepChangesAfter(t, f.store, f.alicePersonID, beforeFromMe)
	requirements.Len(fromMeChanges, 1)
	assert.Equal(t, messageID, fromMeChanges[0].MessageID)
}
