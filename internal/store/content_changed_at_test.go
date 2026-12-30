package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/dbschema"
	"go.kenn.io/msgvault/internal/testutil"
)

// TestMessagesColumnClassificationIsExhaustive makes the hand-written trigger
// column list safe to maintain. A column added to messages later that nobody
// classifies would silently never bump the watermark, and a consumer would miss
// the change forever -- invisible in production and untestable after the fact.
// Every real column must appear in exactly one list.
func TestMessagesColumnClassificationIsExhaustive(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	actual, err := store.MessagesTableColumns(st)
	require.NoError(err)
	require.NotEmpty(actual)

	classified := map[string]int{}
	for _, c := range dbschema.MessagesContentColumns {
		classified[c]++
	}
	for _, c := range dbschema.MessagesNonContentColumns {
		classified[c]++
	}

	for _, col := range actual {
		assert.Equal(1, classified[col],
			"messages.%s must appear in exactly one of MessagesContentColumns / "+
				"MessagesNonContentColumns (found %d). Classify it: does changing it "+
				"mean a consumer should re-read the message?", col, classified[col])
	}

	actualSet := map[string]bool{}
	for _, col := range actual {
		actualSet[col] = true
	}
	for col := range classified {
		if (col == "search_fts" || col == "search_fts_fields") && !st.IsPostgreSQL() {
			continue // PostgreSQL-only column
		}
		assert.True(actualSet[col], "%q is classified but is not a column of messages", col)
	}
}

// contentChangedPast is the fixed far-past watermark the helpers stamp before
// exercising a write, so "did the trigger fire?" is an exact string comparison
// instead of a sleep long enough for the clock to tick. It is written in a form
// both backends accept: SQLite stores the text verbatim in its DATETIME column,
// PostgreSQL parses it as TIMESTAMPTZ.
const contentChangedPast = "2000-01-01 00:00:00+00"

// seedMessage inserts one message with a unique source_message_id derived from
// n, and NO body row, so body-insert tests have something to insert. Returns
// the message id. It deliberately does not reuse seedMessageForLM, which
// hard-codes one source_message_id (so a second call upserts the same row) and
// already inserts a body row (so a later INSERT INTO message_bodies would
// violate the primary key).
func seedMessage(t *testing.T, st *store.Store, n int) int64 {
	t.Helper()
	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err, "GetOrCreateSource")
	convID, err := st.EnsureConversationWithType(src.ID, fmt.Sprintf("conv-%d", n), "email_thread", "Subject")
	require.NoError(t, err, "EnsureConversationWithType")
	id, err := st.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		SourceMessageID: fmt.Sprintf("msg-%d", n),
		ConversationID:  convID,
		MessageType:     "email",
		Subject:         sql.NullString{String: fmt.Sprintf("subject %d", n), Valid: true},
	})
	require.NoError(t, err, "UpsertMessage")
	return id
}

// persistMessage runs the REAL production persist path for message n:
// PersistMessage, which upserts the message row and its body row in one
// transaction exactly as every importer does. The resync tests must go through
// this rather than a hand-written UPDATE, because upsertMessageBody always
// executes its ON CONFLICT DO UPDATE even when messageBodyChanges reports no
// change -- an UpsertMessage-only test would pass while production churned on
// every sync.
func persistMessage(t *testing.T, st *store.Store, n int, subject, body string) int64 {
	t.Helper()
	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err, "GetOrCreateSource")
	convID, err := st.EnsureConversationWithType(src.ID, fmt.Sprintf("conv-%d", n), "email_thread", "Subject")
	require.NoError(t, err, "EnsureConversationWithType")
	id, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        src.ID,
			SourceMessageID: fmt.Sprintf("msg-%d", n),
			ConversationID:  convID,
			MessageType:     "email",
			Subject:         sql.NullString{String: subject, Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
	})
	require.NoError(t, err, "PersistMessage")
	return id
}

// readContentChangedAt reads the watermark via CAST(... AS TEXT) to defeat
// go-sqlite3's DATETIME -> time.Time coercion, exactly as readLM does, and
// fails loudly on NULL: a NULL watermark is the specific defect the INSERT
// trigger exists to prevent, and it would otherwise surface as an opaque scan
// error.
func readContentChangedAt(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	got := readRawContentChangedAt(t, st, id)
	require.Truef(t, got.Valid, "content_changed_at is NULL for message %d", id)
	return got.String
}

// readRawContentChangedAt is readContentChangedAt without the non-NULL
// requirement, for the one test whose subject IS whether the value is NULL.
func readRawContentChangedAt(t *testing.T, st *store.Store, id int64) sql.NullString {
	t.Helper()
	var got sql.NullString
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT CAST(content_changed_at AS TEXT) FROM messages WHERE id = ?`), id).Scan(&got),
		"read content_changed_at")
	return got
}

// stampContentChangedAt writes contentChangedPast so a subsequent trigger bump
// is a different, easily-asserted value without sleeping for the clock to tick.
// The explicit write survives: the statement names only content_changed_at, so
// the UPDATE OF column list never matches and the trigger does not fire.
func stampContentChangedAt(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages SET content_changed_at = ? WHERE id = ?`), contentChangedPast, id)
	require.NoError(t, err, "stamp content_changed_at")
	return readContentChangedAt(t, st, id)
}

// altConversationID creates a second conversation in the same source as the
// given message and returns its id, so a conversation_id write moves the
// message to a real thread instead of tripping the foreign key.
func altConversationID(t *testing.T, st *store.Store, id int64) int64 {
	t.Helper()
	var sourceID int64
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT source_id FROM messages WHERE id = ?`), id).Scan(&sourceID),
		"read source_id")
	convID, err := st.EnsureConversationWithType(
		sourceID, fmt.Sprintf("conv-alt-%d", id), "email_thread", "Other thread")
	require.NoError(t, err, "EnsureConversationWithType(alt)")
	return convID
}

// altParticipantID creates a participant and returns its id, so a sender_id
// write points at a real row rather than an arbitrary integer the foreign key
// would reject.
func altParticipantID(t *testing.T, st *store.Store, id int64) int64 {
	t.Helper()
	pid, err := st.EnsureParticipant(
		fmt.Sprintf("sender-%d@example.com", id), "Changed Sender", "example.com")
	require.NoError(t, err, "EnsureParticipant")
	return pid
}

// updateMessageColumn writes a genuinely different, type-appropriate value to
// col. Foreign keys (conversation_id, sender_id) get a freshly created valid
// parent row rather than an arbitrary integer; metadata routes through
// SetMessageMetadata so the JSONB cast PostgreSQL requires comes from the
// dialect instead of being duplicated here.
func updateMessageColumn(t *testing.T, st *store.Store, id int64, col string) error {
	t.Helper()
	corrected := time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)
	var value any
	switch col {
	case "source_message_id":
		value = fmt.Sprintf("changed-src-%d", id)
	case "source_id":
		source, err := st.GetOrCreateSource("gmail", fmt.Sprintf("alternate-%d@example.test", id))
		if err != nil {
			return err
		}
		value = source.ID
	case "list_id":
		value = fmt.Sprintf("<changed-list-%d.example.test>", id)
	case "conversation_id":
		value = altConversationID(t, st, id)
	case "sender_id":
		value = altParticipantID(t, st, id)
	case "message_type":
		value = "sms"
	case "sent_at", "received_at", "internal_date", "deleted_at", "deleted_from_source_at":
		value = corrected
	case "subject":
		value = "changed subject"
	case "snippet":
		value = "changed snippet"
	case "metadata":
		return st.SetMessageMetadata(id, sql.NullString{String: `{"changed":true}`, Valid: true})
	case "size_estimate":
		value = int64(4242)
	case "has_attachments":
		value = true
	case "attachment_count":
		value = 7
	default:
		require.Failf(t, "unhandled content column",
			"updateMessageColumn: no write defined for messages.%s -- add one so the "+
				"column's trigger coverage is actually exercised", col)
		return nil
	}
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(fmt.Sprintf(`UPDATE messages SET %s = ? WHERE id = ?`, col)), value, id)
	return err
}

// TestContentChangedAt_ContentColumnUpdateBumps walks every column classified as
// content and proves changing it moves the watermark. Table-driven off the same
// list the triggers are built from, so a column added to the list but missing
// from the trigger fails here.
func TestContentChangedAt_ContentColumnUpdateBumps(t *testing.T) {
	st := testutil.NewTestStore(t)
	for i, col := range dbschema.MessagesContentColumns {
		t.Run(col, func(t *testing.T) {
			id := seedMessage(t, st, i+1)
			base := stampContentChangedAt(t, st, id)
			require.NoErrorf(t, updateMessageColumn(t, st, id, col), "update messages.%s", col)
			assert.NotEqualf(t, base, readContentChangedAt(t, st, id),
				"changing messages.%s must bump content_changed_at: it is classified as "+
					"content, so a consumer that missed it would hold a stale copy forever", col)
		})
	}
}

// TestContentChangedAt_BookkeepingUpdateDoesNotBump is the other half. embed_gen
// is the motivating case: the embed worker stamps it continuously, and a
// consumer woken by every embedding stamp would re-read the archive on every
// index-generation rollover.
func TestContentChangedAt_BookkeepingUpdateDoesNotBump(t *testing.T) {
	st := testutil.NewTestStore(t)
	cases := []struct {
		col   string
		value any
	}{
		{"embed_gen", int64(7)},
		{"indexing_version", 2},
		{"is_read", false},
		{"read_at", time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)},
		{"archived_at", time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)},
		{"delete_batch_id", "batch-1"},
	}
	for i, tc := range cases {
		t.Run(tc.col, func(t *testing.T) {
			id := seedMessage(t, st, i+1)
			base := stampContentChangedAt(t, st, id)
			_, err := st.DB().ExecContext(
				t.Context(),
				st.Rebind(fmt.Sprintf(`UPDATE messages SET %s = ? WHERE id = ?`, tc.col)), tc.value, id)
			require.NoErrorf(t, err, "update messages.%s", tc.col)
			assert.Equalf(t, base, readContentChangedAt(t, st, id),
				"messages.%s is bookkeeping, not content: writing it must leave "+
					"content_changed_at alone", tc.col)
		})
	}
}

// TestContentChangedAt_SameValueWriteDoesNotBump: both backends fire UPDATE OF
// on the columns a statement NAMES, not the ones whose value changed. Without
// the value guard this passes vacuously and the feed reports every message a
// sync touches.
func TestContentChangedAt_SameValueWriteDoesNotBump(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := seedMessage(t, st, 1)
	base := stampContentChangedAt(t, st, id)

	// Self-assignment puts five content columns in the SET list -- all that
	// UPDATE OF inspects on either backend -- while changing no value, NULL
	// columns included.
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages
		   SET subject = subject,
		       snippet = snippet,
		       size_estimate = size_estimate,
		       has_attachments = has_attachments,
		       conversation_id = conversation_id
		 WHERE id = ?`), id)
	require.NoError(t, err, "same-value update")

	assert.Equal(t, base, readContentChangedAt(t, st, id),
		"an UPDATE naming content columns but changing no value must not bump "+
			"content_changed_at; the UPDATE OF column list alone is not enough")
}

// TestContentChangedAt_ResyncOfUnchangedMessageDoesNotBump exercises the real
// production path, not a hand-written UPDATE: PersistMessage on a message the
// archive already holds, unchanged, must leave the watermark alone. It must go
// through PersistMessage (message upsert + body upsert in one transaction),
// because upsertMessageBody always executes its ON CONFLICT DO UPDATE even when
// messageBodyChanges reports no change.
func TestContentChangedAt_ResyncOfUnchangedMessageDoesNotBump(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := persistMessage(t, st, 1, "original subject", "original body")
	base := stampContentChangedAt(t, st, id)

	require.Equal(t, id, persistMessage(t, st, 1, "original subject", "original body"),
		"resync must land on the same row")

	assert.Equal(t, base, readContentChangedAt(t, st, id),
		"re-persisting an unchanged message must not bump content_changed_at: "+
			"UpsertMessage re-assigns ten content columns on every sync, and the body "+
			"upsert always runs, so an unguarded trigger reports the whole archive as changed")
}

// TestContentChangedAt_ResyncOfChangedMessageBumps is its complement, for both a
// changed subject and a changed body.
func TestContentChangedAt_ResyncOfChangedMessageBumps(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	subjID := persistMessage(t, st, 1, "original subject", "shared body")
	subjBase := stampContentChangedAt(t, st, subjID)
	require.Equal(subjID, persistMessage(t, st, 1, "corrected subject", "shared body"),
		"subject resync must land on the same row")
	assert.NotEqual(subjBase, readContentChangedAt(t, st, subjID),
		"a resync carrying a changed subject must bump content_changed_at")

	bodyID := persistMessage(t, st, 2, "steady subject", "original body")
	bodyBase := stampContentChangedAt(t, st, bodyID)
	require.Equal(bodyID, persistMessage(t, st, 2, "steady subject", "corrected body"),
		"body resync must land on the same row")
	assert.NotEqual(bodyBase, readContentChangedAt(t, st, bodyID),
		"a resync carrying a changed body must bump content_changed_at")
}

// TestContentChangedAt_BodyWriteBumpsParent: a body edit must reach the parent's
// watermark. The body lives in a separate table, so without this a
// repair-encoding pass would be invisible to a consumer.
func TestContentChangedAt_BodyWriteBumpsParent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	id := seedMessage(t, st, 1)

	insBase := stampContentChangedAt(t, st, id)
	require.NoError(st.UpsertMessageBody(id,
		sql.NullString{String: "first body", Valid: true},
		sql.NullString{}), "insert body")
	assert.NotEqual(insBase, readContentChangedAt(t, st, id),
		"a message_bodies INSERT must bump the parent's content_changed_at")

	updBase := stampContentChangedAt(t, st, id)
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`),
		"corrected body", id)
	require.NoError(err, "update body")
	assert.NotEqual(updBase, readContentChangedAt(t, st, id),
		"a message_bodies UPDATE must bump the parent's content_changed_at")
}

// TestContentChangedAt_NewRowIsStamped proves every new message is stamped
// non-NULL, whichever writer this backend uses for inserts: the BEFORE INSERT
// trigger on PostgreSQL, the column DEFAULT on a SQLite database created from
// schema.sql (which then gets no INSERT trigger at all), the INSERT trigger on
// a SQLite database upgraded by ALTER TABLE. A NULL watermark drops the row out
// of the range query permanently.
func TestContentChangedAt_NewRowIsStamped(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := seedMessage(t, st, 1)

	var nulls int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id = ? AND content_changed_at IS NULL`),
		id).Scan(&nulls), "count NULL content_changed_at")

	assert.Equal(t, 0, nulls,
		"every new message must be stamped by whichever writer this backend uses for "+
			"inserts, since a NULL watermark would hide the row from the feed forever")
	assert.NotEqual(t, contentChangedPast, readContentChangedAt(t, st, id),
		"a freshly inserted message must be stamped with the current time")
}

// TestContentChangedAt_LastModifiedUnaffected is the compatibility proof: a
// bookkeeping-only UPDATE still bumps last_modified, which the embed worker's
// CAS depends on. If this fails, the change has stopped being additive.
func TestContentChangedAt_LastModifiedUnaffected(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	id := seedMessage(t, st, 1)

	// Baseline last_modified after the stamp, not before. On PostgreSQL the
	// stamp is a plain UPDATE and bumps last_modified; on SQLite the trigger's
	// UPDATE OF scope excludes content_changed_at, so a statement naming only
	// that column does not. Ordering this way makes the assertion below hold on
	// either backend without asserting which one applies.
	ccBase := stampContentChangedAt(t, st, id)
	lmBase := baselineLM(t, st, id)

	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages SET embed_gen = ? WHERE id = ?`), int64(7), id)
	require.NoError(err, "bookkeeping-only update")

	assert.NotEqual(lmBase, readLM(t, st, id),
		"last_modified must still bump on ANY update: it is the embed worker's CAS token")
	assert.Equal(ccBase, readContentChangedAt(t, st, id),
		"the same bookkeeping-only update must leave content_changed_at alone")
}

// stampLastModified writes an explicit last_modified value directly. The write
// is not re-bumped by a trigger: the value differs from the stored one, so the
// last_modified trigger's WHEN guard (OLD.last_modified = NEW.last_modified)
// yields to it. The upgrade test needs a distinguishable, known-past
// value to prove the content_changed_at backfill seeds from last_modified
// rather than from "now"; unlike stampContentChangedAt (which stamps
// content_changed_at to a fixed constant), the value here must vary and must
// survive SQLite's strftime parsing in the backfill SQL, so it is passed with
// no timezone suffix -- a bare "YYYY-MM-DD HH:MM:SS" is the one form both
// SQLite's strftime and PostgreSQL's TIMESTAMPTZ parser accept unambiguously.
func stampLastModified(t *testing.T, st *store.Store, id int64, value string) {
	t.Helper()
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages SET last_modified = ? WHERE id = ?`), value, id)
	require.NoError(t, err, "stamp last_modified")
}

// contentChangedAtTriggerNames are the four triggers EnsureTriggers can create
// (dialect_sqlite.go, dialect_pg.go): two on messages (INSERT, UPDATE) and two
// on message_bodies (INSERT, UPDATE), all of which reference content_changed_at
// and must be dropped before SQLite will allow the column itself to be dropped.
// Only three of them exist on a SQLite database created from schema.sql, whose
// column DEFAULT stamps inserts and where EnsureTriggers therefore skips
// trg_messages_content_changed_ins; the drops below are IF EXISTS for that
// reason.
var contentChangedAtTriggerNames = []struct {
	name  string
	table string
}{
	{"trg_messages_content_changed_ins", "messages"},
	{"trg_messages_content_changed_at", "messages"},
	{"trg_message_bodies_content_changed_ins", "message_bodies"},
	{"trg_message_bodies_content_changed_upd", "message_bodies"},
}

// dropContentChangedAtColumn tears content_changed_at back out of a store
// built by testutil.NewTestStore, reproducing the shape of an archive that
// predates the column, on both backends. SQLite refuses ALTER TABLE ... DROP
// COLUMN while any trigger or index still references the column, so the
// removal must happen in dependency order: triggers first, then indexes,
// then the column. DROP TRIGGER syntax differs by backend -- PostgreSQL
// triggers are namespaced per-table and require "ON <table>"; SQLite triggers
// are named at the schema level and reject a table clause.
func dropContentChangedAtColumn(t *testing.T, st *store.Store) {
	t.Helper()
	for _, trg := range contentChangedAtTriggerNames {
		stmt := `DROP TRIGGER IF EXISTS ` + trg.name
		if st.IsPostgreSQL() {
			stmt += ` ON ` + trg.table
		}
		_, err := st.DB().ExecContext(t.Context(), stmt)
		require.NoErrorf(t, err, "drop trigger %s", trg.name)
	}
	for _, index := range []string{"idx_messages_content_changed_at", "idx_messages_conversation_content_changed", "idx_messages_source_content_changed"} {
		_, err := st.DB().ExecContext(t.Context(), `DROP INDEX IF EXISTS `+index)
		require.NoErrorf(t, err, "drop %s", index)
	}
	_, err := st.DB().ExecContext(t.Context(), `ALTER TABLE messages DROP COLUMN content_changed_at`)
	require.NoError(t, err, "drop content_changed_at column")
}

// contentChangedBackfillMigration is the ledger name InitSchema records once the
// content_changed_at backfill has run.
const contentChangedBackfillMigration = "messages_content_changed_at_backfill"
const messageWatermarkTriggersMigration = "message_and_attachment_triggers_v14"

// clearContentChangedBackfillLedger deletes that row from applied_migrations so
// InitSchema treats the migration as never having run -- the ledger state of
// an archive from before the migration shipped.
func clearContentChangedBackfillLedger(t *testing.T, st *store.Store) {
	t.Helper()
	for _, name := range []string{
		contentChangedBackfillMigration,
		messageWatermarkTriggersMigration,
	} {
		_, err := st.DB().ExecContext(
			t.Context(),
			st.Rebind(`DELETE FROM applied_migrations WHERE name = ?`), name)
		require.NoErrorf(t, err, "clear migration ledger entry %s", name)
	}
}

// TestContentChangedAt_UpgradeFromDatabaseWithoutColumn takes one archive from
// before content_changed_at through InitSchema and checks everything the
// upgrade must leave behind.
//
// A store from testutil.NewTestStore already has the column, its index, the
// triggers and the ledger entry, so the test removes them first. Otherwise
// InitSchema would find nothing to upgrade.
func TestContentChangedAt_UpgradeFromDatabaseWithoutColumn(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	freshCols, err := store.MessagesTableColumns(st)
	require.NoError(err)

	seeded := map[string]int64{"2020-01-02 03:04:05": seedMessage(t, st, 1)}
	freshStamp := readContentChangedAt(t, st, seeded["2020-01-02 03:04:05"])
	if !st.IsPostgreSQL() {
		// SQLite's untyped DATETIME text can hold values that strftime maps to
		// NULL. The backfill runs once, so a NULL stamp would keep the message
		// out of the change feed for good.
		for i, value := range []string{"1700000000", "", "not a time", "2020-13-45"} {
			seeded[value] = seedMessage(t, st, i+2)
		}
	}
	for value, id := range seeded {
		stampLastModified(t, st, id, value)
	}

	dropContentChangedAtColumn(t, st)
	clearContentChangedBackfillLedger(t, st)

	// Whole-table index builds follow the column migration. Another connection
	// can insert a message in that window, and the backfill will not revisit it.
	var concurrent int64
	restore := st.SetInitSchemaWindowHookForTest(func() {
		concurrent = seedMessage(t, st, 10)
	})
	defer restore()
	require.NoError(st.InitSchema())
	restore()

	upgradedCols, err := store.MessagesTableColumns(st)
	require.NoError(err)
	freshIdx := slices.Index(freshCols, "content_changed_at")
	require.GreaterOrEqual(freshIdx, 0, "content_changed_at must exist in the fresh schema")
	assert.Equal(freshIdx, slices.Index(upgradedCols, "content_changed_at"),
		"content_changed_at must occupy the same column position on fresh and upgraded databases; "+
			"a divergence silently corrupts any read of a message row that goes by position")

	id := seeded["2020-01-02 03:04:05"]
	assert.Contains(readContentChangedAt(t, st, id), "2020-01-02",
		"backfill must seed from last_modified")
	for value, id := range seeded {
		assert.Truef(readRawContentChangedAt(t, st, id).Valid,
			"the message with last_modified %q has a NULL watermark", value)
	}
	require.NotZero(concurrent,
		"the hook never fired, so this test proves nothing about the window")
	assert.True(readRawContentChangedAt(t, st, concurrent).Valid,
		"a message inserted while InitSchema was building indexes must be stamped")

	// SQLite cannot add a column with this DEFAULT, so on an upgraded archive
	// the INSERT trigger is the only writer.
	inserted := seedMessage(t, st, 11)
	insertedStamp := readContentChangedAt(t, st, inserted)
	assert.NotEmpty(insertedStamp, "the INSERT trigger must stamp rows created after an upgrade")
	if !st.IsPostgreSQL() {
		assert.Regexp(contentChangedStampShape, freshStamp,
			"a fresh database's watermark must carry the millisecond layout the cursor sorts on")
		assert.Regexp(contentChangedStampShape, insertedStamp,
			"an upgraded database's watermark must carry the same layout as a fresh one")
	}

	applied, err := st.IsMigrationApplied(contentChangedBackfillMigration)
	require.NoError(err)
	assert.True(applied)

	settleFeedClock(t, st)
	page, err := st.ListChangedMessages(t.Context(), store.ChangedMessagesCursor{}, 100)
	require.NoError(err)
	var listed []int64
	for _, m := range page.Messages {
		listed = append(listed, m.ID)
	}
	want := []int64{concurrent, inserted}
	for _, id := range seeded {
		want = append(want, id)
	}
	assert.ElementsMatch(want, listed, "every message must reach the change feed after the upgrade")

	base := stampContentChangedAt(t, st, id)
	require.NoError(updateMessageColumn(t, st, id, "subject"))
	assert.NotEqual(base, readContentChangedAt(t, st, id),
		"the UPDATE trigger must work after an upgrade")
}

// TestContentChangedAt_BackfillStopsWhenTheContextIsCancelled is the operator's
// exit from an upgrade that is going to take hours.
//
// The backfill walks every message in an existing archive and runs at daemon
// startup, before the port is bound. Run with a background context it cannot be
// interrupted at all: SIGINT and SIGTERM reach the process, the signal-cancelled
// root context is cancelled, and the backfill and its open transaction carry on
// regardless. The operator's only remaining move is SIGKILL, on a process in the
// middle of writing.
//
// This is NOT the resumability test above. That one injects an error to prove
// the committed batches survive; this one proves an operator can cause the stop
// in the first place. The two halves it adds are that cancellation is honoured
// promptly, and that a cancelled upgrade does not record itself as applied —
// which would strand every unstamped row outside the feed forever.
func TestContentChangedAt_BackfillStopsWhenTheContextIsCancelled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	const rows = 5
	ids := make([]int64, 0, rows)
	for n := 1; n <= rows; n++ {
		id := seedMessage(t, st, n)
		stampLastModified(t, st, id, fmt.Sprintf("2020-01-%02d 03:04:05", n))
		ids = append(ids, id)
	}

	dropContentChangedAtColumn(t, st)
	clearContentChangedBackfillLedger(t, st)
	defer st.SetContentChangedBackfillBatchSizeForTest(2)()

	// Cancel at the second batch boundary: one batch has committed and the rest
	// of the table is still ahead, which is where an operator's Ctrl-C lands.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	batches := 0
	restoreHook := st.SetContentChangedBackfillBatchHookForTest(func(fromID, toID int64) error {
		batches++
		if batches == 2 {
			cancel()
		}
		return nil
	})
	err := st.InitSchemaContext(ctx)
	restoreHook()

	require.Error(err, "a cancelled initialisation must report failure, not a silent partial upgrade")
	require.ErrorIs(err, context.Canceled,
		"and report it as cancellation, so the daemon exits on the signal rather than "+
			"treating an operator's Ctrl-C as a corrupt archive")
	require.Equal(2, batches,
		"the backfill must stop at the batch the cancellation reached, not walk the rest "+
			"of the table first: on a real archive that is the hours the operator was "+
			"trying to get back")

	stamped := map[int64]string{}
	for _, id := range ids {
		if got := readRawContentChangedAt(t, st, id); got.Valid {
			stamped[id] = got.String
		}
	}
	require.NotEmpty(stamped,
		"the batch that committed before the cancellation must survive it")
	require.Less(len(stamped), len(ids),
		"the cancellation must leave real work behind, or the resume half proves nothing")

	applied, err := st.IsMigrationApplied(contentChangedBackfillMigration)
	require.NoError(err)
	require.False(applied,
		"a cancelled backfill must not record itself as applied: the ledger gate would "+
			"stop the remaining rows from ever being stamped")

	// The next open — an uncancelled one — finishes the job.
	// A second stamp would now seed from this value instead.
	for id := range stamped {
		stampLastModified(t, st, id, "2031-06-07 08:09:10")
	}
	require.NoError(st.InitSchema(), "the next open must resume and complete the backfill")
	for id, before := range stamped {
		assert.Equalf(before, readRawContentChangedAt(t, st, id).String,
			"message %d was stamped before the cancellation and must not be re-stamped", id)
	}
	for i, id := range ids {
		got := readRawContentChangedAt(t, st, id)
		require.Truef(got.Valid, "message %d must be stamped after the resumed run", id)
		assert.Containsf(got.String, fmt.Sprintf("2020-01-%02d", i+1),
			"message %d must be seeded from its own last_modified", id)
	}
	applied, err = st.IsMigrationApplied(contentChangedBackfillMigration)
	require.NoError(err)
	assert.True(applied, "the completed backfill must record itself")
}

// seedMessageAtID seeds message n and gives it an explicit id, so a test can
// place a row anywhere in the id space the backfill has to cope with. The two
// backends need opposite orders: SQLite's `INTEGER PRIMARY KEY` is the rowid and
// takes any 64-bit value, so the row is inserted first and moved afterwards;
// PostgreSQL's id is `GENERATED ALWAYS AS IDENTITY`, which refuses an UPDATE
// outright, so the identity sequence is repositioned before the insert instead.
// Returns the id, having checked the row really landed on it.
func seedMessageAtID(t *testing.T, st *store.Store, n int, id int64) int64 {
	t.Helper()
	if st.IsPostgreSQL() {
		// The default lower bound of a bigint identity is 1, so an id below that
		// needs MINVALUE lowered before RESTART will accept it. MINVALUE is only
		// ever lowered: raising it above the sequence's START (still 1) or up to
		// MAXVALUE is rejected outright.
		alter := fmt.Sprintf(`ALTER TABLE messages ALTER COLUMN id RESTART WITH %d`, id)
		if id < 1 {
			alter = fmt.Sprintf(
				`ALTER TABLE messages ALTER COLUMN id SET MINVALUE %d RESTART WITH %d`, id, id)
		}
		_, err := st.DB().ExecContext(t.Context(), alter)
		require.NoErrorf(t, err, "reposition the messages identity sequence to %d", id)
		got := seedMessage(t, st, n)
		require.Equalf(t, id, got, "message %d did not land on the requested id", n)
		return id
	}
	got := seedMessage(t, st, n)
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages SET id = ? WHERE id = ?`), id, got)
	require.NoErrorf(t, err, "move message %d to id %d", n, id)
	return id
}

// countBackfillBatches installs the batch hook as a counter and returns a
// pointer to the count. The guard is not decoration: a backfill that walks the
// numeric id span instead of the rows needing work does not merely run slowly at
// the extremes of the id space, it never terminates, so a test that only
// asserted on the count would hang the whole suite instead of failing. The hook
// aborts the run once the batch count passes what any correct walk could need,
// turning that into a fast, readable failure.
func countBackfillBatches(t *testing.T, st *store.Store, maxBatches int) *int {
	t.Helper()
	batches := 0
	restore := st.SetContentChangedBackfillBatchHookForTest(func(fromID, toID int64) error {
		batches++
		if batches > maxBatches {
			return fmt.Errorf(
				"the backfill has run %d batches for an archive that needs at most %d: "+
					"it is walking the id span rather than the rows that need work",
				batches, maxBatches)
		}
		return nil
	})
	t.Cleanup(restore)
	return &batches
}

// TestContentChangedAt_BackfillCoversTheWholeIDSpace checks that the backfill
// walks the rows that need work, not the id span between them. The ids include
// both ends of the signed range, zero and a gap of four million, which is what
// an archive that deleted a large import looks like. A walk that starts at id 1
// skips the first two rows for good, and one that steps by id would open one
// transaction per empty batch.
func TestContentChangedAt_BackfillCoversTheWholeIDSpace(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	ids := []int64{math.MinInt64, 0, 1, 4_000_001, math.MaxInt64}
	for i, id := range ids {
		seedMessageAtID(t, st, i+1, id)
		stampLastModified(t, st, id, fmt.Sprintf("2020-01-%02d 03:04:05", i+1))
	}

	dropContentChangedAtColumn(t, st)
	clearContentChangedBackfillLedger(t, st)
	batches := countBackfillBatches(t, st, 8)

	require.NoError(st.InitSchema())
	for i, id := range ids {
		got := readRawContentChangedAt(t, st, id)
		require.Truef(got.Valid, "message %d has a NULL watermark after the upgrade", id)
		assert.Containsf(got.String, fmt.Sprintf("2020-01-%02d", i+1),
			"message %d must be seeded from its own last_modified", id)
	}
	assert.Equal(1, *batches, "all rows fit in one batch of work, so the upgrade must open one transaction")
}

// contentChangedStampShape is the fixed-width text layout SQLite watermarks
// must have. The feed's cursor comparison is lexical on SQLite, so a stamp of a
// different width sorts into the wrong place and is skipped or repeated
// forever.
var contentChangedStampShape = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3}$`)

// insertMessagesTriggerPrograms counts the trigger subprograms SQLite compiles
// into an INSERT on messages. The `Program` opcode is how the bytecode invokes a
// row trigger, and its presence — not the trigger body actually running — is
// what forces SQLite to open a statement journal per INSERT.
func insertMessagesTriggerPrograms(t *testing.T, st *store.Store, insert string, args ...any) int {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), "EXPLAIN "+insert, args...)
	require.NoError(t, err, "EXPLAIN insert")
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	require.NoError(t, err)
	opcodeCol := slices.Index(cols, "opcode")
	require.GreaterOrEqual(t, opcodeCol, 0, "EXPLAIN must report an opcode column")

	cells := make([]sql.NullString, len(cols))
	targets := make([]any, len(cols))
	for i := range cells {
		targets[i] = &cells[i]
	}
	programs := 0
	for rows.Next() {
		require.NoError(t, rows.Scan(targets...))
		if cells[opcodeCol].String == "Program" {
			programs++
		}
	}
	require.NoError(t, rows.Err())
	return programs
}

// TestContentChangedAt_InsertNeedsNoWatermarkTrigger verifies that the
// fresh-schema watermark still comes from the column DEFAULT. The retired-source
// guard necessarily compiles one trigger subprogram for every messages INSERT.
//
// SQLite triggers cannot assign to NEW, so an AFTER INSERT trigger that stamps
// the watermark has to re-UPDATE the row that was just inserted. Worse, merely
// HAVING a row trigger on messages makes SQLite compile a trigger subprogram
// into every INSERT and open a statement journal for it, whether or not the
// body runs — measured at 7.3s against 1.4s for 100k rows inserted inside one
// transaction (Linux, WAL, synchronous=FULL, same at OFF) with the WHEN guard
// never once satisfied. The cost is specific to inserts sharing a transaction:
// the same trigger over 20k messages persisted one transaction each made no
// measurable difference. The bulk paths are the ones that pay — fakevault's
// INSERT ... SELECT generator and subset.go's message copy. The column DEFAULT
// stamps fresh databases instead, and EnsureTriggers omits the INSERT trigger
// entirely when that DEFAULT is present.
//
// Metadata indexing, per-source message counts, and the cache journal add their
// own INSERT triggers. Remove them in this fixture to isolate the watermark's
// cost; each is covered separately.
//
// total_changes() is SQLite's per-connection count of rows written, and unlike
// changes() it does include rows written by trigger programs — which is exactly
// what has to be counted.
func TestContentChangedAt_InsertNeedsNoWatermarkTrigger(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL stamps in a BEFORE trigger, which needs no second write")
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "insert-cost@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversationWithType(src.ID, "insert-cost", "email_thread", "Insert cost")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS messages_metadata_fts_insert`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS trg_source_message_counts_insert`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS trg_cache_message_facts_insert`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS trg_chat_message_participants_sender_insert`)
	require.NoError(err)

	const insert = `INSERT INTO messages (source_id, source_message_id, conversation_id, message_type, subject)
		 VALUES (?,?,?,?,?)`

	assert.Equal(1, insertMessagesTriggerPrograms(t, st, insert, src.ID, "explain-only", conv, "email", "x"),
		"with maintenance triggers excluded, only the retired-source guard must remain; "+
			"the watermark DEFAULT must not add a second trigger subprogram")

	// One pinned connection: total_changes() is per-connection and the pool
	// would otherwise hand the two readings out of different sessions.
	ctx := t.Context()
	conn, err := st.DB().Conn(ctx)
	require.NoError(err)
	defer func() { _ = conn.Close() }()

	totalChanges := func() int64 {
		var n int64
		require.NoError(conn.QueryRowContext(ctx, `SELECT total_changes()`).Scan(&n))
		return n
	}

	before := totalChanges()
	_, err = conn.ExecContext(ctx, insert, src.ID, "insert-cost-1", conv, "email", "insert cost")
	require.NoError(err)
	written := totalChanges() - before

	var stamp sql.NullString
	require.NoError(conn.QueryRowContext(ctx,
		`SELECT CAST(content_changed_at AS TEXT) FROM messages WHERE source_message_id = 'insert-cost-1'`).
		Scan(&stamp))
	require.True(stamp.Valid, "the inserted row must still get a watermark")
	assert.Regexp(contentChangedStampShape, stamp.String)

	assert.EqualValues(1, written,
		"inserting one message must write one row; the watermark has to come from the column "+
			"DEFAULT rather than from an AFTER INSERT trigger that re-UPDATEs the row")
}

// rewriteMessagesContentChangedAtDefault replaces the DEFAULT expression on
// messages.content_changed_at in the stored schema.
//
// SQLite has no ALTER COLUMN, and ADD COLUMN refuses a non-constant default, so
// the only way to reach this state — from a test or from an operator with a
// SQLite shell — is to rewrite sqlite_master under PRAGMA writable_schema. All
// three statements run on ONE pinned connection: writable_schema is a
// per-connection setting and the pool would otherwise hand the UPDATE to a
// connection that still refuses it.
func rewriteMessagesContentChangedAtDefault(t *testing.T, st *store.Store, want string) {
	t.Helper()
	ctx := t.Context()
	conn, err := st.DB().Conn(ctx)
	require.NoError(t, err, "pin a connection")
	defer func() { _ = conn.Close() }()

	const read = `SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'messages'`
	var schema string
	require.NoError(t, conn.QueryRowContext(ctx, read).Scan(&schema),
		"read the messages schema")

	// Line-anchored, because the default expression itself contains a comma:
	// strftime('%Y-%m-%d %H:%M:%f','now'). The final comma is required and
	// captured separately so the rewrite cannot remove the column delimiter.
	declaration := regexp.MustCompile(`(?m)^(\s*content_changed_at DATETIME DEFAULT ).*(,)(\r?)$`)
	rewritten := declaration.ReplaceAllStringFunc(schema, func(line string) string {
		parts := declaration.FindStringSubmatch(line)
		return parts[1] + want + parts[2] + parts[3]
	})
	require.NotEqual(t, schema, rewritten,
		"the messages schema must declare a content_changed_at default to rewrite")

	for _, stmt := range []string{`PRAGMA writable_schema=ON`, "", `PRAGMA writable_schema=OFF`} {
		if stmt == "" {
			_, err = conn.ExecContext(ctx,
				`UPDATE sqlite_master SET sql = ? WHERE type = 'table' AND name = 'messages'`,
				rewritten)
			require.NoError(t, err, "rewrite the messages schema")
			continue
		}
		_, err = conn.ExecContext(ctx, stmt)
		require.NoErrorf(t, err, "exec %s", stmt)
	}
}

// readContentChangedAtDefault reports the DEFAULT SQLite records for the column.
func readContentChangedAtDefault(t *testing.T, st *store.Store) string {
	t.Helper()
	var dflt sql.NullString
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		`SELECT dflt_value FROM pragma_table_info('messages') WHERE name = 'content_changed_at'`).
		Scan(&dflt), "read content_changed_at default")
	return dflt.String
}

// TestContentChangedAt_NoncanonicalDefaultIsRejected covers the archive whose
// content_changed_at DEFAULT is neither absent nor the one this build writes.
//
// The INSERT trigger cannot rescue such an archive, which is what makes it a
// data-loss case rather than a slow one. The trigger fires only WHEN
// NEW.content_changed_at IS NULL, and SQLite applies a non-NULL column DEFAULT
// BEFORE the trigger runs — so any drifted non-NULL default stays authoritative
// and keeps writing a value with the wrong meaning or shape. The feed compares
// SQLite timestamps lexically, so once both shapes are in the table a cursor
// sorts rows into the wrong place and silently skips or repeats changes, with
// nothing anywhere reporting it.
//
// So the archive is refused at open, before a single row can be written with the
// wrong shape. Loud and immediate beats a feed that quietly loses records.
func TestContentChangedAt_NoncanonicalDefaultIsRejected(t *testing.T) {
	testutil.SkipIfPostgres(t, "the DEFAULT/trigger interaction is a SQLite one")
	require := require.New(t)
	assert := assert.New(t)

	dbPath := filepath.Join(t.TempDir(), "drifted-default.db")
	seed := testutil.NewSQLiteTestStoreAt(t, dbPath)
	const driftedDefault = `'2000-01-01 00:00:00'`
	rewriteMessagesContentChangedAtDefault(t, seed, driftedDefault)
	require.NoError(seed.Close(), "close seed store")

	drifted, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err, "reopen the drifted archive")
	require.Equal(driftedDefault, readContentChangedAtDefault(t, drifted),
		"precondition: the archive must really carry a drifted default")

	err = drifted.InitSchema()
	require.Error(err,
		"an archive whose content_changed_at default is not the one this build writes "+
			"must be refused, not opened with a trigger that cannot override the default")
	assert.Contains(err.Error(), "content_changed_at",
		"the error must name the column an operator has to repair")
	assert.Contains(err.Error(), driftedDefault,
		"and the default it found")
	assert.Contains(err.Error(), "strftime",
		"and the default it expects, so the repair does not need this source file")
	require.NoError(drifted.Close(), "close the drifted archive")

	// The remedy: put the default back, and the archive opens and stamps in the
	// one shape the feed's lexical cursor can order. The rewrite gets its own
	// handle because a sqlite_master edit only reaches connections opened after
	// it — which is also how an operator would do the repair, with the daemon
	// stopped.
	repairHandle, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err, "reopen for repair")
	rewriteMessagesContentChangedAtDefault(t, repairHandle,
		`(strftime('%Y-%m-%d %H:%M:%f','now'))`)
	require.NoError(repairHandle.Close(), "close the repair handle")

	repaired, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err, "reopen the repaired archive")
	t.Cleanup(func() { _ = repaired.Close() })
	require.Equal(`strftime('%Y-%m-%d %H:%M:%f','now')`,
		readContentChangedAtDefault(t, repaired), "precondition: the repair landed")
	require.NoError(repaired.InitSchema(), "a repaired archive must open")

	src, err := repaired.GetOrCreateSource("gmail", "repaired@example.com")
	require.NoError(err)
	conv, err := repaired.EnsureConversationWithType(src.ID, "repaired", "email_thread", "Repaired")
	require.NoError(err)
	_, err = repaired.DB().ExecContext(
		t.Context(),
		`INSERT INTO messages (source_id, source_message_id, conversation_id, message_type)
		 VALUES (?,?,?,?)`, src.ID, "repaired-1", conv, "email")
	require.NoError(err)

	var stamp sql.NullString
	require.NoError(repaired.DB().QueryRowContext(
		t.Context(),
		`SELECT CAST(content_changed_at AS TEXT) FROM messages WHERE source_message_id = 'repaired-1'`).
		Scan(&stamp))
	require.True(stamp.Valid, "the repaired archive must still stamp new rows")
	assert.Regexp(contentChangedStampShape, stamp.String,
		"and stamp them in the one shape the feed's lexical cursor can order")
}

// TestContentChangedAt_NullWatermarkIsStamped pins the null-safe comparison in
// the UPDATE trigger's yield guard. With `=` (SQLite) or `=`/`<>` (PostgreSQL)
// instead of IS / IS NOT DISTINCT FROM, `OLD.content_changed_at = NEW.content_changed_at`
// evaluates to NULL for a row whose watermark is NULL, the WHEN clause is never
// satisfied, and that row is stranded outside the feed forever. Rows can carry a
// NULL watermark on an archive copied or restored from a pre-backfill database.
func TestContentChangedAt_NullWatermarkIsStamped(t *testing.T) {
	st := testutil.NewTestStore(t)
	id := seedMessage(t, st, 1)

	// Naming only content_changed_at keeps the UPDATE OF list from matching, so
	// this write establishes the NULL precondition instead of being re-stamped.
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages SET content_changed_at = NULL WHERE id = ?`), id)
	require.NoError(t, err, "clear content_changed_at")

	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages SET subject = ? WHERE id = ?`), "changed subject", id)
	require.NoError(t, err, "update subject")

	// readContentChangedAt fails on NULL, which is the assertion.
	assert.NotEmpty(t, readContentChangedAt(t, st, id),
		"a content update must stamp a row whose watermark is NULL: the guard has to be "+
			"null-safe or the row never rejoins the feed")
}
