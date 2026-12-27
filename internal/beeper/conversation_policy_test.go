package beeper

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

// servedPolicyRoom serves one Beeper group so ensureConversation can verify
// its roster. Synthetic members pad the room to size.
func servedPolicyRoom(t *testing.T, accountID, chatID string, size int, members ...map[string]any) (*Importer, *store.Store, int64, *wire.Chat) {
	t.Helper()
	for i := len(members); i < size; i++ {
		members = append(members, map[string]any{"id": fmt.Sprintf("@member%d:beeper.local", i), "fullName": fmt.Sprintf("Member %d", i)})
	}
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{ID: chatID, AccountID: accountID, Network: "Signal", Title: "Room", Type: "group", Participants: members})
	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	sourceID := newBeeperTestSource(t, st, accountID)
	chat, err := imp.client.GetChat(t.Context(), chatID)
	require.NoError(t, err)
	return imp, st, sourceID, chat
}

func TestBeeperColdRoomResolvesRichIdentityOnceFull(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	imp, s, sourceID, chat := servedPolicyRoom(t, "account", "cold", 1,
		map[string]any{"id": "synthetic-user", "phoneNumber": "+12025550123", "fullName": "Cold User"})
	existing, err := s.EnsureParticipantByPhone(t.Context(), "+12025550123", "Independent Contact", "sms")
	requirements.NoError(err)
	_, err = s.EnsureConversation(t.Context(), sourceID, chat.ID, "Cold")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), sourceID, chat.ID, conversationpolicy.Cold))
	opts := ImportOptions{AccountID: "account", rosterState: &rosterWork{}}
	_, complete, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	requirements.True(complete)
	pid, _, err := s.ParticipantByIdentifier("beeper", beeperidentity.Fallback("account", "synthetic-user"))
	requirements.NoError(err)
	assertions.NotEqual(existing, pid)
	assertions.Empty(imp.res.rich)
	raw, err := s.ListParticipantObservationsContext(t.Context(), pid, true)
	requirements.NoError(err)
	var providerUserID string
	for _, observation := range raw {
		if observation.ProviderUserID != nil {
			providerUserID = *observation.ProviderUserID
		}
	}
	requirements.NotEmpty(providerUserID)
	eligible, err := s.FindObservationsByProviderUserIDContext(t.Context(), providerUserID, 0)
	requirements.NoError(err)
	assertions.Empty(eligible)

	// A promotion made outside the importer still reaches the finished roster.
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), sourceID, chat.ID, conversationpolicy.Full))
	_, complete, _, err = imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	requirements.True(complete)
	pid, _, err = s.ParticipantByIdentifier("beeper", beeperidentity.Fallback("account", "synthetic-user"))
	requirements.NoError(err)
	assertions.Equal(existing, pid)
	eligible, err = s.FindObservationsByProviderUserIDContext(t.Context(), providerUserID, 0)
	requirements.NoError(err)
	assertions.NotEmpty(eligible)
}

func TestBeeperColdPolicyKeepsEstablishedIdentityAndSelfActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	imp, s, sourceID, chat := servedPolicyRoom(t, "account", "cold", 1,
		map[string]any{"id": "synthetic-self", "phoneNumber": "+12025550124", "isSelf": true})
	imp.res.accountID = "account"
	existing, err := imp.res.resolveUser(t.Context(), &chat.Participants.Items[0].User)
	requirements.NoError(err)
	_, err = s.EnsureConversation(t.Context(), sourceID, chat.ID, "Cold")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), sourceID, chat.ID, conversationpolicy.Cold))
	room, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, ImportOptions{AccountID: "account"}, &ImportSummary{})
	requirements.NoError(err)
	pid, _, err := s.ParticipantByIdentifier("beeper", beeperidentity.Fallback("account", "synthetic-self"))
	requirements.NoError(err)
	assertions.Equal(existing, pid)
	now := time.Now().UTC().Truncate(time.Second)
	_, err = s.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "own", MessageType: "beeper", SenderID: sql.NullInt64{Int64: pid, Valid: true}, IsFromMe: true, SentAt: sql.NullTime{Time: now, Valid: true}})
	requirements.NoError(err)
	activity, err := s.ConversationLastActivityContext(t.Context(), room, now)
	requirements.NoError(err)
	assertions.Equal(now, activity)
}

func TestBeeperIdleSyncSkipsExclusivePolicyFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	members := []map[string]any{
		{"id": "@self:example.test", "fullName": "Self", "isSelf": true},
	}
	for i := range 21 {
		members = append(members, map[string]any{"id": fmt.Sprintf("@peer%02d:example.test", i), "fullName": fmt.Sprintf("Peer %02d", i)})
	}
	f := beepertest.New(t)
	chat := &beepertest.Chat{
		ID:           "!idle-cold:example.test",
		AccountID:    "signal",
		Network:      "Signal",
		Title:        "Idle Cold",
		Type:         "group",
		LastActivity: time.Now().UTC().Add(-time.Hour),
		Participants: members,
		Msgs: []beepertest.Message{{
			ID:         "msg-1",
			SortKey:    100,
			Timestamp:  time.Now().UTC().Add(-time.Hour),
			Text:       "quiet message",
			SenderID:   "@peer00:example.test",
			SenderName: "Peer 00",
		}},
	}
	f.AddChat(chat)
	// The connected account lets the import record a usable self proof, so
	// the second sync renews proof that actually feeds room activity.
	imp, st, closeServer := coldPolicyImporter(t, f)
	t.Cleanup(closeServer)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	requirements.Zero(sum.Errors)
	var raw string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT CAST(metadata AS TEXT) FROM conversations WHERE source_conversation_id=?`), chat.ID).Scan(&raw))
	var metadata struct {
		Route store.MessagingRouteEvidence `json:"messaging_route"`
	}
	requirements.NoError(json.Unmarshal([]byte(raw), &metadata))
	requirements.Empty(metadata.Route.Failure, "the first import must record a usable self proof")
	requirements.NotEmpty(metadata.Route.SelfParticipantIDs, "the first import must record a usable self proof")

	// Hold the shared policy fence during a second idle sync where Beeper
	// refreshes route evidence with a newer ObservedAt timestamp on the same
	// verified roster. RefreshConversationPolicyIfNeeded must skip the exclusive fence.
	var release func()
	if st.IsPostgreSQL() {
		tx, txErr := st.DB().BeginTx(t.Context(), nil)
		requirements.NoError(txErr)
		requirements.NoError(st.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
		release = func() { _ = tx.Rollback() }
	} else {
		var fenceErr error
		release, fenceErr = st.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
		requirements.NoError(fenceErr)
	}
	defer release()

	idleCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	sum, err = imp.Import(idleCtx, ImportOptions{AccountID: "signal", NoMedia: true})
	cancel()
	requirements.NoError(err, "idle Beeper sync with newer ObservedAt must not block on the exclusive policy fence")
	assertions.Zero(sum.Errors)
}

func TestBeeperColdPolicyFreshSelfMentionResolvesRosterOnNextVisit(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	imp, s, sourceID, chat := servedPolicyRoom(t, "self-account", "large", 21,
		map[string]any{"id": "new-self", "phoneNumber": "+12025550125", "isSelf": true})
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	opts := ImportOptions{AccountID: "self-account", rosterState: &rosterWork{}, routeAccount: &wire.Account{AccountID: "self-account", Status: "connected", Bridge: &wire.AccountBridge{Type: "signal"}}}
	room, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	full, err := s.ConversationFullEligibleContext(t.Context(), room)
	requirements.NoError(err)
	requirements.False(full)
	self, _, err := s.ParticipantByIdentifier("beeper", beeperidentity.Fallback(opts.AccountID, "new-self"))
	requirements.NoError(err)
	assertions.Empty(imp.res.rich)
	now := time.Now().UTC().Truncate(time.Second)
	message, err := s.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "mention-self", MessageType: "beeper", SentAt: sql.NullTime{Time: now, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipients(message, "mention", []int64{self}, []string{""}))
	activity, err := s.ConversationLastActivityContext(t.Context(), room, now)
	requirements.NoError(err)
	assertions.Equal(now, activity)
	refreshed, err := s.RefreshConversationPolicy(t.Context(), []int64{room}, now)
	requirements.NoError(err)
	assertions.Contains(refreshed.ChangedConversationIDs, room)
	revisited, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	assertions.Equal(room, revisited)
	assertions.NotEmpty(imp.res.rich)
	activity, err = s.ConversationLastActivityContext(t.Context(), room, now)
	requirements.NoError(err)
	assertions.Equal(now, activity)
}

func TestBeeperColdPolicyCapturesEveryRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("beeper", "multi-room")
	requirements.NoError(err)
	first, err := s.EnsureConversation(t.Context(), source.ID, "first", "First")
	requirements.NoError(err)
	second, err := s.EnsureConversation(t.Context(), source.ID, "second", "Second")
	requirements.NoError(err)
	pid, err := s.EnsureParticipantByIdentifier("beeper", "multi-room-user", "")
	requirements.NoError(err)
	recorder := newObservationRecorder(s)
	user := &wire.User{ID: "multi-room-user", Email: "rooms@example.org"}
	cc := captureContext{SourceID: source.ID, ConversationID: first, AccountID: "multi-room", Network: "Signal"}
	initial, err := recorder.capture(t.Context(), pid, user, cc)
	requirements.NoError(err)
	requirements.Len(initial, 1)
	cc.ConversationID = second
	repeated, err := recorder.capture(t.Context(), pid, user, cc)
	requirements.NoError(err)
	requirements.Len(repeated, 1)
	assertions.False(repeated[0].Created)
	assertions.Equal(initial[0].Observation.Envelope.ID, repeated[0].Observation.Envelope.ID)
	var count int
	requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT COUNT(*) FROM participant_contact_observation_conversations WHERE observation_id=?`), initial[0].Observation.Envelope.ID).Scan(&count))
	assertions.Equal(2, count)
	repeated, err = recorder.capture(t.Context(), pid, user, cc)
	requirements.NoError(err)
	assertions.Empty(repeated)
}

func TestBeeperColdPolicyConfirmsSelfBeforeRichAdmission(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	imp, s, sourceID, chat := servedPolicyRoom(t, "history-account", "history-room", 21,
		map[string]any{"id": "history-self", "isSelf": true, "phoneNumber": "+12025550126"})
	// Classification must be on: otherwise every room is full and the test
	// cannot tell whether self proof arrived before rich admission.
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), sourceID, chat.ID, "History")
	requirements.NoError(err)
	resolver := newParticipantResolver(s, "history-account")
	self, err := resolver.resolveID(t.Context(), "history-self", "")
	requirements.NoError(err)
	now := time.Now().UTC().Truncate(time.Second)
	_, err = s.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "historical-own", MessageType: "beeper", SenderID: sql.NullInt64{Int64: self, Valid: true}, SentAt: sql.NullTime{Time: now, Valid: true}})
	requirements.NoError(err)
	full, err := s.ConversationFullEligibleContext(t.Context(), room)
	requirements.NoError(err)
	requirements.False(full, "the own message does not count until the sender is proven to be the user")
	opts := ImportOptions{AccountID: "history-account", routeAccount: &wire.Account{AccountID: "history-account", Status: "connected", Bridge: &wire.AccountBridge{Type: "signal"}}}
	conversationID, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	assertions.Equal(room, conversationID)
	full, err = s.ConversationFullEligibleContext(t.Context(), room)
	requirements.NoError(err)
	assertions.True(full)
	assertions.NotEmpty(imp.res.rich)
}

func TestBeeperColdPolicyLateEvidenceDoesNotFailCapture(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	s.DB().SetMaxOpenConns(1)
	source, err := s.GetOrCreateSource("beeper", "late-account")
	requirements.NoError(err)
	room := fullBeeperObservationRoom(t, s, source.ID)
	left, err := s.EnsureParticipantByIdentifier("test", "late-left", "")
	requirements.NoError(err)
	right, err := s.EnsureParticipantByIdentifier("test", "late-right", "")
	requirements.NoError(err)
	user := &wire.User{ID: "late-shared-user", PhoneNumber: "+12025550127"}
	imp := NewImporter(s, nil)
	peer, err := imp.obs.capture(t.Context(), right, user, captureContext{SourceID: source.ID, ConversationID: room, AccountID: "late-account", Network: "Signal"})
	requirements.NoError(err)
	requirements.Len(peer, 1)
	obs := peer[0].Observation
	candidate, _, err := s.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right, Basis: store.IdentityMatchStableProviderID, ServiceSlug: obs.ServiceSlug, NormalizedValue: obs.ProviderUserID, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceUser})
	requirements.NoError(err)
	imp.matcher.beforeEvidenceWrite = func() {
		imp.matcher.beforeEvidenceWrite = nil
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), source.ID, "identity-test-room", conversationpolicy.Cold))
	}
	sum := &ImportSummary{}
	imp.captureObservations(t.Context(), left, user, &wire.Chat{Network: "Signal"}, source.ID, room, "late-account", "", sum)
	assertions.Nil(imp.matcher.beforeEvidenceWrite, "exercise demotion immediately before evidence publication")
	assertions.Zero(sum.Errors)
	assertions.EqualValues(1, sum.ObservationsRecorded)
	kept, err := s.GetIdentityMatchCandidateContext(t.Context(), candidate.ID)
	requirements.NoError(err)
	assertions.Empty(kept.Evidence)
	assertions.False(linked(t, s, left, right))
}

// A Full room whose roster grows past the participant limit must be demoted
// before its new members are resolved, so their contact details cannot merge
// identities.
func TestBeeperGrownRoomIsDemotedBeforeRichResolution(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := beepertest.New(t)
	room := &beepertest.Chat{ID: "growing", AccountID: "account", Network: "Signal", Title: "Room", Type: "group",
		Participants: []map[string]any{{"id": "@member0:beeper.local"}, {"id": "@member1:beeper.local"}}}
	f.AddChat(room)
	imp, s, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	sourceID := newBeeperTestSource(t, s, "account")
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	existing, err := s.EnsureParticipantByPhone(t.Context(), "+12025550131", "Independent Contact", "sms")
	requirements.NoError(err)
	opts := ImportOptions{AccountID: "account", rosterState: &rosterWork{}}
	chat, err := imp.client.GetChat(t.Context(), room.ID)
	requirements.NoError(err)
	conversationID, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	// The chat sync clears the repair marker and refreshes policy after a visit.
	requirements.NoError(s.SetConversationRosterRepairPendingContext(t.Context(), conversationID, false))
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{conversationID}, time.Now())
	requirements.NoError(err)
	full, err := s.ConversationFullEligibleContext(t.Context(), conversationID)
	requirements.NoError(err)
	requirements.True(full, "a two-member room is within the limit")

	f.Mu.Lock()
	room.Participants = append(room.Participants, map[string]any{"id": "@phone-member:beeper.local", "phoneNumber": "+12025550131"})
	for i := 2; len(room.Participants) < 22; i++ {
		room.Participants = append(room.Participants, map[string]any{"id": fmt.Sprintf("@member%d:beeper.local", i)})
	}
	f.Mu.Unlock()
	chat, err = imp.client.GetChat(t.Context(), room.ID)
	requirements.NoError(err)
	revisited, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, opts, &ImportSummary{})
	requirements.NoError(err)
	assertions.Equal(conversationID, revisited)
	full, err = s.ConversationFullEligibleContext(t.Context(), conversationID)
	requirements.NoError(err)
	assertions.False(full, "22 members exceed the limit")
	member, _, err := s.ParticipantByIdentifier("beeper", beeperidentity.Fallback("account", "@phone-member:beeper.local"))
	requirements.NoError(err)
	assertions.NotZero(member)
	assertions.NotEqual(existing, member, "the demoted room's phone must not merge the member")
}

// A message-first visit skips the roster but still demotes a Full room whose
// roster outgrew its limit before its messages resolve anyone.
func TestBeeperGrownRoomIsDemotedBeforeMessageFirstVisit(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := beepertest.New(t)
	room := &beepertest.Chat{ID: "growing-messages", AccountID: "account", Network: "Signal", Title: "Room", Type: "group",
		Participants: []map[string]any{{"id": "@member0:beeper.local"}, {"id": "@member1:beeper.local"}}}
	f.AddChat(room)
	imp, s, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	sourceID := newBeeperTestSource(t, s, "account")
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	existing, err := s.EnsureParticipantByPhone(t.Context(), "+12025550132", "Independent Contact", "sms")
	requirements.NoError(err)
	work := &rosterWork{}
	chat, err := imp.client.GetChat(t.Context(), room.ID)
	requirements.NoError(err)
	conversationID, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, ImportOptions{AccountID: "account", rosterState: work}, &ImportSummary{})
	requirements.NoError(err)
	requirements.NoError(s.SetConversationRosterRepairPendingContext(t.Context(), conversationID, false))
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{conversationID}, time.Now())
	requirements.NoError(err)
	full, err := s.ConversationFullEligibleContext(t.Context(), conversationID)
	requirements.NoError(err)
	requirements.True(full, "a two-member room is within the limit")

	f.Mu.Lock()
	room.Participants = append(room.Participants, map[string]any{"id": "@phone-member:beeper.local", "phoneNumber": "+12025550132"})
	for i := 2; len(room.Participants) < 22; i++ {
		room.Participants = append(room.Participants, map[string]any{"id": fmt.Sprintf("@member%d:beeper.local", i)})
	}
	f.Mu.Unlock()
	chat, err = imp.client.GetChat(t.Context(), room.ID)
	requirements.NoError(err)
	_, complete, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, ImportOptions{AccountID: "account", rosterState: work, skipRoster: true}, &ImportSummary{})
	requirements.NoError(err)
	requirements.False(complete, "the message-first visit defers the changed roster")
	message := &wire.Message{ID: "mention-after-growth", SenderID: "@member0:beeper.local", Text: "Synthetic text", Mentions: []string{"@phone-member:beeper.local"}}
	requirements.NoError(imp.persistMessage(t.Context(), &chatScope{convID: conversationID, sourceID: sourceID, cs: &ChatState{}}, message, map[string]int64{}, &ImportSummary{}))
	member, _, err := s.ParticipantByIdentifier("beeper", beeperidentity.Fallback("account", "@phone-member:beeper.local"))
	requirements.NoError(err)
	assertions.NotZero(member)
	assertions.NotEqual(existing, member, "a grown room's listing must not merge the mentioned member")
}

// serial: changes tailScanInterval.
func TestStubRetention(t *testing.T) {
	setup := func(t *testing.T, f *beepertest.Server, chat *beepertest.Chat) (*Importer, *store.Store) {
		t.Helper()
		f.AddChat(chat)
		imp, st, closeServer := coldPolicyImporter(t, f)
		t.Cleanup(closeServer)
		settings := conversationpolicy.RecommendedSettings()
		settings.Overrides = []conversationpolicy.Override{{SourceType: "beeper", SourceIdentifier: "signal", ConversationID: chat.ID, Tier: conversationpolicy.Stub}}
		_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
		require.NoError(t, err)
		return imp, st
	}

	t.Run("incomplete roster includes sender of omitted message", func(t *testing.T) {
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{
			ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now,
			ParticipantsTruncated: true, DetailTruncated: true,
			Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@peer:example.test"}},
			Msgs:         []beepertest.Message{{ID: "noise", SortKey: 1, Timestamp: now, Text: "noise", SenderID: "@peer:example.test"}},
		}
		imp, st := setup(t, beepertest.New(t), chat)
		sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
		require.NoError(t, err)
		assert.Zero(t, sum.MessagesAdded)
		var members int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversation_participants").Scan(&members))
		assert.Equal(t, 2, members)
	})

	t.Run("paginated replies and tail scan", func(t *testing.T) {
		f := beepertest.New(t)
		f.PageSize = 1
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Title: "Room", Type: "group", LastActivity: now, Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@peer:example.test"}}, Msgs: []beepertest.Message{
			{ID: "noise"},
			{ID: "mine", SenderID: "@self:example.test"},
			{ID: "reply", LinkedMessageID: "mine"},
			{ID: "peer-reply-1", LinkedMessageID: "noise"},
			{ID: "peer-reply-2", LinkedMessageID: "noise"},
			{ID: "mention", Mentions: []string{"@self:example.test"}},
		}}
		for i := range chat.Msgs {
			m := &chat.Msgs[i]
			m.SortKey = i + 5
			m.Timestamp = now.Add(time.Duration(i) * time.Second)
			m.Text = m.ID
			if m.SenderID == "" {
				m.SenderID = "@peer:example.test"
			}
		}
		imp, st := setup(t, f, chat)
		sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
		require.NoError(t, err)
		ids, err := st.MessageExistsBatchContext(t.Context(), sum.SourceID, []string{"mine", "reply", "mention", "noise", "peer-reply-1", "peer-reply-2"})
		require.NoError(t, err)
		assert.Len(t, ids, 3)
		assert.NotContains(t, ids, "noise")
		var parentFetches int
		for _, request := range f.Requests() {
			if request == "/v1/chats/"+chat.ID+"/messages/noise" {
				parentFetches++
			}
		}
		assert.Equal(t, 1, parentFetches)

		defer func(d time.Duration) { tailScanInterval = d }(tailScanInterval)
		tailScanInterval = 0
		opts := ImportOptions{AccountID: "signal", NoMedia: true}
		chat.TailCountdown = true
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Zero(t, sum.ChatsReopened)
		chat.TailCountdown = false
		f.PrependMsgs(chat.ID, beepertest.Message{ID: "older", SortKey: 3, Timestamp: now.Add(-time.Hour), Text: "older", SenderID: "@self:example.test", IsSender: true}, beepertest.Message{ID: "ignored", SortKey: 4, Timestamp: now.Add(-time.Minute), Text: "peer", SenderID: "@peer:example.test"})
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.EqualValues(t, 1, sum.ChatsReopened)
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Zero(t, sum.ChatsReopened)
		f.PrependMsgs(chat.ID, beepertest.Message{ID: "early-reply", LinkedMessageID: "older", SortKey: 2, Timestamp: now.Add(-2 * time.Hour), Text: "reply", SenderID: "@peer:example.test"})
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.EqualValues(t, 1, sum.ChatsReopened)
	})

	t.Run("tail probe resolves unarchived parents", func(t *testing.T) {
		defer func(d time.Duration) { tailScanInterval = d }(tailScanInterval)
		tailScanInterval = 0
		f := beepertest.New(t)
		now := time.Now().UTC().Add(-60 * 24 * time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now,
			Participants: []map[string]any{{"id": "peer"}},
			Msgs:         []beepertest.Message{{ID: "parent", Text: "peer", SenderID: "peer", SortKey: 3, Timestamp: now}}}
		imp, st := setup(t, f, chat)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}
		_, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		f.PrependMsgs(chat.ID, beepertest.Message{ID: "ignored", LinkedMessageID: "parent", SortKey: 2, Timestamp: now.Add(-time.Minute), Text: "reply", SenderID: "peer"})
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Zero(t, sum.ChatsReopened)

		f.PrependMsgs(chat.ID, beepertest.Message{ID: "reply", LinkedMessageID: "missing", SortKey: 1, Timestamp: now.Add(-time.Hour), Text: "reply", SenderID: "peer"})
		f.SetMessageGetFailure("missing", true)
		sum, err = imp.Import(t.Context(), opts)
		var partial *PartialSyncError
		require.ErrorAs(t, err, &partial)
		assert.Positive(t, sum.FetchErrors)
		assert.Zero(t, sum.ChatsReopened)

		f.SetMessageGetFailure("missing", false)
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.EqualValues(t, 1, sum.ChatsReopened)
		ids, err := st.MessageExistsBatchContext(t.Context(), sum.SourceID, []string{"ignored", "reply"})
		require.NoError(t, err)
		assert.Contains(t, ids, "reply")
		assert.NotContains(t, ids, "ignored")
	})

	t.Run("message first roster retry", func(t *testing.T) {
		f := beepertest.New(t)
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now, ParticipantsTruncated: true, Participants: []map[string]any{{"id": "peer"}, {"id": "self", "isSelf": true}}, Msgs: []beepertest.Message{{ID: "mention", Text: "mention", Mentions: []string{"self"}, SenderID: "peer", SortKey: 1, Timestamp: now}}}
		imp, st := setup(t, f, chat)
		src := newBeeperTestSource(t, st, "signal")
		listing, err := imp.client.GetChat(t.Context(), chat.ID)
		require.NoError(t, err)
		listing.Participants.Items = listing.Participants.Items[:1]
		listing.Participants.HasMore = true
		state := NewSyncState()
		opts := ImportOptions{AccountID: "signal", Scheduled: true, NoMedia: true}
		for _, fail := range []bool{true, false} {
			state.EnsureChat(chat.ID).RosterWork = &rosterWork{}
			f.SetChatGetFailure(chat.ID, fail)
			sum := &ImportSummary{}
			_, complete, err := imp.syncChat(t.Context(), 0, src, listing, opts, state, time.Time{}, false, false, sum)
			require.NoError(t, err)
			if fail {
				assert.False(t, complete)
				assert.Positive(t, sum.FetchErrors)
			}
			ids, err := st.MessageExistsBatchContext(t.Context(), src, []string{"mention"})
			require.NoError(t, err)
			assert.Equal(t, !fail, ids["mention"] != 0)
		}
	})

	t.Run("missing parent retry", func(t *testing.T) {
		f := beepertest.New(t)
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now, Participants: []map[string]any{{"id": "peer"}}, Msgs: []beepertest.Message{{ID: "reply", Text: "reply", LinkedMessageID: "missing", SenderID: "peer", SortKey: 1, Timestamp: now}}}
		imp, st := setup(t, f, chat)
		for _, fail := range []bool{true, false} {
			f.SetMessageGetFailure("missing", fail)
			sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
			if fail {
				var partial *PartialSyncError
				require.ErrorAs(t, err, &partial)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, fail, sum.FetchErrors > 0)
			ids, err := st.MessageExistsBatchContext(t.Context(), sum.SourceID, []string{"reply"})
			require.NoError(t, err)
			assert.Equal(t, !fail, ids["reply"] != 0)
		}
	})

	t.Run("omitted parent leaves no reply debt after reanchor", func(t *testing.T) {
		f := beepertest.New(t)
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now,
			Participants: []map[string]any{{"id": "peer"}, {"id": "self", "isSelf": true}},
			Msgs: []beepertest.Message{
				{ID: "parent", Text: "parent", SenderID: "peer", SortKey: 1, Timestamp: now},
				{ID: "reply", Text: "reply", LinkedMessageID: "parent", SenderID: "self", IsSender: true, SortKey: 2, Timestamp: now.Add(time.Second)},
			}}
		imp, st := setup(t, f, chat)
		src := newBeeperTestSource(t, st, "signal")
		listing, err := imp.client.GetChat(t.Context(), chat.ID)
		require.NoError(t, err)
		state := NewSyncState()
		opts := ImportOptions{AccountID: "signal", NoMedia: true, hasAnyInvalidatedMessages: true}
		_, _, err = imp.syncChat(t.Context(), 0, src, listing, opts, state, time.Time{}, false, false, &ImportSummary{})
		require.NoError(t, err)
		ids, err := st.MessageExistsBatchContext(t.Context(), src, []string{"parent", "reply"})
		require.NoError(t, err)
		require.Contains(t, ids, "reply")
		require.NotContains(t, ids, "parent")
		assert.Empty(t, state.EnsureChat(chat.ID).PendingReplies)
	})

	t.Run("omitted history does not reopen backfill", func(t *testing.T) {
		defer func(d time.Duration) { tailScanInterval = d }(tailScanInterval)
		tailScanInterval = 0
		f := beepertest.New(t)
		f.PageSize = 1
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now,
			Participants: []map[string]any{{"id": "peer"}},
			Msgs:         []beepertest.Message{{ID: "first", Text: "first", SenderID: "peer", SortKey: maxTailProbePages + 1, Timestamp: now}}}
		imp, _ := setup(t, f, chat)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}
		_, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		for i := maxTailProbePages; i > 0; i-- {
			f.PrependMsgs(chat.ID, beepertest.Message{ID: strconv.Itoa(i), SortKey: i, Timestamp: now.Add(-time.Duration(maxTailProbePages+1-i) * time.Minute), Text: "noise", SenderID: "peer"})
		}
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Zero(t, sum.ChatsReopened)
	})

	t.Run("same page parent", func(t *testing.T) {
		f := beepertest.New(t)
		now := time.Now().UTC().Add(-time.Hour)
		chat := &beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Type: "group", LastActivity: now,
			Participants: []map[string]any{{"id": "peer"}, {"id": "other"}},
			Msgs: []beepertest.Message{
				{ID: "parent", Text: "parent", SenderID: "peer", SortKey: 1, Timestamp: now},
				{ID: "reply", Text: "reply", LinkedMessageID: "parent", SenderID: "other", SortKey: 2, Timestamp: now.Add(time.Second)},
			}}
		imp, st := setup(t, f, chat)
		sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
		require.NoError(t, err)
		assert.NotContains(t, f.Requests(), "/v1/chats/"+chat.ID+"/messages/parent")
		ids, err := st.MessageExistsBatchContext(t.Context(), sum.SourceID, []string{"parent", "reply"})
		require.NoError(t, err)
		assert.Empty(t, ids)
	})
}

func TestSkipRetentionRecovery(t *testing.T) {
	f := beepertest.New(t)
	now := time.Now().UTC().Add(-time.Hour)
	f.AddChat(&beepertest.Chat{ID: "!room:example.test", AccountID: "signal", Network: "Signal", Title: "Room", Type: "group", LastActivity: now,
		Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@peer:example.test"}},
		Msgs:         []beepertest.Message{{ID: "history", SortKey: 1, Timestamp: now, Text: "history", SenderID: "@peer:example.test"}}})
	imp, st, closeServer := coldPolicyImporter(t, f)
	t.Cleanup(closeServer)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "beeper", SourceIdentifier: "signal", ConversationID: "!room:example.test", Tier: conversationpolicy.Skip}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	var members, messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversation_participants").Scan(&members))
	assert.Positive(t, members)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Zero(t, messages)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, "!room:example.test", conversationpolicy.Full))
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Equal(t, 1, messages)
}

func TestLegacyStubMention(t *testing.T) {
	cc := chatScope{self: map[string]bool{"@me:example.test": true}}
	const link = `<a href="https://matrix.to/#/@me:example.test">Me</a>`
	assert.True(t, cc.directlyInvolvesOwner(&wire.Message{Text: link}))
	assert.True(t, cc.directlyInvolvesOwner(&wire.Message{Text: "<a href='https://matrix.to/#/@me:example.test'>Me</a>"}))
	assert.True(t, cc.directlyInvolvesOwner(&wire.Message{Text: "<p> one <p> " + link}))
	assert.False(t, cc.directlyInvolvesOwner(&wire.Message{Text: `<a data-href="https://matrix.to/#/@me:example.test">Me</a>`}))
	assert.False(t, cc.directlyInvolvesOwner(&wire.Message{Text: link, Mentions: []string{}}))
	assert.False(t, cc.directlyInvolvesOwner(&wire.Message{Text: "<mx-reply>" + link + "</mx-reply>hello"}))
	assert.False(t, cc.directlyInvolvesOwner(&wire.Message{Text: `<a href="https://matrix.to/#/@me:example.test.other">Peer</a>`}))
}

func TestStubReconnectsArchivedPeerMessage(t *testing.T) {
	ctx := t.Context()
	f := beepertest.New(t)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	chat := &beepertest.Chat{
		ID: "!room:example.test", AccountID: "signal", Network: "Signal", Title: "Room", Type: "group",
		Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@peer:example.test"}},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "older", SenderID: "@peer:example.test"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "anchor", SenderID: "@peer:example.test"},
		},
		LastActivity: base.Add(time.Minute),
	}
	f.AddChat(chat)
	imp, st, done := newTestImporter(t, f)
	t.Cleanup(done)
	opts := ImportOptions{AccountID: "signal", NoMedia: true, Full: true}
	_, err := imp.Import(ctx, opts)
	require.NoError(t, err)
	var original int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&original))

	chat.Msgs[0].ID = "new-1"
	chat.Msgs[1].ID = "new-2"
	applied, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(t, err)
	require.Equal(t, int64(1), applied.MessagesRekeyed)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "beeper", SourceIdentifier: "signal", ConversationID: chat.ID, Tier: conversationpolicy.Stub}}
	_, err = st.ConfigureConversationPolicy(ctx, settings, time.Now())
	require.NoError(t, err)
	_, err = imp.Import(ctx, opts)
	require.NoError(t, err)
	var liveID string
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT source_message_id FROM messages WHERE id = ?`), original).Scan(&liveID))
	assert.Equal(t, "new-1", liveID)
}
