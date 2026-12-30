package identitytest

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestForeignContactValues(t *testing.T) {
	st := testutil.NewTestStore(t)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), args...)
		require.NoError(t, err)
	}
	source := func(kind, account string) int64 {
		t.Helper()
		s, err := st.GetOrCreateSource(kind, account)
		require.NoError(t, err)
		return s.ID
	}
	granted, chat, private := source("gmail", "work@example.com"), source("whatsapp", "work-phone"), source("gmail", "home@example.com")
	persist := func(sourceID int64, key string, sender int64, name string) int64 {
		t.Helper()
		id, err := st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: sourceID, SourceMessageID: key, MessageType: "email", SenderID: sql.NullInt64{Int64: sender, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: key},
			Recipients:   []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{name}}},
		})
		require.NoError(t, err)
		return id
	}
	contact := func(address string) int64 {
		t.Helper()
		id, err := st.EnsureParticipant(address, "", "example.net")
		require.NoError(t, err)
		return id
	}
	shared, phones := contact("alice@example.net"), "+15550100"
	exec(`UPDATE participants SET display_name = 'Alice Private', phone_number = ? WHERE id = ?`, phones, shared)
	unnamed := persist(granted, "unnamed", shared, "")
	persist(private, "private", shared, "Alice Private")

	named := contact("bob@example.net")
	exec(`UPDATE participants SET display_name = 'Bob' WHERE id = ?`, named)
	bob := persist(granted, "bob", named, "")
	persist(granted, "bob-named", named, "Bob")
	persist(private, "bob-private", named, "Bob")

	only := contact("carol@example.net")
	exec(`UPDATE participants SET display_name = 'Carol' WHERE id = ?`, only)
	carol := persist(granted, "carol", only, "")

	// Another Alice, whose name comes from a granted account.
	namesake := contact("alice@example.org")
	exec(`UPDATE participants SET display_name = 'Alice Private' WHERE id = ?`, namesake)
	caller, err := st.EnsureParticipant("", "Alice Private", "")
	require.NoError(t, err)
	exec(`UPDATE participants SET display_name = 'Alice Private', phone_number = '+15550199' WHERE id = ?`, caller)
	list, err := st.EnsureParticipant("list@example.org", "Mailing list", "example.org")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipients(unnamed, "to", []int64{namesake, caller, list}, nil))
	recorded := contact("al@example.net")
	exec(`UPDATE participants SET display_name = 'Al' WHERE id = ?`, recorded)
	persist(private, "recorded-private", recorded, "Al")
	require.NoError(t, st.ReplaceMessageRecipients(unnamed, "cc", []int64{recorded}, []string{"Alice Private"}))

	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{granted, chat})
	ids := []int64{unnamed, bob, carol}
	values, err := st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	require.Len(t, values, 1, "Bob's name is on a granted message, and Carol is known only from granted accounts")
	type details struct{ name, address string }
	clean := func(name, address string) details {
		name, address = values[unnamed].Clean(name, address)
		return details{name, address}
	}
	assert.Equal(t, details{"", "alice@example.net"}, clean("Alice Private", "alice@example.net"))
	assert.Equal(t, details{"", "relay@example.com"}, clean("Alice Private\u00a0", "relay@example.com"))
	assert.Equal(t, details{"Alice Private", "alice@example.org"}, clean("Alice Private", "alice@example.org"), "only one of the two names is foreign")
	assert.Equal(t, details{"Alice Private", "+15550199"}, clean("Alice Private", "+15550199"), "a contact with only a phone number")
	assert.Equal(t, details{"Alice Private", "al@example.net"}, clean("Alice Private", "al@example.net"), "the message itself has this name")
	assert.Equal(t, details{"", "list@example.org"}, clean("Alice Private", "list@example.org"), "a list can be shown as the address of its authors")
	assert.Equal(t, details{"", ""}, clean(phones, phones), "a number can stand in for the name and the address")
	assert.Equal(t, details{"Someone else", "x@example.com"}, clean("Someone else", "x@example.com"))

	persist(chat, "chat", shared, "")
	values, err = st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	assert.Equal(t, details{"", ""}, clean("Alice Private", phones), "taking part in a phone service does not prove the number")
	exec(`INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value) VALUES (?, 'whatsapp', ?)`, shared, phones)
	values, err = st.ForeignContactValuesContext(ctx, ids)
	require.NoError(t, err)
	assert.Equal(t, details{"", phones}, clean("Alice Private", phones), "a granted phone account knows the number")

	values, err = st.ForeignContactValuesContext(t.Context(), ids)
	require.NoError(t, err)
	assert.Empty(t, values, "the owner has no scope")
}

func TestForeignContactValuesCountOnlyWhatTheReaderMaySee(t *testing.T) {
	st := testutil.NewTestStore(t)
	source := func(kind, account string) int64 {
		t.Helper()
		s, err := st.GetOrCreateSource(kind, account)
		require.NoError(t, err)
		return s.ID
	}
	contact := func(address, name, phone string) int64 {
		t.Helper()
		id, err := st.EnsureParticipant(address, "", "example.net")
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET display_name = ?, phone_number = NULLIF(?, '') WHERE id = ?`), name, phone, id)
		require.NoError(t, err)
		return id
	}
	persist := func(sourceID int64, key string, from, to int64, fromAddress, toName string) int64 {
		t.Helper()
		id, err := st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: sourceID, SourceMessageID: key, MessageType: "email", SenderID: sql.NullInt64{Int64: from, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: key},
			Recipients: []store.RecipientSet{
				{Type: "from", ParticipantIDs: []int64{from}, DisplayNames: []string{""}, EmailAddresses: []string{fromAddress}},
				{Type: "to", ParticipantIDs: []int64{to}, DisplayNames: []string{toName}},
			},
		})
		require.NoError(t, err)
		return id
	}
	private := source("gmail", "home@example.com")

	t.Run("phone numbers", func(t *testing.T) {
		for i, tc := range []struct {
			name, source, address string
			known                 []string // identifier types under which the number is stored
			shown                 bool
		}{
			{"iMessage by email address", "imessage", "dana@example.net", nil, false},
			{"iMessage by number", "imessage", "eve@example.net", []string{"imessage"}, true},
			{"Apple Messages by number", "apple_messages", "ann@example.net", []string{"imessage"}, true},
			{"number of another service", "imessage", "kim@example.net", []string{"whatsapp"}, false},
			{"iMazing by email address", "imazing_csv", "ida@example.net", nil, false},
			{"Signal without a number or email address", "signal_export", "", nil, false},
			{"Signal by number", "signal_export", "", []string{"signal"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				texts, phone := source(tc.source, tc.name), fmt.Sprintf("+1555010%d", i)
				sender, err := st.EnsureParticipantByIdentifier("test", tc.name, "")
				require.NoError(t, err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET email_address = NULLIF(?, ''), phone_number = ? WHERE id = ?`), tc.address, phone, sender)
				require.NoError(t, err)
				for _, kind := range tc.known {
					_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value) VALUES (?, ?, ?)`), sender, kind, phone)
					require.NoError(t, err)
				}
				message := persist(texts, "text", sender, sender, "", "")
				persist(private, tc.name, sender, sender, "", "")
				values, err := st.ForeignContactValuesContext(sourcescope.WithSourceIDs(t.Context(), []int64{texts}), []int64{message})
				require.NoError(t, err)
				_, got := values[message].Clean("", phone)
				assert.Equal(t, tc.shown, got == phone)
			})
		}
	})

	t.Run("two accounts of a service", func(t *testing.T) {
		const phone = "+15550120"
		granted, other := source("signal_export", "work-signal"), source("signal", "home-signal")
		sender, err := st.EnsureParticipantByPhone(t.Context(), phone, "", "signal")
		require.NoError(t, err)
		message := persist(granted, "work-text", sender, sender, "", "")
		persist(private, "home-mail", sender, sender, "", "")
		shown := func(sources ...int64) string {
			t.Helper()
			values, err := st.ForeignContactValuesContext(sourcescope.WithSourceIDs(t.Context(), sources), []int64{message})
			require.NoError(t, err)
			_, address := values[message].Clean("", phone)
			return address
		}
		require.Equal(t, phone, shown(granted), "only the granted account has the contact")
		persist(other, "home-text", sender, sender, "", "")
		assert.Empty(t, shown(granted), "the number can come from the other account")
		assert.Equal(t, phone, shown(granted, other))
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO participant_contact_observations (participant_id, source_id, address_kind, original_value, normalized_value, source) VALUES (?, ?, 'phone', ?, ?, 'archive_observation')`), sender, granted, phone, phone)
		require.NoError(t, err)
		assert.Equal(t, phone, shown(granted), "the granted account recorded the number")
	})

	t.Run("email addresses", func(t *testing.T) {
		for _, tc := range []struct {
			name, source, recorded string
			identifier             string // of the service, if the contact has one
			observed, shown        bool
		}{
			{"recorded on a message", "gmail", "Address@example.net", "", false, true},
			{"another address recorded", "gmail", "old@example.net", "", false, false},
			{"mail without a recorded address", "gmail", "", "", false, true},
			{"chat without a recorded address", "whatsapp", "", "", false, false},
			{"known by a phone number", "whatsapp", "", "+15550130", false, false},
			{"known by a phone number, address observed", "whatsapp", "", "+15550130", true, true},
			{"iMessage by email address", "imessage", "", "address@example.net", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				st := testutil.NewTestStore(t)
				granted, err := st.GetOrCreateSource(tc.source, "work")
				require.NoError(t, err)
				other, err := st.GetOrCreateSource("gmail", "home@example.com")
				require.NoError(t, err)
				sender, err := st.EnsureParticipant("address@example.net", "", "example.net")
				require.NoError(t, err)
				exec := func(query string, args ...any) {
					t.Helper()
					_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), args...)
					require.NoError(t, err)
				}
				if tc.identifier != "" {
					exec(`INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value) VALUES (?, ?, ?)`, sender, tc.source, tc.identifier)
				}
				if tc.observed {
					exec(`INSERT INTO participant_contact_observations (participant_id, source_id, address_kind, original_value, normalized_value, source)
						VALUES (?, ?, 'email', ?, ?, 'archive_observation')`, sender, granted.ID, "address@example.net", "address@example.net")
				}
				messageType := tc.source
				if messageType == "gmail" {
					messageType = "email"
				}
				ids := map[int64]int64{}
				for source, address := range map[int64]string{granted.ID: tc.recorded, other.ID: "address@example.net"} {
					ids[source], err = st.PersistMessage(&store.MessagePersistData{
						Message:      &store.Message{SourceID: source, SourceMessageID: "message", MessageType: messageType, SenderID: sql.NullInt64{Int64: sender, Valid: true}},
						Conversation: &store.ConversationPersistData{SourceConversationID: "thread"},
						Recipients:   []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{""}, EmailAddresses: []string{address}}},
					})
					require.NoError(t, err)
				}
				message := ids[granted.ID]
				values, err := st.ForeignContactValuesContext(sourcescope.WithSourceIDs(t.Context(), []int64{granted.ID}), []int64{message})
				require.NoError(t, err)
				_, got := values[message].Clean("", "address@example.net")
				want := tc.recorded
				if tc.shown {
					want = "address@example.net"
				}
				assert.Equal(t, want, got)
				if tc.recorded != "" {
					_, got = values[message].Clean("", tc.recorded)
					assert.Equal(t, tc.recorded, got, "the address on the message is always shown")
				}
			})
		}
	})

	t.Run("two addresses on one message", func(t *testing.T) {
		work := source("gmail", "aliases@example.com")
		sender := contact("private-alias@example.net", "", "")
		message := persist(work, "aliases", sender, sender, "one@example.net", "")
		persist(private, "aliases", sender, sender, "private-alias@example.net", "")
		ctx := sourcescope.WithSourceIDs(t.Context(), []int64{work})
		for _, tc := range []struct{ to, want string }{{"One@example.net", "one@example.net"}, {"two@example.net", ""}} {
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_recipients SET email_address = ? WHERE message_id = ? AND recipient_type = 'to'`), tc.to, message)
			require.NoError(t, err)
			values, err := st.ForeignContactValuesContext(ctx, []int64{message})
			require.NoError(t, err)
			_, got := values[message].Clean("", "private-alias@example.net")
			assert.Equal(t, tc.want, strings.ToLower(got), "it is unknown which address belongs to which role")
		}
	})

	t.Run("messages from certain senders", func(t *testing.T) {
		const phone = "+15550140"
		texts := source("apple_messages", "work-texts")
		sender, err := st.EnsureParticipantByPhone(t.Context(), phone, "", "imessage")
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET email_address = 'sender@example.net' WHERE id = ?`), sender)
		require.NoError(t, err)
		message := persist(texts, "allowed-text", sender, sender, "sender@example.net", "")
		persist(texts, "excluded-text", sender, sender, phone, "")
		ctx := sourcescope.WithSourceIDs(t.Context(), []int64{texts})
		for name, tc := range map[string]struct {
			senders []string
			want    string
		}{"all": {nil, phone}, "one": {[]string{"sender@example.net"}, ""}} {
			values, err := st.ForeignContactValuesContext(sourcescope.WithIncomingSenders(ctx, map[int64][]string{texts: tc.senders}), []int64{message})
			require.NoError(t, err)
			_, shown := values[message].Clean("", phone)
			assert.Equal(t, tc.want, shown, name)
		}
	})

	t.Run("mail from certain senders", func(t *testing.T) {
		work := source("gmail", "work@example.com")
		boss, other := contact("boss@example.com", "", ""), contact("other@example.com", "", "")
		frank := contact("frank@example.net", "Frank Private", "")
		message := persist(work, "allowed", boss, frank, "boss@example.com", "")
		persist(work, "excluded", other, frank, "other@example.com", "Frank Private")
		ctx := sourcescope.WithSourceIDs(t.Context(), []int64{work})
		for name, tc := range map[string]struct {
			senders []string
			want    string
		}{"all": {nil, "Frank Private"}, "one": {[]string{"boss@example.com"}, ""}} {
			values, err := st.ForeignContactValuesContext(sourcescope.WithIncomingSenders(ctx, map[int64][]string{work: tc.senders}), []int64{message})
			require.NoError(t, err)
			shown, _ := values[message].Clean("Frank Private", "frank@example.net")
			assert.Equal(t, tc.want, shown, name)
		}
	})
}
