package beeper

import (
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestResolveUserPhoneRungDedupesAcrossSources(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	// A native SMS/WhatsApp import already created this person by phone.
	existing, err := st.EnsureParticipantByPhone(t.Context(), "+15550100001", "Alice Native", "whatsapp")
	require.NoError(err)

	pid, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100001:local-whatsapp.localhost",
		PhoneNumber: "+15550100001",
		FullName:    "Alice",
	})
	require.NoError(err)
	assert.Equal(existing, pid, "phone rung must dedupe with native imports")
}

func TestResolveUserEmailRung(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	existing, err := st.EnsureParticipant("bob@example.com", "Bob Mail", "example.com")
	require.NoError(err)

	pid, err := r.resolveUser(t.Context(), &wire.User{
		ID:       "@linkedin_bob:beeper.local",
		Email:    "Bob@Example.com",
		FullName: "Bob",
	})
	require.NoError(err)
	assert.Equal(existing, pid, "email rung must lowercase and dedupe with mail archives")
}

func TestResolveUserIdentifierFallback(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st, "account-a")

	pid, err := r.resolveUser(t.Context(), &wire.User{ID: "@signal_uuid:beeper.local", FullName: "Carol"})
	require.NoError(err)
	require.NotZero(pid)

	var identifierType, identifierValue string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT identifier_type, identifier_value FROM participant_identifiers WHERE participant_id = ?`), pid,
	).Scan(&identifierType, &identifierValue))
	assert.Equal("beeper", identifierType)
	assert.Equal(beeperidentity.Fallback("account-a", "@signal_uuid:beeper.local"), identifierValue)
}

func TestResolveIDAdoptsLegacyUnscopedIdentifier(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	rawID := "@signal_legacy:beeper.local"

	legacy, err := st.EnsureParticipantByIdentifier(
		participantIdentifierType, rawID, "Legacy User",
	)
	require.NoError(err)

	resolver := newParticipantResolver(st, "account-a")
	resolved, err := resolver.resolveID(t.Context(), rawID, "Legacy User")
	require.NoError(err)
	assert.Equal(legacy, resolved,
		"the first scoped import must retain the legacy participant and its history")

	scopedID := beeperidentity.Fallback("account-a", rawID)
	owner, _, err := st.ParticipantByIdentifier(participantIdentifierType, scopedID)
	require.NoError(err)
	assert.Equal(legacy, owner, "the scoped key must be attached to the legacy participant")
	legacyOwner, _, err := st.ParticipantByIdentifier(participantIdentifierType, rawID)
	require.NoError(err)
	assert.Zero(legacyOwner, "the reusable legacy key must be consumed by the first account")

	secondResolver := newParticipantResolver(st, "account-b")
	second, err := secondResolver.resolveID(t.Context(), rawID, "Legacy User")
	require.NoError(err)
	assert.NotEqual(legacy, second,
		"a second account with the same raw ID must not reuse the first account's participant")
	secondOwner, _, err := st.ParticipantByIdentifier(
		participantIdentifierType, beeperidentity.Fallback("account-b", rawID),
	)
	require.NoError(err)
	assert.Equal(second, secondOwner)

	var participants int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants`).Scan(&participants))
	assert.Equal(2, participants, "the second account must get an isolated participant")
}

func TestResolveIDRejectsAmbiguousLegacyIdentifier(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	rawID := "@signal_ambiguous:beeper.local"

	legacy, err := st.EnsureParticipantByIdentifier(
		participantIdentifierType, rawID, "Legacy User",
	)
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(
		legacy, participantIdentifierType, beeperidentity.Fallback("account-a", rawID),
	))

	resolver := newParticipantResolver(st, "account-b")
	resolved, err := resolver.resolveID(t.Context(), rawID, "Legacy User")
	require.NoError(err)
	assert.NotEqual(legacy, resolved,
		"an unscoped key with an existing scoped owner must not be adopted")
	legacyOwner, _, err := st.ParticipantByIdentifier(participantIdentifierType, rawID)
	require.NoError(err)
	assert.Zero(legacyOwner, "ambiguous legacy ownership must be removed")
}

func TestResolveUserLadderIsExclusive(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	// A phone-resolvable user resolves through the phone rung (phone wins
	// over email), and the Beeper user ID is persisted as an identifier of
	// that same participant so later runs cannot fork the person.
	pid, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100002:local-whatsapp.localhost",
		PhoneNumber: "+15550100002",
		Email:       "dave@example.com", // phone wins over email
		FullName:    "Dave",
	})
	require.NoError(err)
	require.NotZero(pid)

	var matrixIDOwner int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT participant_id FROM participant_identifiers WHERE identifier_value = '@15550100002:local-whatsapp.localhost'`,
	).Scan(&matrixIDOwner))
	assert.Equal(pid, matrixIDOwner, "the Beeper user ID must map to the phone participant, not a fork")

	var phone string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT phone_number FROM participants WHERE id = ?`), pid,
	).Scan(&phone))
	assert.Equal("+15550100002", phone)

	// The phone rung records the phone under the beeper identifier namespace.
	var phoneIdentRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM participant_identifiers WHERE participant_id = ? AND identifier_type = 'beeper' AND identifier_value = '+15550100002'`), pid,
	).Scan(&phoneIdentRows))
	assert.Equal(1, phoneIdentRows)
}

func TestResolveUserCache(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	u := &wire.User{ID: "@x:beeper.local", FullName: "X"}
	first, err := r.resolveUser(t.Context(), u)
	require.NoError(err)
	second, err := r.resolveUser(t.Context(), u)
	require.NoError(err)
	assert.Equal(first, second)
}

func TestResolveIDHitsSeededCache(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	// Seeding from the chat participant list (phone rung)…
	seeded, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100003:local-whatsapp.localhost",
		PhoneNumber: "+15550100003",
		FullName:    "Eve",
	})
	require.NoError(err)

	// …means a later bare sender ID resolves to the same person, not a fork.
	pid, err := r.resolveID(t.Context(), "@15550100003:local-whatsapp.localhost", "Eve")
	require.NoError(err)
	assert.Equal(seeded, pid)
}

func TestResolveUserUpgradesBareIDFallback(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	// A departed member is first seen as a bare sender ID (fallback rung)…
	weak, err := r.resolveID(t.Context(), "@15550100004:local-whatsapp.localhost", "Fay")
	require.NoError(err)
	require.NotZero(weak)

	// …but the same user appears later in another chat's participant list
	// with a phone number. The richer metadata must win (deduping across
	// archives), not be blocked by the cached fallback.
	native, err := st.EnsureParticipantByPhone(t.Context(), "+15550100004", "Fay Native", "imessage")
	require.NoError(err)

	rich, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100004:local-whatsapp.localhost",
		PhoneNumber: "+15550100004",
		FullName:    "Fay",
	})
	require.NoError(err)
	assert.Equal(native, rich, "phone metadata must dedupe with the native archive")
	assert.NotEqual(weak, rich)

	// Subsequent bare-ID lookups now resolve to the upgraded participant.
	again, err := r.resolveID(t.Context(), "@15550100004:local-whatsapp.localhost", "Fay")
	require.NoError(err)
	assert.Equal(rich, again)
}

func TestRichResolutionPersistsAcrossRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	for _, user := range []wire.User{
		{ID: "@15550100005:local-whatsapp.localhost", PhoneNumber: "+15550100005", FullName: "Gil"},
		{ID: "@reader:beeper.local", Email: "reader@example.org", FullName: "Reader"},
	} {
		// A later run must find rich metadata by the account-scoped sender ID.
		rich, err := newParticipantResolver(st, "account-a").resolveUser(t.Context(), &user)
		require.NoError(err)
		pid, err := newParticipantResolver(st, "account-a").resolveID(t.Context(), user.ID, user.FullName)
		require.NoError(err)
		assert.Equal(rich, pid, "bare-ID resolution in a later run must find the rich participant")
	}

	// And the reverse order: a weak participant from run 1 is re-pointed
	// when run 2 learns the phone number.
	r3 := newParticipantResolver(st, "account-a")
	weak, err := r3.resolveID(t.Context(), "@15550100006:beeper.local", "Hana")
	require.NoError(err)
	r4 := newParticipantResolver(st, "account-a")
	native, err := st.EnsureParticipantByPhone(t.Context(), "+15550100006", "Hana Native", "imessage")
	require.NoError(err)
	upgraded, err := r4.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100006:beeper.local",
		PhoneNumber: "+15550100006",
		FullName:    "Hana",
	})
	require.NoError(err)
	assert.Equal(native, upgraded)
	assert.NotEqual(weak, upgraded)
	r5 := newParticipantResolver(st, "account-a")
	pid, err := r5.resolveID(t.Context(), "@15550100006:beeper.local", "Hana")
	require.NoError(err)
	assert.Equal(native, pid, "the identifier row must be re-pointed at the rich participant")
}

func TestRichUpgradeMergesWeakHistory(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	// Run 1: the user is only seen as a bare sender ID; messages, a reaction,
	// a mention, and membership are written under the weak participant.
	r1 := newParticipantResolver(st)
	weak, err := r1.resolveID(t.Context(), "@15550100007:beeper.local", "Ida")
	require.NoError(err)

	src, err := st.GetOrCreateSource("beeper", "merge-test")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(src.ID, "!merge:beeper.local", "direct_chat", "Merge")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(convID, weak, "member"))
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID: convID, SourceID: src.ID, SourceMessageID: "mm1",
		MessageType: "beeper", SentAt: sql.NullTime{Time: time.Now(), Valid: true},
		SenderID: sql.NullInt64{Int64: weak, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertReaction(t.Context(), msgID, weak, "emoji", "👍", time.Now()))
	require.NoError(st.ReplaceMessageRecipients(msgID, "mention", []int64{weak}, []string{""}))

	// Run 2: the same user appears with a phone number. The weak history must
	// fold into the rich participant, not stay split.
	r2 := newParticipantResolver(st)
	rich, err := r2.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100007:beeper.local",
		PhoneNumber: "+15550100007",
		FullName:    "Ida",
	})
	require.NoError(err)
	require.NotEqual(weak, rich)

	var senderID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT sender_id FROM messages WHERE id = ?`), msgID).Scan(&senderID))
	assert.Equal(rich, senderID, "messages must move to the rich participant")

	var reactionOwner int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT participant_id FROM reactions WHERE message_id = ?`), msgID).Scan(&reactionOwner))
	assert.Equal(rich, reactionOwner)

	var mentionOwner int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT participant_id FROM message_recipients WHERE message_id = ? AND recipient_type = 'mention'`), msgID).Scan(&mentionOwner))
	assert.Equal(rich, mentionOwner)

	var memberOwner int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT participant_id FROM conversation_participants WHERE conversation_id = ?`), convID).Scan(&memberOwner))
	assert.Equal(rich, memberOwner)

	var weakRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM participants WHERE id = ?`), weak).Scan(&weakRows))
	assert.Zero(weakRows, "the weak participant row must be deleted after the merge")
}

func TestPhoneUpgradesEmailResolution(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	// First seen with only an email (e.g. a LinkedIn chat)…
	emailPID, err := r.resolveUser(t.Context(), &wire.User{
		ID:       "@15550100008:beeper.local",
		Email:    "kim@example.com",
		FullName: "Kim",
	})
	require.NoError(err)

	// …later seen with an E.164 phone. Phone outranks email in the ladder:
	// the cached email resolution must not block deduping with the native
	// SMS archive, and the email participant's history folds into it.
	native, err := st.EnsureParticipantByPhone(t.Context(), "+15550100008", "Kim Native", "imessage")
	require.NoError(err)
	phonePID, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100008:beeper.local",
		PhoneNumber: "+15550100008",
		Email:       "kim@example.com",
		FullName:    "Kim",
	})
	require.NoError(err)
	assert.Equal(native, phonePID, "phone metadata must dedupe with the native archive")
	assert.NotEqual(emailPID, phonePID)

	// The merge preserved the email and its analytics domain on the surviving
	// participant.
	var email, domain string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COALESCE(email_address, ''), COALESCE(domain, '') FROM participants WHERE id = ?`), phonePID).
		Scan(&email, &domain))
	assert.Equal("kim@example.com", email)
	assert.Equal("example.com", domain)

	// Cache and identifier now both point at the phone participant.
	again, err := r.resolveUser(t.Context(), &wire.User{ID: "@15550100008:beeper.local", Email: "kim@example.com"})
	require.NoError(err)
	assert.Equal(phonePID, again)
	pid, err := r.resolveID(t.Context(), "@15550100008:beeper.local", "Kim")
	require.NoError(err)
	assert.Equal(phonePID, pid)
}

func TestPhoneUpgradeSkipsMergeAcrossDurablePersons(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	emailPID, err := r.resolveUser(t.Context(), &wire.User{
		ID:       "@user:beeper.local",
		Email:    "user@example.com",
		FullName: "Alice",
	})
	require.NoError(err)
	emailPerson, _, err := st.CreatePersonFromParticipant(emailPID)
	require.NoError(err)

	phonePID, err := st.EnsureParticipantByPhone(t.Context(), "+15550100020", "Bob", "imessage")
	require.NoError(err)
	phonePerson, _, err := st.CreatePersonFromParticipant(phonePID)
	require.NoError(err)

	resolved, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@user:beeper.local",
		PhoneNumber: "+15550100020",
		FullName:    "Alice",
	})
	require.NoError(err)
	assert.Equal(phonePID, resolved)

	gotEmailPerson, err := st.GetPerson(emailPerson.ID)
	require.NoError(err)
	assert.Equal([]int64{emailPID}, gotEmailPerson.ParticipantIDs)
	gotPhonePerson, err := st.GetPerson(phonePerson.ID)
	require.NoError(err)
	assert.Equal([]int64{phonePID}, gotPhonePerson.ParticipantIDs)
}

func TestResolveIDEmpty(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)
	pid, err := r.resolveID(t.Context(), "", "nobody")
	require.NoError(err)
	assert.Zero(pid)
}

func TestPhoneUpgradesEmailResolutionAcrossRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	// Run 1 sees the user with only an email; the Beeper ID lands on the
	// email participant.
	r1 := newParticipantResolver(st)
	emailPID, err := r1.resolveUser(t.Context(), &wire.User{
		ID:       "@15550100013:beeper.local",
		Email:    "mia@example.com",
		FullName: "Mia",
	})
	require.NoError(err)

	// Run 2 (fresh cache) sees a phone: the email participant is the same
	// Beeper user with weaker metadata — its history must fold into the
	// phone-deduped participant, not stay split.
	r2 := newParticipantResolver(st)
	phonePID, err := r2.resolveUser(t.Context(), &wire.User{
		ID:          "@15550100013:beeper.local",
		PhoneNumber: "+15550100013",
		FullName:    "Mia",
	})
	require.NoError(err)
	require.NotEqual(emailPID, phonePID)

	var gone int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM participants WHERE id = ?`), emailPID).Scan(&gone))
	assert.Zero(gone, "the email participant must be merged away")
	var email string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COALESCE(email_address, '') FROM participants WHERE id = ?`), phonePID).Scan(&email))
	assert.Equal("mia@example.com", email, "the merge preserves the email")

	// And the reverse across runs: an email-only sighting must not downgrade
	// a phone-resolved identity.
	r3 := newParticipantResolver(st)
	again, err := r3.resolveUser(t.Context(), &wire.User{
		ID:       "@15550100013:beeper.local",
		Email:    "mia@example.com",
		FullName: "Mia",
	})
	require.NoError(err)
	assert.Equal(phonePID, again, "email-only sightings keep the phone participant")
}

func TestRichUpgradeDoesNotAbsorbContactOwner(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	// The Beeper user ID is already owned by a participant with its own
	// contact metadata (e.g. the person's old number from another archive).
	owner, err := st.EnsureParticipantByPhone(t.Context(), "+15550100011", "Lea Old", "imessage")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(owner, "beeper", "@lea:beeper.local"))

	// Resolving the same Beeper ID with a different phone must re-point the
	// identifier, but never destructively merge a contact-bearing row.
	r := newParticipantResolver(st)
	pid, err := r.resolveUser(t.Context(), &wire.User{
		ID:          "@lea:beeper.local",
		PhoneNumber: "+15550100012",
		FullName:    "Lea",
	})
	require.NoError(err)
	require.NotEqual(owner, pid)

	var oldPhone string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COALESCE(phone_number, '') FROM participants WHERE id = ?`), owner).Scan(&oldPhone))
	assert.Equal("+15550100011", oldPhone, "the previous owner must survive un-merged")

	again, err := r.resolveID(t.Context(), "@lea:beeper.local", "Lea")
	require.NoError(err)
	assert.Equal(pid, again, "the identifier now points at the new resolution")
}

func TestPhoneUpgradeKeepsEmailResolutionOnAliasConflict(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	r := newParticipantResolver(st)

	emailPID, err := r.resolveUser(t.Context(), &wire.User{ID: "@user:beeper.local", Email: "user@example.com"})
	require.NoError(err)
	third, err := st.EnsureParticipant("other@example.com", "Other", "example.com")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(third, "email", "user@example.com"))
	phonePID, err := st.EnsureParticipantByPhone(t.Context(), "+15550100021", "Phone", "imessage")
	require.NoError(err)
	phoneEmail, err := st.EnsureParticipant("phone@example.com", "Phone", "example.com")
	require.NoError(err)
	require.NoError(st.MergeParticipantsContext(t.Context(), phoneEmail, phonePID))

	resolved, err := r.resolveUser(t.Context(), &wire.User{ID: "@user:beeper.local", PhoneNumber: "+15550100021"})
	require.NoError(err)
	assert.Equal(emailPID, resolved)
	again, err := newParticipantResolver(st).resolveID(t.Context(), "@user:beeper.local", "User")
	require.NoError(err)
	assert.Equal(emailPID, again)
}

// Two Beeper IDs that share an email resolve to one participant. When one
// gains a phone and that participant merges into the phone participant, the
// other ID's cached owner must follow the merge in either member order.
func TestSharedEmailMergeKeepsResolverCacheCurrent(t *testing.T) {
	for _, tc := range []struct{ name, upgraded, other string }{
		{"upgraded member first", "@signal_a1:beeper.local", "@signal_a2:beeper.local"},
		{"other member cached first", "@signal_b2:beeper.local", "@signal_b1:beeper.local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			st := testutil.NewTestStore(t)
			r := newParticipantResolver(st, "signal")
			ids := []string{tc.upgraded, tc.other}
			if tc.other < tc.upgraded {
				ids[0], ids[1] = ids[1], ids[0]
			}
			for _, id := range ids {
				_, err := r.resolveUser(t.Context(), &wire.User{ID: id, Email: "shared@example.test"})
				require.NoError(err)
			}
			phone, err := r.resolveUser(t.Context(), &wire.User{ID: tc.upgraded, Email: "shared@example.test", PhoneNumber: "+12025550177"})
			require.NoError(err)
			for _, id := range []string{tc.upgraded, tc.other} {
				owner, err := r.resolveID(t.Context(), id, "")
				require.NoError(err)
				require.Equal(phone, owner)
			}
		})
	}
}

func TestSharedEmailMergeKeepsSenderCacheCurrent(t *testing.T) {
	t.Parallel()
	const upgraded, other = "@signal_c1:beeper.local", "@signal_c2:beeper.local"
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := budgetTestChat("!shared-email:example.test", 1, time.Now().Add(-48*time.Hour))
	chat.Type = "group"
	chat.Participants = append(chat.Participants,
		map[string]any{"id": upgraded, "fullName": "Alex Upgraded", "email": "shared@example.test"},
		map[string]any{"id": other, "fullName": "Alex Other", "email": "shared@example.test"})
	f.AddChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	require.Equal(participantForBeeperUser(t, st, upgraded), participantForBeeperUser(t, st, other),
		"both IDs share the email participant")

	f.Mu.Lock()
	for _, member := range chat.Participants {
		if member["id"] == upgraded {
			member["phoneNumber"] = "+12025550177"
		}
	}
	f.Mu.Unlock()
	f.AppendMsg(chat.ID, beepertest.Message{
		ID: chat.ID + "-other", SortKey: 1, Timestamp: time.Now(), Text: "after merge",
		SenderID: other, SenderName: "Alex Other",
	})
	f.Mu.Lock()
	chat.DetailTruncated = true
	f.Mu.Unlock()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err, "the other ID's message must not use the merged-away participant")

	phone := participantForBeeperUser(t, st, upgraded)

	var sender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT sender_id FROM messages WHERE source_message_id = ?`), chat.ID+"-other").Scan(&sender))
	assert.Equal(phone, sender, "the other ID's new message belongs to the merged participant")
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	receipts, err := st.BeeperRosterReceiptsContext(t.Context(), source.ID, rosterProvider(chat.ID))
	require.NoError(err)
	assert.Equal(strconv.FormatInt(phone, 10), receipts[imp.res.identifierForUser(other)].Name)
	f.Mu.Lock()
	chat.DetailTruncated = false
	f.Mu.Unlock()
	imp = NewImporter(st, imp.client)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	require.True(latestBeeperState(t, imp).Chats[chat.ID].RosterWork.Verified)
	receipts, err = st.BeeperRosterReceiptsContext(t.Context(), source.ID, rosterProvider(chat.ID))
	require.NoError(err)
	assert.Equal(strconv.FormatInt(phone, 10), receipts[imp.res.identifierForUser(other)].Name)
	f.Mu.Lock()
	chat.ParticipantsTruncated = true
	f.Mu.Unlock()
	f.SetChatGetFailure(chat.ID, true)
	f.AppendMsg(chat.ID, beepertest.Message{ID: chat.ID + "-after-restart", SortKey: 100, Timestamp: time.Now().Add(time.Second), Text: "after restart", SenderID: other})
	imp = NewImporter(st, imp.client)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true, Scheduled: true})
	var partial *PartialSyncError
	require.ErrorAs(err, &partial)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_id = ? AND source_message_id = ?`), source.ID, chat.ID+"-after-restart").Scan(&sender))
	assert.Equal(phone, sender)
}
