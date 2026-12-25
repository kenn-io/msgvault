package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// rejectReaction makes the database refuse one reaction value, so a message
// carrying it fails on its last write. The returned func removes it.
func rejectReaction(t *testing.T, st *store.Store, value string) func() {
	t.Helper()
	create := []string{`CREATE TRIGGER reject_reaction BEFORE INSERT ON reactions
		WHEN NEW.reaction_value = '` + value + `'
		BEGIN SELECT RAISE(ABORT, 'synthetic reaction failure'); END`}
	drop := []string{`DROP TRIGGER reject_reaction`}
	if st.IsPostgreSQL() {
		create = []string{
			`CREATE FUNCTION reject_reaction() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.reaction_value = '` + value + `' THEN
					RAISE EXCEPTION 'synthetic reaction failure';
				END IF;
				RETURN NEW;
			END $$`,
			`CREATE TRIGGER reject_reaction BEFORE INSERT ON reactions
			FOR EACH ROW EXECUTE FUNCTION reject_reaction()`,
		}
		drop = []string{`DROP TRIGGER reject_reaction ON reactions`, `DROP FUNCTION reject_reaction()`}
	}
	exec := func(statements []string) {
		for _, statement := range statements {
			_, err := st.DB().ExecContext(t.Context(), statement)
			require.NoError(t, err)
		}
	}
	exec(create)
	return func() { exec(drop) }
}

// storedBodies lists every message's body in time order, with "missing" for a
// message that has none.
func storedBodies(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT COALESCE(mb.body_text, 'missing') FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		ORDER BY m.sent_at, m.id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var bodies []string
	for rows.Next() {
		var body string
		require.NoError(t, rows.Scan(&body))
		bodies = append(bodies, body)
	}
	require.NoError(t, rows.Err())
	return bodies
}

const batchTestMessages = `
	{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"one"},
	{"sender_name":"Test User","timestamp_ms":1600000001000,"content":"two","reactions":[{"reaction":"ok","actor":"Alice"}]},
	{"sender_name":"Departed Member","timestamp_ms":1600000002000,"content":"three",
		"photos":[{"uri":"photos/missing.jpg"}],"reactions":[{"reaction":"bad","actor":"Alice"}]},
	{"sender_name":"Alice","timestamp_ms":1600000003000,"content":"four"},
	{"sender_name":"Alice","timestamp_ms":1600000004000,"content":"five","photos":[{"uri":"photos/gone.jpg"}]}`

// A message whose last write fails must leave no row behind, must not take
// the rest of its batch with it, and must be stored by the next import.
func TestImportDYI_FailedMessageLeavesNothingAndKeepsItsBatch(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(batchTestMessages))
	restore := rejectReaction(t, st, "bad")

	failed := importFixture(t, st, root)
	assert.Equal(1, failed.Errors)
	assert.Equal(int64(1), failed.MessagesSkipped)
	assert.Equal(int64(4), failed.MessagesAdded)
	assert.Equal(1, failed.AttachmentsFound)
	assert.Equal(1, failed.ReactionsAdded)
	assert.Equal([]string{"one", "two\n\n[reacted: ok (Alice)]", "four", "five"}, storedBodies(t, st))
	counts := snapshotRowCounts(t, st)
	assert.Equal(1, counts["attachments"])
	assert.Equal(1, counts["reactions"])

	restore()
	repaired := importFixture(t, st, root)
	assert.Zero(repaired.Errors)
	assert.Equal([]string{"one", "two\n\n[reacted: ok (Alice)]", "three\n\n[reacted: bad (Alice)]", "four", "five"}, storedBodies(t, st))
	counts = snapshotRowCounts(t, st)
	assert.Equal(2, counts["attachments"])
	assert.Equal(2, counts["reactions"])

	importFixture(t, st, root)
	assert.Equal(counts, snapshotRowCounts(t, st), "a repeated import must add nothing")
}

// A limit that falls inside a batch must stop at that message, and a thread
// longer than one batch must be stored once each.
func TestImportDYI_LimitAndBatchBoundaries(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, messengerJSON(batchTestMessages))
	opts := ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir(), batchSize: 2, Limit: 3}

	limited, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(int64(3), limited.MessagesAdded)
	assert.Equal(int64(3), limited.MessagesProcessed)
	assert.Equal(3, countMessages(t, st, ""))

	opts.Limit = 0
	full, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(int64(5), full.MessagesAdded)
	assert.Equal(int64(1), full.FromMeCount)
	assert.Equal(5, countMessages(t, st, ""))
	counts := snapshotRowCounts(t, st)
	assert.Equal(2, counts["attachments"])
	assert.Equal(2, counts["reactions"])
}
