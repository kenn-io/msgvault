package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestGetParticipantIdentityContext(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	root, err := st.EnsureParticipant("root@example.com", "Root Example", "example.com")
	require.NoError(err)
	const key = "beeper:8:whatsapp:9:@user:x.y"
	alias, err := st.EnsureParticipantByIdentifier("beeper", key, "Alias Example")
	require.NoError(err)
	phone, err := st.EnsureParticipantByPhone(t.Context(), "+15550100001", "Phone Example", "sms")
	require.NoError(err)
	service, err := st.ResolveCommunicationServiceContext(ctx, "whatsapp")
	require.NoError(err)
	require.NoError(st.ClassifyParticipantIdentifierServiceContext(
		ctx, "beeper", key, &service.ID, new("account"), new("local-whatsapp_ba_example")))
	_, err = st.LinkParticipants(root, alias)
	require.NoError(err)
	candidate := upsertPairCandidate(t, st, alias, phone, store.IdentityMatchStableProviderID)
	_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", nil)
	require.NoError(err)

	details, err := st.GetParticipantIdentityContext(ctx, []int64{root, alias, phone, alias, 0, -1})
	require.NoError(err)
	assert.ElementsMatch([]store.ParticipantIdentityMember{
		{ParticipantID: root, DisplayName: "Root Example", Email: "root@example.com"},
		{ParticipantID: alias, DisplayName: "Alias Example"},
		{ParticipantID: phone, DisplayName: "Phone Example", Phone: "+15550100001"},
	}, details.Members)
	assert.Contains(details.Identifiers, store.ParticipantIdentifierContext{
		ParticipantID: alias, Type: "beeper", Value: key, DisplayValue: key, NormalizedValue: "beeper:" + key,
		ServiceSlug: "whatsapp", ServiceLabel: "WhatsApp",
		ScopeKind: "account", ScopeValue: "local-whatsapp_ba_example",
	})
	assert.ElementsMatch([]store.ParticipantLinkContext{
		{ParticipantA: root, ParticipantB: alias, OriginKind: "manual"},
		{ParticipantA: alias, ParticipantB: phone, OriginKind: "candidate",
			Source: "archive_observation", Basis: "stable_provider_id"},
	}, details.Links)

	custom, _, err := st.EnsureCommunicationServiceContext(ctx, store.CommunicationServiceInput{Slug: "custom-chat", DisplayLabel: "Custom chat", ScopePolicy: store.ScopePolicyOptional, Normalization: store.NormalizationStripAtLower, NormalizationVersion: 1})
	require.NoError(err)
	reader, err := st.EnsureParticipantByIdentifier("handle", "@Reader", "Reader")
	require.NoError(err)
	require.NoError(st.ClassifyParticipantIdentifierServiceContext(ctx, "handle", "@Reader", &custom.ID, new("server"), new("example.org")))
	details, err = st.GetParticipantIdentityContext(ctx, []int64{reader})
	require.NoError(err)
	assert.Contains(details.Identifiers, store.ParticipantIdentifierContext{ParticipantID: reader, Type: "handle", Value: "@Reader", DisplayValue: "@Reader", NormalizedValue: "reader", ServiceSlug: "custom-chat", ServiceLabel: "Custom chat", ScopeKind: "server", ScopeValue: "example.org"})

	unscopedPhone, err := st.EnsurePhoneParticipantContext(ctx, "+16045550103", "Unscoped phone")
	require.NoError(err)
	details, err = st.GetParticipantIdentityContext(ctx, []int64{unscopedPhone})
	require.NoError(err)
	require.Len(details.Identifiers, 1)
	assert.Empty(details.Identifiers[0].ServiceSlug)
	assert.Equal("+16045550103", details.Identifiers[0].NormalizedValue)

	migrated, scoped := migratedBeeperParticipant(ctx, t, st)
	details, err = st.GetParticipantIdentityContext(ctx, []int64{migrated})
	require.NoError(err)
	require.Len(details.Identifiers, 1)
	assert.Equal(store.ParticipantIdentifierContext{ParticipantID: migrated, Type: "beeper", Value: scoped, DisplayValue: "@legacy_member:beeper.local", NormalizedValue: "beeper:" + scoped, ServiceSlug: "whatsapp", ServiceLabel: "WhatsApp", ScopeKind: "account", ScopeValue: "garden-account"}, details.Identifiers[0])

	empty, err := st.GetParticipantIdentityContext(ctx, nil)
	require.NoError(err)
	assert.Empty(empty.Members)
	assert.Empty(empty.Identifiers)
	assert.Empty(empty.Links)
}

func TestGetParticipantIdentityContextBatchesAndExcludesOutsideLinks(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ids := make([]int64, 302)
	wantMembers := make([]store.ParticipantIdentityMember, len(ids))
	wantIdentifiers := make([]store.ParticipantIdentifierContext, len(ids))
	for i := range ids {
		key := fmt.Sprintf("beeper-user-%d", i)
		name := fmt.Sprintf("Example Person %d", i)
		id, err := st.EnsureParticipantByIdentifier("beeper", key, name)
		require.NoError(err)
		ids[i] = id
		wantMembers[i] = store.ParticipantIdentityMember{ParticipantID: id, DisplayName: name}
		wantIdentifiers[i] = store.ParticipantIdentifierContext{ParticipantID: id, Type: "beeper", Value: key, DisplayValue: key, NormalizedValue: "beeper:" + key}
	}
	outside, err := st.EnsureParticipant("outside@example.com", "Outside Example", "example.com")
	require.NoError(err)
	// One edge crosses the batch boundary; another starts in the second batch.
	for _, pair := range [][2]int64{{ids[0], ids[301]}, {ids[300], ids[301]}, {ids[0], outside}} {
		_, err = st.LinkParticipants(pair[0], pair[1])
		require.NoError(err)
	}

	details, err := st.GetParticipantIdentityContext(t.Context(), ids)
	require.NoError(err)
	assert.ElementsMatch(wantMembers, details.Members)
	assert.ElementsMatch(wantIdentifiers, details.Identifiers)
	assert.ElementsMatch([]store.ParticipantLinkContext{
		{ParticipantA: ids[0], ParticipantB: ids[301], OriginKind: "manual"},
		{ParticipantA: ids[300], ParticipantB: ids[301], OriginKind: "manual"},
	}, details.Links)
}

func migratedBeeperParticipant(ctx context.Context, t *testing.T, st *store.Store) (int64, string) {
	t.Helper()
	require := require.New(t)
	legacy := "@legacy_member:beeper.local"
	participant, err := st.EnsureParticipantByIdentifier("beeper", legacy, "Garden member")
	require.NoError(err)
	scoped := beeperidentity.Fallback("garden-account", legacy)
	adopted, err := st.AdoptLegacyParticipantIdentifier(ctx, "beeper", legacy, scoped, beeperidentity.Prefix+":")
	require.NoError(err)
	require.Equal(participant, adopted)
	service, err := st.ResolveCommunicationServiceContext(ctx, "whatsapp")
	require.NoError(err)
	require.NoError(st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", scoped, &service.ID, new("account"), new("garden-account")))
	return participant, scoped
}

func TestGetFullParticipantIdentityContextFiltersColdValues(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	source, err := st.GetOrCreateSource("slack", "workspace@example.test")
	require.NoError(err)
	coldRoom, err := st.EnsureConversation(ctx, source.ID, "cold-room", "Cold Room")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "cold-room", conversationpolicy.Full))
	emailRes, err := st.ResolveConversationParticipantContext(ctx, coldRoom, store.ConversationParticipantIdentity{
		IdentifierType:  "slack",
		IdentifierValue: "T1:U1",
		DisplayName:     "Cold Only Name",
		Email:           "cold-only@example.test",
	})
	require.NoError(err)
	phoneRes, err := st.ResolveConversationParticipantContext(ctx, coldRoom, store.ConversationParticipantIdentity{
		IdentifierType:  "slack",
		IdentifierValue: "T1:U2",
		DisplayName:     "Cold Phone Name",
		Phone:           "+12025550199",
	})
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "cold-room", conversationpolicy.Cold))

	filtered, err := st.GetFullParticipantIdentityContext(ctx, []int64{emailRes.ParticipantID, phoneRes.ParticipantID})
	require.NoError(err)
	require.Len(filtered.Members, 2)
	assert.Empty(filtered.Members[0].DisplayName)
	assert.Empty(filtered.Members[0].Email)
	assert.Empty(filtered.Members[1].DisplayName)
	assert.Empty(filtered.Members[1].Phone)

	raw, err := st.GetParticipantIdentityContext(ctx, []int64{emailRes.ParticipantID, phoneRes.ParticipantID})
	require.NoError(err)
	require.Len(raw.Members, 2)
	assert.Equal("Cold Only Name", raw.Members[0].DisplayName)
	assert.Equal("cold-only@example.test", raw.Members[0].Email)
	assert.Equal("Cold Phone Name", raw.Members[1].DisplayName)
	assert.Equal("+12025550199", raw.Members[1].Phone)

	// Supporting the email in a Full room restores only the email while keeping
	// the Cold-only display name and phone filtered out.
	fullRoom, err := st.EnsureConversation(ctx, source.ID, "full-room", "Full Room")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "full-room", conversationpolicy.Full))
	_, err = st.ResolveConversationParticipantContext(ctx, fullRoom, store.ConversationParticipantIdentity{
		IdentifierType:  "slack",
		IdentifierValue: "T1:U1",
		Email:           "cold-only@example.test",
	})
	require.NoError(err)

	filtered, err = st.GetFullParticipantIdentityContext(ctx, []int64{emailRes.ParticipantID, phoneRes.ParticipantID})
	require.NoError(err)
	require.Len(filtered.Members, 2)
	assert.Empty(filtered.Members[0].DisplayName)
	assert.Equal("cold-only@example.test", filtered.Members[0].Email)
	assert.Empty(filtered.Members[1].Phone)
}

func TestChatProfileChangesDoNotMergeExistingContacts(t *testing.T) {
	const alice, bob, number = "alice@example.net", "bob@example.net", "+15550100"
	for _, tc := range []struct {
		name          string
		first, second store.ConversationParticipantIdentity
		phoneOwner    bool
		wantMerge     bool
	}{
		{"email changes to that of another contact", store.ConversationParticipantIdentity{Email: alice}, store.ConversationParticipantIdentity{Email: bob}, false, false},
		{"phone number of another contact", store.ConversationParticipantIdentity{Email: alice}, store.ConversationParticipantIdentity{Phone: number}, true, false},
		{"new phone number", store.ConversationParticipantIdentity{Email: alice}, store.ConversationParticipantIdentity{Phone: number}, false, true},
		{"first email", store.ConversationParticipantIdentity{}, store.ConversationParticipantIdentity{Email: bob}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("slack", "T1:UME")
			require.NoError(err)
			room, err := st.EnsureConversation(t.Context(), source.ID, "C1", "room")
			require.NoError(err)
			require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "C1", conversationpolicy.Full))
			_, err = st.EnsureParticipant(bob, "Bob", "example.net")
			require.NoError(err)
			if tc.phoneOwner {
				_, err = st.EnsureParticipantByPhone(t.Context(), number, "Carol", "sms")
				require.NoError(err)
			}
			resolve := func(identity store.ConversationParticipantIdentity) store.ConversationParticipantResolution {
				identity.IdentifierType, identity.IdentifierValue = "slack", "T1:UALICE"
				result, err := st.ResolveConversationParticipantContext(t.Context(), room, identity)
				require.NoError(err)
				return result
			}
			before := resolve(tc.first)
			if tc.second.Email == bob {
				require.NoError(st.SetParticipantIdentifier(before.ParticipantID, "email", "Bob@Example.Net"))
			}
			after := resolve(tc.second)
			assert.NotEqual(before.ParticipantID, after.ParticipantID)
			owner, _, err := st.ParticipantByIdentifier("slack", "T1:UALICE")
			require.NoError(err)
			assert.Equal(after.ParticipantID, owner, "the chat account follows its profile")
			if tc.wantMerge {
				assert.Equal(before.ParticipantID, after.MergedParticipantID)
				return
			}
			assert.Zero(after.MergedParticipantID)
			var address string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT email_address FROM participants WHERE id = ?`), before.ParticipantID).Scan(&address))
			assert.Equal(alice, address, "Alice keeps her mail history")
		})
	}
}

func TestChatProfileNewEmail(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, name := range []string{"single account", "shared mailbox", "different apps", "older export", "CardDAV", "own card", "other card", "other observation", "Matrix card", "Matrix observation", "linked observation"} {
		t.Run(name, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			f := emptiedFixture(t, shared)
			st := f.Store
			ctx := t.Context()
			source, err := st.GetOrCreateSource("slack", "T1:UME")
			require.NoError(err)
			room := storetest.FullObservationRoom(t, st, source.ID)
			resolve := func(id, email string) store.ConversationParticipantResolution {
				result, err := st.ResolveConversationParticipantContext(ctx, room, store.ConversationParticipantIdentity{
					IdentifierType: "slack", IdentifierValue: id, Email: email,
				})
				require.NoError(err)
				return result
			}
			const oldEmail, newEmail = "dana@old.example", "dana@bücher.example"
			before := resolve("T1:UDANA", oldEmail)
			expected := []int64{before.ParticipantID}
			person, _, err := st.CreatePersonFromParticipant(before.ParticipantID)
			require.NoError(err)
			switch name {
			case "shared mailbox":
				require.Equal(before.ParticipantID, resolve("T1:UOTHER", oldEmail).ParticipantID)
			case "different apps":
				teams, err := st.GetOrCreateSource("teams", "tenant")
				require.NoError(err)
				teamsRoom := storetest.FullObservationRoom(t, st, teams.ID)
				other, err := st.ResolveConversationParticipantContext(ctx, teamsRoom, store.ConversationParticipantIdentity{
					IdentifierType: "teams", IdentifierValue: "tenant:dana", Email: oldEmail,
				})
				require.NoError(err)
				require.Equal(before.ParticipantID, other.ParticipantID)
			case "own card", "other card":
				owner := person
				if name == "other card" {
					id, err := st.EnsureParticipant("other@example.org", "Other", "example.org")
					require.NoError(err)
					owner, _, err = st.CreatePersonFromParticipant(id)
					require.NoError(err)
				}
				_, err := st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_contact_points
					(person_id,address_kind,original_value,normalized_value,source) VALUES (?,'email',?,?,'user')`), owner.ID, newEmail, newEmail)
				require.NoError(err)
			case "Matrix card":
				storetest.MatrixCuratedContact(f, store.ContactAddressEmail, "Dana@BÜCHER.Example")
			case "Matrix observation":
				storetest.MatrixObservedContact(f, store.ContactAddressEmail, "Dana@BÜCHER.Example")
			case "other observation", "linked observation":
				id, err := st.EnsureParticipant("other@example.org", "Other", "example.org")
				require.NoError(err)
				if name == "linked observation" {
					_, err = st.LinkParticipants(before.ParticipantID, id)
					require.NoError(err)
					expected = append(expected, id)
				}
				_, err = st.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
					SourceID: &source.ID, ConversationID: &room, AddressKind: store.ContactAddressEmail, OriginalValue: newEmail,
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
				})
				require.NoError(err)
			case "older export":
				require.NoError(st.SetParticipantIdentifier(before.ParticipantID, "email", "Dana@BÜCHER.Example"))
			case "CardDAV":
				_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_participants SET carddav_owned=TRUE WHERE participant_id=?`), before.ParticipantID)
				require.NoError(err)
			}
			after := resolve("T1:UDANA", newEmail)
			assert.Zero(after.MergedParticipantID)
			assert.NotEqual(before.ParticipantID, after.ParticipantID)
			saved, err := st.GetPerson(person.ID)
			require.NoError(err)
			if name == "shared mailbox" || name == "other card" || name == "other observation" || name == "Matrix card" || name == "Matrix observation" {
				assert.Equal([]int64{before.ParticipantID}, saved.ParticipantIDs)
				return
			}
			assert.ElementsMatch(append(expected, after.ParticipantID), saved.ParticipantIDs)
			if name == "CardDAV" {
				assert.True(carddavfixture.BindingOwned(t, st, before.ParticipantID))
				assert.True(carddavfixture.BindingOwned(t, st, after.ParticipantID))
			}
			owner, err := st.EnsureParticipant(oldEmail, "Dana", "old.example")
			require.NoError(err)
			assert.Equal(before.ParticipantID, owner)
			assert.Equal(after.ParticipantID, resolve("T1:UDANA", newEmail).ParticipantID)
		})
	}
}

func TestChatProfileBeeperEmail(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSource("beeper", "account")
	require.NoError(err)
	room := storetest.FullObservationRoom(t, st, source.ID)
	resolve := func(user, email string) int64 {
		result, err := st.ResolveConversationParticipantContext(ctx, room, store.ConversationParticipantIdentity{
			IdentifierType: "beeper", IdentifierValue: beeperidentity.Fallback(source.Identifier, user), Email: email,
		})
		require.NoError(err)
		return result.ParticipantID
	}
	observe := func(user, slug, key string) int64 {
		id := resolve(user, "dana@old.example")
		service, _, err := st.EnsureCommunicationServiceContext(ctx, store.CommunicationServiceInput{Slug: slug, DisplayLabel: slug, ScopePolicy: store.ScopePolicyNone, Normalization: store.NormalizationNone, NormalizationVersion: 1})
		require.NoError(err)
		var scope *string
		if service.DefaultScopeKind != nil {
			scope = new("T1")
		}
		require.NoError(st.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", beeperidentity.Fallback(source.Identifier, user), &service.ID, service.DefaultScopeKind, scope))

		_, err = st.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
			SourceID: &source.ID, ConversationID: &room, ServiceSlug: &service.Slug, ScopeKind: service.DefaultScopeKind, ScopeValue: scope,
			AddressKind: store.ContactAddressProviderIdentity, OriginalValue: key, ProviderUserID: &key,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:" + source.Identifier + ":" + user)},
		})
		require.NoError(err)
		return id
	}
	before := observe("dana", "slack", "slack:123")
	require.Equal(before, observe("dana-teams", "teams", "teams:456"))
	person, _, err := st.CreatePersonFromParticipant(before)
	require.NoError(err)
	want := []int64{before, resolve("dana", "dana@new.example"), resolve("dana-teams", "dana@teams.example")}
	saved, err := st.GetPerson(person.ID)
	require.NoError(err)
	assert.ElementsMatch(want, saved.ParticipantIDs)
}

func TestChatProfileNewEmailObservedBySameCardDAVPerson(t *testing.T) {
	require := require.New(t)
	st, account, book := storetest.NewCardDAVStore(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSource("slack", "T1:UME")
	require.NoError(err)
	room := storetest.FullObservationRoom(t, st, source.ID)
	resolve := func(email string) int64 {
		result, err := st.ResolveConversationParticipantContext(ctx, room, store.ConversationParticipantIdentity{
			IdentifierType: "slack", IdentifierValue: "T1:UDANA", Email: email,
		})
		require.NoError(err)
		return result.ParticipantID
	}
	before := resolve("old@example.test")
	alias, err := st.EnsureParticipant("alias@example.test", "Dana", "example.test")
	require.NoError(err)
	card := carddavfixture.RemoteResource(book.CanonicalURL+"dana.vcf", "dana", "Dana", "old@example.test", "one")
	card.Emails = append(card.Emails, "alias@example.test")
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:dana\r\nFN:Dana\r\nEMAIL:old@example.test\r\nEMAIL:alias@example.test\r\nEND:VCARD\r\n")
	carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
	person := carddavfixture.BindingCardPerson(t, st, book, card.Href)
	require.ElementsMatch([]int64{before, alias}, person.ParticipantIDs)
	_, err = st.RecordContactObservationContext(ctx, alias, store.ParticipantContactObservationInput{
		SourceID: &source.ID, ConversationID: &room, AddressKind: store.ContactAddressEmail, OriginalValue: "new@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(err)
	after := resolve("new@example.test")
	saved, err := st.GetPerson(person.ID)
	require.NoError(err)
	assert.ElementsMatch(t, []int64{before, alias, after}, saved.ParticipantIDs)
}
