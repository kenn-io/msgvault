package whatsapp

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportContactsPhoneCountryCodePolicy(t *testing.T) {
	tests := []struct {
		name             string
		tel              string
		participantPhone string
		wantMatched      int
		wantDisplayName  string
	}{
		{
			name:             "bare ten digit issue reproduction",
			tel:              "TEL:2025551234",
			participantPhone: "+12025551234",
			wantMatched:      0,
			wantDisplayName:  "",
		},
		{
			name:             "explicit plus",
			tel:              "TEL:+1-202-555-0101",
			participantPhone: "+12025550101",
			wantMatched:      1,
			wantDisplayName:  "Test User",
		},
		{
			name:             "explicit zero zero",
			tel:              "TEL:00 1 202-555-0102",
			participantPhone: "+12025550102",
			wantMatched:      1,
			wantDisplayName:  "Test User",
		},
		{
			name:             "phone context",
			tel:              "TEL;VALUE=uri:tel:555-0103;phone-context=+1-202",
			participantPhone: "+12025550103",
			wantMatched:      1,
			wantDisplayName:  "Test User",
		},
		{
			name:             "local trunk",
			tel:              "TEL:077-555-0100",
			participantPhone: "+10775550100",
			wantMatched:      0,
			wantDisplayName:  "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			participantID, err := st.EnsureParticipantByPhone(t.Context(), tt.participantPhone, "", "whatsapp")
			require.NoError(err)

			path := filepath.Join(t.TempDir(), "contacts.vcf")
			vcf := "BEGIN:VCARD\r\n" +
				"VERSION:3.0\r\n" +
				"FN:Test User\r\n" +
				tt.tel + "\r\n" +
				"END:VCARD\r\n"
			require.NoError(os.WriteFile(path, []byte(vcf), 0o600))

			matched, total, err := ImportContacts(t.Context(), st, path)
			require.NoError(err)
			assert.Equal(1, total)
			assert.Equal(tt.wantMatched, matched)

			displayNames, err := st.ParticipantDisplayNamesContext(t.Context(), []int64{participantID})
			require.NoError(err)
			if tt.wantDisplayName == "" {
				assert.Equal(map[int64]string{}, displayNames)
			} else {
				assert.Equal(map[int64]string{participantID: tt.wantDisplayName}, displayNames)
			}
		})
	}
}

func TestImportContactsLegacyMobile(t *testing.T) {
	const (
		mexico    = "+525512345678"
		oldMexico = "+5215512345678"
		brazil    = "+5531987654321"
		oldBrazil = "+553187654321"
	)
	card := func(name, phone string) string {
		return "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:" + name + "\r\nTEL:" + phone + "\r\nEND:VCARD\r\n"
	}
	for _, tc := range []struct {
		name, phone, old, service, cards, want string
		link                                   bool
	}{
		{"Mexico", mexico, oldMexico, "whatsapp", card("Ana", mexico), "Ana", true},
		{"Brazil", brazil, oldBrazil, "whatsapp", card("Bia", brazil), "Bia", true},
		{"same name across cards", mexico, oldMexico, "whatsapp", card("Ana", mexico) + card("Ana", oldMexico), "Ana", false},
		{"both on one card", mexico, oldMexico, "whatsapp", card("Ana", mexico+"\r\nTEL:"+oldMexico), "Ana", true},
		{"old Brazil saved", brazil, oldBrazil, "whatsapp", card("Bia", oldBrazil), "Bia", true},
		{"old without WhatsApp", mexico, oldMexico, "sms", card("Ana", oldMexico), "Ana", false},
		{"current Mexico on WhatsApp, old saved", oldMexico, mexico, "whatsapp", card("Ana", oldMexico), "Ana", true},
		{"both on one card, current on WhatsApp", oldMexico, mexico, "whatsapp", card("Ana", mexico+"\r\nTEL:"+oldMexico), "Ana", true},
		{"exact last", mexico, oldMexico, "whatsapp", card("Ana", mexico) + card("Bea", oldMexico), "Bea", false},
		{"shared", mexico, oldMexico, "whatsapp", card("Ana", mexico) + card("Bea", mexico), "", false},
		{"other service", mexico, oldMexico, "sms", card("Ana", mexico), "", false},
		{"landline", "+5531937654321", "+553137654321", "whatsapp", card("Bia", "+5531937654321"), "", false},
		{"short Mexico", "+52551234567", "+521551234567", "whatsapp", card("Ana", "+52551234567"), "", false},
		{"long Brazil", "+55319876543210", "+553187654321", "whatsapp", card("Bia", "+55319876543210"), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			id, err := st.EnsureParticipantByPhone(ctx, tc.old, "", tc.service)
			require.NoError(t, err)
			path := filepath.Join(t.TempDir(), "contacts.vcf")
			require.NoError(t, os.WriteFile(path, []byte(tc.cards), 0o600))
			matched, _, err := ImportContacts(ctx, st, path)
			require.NoError(t, err)
			names, err := st.ParticipantDisplayNamesContext(ctx, []int64{id})
			require.NoError(t, err)
			assert.Equal(t, tc.want, names[id])
			assert.Equal(t, len(names), matched)

			saved, err := st.EnsureParticipantByPhone(ctx, tc.phone, "Saved", "imessage")
			require.NoError(t, err)
			_, _, err = ImportContacts(ctx, st, path)
			require.NoError(t, err)
			members, err := st.ClusterMembers(id)
			require.NoError(t, err)
			if !tc.link {
				assert.Equal(t, []int64{id}, members)
				return
			}
			assert.ElementsMatch(t, []int64{id, saved}, members)
			if tc.name != "Mexico" {
				return
			}
			for number, want := range map[string]int64{tc.phone: saved, tc.old: id} {
				got, err := st.ParticipantByPhoneContext(ctx, number)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
			_, err = st.UnlinkParticipants(id, saved)
			require.NoError(t, err)
			_, _, err = ImportContacts(ctx, st, path)
			require.NoError(t, err)
			members, err = st.ClusterMembers(id)
			require.NoError(t, err)
			assert.Equal(t, []int64{id}, members)
		})
	}
}

func TestImportContactsLegacyMobilePreservesSeparatePeople(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	saved, err := st.EnsureParticipantByPhone(ctx, "+525512345678", "Ana", "imessage")
	require.NoError(t, err)
	old, err := st.EnsureParticipantByPhone(ctx, "+5215512345678", "", "whatsapp")
	require.NoError(t, err)
	for _, id := range []int64{saved, old} {
		_, _, err := st.CreatePersonFromParticipantContext(ctx, id)
		require.NoError(t, err)
	}
	path := filepath.Join(t.TempDir(), "contacts.vcf")
	require.NoError(t, os.WriteFile(path, []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ana\r\nTEL:+525512345678\r\nEND:VCARD\r\n"), 0o600))
	_, _, err = ImportContacts(ctx, st, path)
	require.NoError(t, err)
	names, err := st.ParticipantDisplayNamesContext(ctx, []int64{old})
	require.NoError(t, err)
	assert.Empty(t, names)
	members, err := st.ClusterMembers(old)
	require.NoError(t, err)
	assert.Equal(t, []int64{old}, members)
}

func TestImportContactsLegacyMobileRespectsPersonUnbind(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	saved, err := st.EnsureParticipantByPhone(ctx, "+525512345678", "Ana", "imessage")
	require.NoError(err)
	old, err := st.EnsureParticipantByPhone(ctx, "+5215512345678", "", "whatsapp")
	require.NoError(err)
	_, err = st.LinkParticipants(saved, old)
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, saved)
	require.NoError(err)
	_, err = st.UnbindPersonParticipantContext(ctx, person.ID, old, person.Revision)
	require.NoError(err)

	path := filepath.Join(t.TempDir(), "contacts.vcf")
	require.NoError(os.WriteFile(path, []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ana\r\nTEL:+525512345678\r\nEND:VCARD\r\n"), 0o600))
	matched, _, err := ImportContacts(ctx, st, path)
	require.NoError(err)
	assert.Zero(matched, "detachment-suppressed legacy mobile link must not count as matched or rename the chat")
	names, err := st.ParticipantDisplayNamesContext(ctx, []int64{old})
	require.NoError(err)
	assert.Empty(names)
	members, err := st.ClusterMembers(old)
	require.NoError(err)
	assert.Equal([]int64{old}, members)
}

func TestImportContactsMakesSendersSearchableByName(t *testing.T) {
	t.Run("first run", func(t *testing.T) { testContactsNameSearch(t, false, 1) })
	t.Run("retry after an interrupted run", func(t *testing.T) { testContactsNameSearch(t, true, 0) })
}

func testContactsNameSearch(t *testing.T, interrupted bool, wantMatched int) {
	t.Helper()
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+12025550123"
	_, err := NewImporter(st, nil).Import(t.Context(), createGroupParticipantsImportFixture(t, nil), opts)
	require.NoError(err)
	var phone string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT p.phone_number FROM messages m
		JOIN participants p ON p.id = m.sender_id WHERE NOT m.is_from_me ORDER BY m.id LIMIT 1`).Scan(&phone))
	vcf := filepath.Join(t.TempDir(), "contacts.vcf")
	require.NoError(os.WriteFile(vcf, []byte("BEGIN:VCARD\nVERSION:3.0\nFN:Bobbert\nTEL:"+phone+"\nEND:VCARD\n"), 0o600))
	if interrupted {
		// The earlier run saved the name but did not refresh the search index.
		named, err := st.UpdateParticipantDisplayNameByPhone(t.Context(), phone, "Bobbert")
		require.NoError(err)
		require.True(named)
	}
	matched, _, err := ImportContacts(t.Context(), st, vcf)
	require.NoError(err)
	require.Equal(wantMatched, matched)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Bobbert", phone)
	assert.NotEmpty(before["Bobbert"])
	assert.Equal(before["Bobbert"], before[phone])
	assert.Equal(before, after)
}

// WhatsApp can keep the older spelling of a mobile number, so the file names a
// sender without listing the number their messages are saved under.
func TestImportContactsMakesLegacyMobileSenderSearchableByName(t *testing.T) {
	const oldMexico = "+5215512345678"
	for _, tc := range []struct {
		name        string
		interrupted bool
		wantMatched int
	}{{"first run", false, 1}, {"retry after an interrupted run", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("whatsapp", "+12025550123")
			require.NoError(err)
			sender, err := st.EnsureParticipantByPhone(t.Context(), oldMexico, "", "whatsapp")
			require.NoError(err)
			_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
				Message:        &store.Message{SourceID: source.ID, SourceMessageID: "old-spelling", MessageType: "whatsapp", SenderID: sql.NullInt64{Int64: sender, Valid: true}},
				Conversation:   &store.ConversationPersistData{SourceConversationID: "chat", ConversationType: "direct_chat"},
				BodyText:       sql.NullString{String: "hello", Valid: true},
				IndexStoredFTS: true,
			})
			require.NoError(err)
			if tc.interrupted {
				// The earlier run saved the name but did not refresh the search index.
				named, err := st.UpdateParticipantDisplayNameByPhone(t.Context(), oldMexico, "Bobbert")
				require.NoError(err)
				require.True(named)
			}
			vcf := filepath.Join(t.TempDir(), "contacts.vcf")
			require.NoError(os.WriteFile(vcf, []byte("BEGIN:VCARD\nVERSION:3.0\nFN:Bobbert\nTEL:+525512345678\nEND:VCARD\n"), 0o600))
			matched, _, err := ImportContacts(t.Context(), st, vcf)
			require.NoError(err)
			require.Equal(tc.wantMatched, matched)
			before, after := testutil.SearchAroundFTSRebuild(t, st, "Bobbert", oldMexico)
			assert.Equal([]string{"old-spelling"}, before["Bobbert"])
			assert.Equal(before["Bobbert"], before[oldMexico])
			assert.Equal(before, after)
		})
	}
}
