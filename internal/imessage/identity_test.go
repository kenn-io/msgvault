package imessage

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportRefusesRowIDReuseAndPreservesArchive(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	importDB := func(guid, text string, date int64) (*ImportSummary, error) {
		path, db := testutil.NewIMessageChatDB(t)
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES (?, ?, ?)`, guid, date, text)
		require.NoError(err)
		client, err := NewClient(t.Context(), path)
		require.NoError(err)
		defer func() { _ = client.Close() }()
		return client.ImportWithProgress(t.Context(), st, src.ID, nil)
	}

	first, err := importDB("guid-a", "original message from database A", 700000000)
	require.NoError(err)
	assert.Equal(1, first.MessagesAdded)
	assert.Equal(int64(1), first.FirstROWID)
	assert.Equal("guid-a", first.FirstGUID)

	var origID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '1'`), src.ID).Scan(&origID))
	origRaw, err := st.GetMessageRaw(origID)
	require.NoError(err)

	second, err := importDB("guid-b", "unrelated message from database B", 710000000)
	require.Error(err)
	require.ErrorIs(err, ErrSourceIdentityMismatch)
	mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
	require.True(ok)
	assert.Equal(int64(1), mismatch.ROWID)
	assert.Equal("guid-a", mismatch.ArchivedGUID)
	assert.Equal("guid-b", mismatch.IncomingGUID)
	assert.Contains(err.Error(), "ROWID 1")
	assert.Contains(err.Error(), "guid-a")
	assert.Contains(err.Error(), "guid-b")
	assert.Zero(second.MessagesAdded)
	assert.Zero(second.MessagesUpdated)

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
	assert.Equal(1, count)
	body, err := st.GetMessageBodyText(t.Context(), origID)
	require.NoError(err)
	assert.Equal("original message from database A", body)
	afterRaw, err := st.GetMessageRaw(origID)
	require.NoError(err)
	assert.Equal(origRaw, afterRaw)
}

func TestImportRefusesRowIDReuseWithUndecodableAttributedBody(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	pathA, dbA := testutil.NewIMessageChatDB(t)
	_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-a', 700000000, 'original message from database A')`)
	require.NoError(err)
	clientA, err := NewClient(t.Context(), pathA)
	require.NoError(err)
	t.Cleanup(func() { _ = clientA.Close() })
	_, err = clientA.Import(t.Context(), st, src.ID)
	require.NoError(err)

	var origID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '1'`), src.ID).Scan(&origID))
	origRaw, err := st.GetMessageRaw(origID)
	require.NoError(err)

	pathB, dbB := testutil.NewIMessageChatDB(t)
	_, err = dbB.ExecContext(t.Context(), `UPDATE handle SET id = 'other@example.test';
		INSERT INTO message (guid, date, text, attributedBody) VALUES ('guid-b', 710000000, NULL, ?)`, []byte("invalid blob"))
	require.NoError(err)
	clientB, err := NewClient(t.Context(), pathB)
	require.NoError(err)
	t.Cleanup(func() { _ = clientB.Close() })

	summary, err := clientB.Import(t.Context(), st, src.ID)
	require.ErrorIs(err, ErrSourceIdentityMismatch)
	assert.Zero(summary.BodiesUndecoded)
	assert.Zero(summary.MessagesUpdated)

	body, err := st.GetMessageBodyText(t.Context(), origID)
	require.NoError(err)
	assert.Equal("original message from database A", body)
	afterRaw, err := st.GetMessageRaw(origID)
	require.NoError(err)
	assert.Equal(origRaw, afterRaw)
}

func TestImportRefusesDifferentDatabaseBeforeAnyWrite(t *testing.T) {
	t.Run("collision on later page writes nothing", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (2, 'guid-a-2', 700000000, 'archive row 2')`)
		require.NoError(err)
		clientA, err := NewClient(t.Context(), pathA)
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		_, err = clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)

		pathB, dbB := testutil.NewIMessageChatDB(t)
		_, err = dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'guid-b-1', 700000000, 'new row from B'),
			(2, 'guid-b-2', 700000001, 'colliding row from B')`)
		require.NoError(err)
		clientB, err := NewClient(t.Context(), pathB)
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })
		clientB.pageSize = 1

		summary, err := clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(2), mismatch.ROWID)
		assert.Equal("guid-a-2", mismatch.ArchivedGUID)
		assert.Equal("guid-b-2", mismatch.IncomingGUID)
		assert.Zero(summary.MessagesAdded)
		assert.Zero(summary.MessagesUpdated)

		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
		assert.Equal(1, count, "ROWID 1 from database B must not be written before the collision is detected")
	})

	t.Run("diverged clone refuses before editing shared prefix", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'shared-1', 700000000, 'original shared text'),
			(2, 'guid-a-2', 700000001, 'database A row 2')`)
		require.NoError(err)
		clientA, err := NewClient(t.Context(), pathA)
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		_, err = clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)

		pathB, dbB := testutil.NewIMessageChatDB(t)
		_, err = dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'shared-1', 700000000, 'edited in clone B'),
			(2, 'guid-b-2', 700000001, 'database B row 2')`)
		require.NoError(err)
		clientB, err := NewClient(t.Context(), pathB)
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })
		clientB.pageSize = 1

		summary, err := clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(2), mismatch.ROWID)
		assert.Equal("guid-a-2", mismatch.ArchivedGUID)
		assert.Equal("guid-b-2", mismatch.IncomingGUID)
		assert.Zero(summary.MessagesUpdated)

		var row1ID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '1'`), src.ID).Scan(&row1ID))
		body, err := st.GetMessageBodyText(t.Context(), row1ID)
		require.NoError(err)
		assert.Equal("original shared text", body)
	})

	t.Run("restored older backup diverging before archive end writes nothing", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 20; i++ {
			_, err := dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-%d", i), 700000000+i, fmt.Sprintf("newer text %d", i))
			require.NoError(err)
		}
		clientA, err := NewClient(t.Context(), pathA)
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		_, err = clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)

		// Backup B shares rows 1..10 (with older text on row 3), diverges at 11..13,
		// and does not contain the archive's newest rows (16..20).
		pathB, dbB := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 10; i++ {
			text := fmt.Sprintf("newer text %d", i)
			if i == 3 {
				text = "older text from backup"
			}
			_, err := dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-%d", i), 700000000+i, text)
			require.NoError(err)
		}
		for i := 11; i <= 13; i++ {
			_, err := dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-backup-%d", i), 700000000+i, fmt.Sprintf("backup text %d", i))
			require.NoError(err)
		}
		clientB, err := NewClient(t.Context(), pathB)
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })
		clientB.pageSize = 3

		summary, err := clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(11), mismatch.ROWID)
		assert.Equal("guid-11", mismatch.ArchivedGUID)
		assert.Equal("guid-backup-11", mismatch.IncomingGUID)
		assert.Zero(summary.MessagesUpdated)

		var row3ID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '3'`), src.ID).Scan(&row3ID))
		body, err := st.GetMessageBodyText(t.Context(), row3ID)
		require.NoError(err)
		assert.Equal("newer text 3", body)
	})

	t.Run("disjoint ROWIDs from another database are refused", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (1, 'guid-a-1', 700000000, 'from A')`)
		require.NoError(err)
		clientA, err := NewClient(t.Context(), pathA)
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		_, err = clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)

		pathB, dbB := testutil.NewIMessageChatDB(t)
		_, err = dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (10, 'guid-b-10', 710000000, 'from B')`)
		require.NoError(err)
		clientB, err := NewClient(t.Context(), pathB)
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })

		summary, err := clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		dbErr, ok := errors.AsType[*SourceDatabaseMismatchError](err)
		require.True(ok)
		assert.Equal(int64(1), dbErr.ExpectedROWID)
		assert.Equal("guid-a-1", dbErr.ExpectedGUID)
		assert.Equal(int64(10), dbErr.ActualROWID)
		assert.Equal("guid-b-10", dbErr.ActualGUID)
		assert.Zero(summary.MessagesAdded)

		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
		assert.Equal(1, count)
	})

	t.Run("filtered import binds database origin in cursor", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		oldDate := timeToAppleTimestamp(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), false)
		newDate := timeToAppleTimestamp(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), false)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES
			(1, 'guid-a-1', ?, 'old A'),
			(2, 'guid-a-2', ?, 'new A')`, oldDate, newDate)
		require.NoError(err)
		clientA, err := NewClient(t.Context(), pathA, WithAfterDate(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)))
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		first, err := clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)
		assert.Equal(1, first.MessagesAdded)

		// DB B only has ROWID 1 (not archived because of --after), yet its origin differs from DB A's bound cursor.
		pathB, dbB := testutil.NewIMessageChatDB(t)
		_, err = dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (1, 'guid-b-1', ?, 'old B')`, oldDate)
		require.NoError(err)
		clientB, err := NewClient(t.Context(), pathB)
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })

		_, err = clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(1), mismatch.ROWID)
		assert.Equal("guid-a-1", mismatch.ArchivedGUID)
		assert.Equal("guid-b-1", mismatch.IncomingGUID)

		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
		assert.Equal(1, count)
	})

	t.Run("middle row GUID mismatch stops before overwriting", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		path, db := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 20; i++ {
			_, err := db.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-%d", i), 700000000+i, fmt.Sprintf("original %d", i))
			require.NoError(err)
		}
		client, err := NewClient(t.Context(), path)
		require.NoError(err)
		t.Cleanup(func() { _ = client.Close() })
		client.pageSize = 3

		_, err = client.Import(t.Context(), st, src.ID)
		require.NoError(err)

		// Boundary rows (1..5 and 16..20) still match, an earlier page (row 3) has
		// older text, and an interior row (row 8) is reassigned to a different GUID.
		// Preflight must stop before page 1 overwrites row 3.
		_, err = db.ExecContext(t.Context(), `
			UPDATE message SET text = 'older text from diverged db' WHERE ROWID = 3;
			UPDATE message SET guid = 'reassigned-8', text = 'overwritten 8' WHERE ROWID = 8`)
		require.NoError(err)

		summary, err := client.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(8), mismatch.ROWID)
		assert.Equal("guid-8", mismatch.ArchivedGUID)
		assert.Equal("reassigned-8", mismatch.IncomingGUID)
		assert.Zero(summary.MessagesUpdated)

		var row3ID, row8ID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '3'`), src.ID).Scan(&row3ID))
		body3, err := st.GetMessageBodyText(t.Context(), row3ID)
		require.NoError(err)
		assert.Equal("original 3", body3, "earlier page must not be overwritten before a later-page mismatch")

		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '8'`), src.ID).Scan(&row8ID))
		body8, err := st.GetMessageBodyText(t.Context(), row8ID)
		require.NoError(err)
		assert.Equal("original 8", body8)
	})

	t.Run("diverged backup with --after refuses conflict outside date filter", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		oldDate := timeToAppleTimestamp(time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC), false)
		newDate := timeToAppleTimestamp(time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), false)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 10; i++ {
			date := oldDate
			if i >= 6 {
				date = newDate
			}
			_, err := dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-%d", i), date, fmt.Sprintf("newer text %d", i))
			require.NoError(err)
		}
		clientA, err := NewClient(t.Context(), pathA)
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		_, err = clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)

		// Diverged backup keeps ROWID 1 (bound origin) and 6..10 matching in GUID,
		// has older text on ROWID 7 inside the --after window, and reassigns ROWID 4
		// outside the --after window.
		pathB, dbB := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 10; i++ {
			date := oldDate
			guid := fmt.Sprintf("guid-%d", i)
			text := fmt.Sprintf("newer text %d", i)
			if i >= 6 {
				date = newDate
			}
			if i == 4 {
				guid = "guid-backup-4"
				text = "unrelated old message"
			}
			if i == 7 {
				text = "older text from backup"
			}
			_, err := dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, guid, date, text)
			require.NoError(err)
		}
		clientB, err := NewClient(t.Context(), pathB, WithAfterDate(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)))
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })

		summary, err := clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(4), mismatch.ROWID)
		assert.Equal("guid-4", mismatch.ArchivedGUID)
		assert.Equal("guid-backup-4", mismatch.IncomingGUID)
		assert.Zero(summary.MessagesUpdated)

		var row7ID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '7'`), src.ID).Scan(&row7ID))
		body7, err := st.GetMessageBodyText(t.Context(), row7ID)
		require.NoError(err)
		assert.Equal("newer text 7", body7, "conflict outside --after window must stop before overwriting rows inside it")
	})

	t.Run("resumed import after manual advance refuses conflict below resume ROWID", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(err)

		pathA, dbA := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 10; i++ {
			_, err := dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-%d", i), 700000000+i, fmt.Sprintf("newer text %d", i))
			require.NoError(err)
		}
		clientA, err := NewClient(t.Context(), pathA)
		require.NoError(err)
		t.Cleanup(func() { _ = clientA.Close() })
		_, err = clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)

		// Save a scheduled cursor at ROWID 10, then manually import newer rows 11..15
		// (manual imports preserve the scheduled cursor at ROWID 10).
		require.NoError(st.UpdateSourceSyncState(t.Context(), src.ID,
			`{"version":3,"full_read_day":"2026-12-07","rowid":10,"guid":"guid-10","first_rowid":1,"first_guid":"guid-1"}`))
		for i := 11; i <= 15; i++ {
			_, err := dbA.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, fmt.Sprintf("guid-%d", i), 700000000+i, fmt.Sprintf("newer text %d", i))
			require.NoError(err)
		}
		manualSum, err := clientA.Import(t.Context(), st, src.ID)
		require.NoError(err)
		assert.Equal(5, manualSum.MessagesAdded)

		// Diverged backup keeps ROWID 1 and ROWID 10 matching cursor anchors, has a
		// conflicting GUID at ROWID 5 (below the resume cursor), and carries older
		// text on ROWID 12 (above the resume cursor).
		pathB, dbB := testutil.NewIMessageChatDB(t)
		for i := 1; i <= 15; i++ {
			guid := fmt.Sprintf("guid-%d", i)
			text := fmt.Sprintf("newer text %d", i)
			if i == 5 {
				guid = "guid-backup-5"
				text = "unrelated backup message"
			}
			if i == 12 {
				text = "older text from backup"
			}
			_, err := dbB.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
				i, guid, 700000000+i, text)
			require.NoError(err)
		}
		clientB, err := NewClient(t.Context(), pathB)
		require.NoError(err)
		t.Cleanup(func() { _ = clientB.Close() })
		clientB.pageSize = 3
		clientB.ResumeAfter(t.Context(), 10, "guid-10")

		summary, err := clientB.Import(t.Context(), st, src.ID)
		require.ErrorIs(err, ErrSourceIdentityMismatch)
		mismatch, ok := errors.AsType[*MessageIdentityMismatchError](err)
		require.True(ok)
		assert.Equal(int64(5), mismatch.ROWID)
		assert.Equal("guid-5", mismatch.ArchivedGUID)
		assert.Equal("guid-backup-5", mismatch.IncomingGUID)
		assert.Zero(summary.MessagesUpdated)

		var row12ID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '12'`), src.ID).Scan(&row12ID))
		body12, err := st.GetMessageBodyText(t.Context(), row12ID)
		require.NoError(err)
		assert.Equal("newer text 12", body12, "conflict below resume ROWID must stop before overwriting rows above it")
	})
}

func TestImportAfterFilterSurvivesBoundaryDeletions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	oldDate := timeToAppleTimestamp(time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), false)
	midDate := timeToAppleTimestamp(time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC), false)
	newDate := timeToAppleTimestamp(time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC), false)

	path, db := testutil.NewIMessageChatDB(t)
	for i := 1; i <= 9; i++ {
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
			i, fmt.Sprintf("guid-%d", i), oldDate, fmt.Sprintf("old %d", i))
		require.NoError(err)
	}
	for i := 10; i <= 25; i++ {
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
			i, fmt.Sprintf("guid-%d", i), midDate, fmt.Sprintf("mid %d", i))
		require.NoError(err)
	}
	for i := 26; i <= 30; i++ {
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
			i, fmt.Sprintf("guid-%d", i), newDate, fmt.Sprintf("new %d", i))
		require.NoError(err)
	}

	// Import only the 2024 slice (rows 10..25); cursor binds origin ROWID 1.
	firstClient, err := NewClient(t.Context(), path,
		WithAfterDate(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)),
		WithBeforeDate(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
	)
	require.NoError(err)
	t.Cleanup(func() { _ = firstClient.Close() })
	firstSum, err := firstClient.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(16, firstSum.MessagesAdded)

	// Delete the saved origin (row 1) and both ends of the archived slice (rows 10..14
	// and 21..25). Unarchived rows (2..9 and 26..30) now occupy both ends of chat.db,
	// while archived rows 15..20 survive in the interior.
	_, err = db.ExecContext(t.Context(), `DELETE FROM message WHERE ROWID = 1 OR ROWID BETWEEN 10 AND 14 OR ROWID BETWEEN 21 AND 25`)
	require.NoError(err)

	// A later --after import scans only unarchived rows 26..30, yet must recognize
	// the original database through surviving interior archived rows 15..20.
	nextClient, err := NewClient(t.Context(), path, WithAfterDate(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)))
	require.NoError(err)
	t.Cleanup(func() { _ = nextClient.Close() })
	nextClient.pageSize = 4

	nextSum, err := nextClient.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(5, nextSum.MessagesAdded)

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
	assert.Equal(21, count)
}

func TestImportAllowsSameDatabaseAfterDeletions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	path, db := testutil.NewIMessageChatDB(t)
	for i := 1; i <= 15; i++ {
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (ROWID, guid, date, text) VALUES (?, ?, ?, ?)`,
			i, fmt.Sprintf("guid-%d", i), 700000000+i, fmt.Sprintf("msg %d", i))
		require.NoError(err)
	}
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(15, first.MessagesAdded)

	// Delete both the oldest 5 and newest 5 messages from the same chat.db, edit one
	// surviving middle row, and append a new message.
	_, err = db.ExecContext(t.Context(), `
		DELETE FROM message WHERE ROWID <= 5 OR ROWID >= 11;
		UPDATE message SET text = 'edited 8' WHERE ROWID = 8;
		INSERT INTO message (ROWID, guid, date, text) VALUES (16, 'guid-16', 700000016, 'msg 16')`)
	require.NoError(err)

	second, err := client.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(1, second.MessagesAdded)
	assert.Equal(1, second.MessagesUpdated)
	assert.Equal(int64(6), second.FirstROWID)
	assert.Equal("guid-6", second.FirstGUID)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&total))
	assert.Equal(16, total)

	var row8ID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = '8'`), src.ID).Scan(&row8ID))
	body, err := st.GetMessageBodyText(t.Context(), row8ID)
	require.NoError(err)
	assert.Equal("edited 8", body)
}

func TestImportEmptyChatDBPreservesArchiveAndCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	pathA, dbA := testutil.NewIMessageChatDB(t)
	_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-a', 700000000, 'from A')`)
	require.NoError(err)
	clientA, err := NewClient(t.Context(), pathA)
	require.NoError(err)
	t.Cleanup(func() { _ = clientA.Close() })
	_, err = clientA.Import(t.Context(), st, src.ID)
	require.NoError(err)

	beforeSrc, err := st.GetSourceByIDContext(t.Context(), src.ID)
	require.NoError(err)
	require.True(beforeSrc.SyncCursor.Valid)

	emptyPath, _ := testutil.NewIMessageChatDB(t)
	emptyClient, err := NewClient(t.Context(), emptyPath)
	require.NoError(err)
	t.Cleanup(func() { _ = emptyClient.Close() })
	emptySum, err := emptyClient.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Zero(emptySum.MessagesImported)

	afterSrc, err := st.GetSourceByIDContext(t.Context(), src.ID)
	require.NoError(err)
	assert.Equal(beforeSrc.SyncCursor, afterSrc.SyncCursor)

	// A different non-empty database is still refused afterwards.
	pathB, dbB := testutil.NewIMessageChatDB(t)
	_, err = dbB.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-b', 710000000, 'from B')`)
	require.NoError(err)
	clientB, err := NewClient(t.Context(), pathB)
	require.NoError(err)
	t.Cleanup(func() { _ = clientB.Close() })
	_, err = clientB.Import(t.Context(), st, src.ID)
	require.ErrorIs(err, ErrSourceIdentityMismatch)
}

func TestImportRejectsUnsupportedFutureCursorVersion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncState(t.Context(), src.ID, `{"version":4,"first_rowid":1,"first_guid":"guid-a"}`))

	path, db := testutil.NewIMessageChatDB(t)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-a', 700000000, 'from A')`)
	require.NoError(err)
	client, err := NewClient(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	_, err = client.Import(t.Context(), st, src.ID)
	require.ErrorContains(err, "unsupported iMessage cursor version 4")

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
	assert.Zero(count)
}

func TestImportRefusesLegacyArchiveWithoutCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(err)

	pathA, dbA := testutil.NewIMessageChatDB(t)
	_, err = dbA.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-a', 700000000, 'legacy archived')`)
	require.NoError(err)
	clientA, err := NewClient(t.Context(), pathA)
	require.NoError(err)
	t.Cleanup(func() { _ = clientA.Close() })
	_, err = clientA.Import(t.Context(), st, src.ID)
	require.NoError(err)

	// Simulate an archive created by an older version with no sync_cursor.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET sync_cursor = NULL WHERE id = ?`), src.ID)
	require.NoError(err)

	pathB, dbB := testutil.NewIMessageChatDB(t)
	_, err = dbB.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('guid-b', 710000000, 'different db')`)
	require.NoError(err)
	clientB, err := NewClient(t.Context(), pathB)
	require.NoError(err)
	t.Cleanup(func() { _ = clientB.Close() })

	_, err = clientB.Import(t.Context(), st, src.ID)
	require.ErrorIs(err, ErrSourceIdentityMismatch)

	var stored map[string]store.StoredMessage
	stored, err = st.StoredMessagesContext(t.Context(), src.ID, rawFormatIMessage, []string{"1"})
	require.NoError(err)
	require.Contains(stored, "1")
	body, err := st.GetMessageBodyText(t.Context(), stored["1"].ID)
	require.NoError(err)
	assert.Equal("legacy archived", body)
}
