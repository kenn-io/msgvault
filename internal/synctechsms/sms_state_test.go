package synctechsms

import (
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestOlderSMSRepairsSentEmoji(t *testing.T) {
	for _, initial := range []string{"2", "6"} {
		t.Run(initial, func(t *testing.T) {
			st := storetest.New(t).Store
			imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
			dir := t.TempDir()
			run := func(state, body string) {
				writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><sms address="+15551234567" date="1717214401000" type="`+state+`" body="`+body+`"/></smses>`)
				_, err := imp.ImportPath(t.Context(), dir)
				require.NoError(t, err)
			}
			if initial == "6" {
				run(initial, "hi ��")
			}
			run("2", "hi ��")
			run("6", "hi &#55357;&#56832;")
			var body string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies WHERE message_id = (SELECT id FROM messages WHERE is_sent)`).Scan(&body))
			assert.Equal(t, "hi 😀", body)
		})
	}
}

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
	const initial = `sub_id="1" _id="9" read="0" locked="0" readable_date="12:00" service_center="null" toa="0"`
	const read = `sub_id="1" _id="9" read="1" locked="1" readable_date="noon" date_sent="1717214460124" service_center="+12025550102" toa="1"`
	const renamed = `sub_id="1" _id="9" read="1" locked="1" readable_date="12:00:00" contact_name="Alex"`
	first := run(SMSTypeQueued, initial)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	for _, attrs := range []string{read, renamed} {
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

func TestImportSMSCollisionsAndOtherStates(t *testing.T) {
	st := storetest.New(t).Store
	dir := t.TempDir()
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	var records strings.Builder
	for _, state := range []SMSType{SMSTypeQueued, SMSTypeSent} {
		for id := 1; id <= 3; id++ {
			fmt.Fprintf(&records, `<sms address="+12025550101" date="1717214460123" type="%d" body="Shuttle arriving" _id="%d" />`, state, id)
		}
	}
	for _, state := range []SMSType{SMSTypeDraft, SMSTypeFailed, SMSTypeInbox} {
		fmt.Fprintf(&records, `<sms address="+12025550101" date="1717214460123" type="%d" body="Shuttle arriving" />`, state)
	}
	records.WriteString(`<sms address="+12025550101" date="1717214460124" type="2" body="Later" />`)
	writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+records.String()+"</smses>")
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 5, summary.SMSImported)
	assertMessageCount(t, st, 5)
	summary, err = imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.SMSImported)
	assertMessageCount(t, st, 5)
}

func TestImportSMSOutgoingStateSIMs(t *testing.T) {
	for _, tc := range []struct {
		name, initial string
		count         int
	}{
		{"different SIMs", `sub_id="2"`, 2},
		{"unknown SIM", `sub_id="-1"`, 1},
		{"missing SIM", ``, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, run := smsStateFixture(t)
			first := run(SMSTypeQueued, tc.initial)
			require.Len(t, first.MessageIDs, 1)
			sent := run(SMSTypeSent, `sub_id="1"`)
			require.Len(t, sent.MessageIDs, 1)
			if tc.count == 1 {
				assert.Equal(t, first.MessageIDs, sent.MessageIDs)
			} else {
				assert.NotEqual(t, first.MessageIDs, sent.MessageIDs)
				_, queued := archivedSMS(t, st, first.MessageIDs[0])
				assert.Equal(t, SMSTypeQueued, queued.Type)
			}
			_, raw := archivedSMS(t, st, sent.MessageIDs[0])
			assert.Equal(t, SMSTypeSent, raw.Type)
			assertMessageCount(t, st, tc.count)
		})
	}
}

func TestImportSMSOutgoingStateRepairsMissingRawAtEarlierKey(t *testing.T) {
	st, run := smsStateFixture(t)
	first := run(SMSTypeQueued, `sub_id="1"`)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), id)
	require.NoError(t, err)
	sent := run(SMSTypeSent, `sub_id="1"`)
	assert.Zero(t, sent.SMSImported)
	assert.Equal(t, []int64{id}, sent.MessageIDs)
	_, raw := archivedSMS(t, st, id)
	assert.Equal(t, SMSTypeSent, raw.Type)
	assertMessageCount(t, st, 1)
}

func TestImportSMSOutgoingStateAmbiguousSIM(t *testing.T) {
	st, run := smsStateFixture(t)
	queued := run(SMSTypeQueued, `sub_id="1"`)
	outbox := run(SMSTypeOutbox, `sub_id="2"`)
	sent := run(SMSTypeSent, ``)
	require.Len(t, queued.MessageIDs, 1)
	require.Len(t, outbox.MessageIDs, 1)
	require.Len(t, sent.MessageIDs, 1)
	assertMessageCount(t, st, 3)
	for _, tc := range []struct {
		id    int64
		state SMSType
		sim   string
		valid bool
	}{
		{queued.MessageIDs[0], SMSTypeQueued, "1", true},
		{outbox.MessageIDs[0], SMSTypeOutbox, "2", true},
		{sent.MessageIDs[0], SMSTypeSent, "", false},
	} {
		_, raw := archivedSMS(t, st, tc.id)
		assert.Equal(t, tc.state, raw.Type)
		assert.Equal(t, tc.valid, raw.SubID.Valid)
		assert.Equal(t, tc.sim, raw.SubID.String)
	}
}

func TestImportSMSOutgoingStateConflictingOriginalSIM(t *testing.T) {
	st, run := smsStateFixture(t)
	queued := run(SMSTypeQueued, `sub_id="1"`)
	sentOther := run(SMSTypeSent, `sub_id="2"`)
	sent := run(SMSTypeSent, `sub_id="1"`)
	require.Len(t, queued.MessageIDs, 1)
	require.Len(t, sentOther.MessageIDs, 1)
	assert.Equal(t, queued.MessageIDs, sent.MessageIDs)
	assertMessageCount(t, st, 2)
	for _, tc := range []struct {
		id  int64
		sim string
	}{{queued.MessageIDs[0], "1"}, {sentOther.MessageIDs[0], "2"}} {
		stored, raw := archivedSMS(t, st, tc.id)
		assert.True(t, stored.IsSent.Bool)
		assert.Equal(t, SMSTypeSent, raw.Type)
		assert.Equal(t, tc.sim, raw.SubID.String)
	}
}
