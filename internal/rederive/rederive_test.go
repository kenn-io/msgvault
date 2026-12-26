package rederive

import (
	"context"
	"database/sql"
	"go.kenn.io/msgvault/internal/search"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestLedgerKeyIsPerSourceAndVersion(t *testing.T) {
	assert := assert.New(t)
	assert.Equal("rederive:beeper:instagramgo:v1", LedgerKey("beeper", "instagramgo", "v1"))
	// One account healing must not mark another as done, and a version bump
	// must make an already-healed source stale again.
	assert.NotEqual(LedgerKey("beeper", "instagramgo", "v1"), LedgerKey("beeper", "whatsapp", "v1"))
	assert.NotEqual(LedgerKey("beeper", "instagramgo", "v1"), LedgerKey("beeper", "instagramgo", "v2"))
}

func TestRegisterRejectsDuplicates(t *testing.T) {
	assert := assert.New(t)
	noop := func(context.Context, *store.Store, int64, func(string)) (*Summary, error) { return &Summary{}, nil }
	Register("test-dup", "v1", noop)
	t.Cleanup(func() { delete(registry, "test-dup") })
	// A silently shadowed pass would leave archives unrepaired with no signal.
	assert.Panics(func() { Register("test-dup", "v1", noop) })
}

func TestSummaryAddAccumulates(t *testing.T) {
	assert := assert.New(t)
	total := &Summary{}
	total.Add(&Summary{MessagesScanned: 3, MessageMetadataRewritten: 2, BodiesRewritten: 2, Errors: 1})
	total.Add(&Summary{MessagesScanned: 4, MessageMetadataRewritten: 1, AttachmentsTagged: 5, Undecodable: 1})
	total.Add(nil)
	assert.Equal(int64(7), total.MessagesScanned)
	assert.Equal(int64(3), total.MessageMetadataRewritten)
	assert.Equal(int64(2), total.BodiesRewritten)
	assert.Equal(int64(5), total.AttachmentsTagged)
	assert.Equal(int64(1), total.Undecodable)
	assert.Equal(int64(1), total.Errors)
}

// TestRunIfStaleRecordsAndSkips covers the gate that keeps a healed archive
// from re-deriving on every sync, and the retry left behind by a failed pass.
func TestRunIfStaleRecordsAndSkips(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	beforeRevision := derivedDataRevision(t, st)
	calls := 0
	Register("test-gate", "v1", func(context.Context, *store.Store, int64, func(string)) (*Summary, error) {
		calls++
		return &Summary{MessagesScanned: 10}, nil
	})
	t.Cleanup(func() { delete(registry, "test-gate") })

	sum, ran, err := RunIfStale(t.Context(), st, "test-gate", "acct", 1, nil)
	require.NoError(err)
	require.True(ran)
	require.NotNil(sum)
	assert.Equal(int64(10), sum.MessagesScanned)
	assert.Equal(1, calls)
	assert.Equal(beforeRevision+1, derivedDataRevision(t, st),
		"a sync-triggered repair must invalidate the analytics cache")

	_, ran, err = RunIfStale(t.Context(), st, "test-gate", "acct", 1, nil)
	require.NoError(err)
	assert.False(ran, "an already-recorded pass must not run again")
	assert.Equal(1, calls)
	assert.Equal(beforeRevision+1, derivedDataRevision(t, st),
		"skipping an applied pass must not invalidate the cache again")

	// A different account of the same type is tracked separately.
	_, ran, err = RunIfStale(t.Context(), st, "test-gate", "other", 2, nil)
	require.NoError(err)
	assert.True(ran)
	assert.Equal(2, calls)
	assert.Equal(beforeRevision+2, derivedDataRevision(t, st),
		"each completed source repair must advance cache freshness")
}

func TestRunIfStaleEmptyPassRecordsWithoutAdvancingRevision(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	beforeRevision := derivedDataRevision(t, st)
	calls := 0
	Register("test-empty", "v1", func(context.Context, *store.Store, int64, func(string)) (*Summary, error) {
		calls++
		return &Summary{}, nil
	})
	t.Cleanup(func() { delete(registry, "test-empty") })

	sum, ran, err := RunIfStale(t.Context(), st, "test-empty", "acct", 1, nil)
	require.NoError(err)
	require.True(ran)
	require.NotNil(sum)
	assert.Zero(sum.MessagesScanned)
	assert.Equal(1, calls)
	assert.Equal(beforeRevision, derivedDataRevision(t, st),
		"an empty source has no derived rows that could stale the analytics cache")

	applied, err := st.IsMigrationApplied(LedgerKey("test-empty", "acct", "v1"))
	require.NoError(err)
	assert.True(applied, "an empty successful pass must still be recorded")

	_, ran, err = RunIfStale(t.Context(), st, "test-empty", "acct", 1, nil)
	require.NoError(err)
	assert.False(ran, "the recorded empty pass must not repeat on every sync")
	assert.Equal(1, calls)
}

func TestRunIfStaleRetriesSummaryErrorsWithoutRecordingLedger(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	beforeRevision := derivedDataRevision(t, st)
	calls := 0
	Register("test-partial", "v1", func(context.Context, *store.Store, int64, func(string)) (*Summary, error) {
		calls++
		return &Summary{MessagesScanned: 3, Errors: 1}, nil
	})
	t.Cleanup(func() { delete(registry, "test-partial") })

	sum, ran, err := RunIfStale(t.Context(), st, "test-partial", "acct", 1, nil)
	require.NoError(err)
	require.True(ran)
	require.NotNil(sum)
	assert.Equal(int64(1), sum.Errors)

	applied, err := st.IsMigrationApplied(LedgerKey("test-partial", "acct", "v1"))
	require.NoError(err)
	assert.False(applied, "a pass with row-level errors must remain retryable")
	assert.Equal(beforeRevision+1, derivedDataRevision(t, st),
		"partial writes must still invalidate the analytics cache")

	_, ran, err = RunIfStale(t.Context(), st, "test-partial", "acct", 1, nil)
	require.NoError(err)
	assert.True(ran, "the next sync must retry an incomplete pass")
	assert.Equal(2, calls)
	assert.Equal(beforeRevision+2, derivedDataRevision(t, st))
}

// TestRunRecordsSoASyncDoesNotRepeatIt covers the on-demand path: it runs even
// when the ledger already holds the pass, but still records it, so repairing by
// hand does not leave the next sync re-scanning a current archive.
func TestRunRecordsSoASyncDoesNotRepeatIt(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	beforeRevision := derivedDataRevision(t, st)
	calls := 0
	Register("test-run", "v1", func(context.Context, *store.Store, int64, func(string)) (*Summary, error) {
		calls++
		return &Summary{MessagesScanned: 7}, nil
	})
	t.Cleanup(func() { delete(registry, "test-run") })

	sum, err := Run(t.Context(), st, "test-run", "acct", 1, nil)
	require.NoError(err)
	assert.Equal(int64(7), sum.MessagesScanned)
	assert.Equal(1, calls)
	assert.Equal(beforeRevision+1, derivedDataRevision(t, st),
		"an on-demand repair must invalidate the analytics cache")

	// A later sync sees the archive as current.
	_, ran, err := RunIfStale(t.Context(), st, "test-run", "acct", 1, nil)
	require.NoError(err)
	assert.False(ran, "an on-demand repair must record the ledger")
	assert.Equal(1, calls)
	assert.Equal(beforeRevision+1, derivedDataRevision(t, st))

	// Asking again by hand still re-runs: that is the point of the escape hatch.
	_, err = Run(t.Context(), st, "test-run", "acct", 1, nil)
	require.NoError(err)
	assert.Equal(2, calls)
	assert.Equal(beforeRevision+2, derivedDataRevision(t, st))
}

func derivedDataRevision(t *testing.T, st *store.Store) int64 {
	t.Helper()
	var revision int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT COALESCE(CAST((
			SELECT value FROM archive_metadata WHERE key = 'derived_data_revision'
		) AS BIGINT), 0)
	`).Scan(&revision))
	return revision
}

// Every sync heals first, so an email archived before email linkage existed
// is picked up without a repair-derived run. The store owns what repair derives.
func TestHealRepairsPendingEmailLinkage(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("imap", "heal@example.test")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Heal")
	require.NoError(err)
	id, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "mail", MessageType: "email"},
	})
	require.NoError(err)
	Heal(t.Context(), slog.Default(), st, src)
	var outcome string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT email_linkage_outcome FROM messages WHERE id = ?`), id).Scan(&outcome))
	assert.NotEqual(t, "pending", outcome)
}

func TestHealICSNames(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("ics", "archive")
	require.NoError(t, err)
	items, err := store.PrepareICalendar([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nDTSTAMP:20270101T000000Z\r\nUID:class\r\nDTSTART:20270105T150000Z\r\nATTENDEE;CN=Wintergreen:mailto:guest@example.org\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	require.NoError(t, err)
	_, err = st.PersistICalendarContext(ctx, src.ID, items)
	require.NoError(t, err)
	rows, err := st.ScanArchivedRawMessagesContext(ctx, src.ID, "ics", 0, 2)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, st.RepairMessageBodyContext(ctx, rows[0].MessageID, sql.NullString{}, sql.NullString{}))
	for _, want := range []int{0, 1} {
		if want == 1 {
			Heal(ctx, slog.Default(), st, src)
		}
		_, total, err := st.SearchMessagesQueryContext(ctx, search.Parse("Wintergreen"), 0, 10)
		require.NoError(t, err)
		assert.EqualValues(t, want, total)
	}
}

func TestHealCalDAVAfterICSTextV1(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("caldav", "archive")
	require.NoError(t, err)
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nDTSTAMP:20270101T000000Z\r\nUID:class\r\nDTSTART:20270105T150000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	items, err := store.PrepareCalendarResource(raw, "UTC")
	require.NoError(t, err)
	_, err = st.PersistICalendarContext(ctx, src.ID, items)
	require.NoError(t, err)
	rows, err := st.ScanArchivedRawMessagesContext(ctx, src.ID, "ics", 0, 2)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	id := rows[0].MessageID
	old := sql.NullString{String: "When: 2027-01-05 15:00", Valid: true}
	require.NoError(t, st.RepairMessageBodyContext(ctx, id, old, sql.NullString{}))
	require.NoError(t, st.MarkMigrationApplied(LedgerKey(src.SourceType, src.Identifier, "ics-text-v1")))

	Heal(ctx, slog.Default(), st, src)
	body, err := st.GetMessageBodyText(ctx, id)
	require.NoError(t, err)
	assert.Contains(t, body, "When: 2027-01-05 15:00 UTC")
}

func TestRepairCalDAVFloatingDuration(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("caldav", "archive")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncConfig(ctx, src.ID, `{"time_zone":"America/New_York"}`))
	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nDTSTAMP:20270101T000000Z\r\nUID:class\r\nDTSTART:20270313T120000\r\nDURATION:PT24H\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	items, err := store.PrepareCalendarResource(raw, "America/New_York")
	require.NoError(t, err)
	_, err = st.PersistICalendarContext(ctx, src.ID, items)
	require.NoError(t, err)
	sum, err := icsText(ctx, st, src.ID, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, sum.MessagesScanned)
	assert.Zero(t, sum.BodiesRewritten)
}

func TestICSTextContinuesAfterCorruptPayload(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("ics", "archive")
	require.NoError(t, err)
	for _, uid := range []string{"broken", "readable"} {
		items, err := store.PrepareICalendar([]byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nDTSTAMP:20270101T000000Z\r\nUID:" + uid + "\r\nDTSTART:20270105T150000Z\r\nSUMMARY:Workshop\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
		require.NoError(t, err)
		_, err = st.PersistICalendarContext(ctx, src.ID, items)
		require.NoError(t, err)
	}
	rows, err := st.ScanArchivedRawMessagesContext(ctx, src.ID, "ics", 0, 2)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE message_raw SET raw_data = ?, compression = 'zlib' WHERE message_id = ?"), []byte("invalid zlib"), rows[0].MessageID)
	require.NoError(t, err)
	require.NoError(t, st.RepairMessageBodyContext(ctx, rows[1].MessageID, sql.NullString{}, sql.NullString{}))

	sum, err := icsText(ctx, st, src.ID, nil)
	require.NoError(t, err)
	assert.EqualValues(t, 1, sum.Undecodable)
	assert.EqualValues(t, 1, sum.BodiesRewritten)
}
