package synctechsms

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestImportSMSOutgoingState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		states []SMSType
	}{
		{"progress", []SMSType{SMSTypeQueued, SMSTypeOutbox, SMSTypeSent, SMSTypeQueued, SMSTypeSent}},
		{"skip outbox", []SMSType{SMSTypeQueued, SMSTypeSent, SMSTypeOutbox}},
		{"latest first", []SMSType{SMSTypeSent, SMSTypeOutbox, SMSTypeQueued}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := storetest.New(t).Store
			imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
			dir := t.TempDir()
			const timestamp int64 = 1717214460123
			var id int64
			var strongest SMSType
			for step, state := range tc.states {
				writeSMSState(t, dir, timestamp, state, `_id="9"`)
				summary, err := imp.ImportPath(t.Context(), dir)
				require.NoError(t, err)
				if step == 0 {
					require.Len(t, summary.MessageIDs, 1)
					id = summary.MessageIDs[0]
					assert.Equal(t, 1, summary.SMSImported)
				} else {
					require.Zero(t, summary.SMSImported)
					for _, changed := range summary.MessageIDs {
						assert.Equal(t, id, changed)
					}
				}
				if strongest == 0 || (strongest == SMSTypeQueued && state == SMSTypeOutbox) || state == SMSTypeSent {
					strongest = state
				}
				detail, err := st.GetMessageContext(t.Context(), id)
				require.NoError(t, err)
				assert.Equal(t, stableID("sms", "+12025550101", unixMillis("1717214460123").String(), fmt.Sprint(tc.states[0]), "Shuttle arriving"), detail.SourceMessageID)
				rows, err := st.StoredMessagesContext(t.Context(), detail.SourceID, RawFormat, []string{detail.SourceMessageID})
				require.NoError(t, err)
				stored := rows[detail.SourceMessageID]
				assert.Equal(t, strongest == SMSTypeSent, stored.IsSent.Bool)
				var raw SMS
				require.NoError(t, json.Unmarshal(stored.Raw, &raw))
				assert.Equal(t, strongest, raw.Type)
			}

			writeSMSState(t, dir, timestamp+1, SMSTypeSent, `_id="10"`)
			summary, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			require.Equal(t, 1, summary.SMSImported)
			require.Len(t, summary.MessageIDs, 1)
			assert.NotEqual(t, id, summary.MessageIDs[0])
			assertMessageCount(t, st, 2)
		})
	}
}

func TestImportSMSOutgoingStateKeepsDistinctRecords(t *testing.T) {
	st, run := smsStateFixture(t)
	first := run(SMSTypeQueued, `sub_id="1" _id="9"`)
	second := run(SMSTypeQueued, `sub_id="2" _id="9"`)
	absent := run(SMSTypeQueued, `_id="9"`)
	for _, summary := range []ImportSummary{first, second, absent} {
		require.Equal(t, 1, summary.SMSImported)
		require.Len(t, summary.MessageIDs, 1)
	}
	assert.NotEqual(t, first.MessageIDs[0], second.MessageIDs[0])
	assert.NotEqual(t, first.MessageIDs[0], absent.MessageIDs[0])
	assert.NotEqual(t, second.MessageIDs[0], absent.MessageIDs[0])

	for _, tc := range []struct {
		attrs string
		id    int64
	}{
		{`sub_id="2" _id="9"`, second.MessageIDs[0]},
		{`sub_id="1" _id="9"`, first.MessageIDs[0]},
		{`_id="9"`, absent.MessageIDs[0]},
	} {
		sent := run(SMSTypeSent, tc.attrs)
		assert.Zero(t, sent.SMSImported)
		assert.Equal(t, []int64{tc.id}, sent.MessageIDs)
		assert.Empty(t, run(SMSTypeQueued, tc.attrs).MessageIDs)
	}
	conflict := run(SMSTypeSent, `sub_id="1" _id="different"`)
	require.Equal(t, 1, conflict.SMSImported)
	assertMessageCount(t, st, 4)
}

func TestImportSMSOutgoingStatePreservesHistoricalRows(t *testing.T) {
	st, run := smsStateFixture(t)
	const attrs = `sub_id="1" _id="9"`
	first := run(SMSTypeQueued, attrs)
	second := run(SMSTypeSent, `sub_id="1" _id="other"`)
	require.Len(t, first.MessageIDs, 1)
	require.Len(t, second.MessageIDs, 1)
	queuedID, sentID := first.MessageIDs[0], second.MessageIDs[0]
	_, queued := archivedSMS(t, st, queuedID)
	_, sent := archivedSMS(t, st, sentID)
	// This makes two historical stage keys for the same record, as earlier
	// versions created before reconciling outgoing states.
	for _, row := range []struct {
		id  int64
		sms SMS
	}{{queuedID, queued}, {sentID, sent}} {
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = ? WHERE id = ?`), smsHistoricalKey(row.sms, row.sms.Type), row.id)
		require.NoError(t, err)
	}
	sent.RawAttrs["_id"] = "9"
	raw, err := json.Marshal(sent)
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageRawWithFormatContext(t.Context(), sentID, raw, RawFormat))

	assert.Empty(t, run(SMSTypeQueued, attrs).MessageIDs)
	assert.Empty(t, run(SMSTypeSent, attrs).MessageIDs)
	outbox := run(SMSTypeOutbox, attrs)
	require.Equal(t, 1, outbox.SMSImported)
	assert.Empty(t, run(SMSTypeOutbox, attrs).MessageIDs)
	assertMessageCount(t, st, 3)
	_, queued = archivedSMS(t, st, queuedID)
	_, sent = archivedSMS(t, st, sentID)
	assert.Equal(t, SMSTypeQueued, queued.Type)
	assert.Equal(t, SMSTypeSent, sent.Type)
}

func TestImportSMSOutgoingStateWithUnreadableRaw(t *testing.T) {
	st, run := smsStateFixture(t)
	first := run(SMSTypeQueued, `sub_id="1"`)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	require.NoError(t, st.UpsertMessageRawWithFormatContext(t.Context(), id, []byte("{"), RawFormat))
	sent := run(SMSTypeSent, `sub_id="1"`)
	require.Equal(t, 1, sent.SMSImported)
	require.Len(t, sent.MessageIDs, 1)
	assert.NotEqual(t, id, sent.MessageIDs[0])
	assert.Empty(t, run(SMSTypeSent, `sub_id="1"`).MessageIDs)
	assertMessageCount(t, st, 2)
}

func TestImportSMSOutgoingStateRepairsInterruptedSentWrite(t *testing.T) {
	st, run := smsStateFixture(t)
	const attrs = `sub_id="1" _id="9"`
	first := run(SMSTypeQueued, attrs)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE id = ?`), id)
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipientsContext(t.Context(), id, "to", nil, nil))

	repair := run(SMSTypeQueued, attrs)
	assert.Equal(t, []int64{id}, repair.MessageIDs)
	assert.Zero(t, repair.SMSImported)
	stored, raw := archivedSMS(t, st, id)
	assert.Equal(t, SMSTypeQueued, raw.Type)
	assert.True(t, stored.IsSent.Bool)
	assert.Equal(t, []int64{id}, run(SMSTypeSent, attrs).MessageIDs)
	stored, raw = archivedSMS(t, st, id)
	assert.Equal(t, SMSTypeSent, raw.Type)
	assert.True(t, stored.IsSent.Bool)
	assert.Empty(t, run(SMSTypeQueued, attrs).MessageIDs)
	assertMessageCount(t, st, 1)
}

func TestImportSMSOutgoingStateRepairsMissingRawAtSameKey(t *testing.T) {
	for _, attrs := range []string{`_id="9"`, `_id="9" sub_id="1"`} {
		t.Run(attrs, func(t *testing.T) {
			st, run := smsStateFixture(t)
			first := run(SMSTypeQueued, attrs)
			require.Len(t, first.MessageIDs, 1)
			id := first.MessageIDs[0]
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), id)
			require.NoError(t, err)

			repaired := run(SMSTypeQueued, attrs)
			assert.Zero(t, repaired.SMSImported)
			assert.Equal(t, []int64{id}, repaired.MessageIDs)
			_, sms := archivedSMS(t, st, id)
			assert.Equal(t, SMSTypeQueued, sms.Type)
			assertMessageCount(t, st, 1)
		})
	}
}

func TestImportSMSOutgoingStateIgnoresMutableBackupAttributes(t *testing.T) {
	st, run := smsStateFixture(t)
	const initial = `sub_id="1" _id="9" read="0" locked="0" readable_date="12:00"`
	const read = `sub_id="1" _id="9" read="1" locked="1" readable_date="noon" date_sent="1717214460124"`
	const renamed = `sub_id="1" _id="9" read="1" locked="1" readable_date="12:00:00" contact_name="Alex"`
	first := run(SMSTypeQueued, initial)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	for _, attrs := range []string{initial, read, renamed} {
		sent := run(SMSTypeSent, attrs)
		assert.Zero(t, sent.SMSImported)
		assert.Equal(t, []int64{id}, sent.MessageIDs)
	}
	assert.Empty(t, run(SMSTypeQueued, initial).MessageIDs)
	stored, raw := archivedSMS(t, st, id)
	assert.True(t, stored.IsSent.Bool)
	assert.Equal(t, SMSTypeSent, raw.Type)
	assert.True(t, raw.Read)
	assert.Equal(t, "Alex", raw.ContactName.String)
	assertMessageCount(t, st, 1)
}

func smsStateFixture(t *testing.T) (*store.Store, func(SMSType, string) ImportSummary) {
	t.Helper()
	st := storetest.New(t).Store
	dir := t.TempDir()
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	return st, func(state SMSType, attrs string) ImportSummary {
		t.Helper()
		writeSMSState(t, dir, 1717214460123, state, attrs)
		summary, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		return summary
	}
}

func archivedSMS(t *testing.T, st *store.Store, id int64) (store.StoredMessage, SMS) {
	t.Helper()
	detail, err := st.GetMessageContext(t.Context(), id)
	require.NoError(t, err)
	rows, err := st.StoredMessagesContext(t.Context(), detail.SourceID, RawFormat, []string{detail.SourceMessageID})
	require.NoError(t, err)
	stored := rows[detail.SourceMessageID]
	var raw SMS
	require.NoError(t, json.Unmarshal(stored.Raw, &raw))
	return stored, raw
}

func writeSMSState(t *testing.T, dir string, milliseconds int64, state SMSType, extra string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, "messages.xml"), fmt.Sprintf(
		`<smses><sms address="+12025550101" date="%d" type="%d" body="Shuttle arriving" %s /></smses>`,
		milliseconds, state, extra))
}
