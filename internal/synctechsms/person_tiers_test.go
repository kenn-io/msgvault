package synctechsms

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/callhistory"
	"go.kenn.io/msgvault/internal/persontiers"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

const (
	tierRemote = "+15551234567"
	tierOwner  = "+15550000001"
)

// tierMillis is noon UTC, n days before today, as a backup timestamp.
func tierMillis(n int) int64 {
	return time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -n).Add(12 * time.Hour).UnixMilli()
}

func tierSMS(day, smsType int, body string) string {
	return fmt.Sprintf(`<sms address="%s" date="%d" type="%d" body="%s" read="1" status="-1" />`, tierRemote, tierMillis(day), smsType, body)
}

func tierMMS(day, box int, id string) string {
	return fmt.Sprintf(`<mms date="%d" msg_box="%d" read="1" m_id="%s" sub="null"><parts><part seq="0" ct="text/plain" text="%s" /></parts>`+
		`<addrs><addr address="%s" type="137" charset="106" /><addr address="%s" type="151" charset="106" /></addrs></mms>`,
		tierMillis(day), box, id, id, tierOwner, tierRemote)
}

func tierCall(day, callType, seconds int) string {
	return fmt.Sprintf(`<call number="%s" duration="%d" date="%d" type="%d" presentation="1" />`, tierRemote, seconds, tierMillis(day), callType)
}

func TestCallsReadImportedPhoneCalls(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "calls.xml"), `<calls>`+tierCall(1, int(CallIncoming), 600)+tierCall(2, 3, 0)+`</calls>`)
	_, err := NewImporter(f.Store, ImportOptions{OwnerPhone: tierOwner, IncludeCalls: true}).ImportPath(dir)
	require.NoError(t, err)
	remote, err := f.Store.EnsureParticipantByPhone(tierRemote, "Example", ParticipantIdentifierType)
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipant(remote)
	require.NoError(t, err)
	owner, err := f.Store.EnsureParticipantByPhone(tierOwner, "Owner", ParticipantIdentifierType)
	require.NoError(t, err)
	_, _, err = f.Store.CreatePersonFromParticipant(owner)
	require.NoError(t, err)

	summary, err := f.Store.SummarizeCallsContext(t.Context(), store.CallQuery{})
	require.NoError(t, err)
	if assert.Len(t, summary, 1) {
		assert.Equal(t, person.ID, summary[0].PersonID)
		assert.Equal(t, 1, summary[0].Answered)
		assert.Equal(t, 1, summary[0].Unknown)
	}
	items, err := f.Store.ListCallObservationsContext(t.Context(), store.CallQuery{PersonID: person.ID})
	require.NoError(t, err)
	require.Len(t, items, 2)
	assert.Equal(t, "incoming", items[0].Direction)
	assert.Equal(t, "answered", items[0].Outcome)
	assert.Equal(t, []callhistory.Participant{{ID: remote, Participation: "joined"}}, items[0].Participants)
	assert.Equal(t, "unknown", items[1].Outcome)
	assert.Equal(t, []callhistory.Participant{{ID: remote, Participation: "unknown"}}, items[1].Participants)
}

// importedTierSignals imports a backup through the real importer, projects
// activity, and reads the tier counts of the person behind the remote phone.
func importedTierSignals(t *testing.T, files map[string]string) persontiers.Signals {
	t.Helper()
	f := storetest.New(t)
	dir := t.TempDir()
	for file, xml := range files {
		writeFile(t, filepath.Join(dir, file), xml)
	}
	source, err := f.Store.GetOrCreateSource(SourceType, tierOwner)
	require.NoError(t, err)
	require.NoError(t, f.Store.AddAccountIdentity(source.ID, tierOwner, "manual"))
	_, err = NewImporter(f.Store, ImportOptions{OwnerPhone: tierOwner, IncludeSMS: true, IncludeMMS: true, IncludeCalls: true}).ImportPath(t.Context(), dir)
	require.NoError(t, err)
	participant, err := f.Store.EnsureParticipantByPhone(t.Context(), tierRemote, "Ana", ParticipantIdentifierType)
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC", BatchSize: 500, MaxDirectCounterparts: 25})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	explanation, err := f.Store.ExplainPersonTierContext(t.Context(), person.ID, store.PersonTierOptions{Config: persontiers.DefaultConfig()})
	require.NoError(t, err)
	return explanation.Signals
}

// Four texts from Ana and four of the owner's on eight days. Sent texts count
// both ways. Drafts, outbox texts, and calls that never connected count for
// nothing.
func TestPersonTiersCountOnlyMessagesThatWereExchanged(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		own                       func(day int) string
		wantOutbound, wantInbound int
		wantDays                  int
	}{
		{"sent sms", func(d int) string { return tierSMS(d, 2, fmt.Sprint("sent", d)) }, 4, 4, 8},
		{"draft sms", func(d int) string { return tierSMS(d, 3, fmt.Sprint("draft", d)) }, 0, 4, 4},
		{"sent mms", func(d int) string { return tierMMS(d, 2, fmt.Sprint("mms", d)) }, 4, 4, 8},
		{"outbox mms", func(d int) string { return tierMMS(d, 4, fmt.Sprint("mms", d)) }, 0, 4, 4},
		{"failed mms", func(d int) string { return tierMMS(d, 5, fmt.Sprint("mms", d)) }, 0, 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var texts []string
			for i := range 4 {
				texts = append(texts, tierSMS(i*2+1, 1, fmt.Sprint("from ana", i)), tc.own(i*2+2))
			}
			signals := importedTierSignals(t, map[string]string{"messages.xml": `<smses>` + strings.Join(texts, "") + `</smses>`})
			assert.Equal(t, tc.wantOutbound, signals.OutboundLong)
			assert.Equal(t, tc.wantInbound, signals.InboundLong)
			assert.Equal(t, tc.wantDays, signals.ActiveDaysLong)
		})
	}
	t.Run("calls", func(t *testing.T) {
		var calls []string
		for i := range 4 {
			calls = append(calls, tierCall(i*2+1, 2, 0), tierCall(i*2+2, 3, 0))
		}
		signals := importedTierSignals(t, map[string]string{"calls.xml": `<calls>` + strings.Join(calls, "") + `</calls>`})
		assert.Zero(t, signals.OutboundLong+signals.InboundLong+signals.ActiveDaysLong+signals.CallsLong)
	})
}

// An answered call of at least min_call_seconds is two-way contact whoever
// dialed. Shorter calls, voicemail, and missed calls are not.
func TestPersonTiersCountConnectedCalls(t *testing.T) {
	assert := assert.New(t)
	calls := []string{
		tierCall(1, int(CallIncoming), 300),
		tierCall(2, int(CallOutgoing), 200),
		tierCall(3, int(CallOutgoing), 120),
		tierCall(4, int(CallIncoming), 119),
		tierCall(5, int(CallVoicemail), 300),
		tierCall(6, int(CallMissed), 0),
	}
	signals := importedTierSignals(t, map[string]string{"calls.xml": `<calls>` + strings.Join(calls, "") + `</calls>`})
	assert.Equal(3, signals.CallsLong)
	assert.Equal(3, signals.ActiveDaysLong)
	assert.Equal(1, signals.ChannelsLong)
	assert.Zero(signals.OutboundLong + signals.InboundLong)
	decision := persontiers.Evaluate(signals, persontiers.DefaultConfig())
	assert.Equal(2, decision.Tier, "three calls are two-way contact on three days")
	assert.Equal("tier2_two_way", decision.Rule)
}

// Calls are their own channel, so one text each way and one call on three days
// reach the tier 1 breadth rule that texts alone do not.
func TestPersonTiersCountCallsAsTheirOwnChannel(t *testing.T) {
	assert := assert.New(t)
	signals := importedTierSignals(t, map[string]string{
		"messages.xml": `<smses>` + tierSMS(1, 1, "from ana") + tierSMS(2, 2, "to ana") + `</smses>`,
		"calls.xml":    `<calls>` + tierCall(3, int(CallIncoming), 600) + `</calls>`,
	})
	assert.Equal(2, signals.ChannelsLong)
	assert.Equal(1, signals.CallsShort)
	decision := persontiers.Evaluate(signals, persontiers.DefaultConfig())
	assert.Equal(1, decision.Tier)
	assert.Equal("tier1_breadth", decision.Rule)
}

func TestReimportRepairsPartialRecord(t *testing.T) {
	for _, tc := range []struct {
		name, file, content, damage string
		opts                        ImportOptions
		check                       func(*testing.T, *store.Store)
	}{
		{
			name: "call length", file: "calls.xml", content: `<calls>` + tierCall(1, int(CallOutgoing), 240) + `</calls>`,
			damage: `UPDATE messages SET metadata = NULL`, opts: ImportOptions{OwnerPhone: tierOwner, IncludeCalls: true},
			check: func(t *testing.T, st *store.Store) {
				t.Helper()
				var id int64
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE message_type = ?`), store.MessageTypeSynctechCall).Scan(&id))
				metadata, err := st.GetMessageMetadata(id)
				require.NoError(t, err)
				assert.JSONEq(t, `{"call_connected_seconds":240}`, metadata.String)
			},
		},
		{
			name: "send state", file: "messages.xml", content: `<smses>` + tierSMS(1, 3, "draft") + `</smses>`,
			damage: `UPDATE messages SET is_sent = TRUE`, opts: ImportOptions{OwnerPhone: tierOwner, IncludeSMS: true},
			check: func(t *testing.T, st *store.Store) {
				t.Helper()
				var sent bool
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT is_sent FROM messages WHERE message_type = 'sms'`).Scan(&sent))
				assert.False(t, sent)
			},
		},
		{
			name: "recipients", file: "messages.xml", content: `<smses><sms address="+15551234567" date="1717214400000" type="1" body="hello" /></smses>`,
			damage: `DELETE FROM message_recipients WHERE recipient_type = 'to'`, opts: ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true},
			check: func(t *testing.T, st *store.Store) {
				t.Helper()
				var recipients int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&recipients))
				assert.Equal(t, 1, recipients)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, tc.file), tc.content)
			imp := NewImporter(f.Store, tc.opts)
			_, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			_, err = f.Store.DB().ExecContext(t.Context(), tc.damage)
			require.NoError(t, err)
			summary, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			assert.Zero(t, summary.SMSImported)
			assert.Zero(t, summary.CallsImported)
			assert.Len(t, summary.MessageIDs, 1)
			tc.check(t, f.Store)
		})
	}
}
