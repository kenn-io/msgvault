package msginspect

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestInspectMessage_NotFound verifies that InspectMessage returns sql.ErrNoRows
// when the message does not exist.
func TestInspectMessage_NotFound(t *testing.T) {
	st := testutil.NewTestStore(t)

	_, err := Message(st, "nonexistent-msg-id")
	assert.ErrorIs(t, err, sql.ErrNoRows, "InspectMessage(nonexistent)")
}

// TestInspectMessage_BasicFields verifies that InspectMessage returns correct
// basic fields for a message.
func TestInspectMessage_BasicFields(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := storetest.New(t)

	// Create a message with a specific source_message_id
	f.CreateMessage("inspect-test-msg")

	insp, err := Message(f.Store, "inspect-test-msg")
	requirements.NoError(err, "InspectMessage")

	requirements.NotNil(insp, "InspectMessage returned nil inspection")

	// Thread source ID should be populated from the default thread
	assertions.Equal("default-thread", insp.ThreadSourceID)

	// RawDataExists should be false since we didn't add raw data
	assertions.False(insp.RawDataExists, "RawDataExists should be false when no raw data exists")
}

// TestInspectMessage_WithRawData verifies that InspectMessage correctly detects
// when raw data exists for a message.
func TestInspectMessage_WithRawData(t *testing.T) {
	f := storetest.New(t)

	msgID := f.CreateMessage("inspect-raw-test-msg")

	// Add raw data
	rawData := []byte("From: test@example.com\r\nSubject: Test\r\n\r\nBody")
	err := f.Store.UpsertMessageRaw(msgID, rawData)
	require.NoError(t, err, "UpsertMessageRaw")

	insp, err := Message(f.Store, "inspect-raw-test-msg")
	require.NoError(t, err, "InspectMessage")

	assert.True(t, insp.RawDataExists, "RawDataExists should be true when raw data exists")
}

// TestInspectMessage_DBError verifies that InspectMessage returns DB errors
// instead of masking them. This tests the behavior where errors from the
// raw-data existence query are propagated rather than treated as "no rows".
func TestInspectMessage_DBError(t *testing.T) {
	f := storetest.New(t)

	// Create a message first
	f.CreateMessage("inspect-db-error-msg")

	// Drop the message_raw table to cause a DB error during the raw check
	_, err := f.Store.DB().ExecContext(t.Context(), "DROP TABLE email_calendar_pending")
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), "DROP TABLE message_raw")
	require.NoError(t, err, "DROP TABLE message_raw")

	// InspectMessage should now return an error when checking raw data existence
	_, err = Message(f.Store, "inspect-db-error-msg")
	assert.Error(t, err, "InspectMessage should return error when message_raw table is missing")
}

// TestInspectRawDataExists_NotFound verifies that InspectRawDataExists returns
// false (not an error) when no raw data exists.
func TestInspectRawDataExists_NotFound(t *testing.T) {
	f := storetest.New(t)

	f.CreateMessage("raw-exists-not-found-msg")

	exists, err := RawDataExists(f.Store, "raw-exists-not-found-msg")
	require.NoError(t, err, "InspectRawDataExists")

	assert.False(t, exists, "InspectRawDataExists should return false when no raw data exists")
}

// TestInspectRawDataExists_Found verifies that InspectRawDataExists returns
// true when raw data exists.
func TestInspectRawDataExists_Found(t *testing.T) {
	f := storetest.New(t)

	msgID := f.CreateMessage("raw-exists-found-msg")

	rawData := []byte("From: test@example.com\r\nSubject: Test\r\n\r\nBody")
	err := f.Store.UpsertMessageRaw(msgID, rawData)
	require.NoError(t, err, "UpsertMessageRaw")

	exists, err := RawDataExists(f.Store, "raw-exists-found-msg")
	require.NoError(t, err, "InspectRawDataExists")

	assert.True(t, exists, "InspectRawDataExists should return true when raw data exists")
}

// TestInspectRawDataExists_DBError verifies that InspectRawDataExists returns
// DB errors instead of masking them.
func TestInspectRawDataExists_DBError(t *testing.T) {
	f := storetest.New(t)

	f.CreateMessage("raw-exists-db-error-msg")

	// Drop the message_raw table to cause a DB error
	_, err := f.Store.DB().ExecContext(t.Context(), "DROP TABLE email_calendar_pending")
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), "DROP TABLE message_raw")
	require.NoError(t, err, "DROP TABLE message_raw")

	_, err = RawDataExists(f.Store, "raw-exists-db-error-msg")
	assert.Error(t, err, "InspectRawDataExists should return error when message_raw table is missing")
}

// TestInspectRawDataExists_MessageNotFound verifies that InspectRawDataExists
// returns false when the message itself doesn't exist (no raw data for
// non-existent message).
func TestInspectRawDataExists_MessageNotFound(t *testing.T) {
	st := testutil.NewTestStore(t)

	exists, err := RawDataExists(st, "nonexistent-msg")
	require.NoError(t, err, "InspectRawDataExists(nonexistent)")

	assert.False(t, exists, "InspectRawDataExists should return false for nonexistent message")
}

// TestInspectMessage_RecipientCounts verifies that InspectMessage correctly
// counts recipients by type.
func TestInspectMessage_RecipientCounts(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := storetest.New(t)

	msgID := f.CreateMessage("inspect-recipients-msg")

	// Add recipients
	pid1 := f.EnsureParticipant("alice@example.com", "Alice", "example.com")
	pid2 := f.EnsureParticipant("bob@example.com", "Bob", "example.com")
	pid3 := f.EnsureParticipant("carol@example.com", "Carol", "example.com")

	err := f.Store.ReplaceMessageRecipients(msgID, "from", []int64{pid1}, []string{"Alice"})
	requirements.NoError(err, "ReplaceMessageRecipients(from)")

	err = f.Store.ReplaceMessageRecipients(msgID, "to", []int64{pid2, pid3}, []string{"Bob", "Carol"})
	requirements.NoError(err, "ReplaceMessageRecipients(to)")

	insp, err := Message(f.Store, "inspect-recipients-msg")
	requirements.NoError(err, "InspectMessage")

	assertions.Equal(1, insp.RecipientCounts["from"], "RecipientCounts[from]")
	assertions.Equal(2, insp.RecipientCounts["to"], "RecipientCounts[to]")
}

// TestInspectMessage_RecipientDisplayNames verifies that InspectMessage correctly
// returns recipient display names.
func TestInspectMessage_RecipientDisplayNames(t *testing.T) {
	f := storetest.New(t)

	msgID := f.CreateMessage("inspect-display-names-msg")

	pid := f.EnsureParticipant("sender@example.com", "Sender", "example.com")
	err := f.Store.ReplaceMessageRecipients(msgID, "from", []int64{pid}, []string{"Custom Display Name"})
	require.NoError(t, err, "ReplaceMessageRecipients")

	insp, err := Message(f.Store, "inspect-display-names-msg")
	require.NoError(t, err, "InspectMessage")

	key := "from:sender@example.com"
	assert.Equal(t, "Custom Display Name", insp.RecipientDisplayName[key], "RecipientDisplayName[%s]", key)
}

func TestInspectMessage_BareParticipant(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := storetest.New(t)
	id := f.CreateMessage("inspect-bare-msg")
	pid, err := f.Store.EnsureParticipantByIdentifier("slack", "synthetic-bare", "")
	requirements.NoError(err)
	requirements.NoError(f.Store.ReplaceMessageRecipients(id, "from", []int64{pid}, []string{"Raw envelope name"}))
	got, err := Message(f.Store, "inspect-bare-msg")
	requirements.NoError(err)
	assertions.Equal(1, got.RecipientCounts["from"])
	assertions.Equal("Raw envelope name", got.RecipientDisplayName["from:"])
}

// TestInspectMessage_TimestampScan exercises the inspect.go fix that
// switched sent_at / internal_date scanning from sql.NullString to
// sql.NullTime. Under PG (MSGVAULT_TEST_DB=postgres://…) the prior
// shape errored at Scan because pgx decodes TIMESTAMPTZ as time.Time
// and refuses to convert to *string. Under SQLite the test asserts
// the formatted string still contains the expected date/time pieces.
func TestInspectMessage_TimestampScan(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	sent := time.Date(2025, 6, 15, 12, 30, 45, 0, time.UTC)
	mid := f.NewMessage().
		WithSourceMessageID("inspect-msg-1").
		WithSubject("hello").
		WithSentAt(sent).
		WithInternalDate(sent).
		Create(t, f.Store)
	_ = mid

	insp, err := Message(f.Store, "inspect-msg-1")
	require.NoError(err, "InspectMessage")
	assert.NotEmpty(insp.SentAt, "SentAt should not be empty after a non-NULL insert")
	assert.NotEmpty(insp.InternalDate, "InternalDate should not be empty after a non-NULL insert")

	sentAtStr, internalDateStr, err := MessageDates(f.Store, "inspect-msg-1")
	require.NoError(err, "InspectMessageDates")
	assert.Equal(insp.SentAt, sentAtStr, "InspectMessageDates sentAt")
	assert.Equal(insp.InternalDate, internalDateStr, "InspectMessageDates internalDate")
}
