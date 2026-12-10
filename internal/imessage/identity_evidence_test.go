package imessage

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type evidenceFixture struct {
	st    *store.Store
	srcID int64
	path  string
	chat  *sql.DB
}

// evidenceRows is how many messages (guid g-1..g-3) the fixture archives.
const evidenceRows = 3

// newEvidenceFixture imports evidenceRows messages into a fresh archive.
func newEvidenceFixture(t *testing.T) *evidenceFixture {
	t.Helper()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	path, chat := testutil.NewIMessageChatDB(t)
	f := &evidenceFixture{st: st, srcID: src.ID, path: path, chat: chat}
	for i := 1; i <= evidenceRows; i++ {
		f.addChatMessage(t, i)
	}
	summary, err := f.client(t).ImportWithProgress(t.Context(), st, src.ID, nil)
	require.NoError(t, err)
	require.Equal(t, evidenceRows, summary.MessagesAdded)
	f.saveCursor(t, summary, false)
	return f
}

func (f *evidenceFixture) addChatMessage(t *testing.T, n int) {
	t.Helper()
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES (?, ?, ?)`,
		fmt.Sprintf("g-%d", n), 700000000+n, fmt.Sprintf("message %d", n))
	require.NoError(t, err)
}

func (f *evidenceFixture) client(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(t.Context(), f.path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// saveCursor stores a run's cursor the way runScheduledIMessage does.
func (f *evidenceFixture) saveCursor(t *testing.T, summary *ImportSummary, evidence bool) {
	t.Helper()
	cursor := SyncCursor{
		Version: CursorVersion, ROWID: summary.LastROWID, GUID: summary.LastGUID,
		FirstROWID: summary.FirstROWID, FirstGUID: summary.FirstGUID,
	}
	if evidence {
		require.Positive(t, summary.ArchiveMatched)
		require.True(t, summary.ArchiveRevisionKnown)
		cursor.CheckedDigest, cursor.ArchiveRevision = summary.CheckedDigest, summary.ArchiveRevision
	}
	encoded, err := json.Marshal(cursor)
	require.NoError(t, err)
	require.NoError(t, f.st.UpdateSourceSyncState(t.Context(), f.srcID, string(encoded)))
}

func (f *evidenceFixture) run(t *testing.T, c *Client) (*ImportSummary, error) {
	t.Helper()
	return c.ImportWithProgress(t.Context(), f.st, f.srcID, nil)
}

// setRaw replaces the archived raw payload of message 2.
func (f *evidenceFixture) setRaw(t *testing.T, raw string) {
	t.Helper()
	_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`
		UPDATE message_raw SET raw_data = ?, compression = 'none'
		WHERE message_id = (SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?)`),
		[]byte(raw), f.srcID, "2")
	require.NoError(t, err)
}

func (f *evidenceFixture) dropRevisionTriggers(t *testing.T) {
	t.Helper()
	for _, name := range []string{"insert", "update", "delete", "messages_rekey"} {
		_, err := f.st.DB().ExecContext(t.Context(), "DROP TRIGGER trg_imessage_raw_revision_"+name)
		require.NoError(t, err)
	}
}

func (f *evidenceFixture) evidence(t *testing.T) *ImportSummary {
	t.Helper()
	summary, err := f.run(t, f.client(t))
	require.NoError(t, err)
	require.Positive(t, summary.ArchiveMatched)
	f.saveCursor(t, summary, true)
	return summary
}

// Evidence gates the full archive check. Every case archives g-1..g-3, saves
// evidence from a clean run, then resumes after the archived rows so the
// preflight is the only identity check left.
func TestIdentityEvidenceGatesFullCheck(t *testing.T) {
	testutil.SkipIfPostgres(t, "identity evidence needs the SQLite raw-revision triggers; PostgreSQL reports no revision")
	conflict := func(t *testing.T, f *evidenceFixture) {
		t.Helper()
		f.setRaw(t, `{"guid":"other-2"}`)
	}
	for _, tc := range []struct {
		name     string
		evidence bool
		mutate   func(t *testing.T, f *evidenceFixture)
		refuses  bool
	}{
		{"valid evidence skips archive reads", true, func(t *testing.T, f *evidenceFixture) {
			t.Helper()
			f.dropRevisionTriggers(t) // keeps the revision, so only a read would see the conflict
			conflict(t, f)
		}, false},
		{"absent evidence", false, func(t *testing.T, f *evidenceFixture) {
			t.Helper()
			f.dropRevisionTriggers(t)
			conflict(t, f)
		}, true},
		{"changed archive revision", true, conflict, true},
		{"changed source row", true, func(t *testing.T, f *evidenceFixture) {
			t.Helper()
			_, err := f.chat.ExecContext(t.Context(), `UPDATE message SET guid = 'other-2' WHERE ROWID = 2`)
			require.NoError(t, err)
		}, true},
		{"added row", true, func(t *testing.T, f *evidenceFixture) {
			t.Helper()
			f.dropRevisionTriggers(t)
			f.addChatMessage(t, 4)
			conflict(t, f)
		}, true},
		{"deleted row takes one check and saves new evidence", true, func(t *testing.T, f *evidenceFixture) {
			t.Helper()
			_, err := f.chat.ExecContext(t.Context(), `DELETE FROM message WHERE ROWID = 1`)
			require.NoError(t, err)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture(t)
			var before *ImportSummary
			if tc.evidence {
				before = f.evidence(t)
			}
			tc.mutate(t, f)

			c := f.client(t)
			c.ResumeAfter(t.Context(), 3, "g-3")
			summary, err := f.run(t, c)
			if tc.refuses {
				var mismatch *MessageIdentityMismatchError
				require.ErrorAs(t, err, &mismatch)
				assert.Equal(t, int64(2), mismatch.ROWID)
				return
			}
			require.NoError(t, err)
			assert.Positive(t, summary.ArchiveMatched)
			if tc.name == "valid evidence skips archive reads" {
				assert.Equal(t, before.CheckedDigest, summary.CheckedDigest)
			} else {
				assert.NotEqual(t, before.CheckedDigest, summary.CheckedDigest)
			}
		})
	}
}

func TestIdleImportKeepsConversationStatsUntilAMessageIsProcessed(t *testing.T) {
	f := newEvidenceFixture(t)
	// Mark every conversation with a sentinel a recount would overwrite.
	_, err := f.st.DB().ExecContext(t.Context(), `UPDATE conversations SET message_count = 99`)
	require.NoError(t, err)

	idle := f.client(t)
	idle.ResumeAfter(t.Context(), 3, "g-3")
	_, err = f.run(t, idle)
	require.NoError(t, err)
	var changed int
	require.NoError(t, f.st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations WHERE message_count <> 99`).Scan(&changed))
	assert.Zero(t, changed, "an idle run leaves the stored counts")
}

// An interior GUID that changes after the fingerprint but before the full check,
// then changes back, must not leave evidence that accepts a conflicting archive.
func TestIdentityEvidenceSurvivesChatDBChangingMidCheck(t *testing.T) {
	testutil.SkipIfPostgres(t, "identity evidence needs the SQLite raw-revision triggers; PostgreSQL reports no revision")
	f := newEvidenceFixture(t)
	f.evidence(t)
	f.dropRevisionTriggers(t)
	setGUID := func(guid string) {
		t.Helper()
		_, err := f.chat.ExecContext(t.Context(), `UPDATE message SET guid = ? WHERE ROWID = 2`, guid)
		require.NoError(t, err)
	}
	setGUID("a-2")
	f.setRaw(t, `{"guid":"b-2"}`)

	c := f.client(t)
	c.afterFingerprint = func() { setGUID("b-2") }
	c.ResumeAfter(t.Context(), 3, "g-3")
	summary, err := f.run(t, c)
	require.NoError(t, err)
	f.saveCursor(t, summary, true)

	setGUID("a-2")
	next := f.client(t)
	next.ResumeAfter(t.Context(), 3, "g-3")
	_, err = f.run(t, next)
	var mismatch *MessageIdentityMismatchError
	require.ErrorAs(t, err, &mismatch)
	assert.Equal(t, int64(2), mismatch.ROWID)
}
