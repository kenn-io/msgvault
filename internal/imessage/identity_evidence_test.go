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

// newEvidenceFixture imports n messages (guid g-1..g-n) into a fresh archive.
func newEvidenceFixture(t *testing.T, n int) *evidenceFixture {
	t.Helper()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	path, chat := testutil.NewIMessageChatDB(t)
	f := &evidenceFixture{st: st, srcID: src.ID, path: path, chat: chat}
	for i := 1; i <= n; i++ {
		f.addChatMessage(t, i)
	}
	summary, err := f.client(t).ImportWithProgress(t.Context(), st, src.ID, nil)
	require.NoError(t, err)
	require.Equal(t, n, summary.MessagesAdded)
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

func (f *evidenceFixture) setRaw(t *testing.T, rowID int, raw string) {
	t.Helper()
	_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`
		UPDATE message_raw SET raw_data = ?, compression = 'none'
		WHERE message_id = (SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?)`),
		[]byte(raw), f.srcID, fmt.Sprint(rowID))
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

// Tampering one archived GUID conflicts with chat.db. With the revision triggers
// dropped, the evidence run passes, which shows it never read the archive.
func TestIdentityEvidenceSkipsArchiveReads(t *testing.T) {
	f := newEvidenceFixture(t, 3)
	first := f.evidence(t)
	f.dropRevisionTriggers(t)
	f.setRaw(t, 2, `{"guid":"other-2"}`)

	c := f.client(t)
	c.ResumeAfter(t.Context(), 3, "g-3")
	summary, err := f.run(t, c)
	require.NoError(t, err)
	assert.Positive(t, summary.ArchiveMatched)
	assert.Equal(t, first.CheckedDigest, summary.CheckedDigest)
}

func TestIdentityEvidenceStaleOrAbsentTakesFullCheck(t *testing.T) {
	f := newEvidenceFixture(t, 3)
	base, err := f.run(t, f.client(t))
	require.NoError(t, err)
	f.dropRevisionTriggers(t)
	f.setRaw(t, 2, `{"guid":"other-2"}`) // only a full check can see this

	refuses := func(name string, cursor SyncCursor) {
		t.Helper()
		encoded, err := json.Marshal(cursor)
		require.NoError(t, err)
		require.NoError(t, f.st.UpdateSourceSyncState(t.Context(), f.srcID, string(encoded)))
		// Resuming past the conflicting row leaves the preflight as the only check.
		c := f.client(t)
		c.ResumeAfter(t.Context(), 3, "g-3")
		_, err = f.run(t, c)
		var mismatch *MessageIdentityMismatchError
		require.ErrorAs(t, err, &mismatch, name)
	}
	cursor := SyncCursor{Version: CursorVersion, FirstROWID: 1, FirstGUID: "g-1"}
	refuses("no evidence", cursor)
	cursor.CheckedDigest, cursor.ArchiveRevision = "00"+base.CheckedDigest[2:], base.ArchiveRevision
	refuses("different digest", cursor)
	cursor.CheckedDigest, cursor.ArchiveRevision = base.CheckedDigest, base.ArchiveRevision+1
	refuses("different revision", cursor)
}

// A chat.db with a changed or added row takes the full check, which refuses a
// conflicting archived GUID.
func TestIdentityEvidenceChangedChatDBTakesFullCheck(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, f *evidenceFixture)
	}{
		{"changed row", func(t *testing.T, f *evidenceFixture) {
			_, err := f.chat.ExecContext(t.Context(), `UPDATE message SET guid = 'other-2' WHERE ROWID = 2`)
			require.NoError(t, err)
		}},
		{"added row", func(t *testing.T, f *evidenceFixture) {
			f.dropRevisionTriggers(t)
			f.addChatMessage(t, 4)
			f.setRaw(t, 2, `{"guid":"other-2"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture(t, 3)
			f.evidence(t)
			tc.mutate(t, f)

			// Resuming after the archived rows leaves the conflict to the identity check.
			c := f.client(t)
			c.ResumeAfter(t.Context(), 3, "g-3")
			_, err := f.run(t, c)
			var mismatch *MessageIdentityMismatchError
			require.ErrorAs(t, err, &mismatch)
			assert.Equal(t, int64(2), mismatch.ROWID)
		})
	}
}

// Deleting an old message from the genuine chat.db takes one full check without
// a conflict, then saves new evidence.
func TestIdentityEvidenceDeletedChatDBRowSavesNewEvidence(t *testing.T) {
	f := newEvidenceFixture(t, 3)
	before := f.evidence(t)
	_, err := f.chat.ExecContext(t.Context(), `DELETE FROM message WHERE ROWID = 1`)
	require.NoError(t, err)

	c := f.client(t)
	c.ResumeAfter(t.Context(), 3, "g-3")
	after, err := f.run(t, c)
	require.NoError(t, err)
	assert.NotEqual(t, before.CheckedDigest, after.CheckedDigest)
	assert.Equal(t, before.ArchiveRevision, after.ArchiveRevision, "the check wrote nothing")
}

func TestIdleImportKeepsConversationStatsUntilAMessageIsProcessed(t *testing.T) {
	f := newEvidenceFixture(t, 3)
	count := func() int {
		var n int
		require.NoError(t, f.st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(SUM(message_count), 0) FROM conversations`).Scan(&n))
		return n
	}
	require.Equal(t, 3, count())
	_, err := f.st.DB().ExecContext(t.Context(), `UPDATE conversations SET message_count = 99 WHERE id = (SELECT MIN(id) FROM conversations)`)
	require.NoError(t, err)

	idle := f.client(t)
	idle.ResumeAfter(t.Context(), 3, "g-3")
	_, err = f.run(t, idle)
	require.NoError(t, err)
	assert.Equal(t, 3-1+99, count(), "an idle run leaves the stored count")

	f.addChatMessage(t, 4)
	next := f.client(t)
	next.ResumeAfter(t.Context(), 3, "g-3")
	_, err = f.run(t, next)
	require.NoError(t, err)
	assert.Equal(t, 4, count(), "a run that processes a message recomputes")
}

// An interior GUID that changes after the fingerprint but before the full check,
// then changes back, must not leave evidence that accepts a conflicting archive.
func TestIdentityEvidenceSurvivesChatDBChangingMidCheck(t *testing.T) {
	f := newEvidenceFixture(t, 3)
	f.evidence(t)
	f.dropRevisionTriggers(t)
	setGUID := func(guid string) {
		t.Helper()
		_, err := f.chat.ExecContext(t.Context(), `UPDATE message SET guid = ? WHERE ROWID = 2`, guid)
		require.NoError(t, err)
	}
	setGUID("a-2")
	f.setRaw(t, 2, `{"guid":"b-2"}`)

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
