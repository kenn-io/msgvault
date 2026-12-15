package store_test

import (
	"database/sql"
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type ghostFixture struct{ id, source, room int64 }

func addGhost(t *testing.T, s *store.Store, account, user, service, provider string) ghostFixture {
	t.Helper()
	ctx := t.Context()
	src, err := s.GetOrCreateSource("beeper", account)
	require.NoError(t, err)
	room, err := s.EnsureConversation(ctx, src.ID, "room-"+account, "Synthetic")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(ctx, src.ID, "room-"+account, conversationpolicy.Full))
	value := beeperidentity.Fallback(account, user)
	id, err := s.EnsureParticipantByIdentifierContext(ctx, "beeper", value, "Same name")
	require.NoError(t, err)
	var slug *string
	if service != "" {
		svc, err := s.ResolveCommunicationServiceContext(ctx, service)
		require.NoError(t, err)
		require.NoError(t, s.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", value, &svc.ID, nil, nil))
		slug = &service
	}
	if provider == "" {
		provider = value
	}
	_, err = s.RecordContactObservationContext(ctx, id, store.ParticipantContactObservationInput{
		SourceID: &src.ID, ConversationID: &room, ServiceSlug: slug, AddressKind: store.ContactAddressProviderIdentity,
		ProviderUserID: &provider, OriginalValue: provider, Envelope: store.ValueEnvelopeInput{
			Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:" + account + ":" + user)},
	})
	require.NoError(t, err)
	return ghostFixture{id, src.ID, room}
}

func twitterGhosts(t *testing.T) (*store.Store, ghostFixture, ghostFixture) {
	t.Helper()
	s := testutil.NewTestStore(t)
	a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
	b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", store.ProviderIdentityKey("x", "account", "new", "123"))
	return s, a, b
}

func ghostRun(t *testing.T, s *store.Store, o store.BeeperGhostLinkOptions) *store.BeeperGhostLinkResult {
	t.Helper()
	r, err := s.LinkBeeperGhostParticipantsContext(t.Context(), o)
	require.NoError(t, err)
	return r
}

func ghostPreview(t *testing.T, s *store.Store) *store.BeeperGhostLinkResult {
	t.Helper()
	return ghostRun(t, s, store.BeeperGhostLinkOptions{DryRun: true})
}

func ghostApply(t *testing.T, s *store.Store) *store.BeeperGhostLinkResult {
	t.Helper()
	r := ghostPreview(t, s)
	return ghostRun(t, s, store.BeeperGhostLinkOptions{ReviewToken: r.ReviewToken})
}

func ghostCount(t *testing.T, s *store.Store, table string) int {
	t.Helper()
	var n int
	require.NoError(t, s.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n))
	return n
}

func TestBeeperGhostLinksPreviewApplyUndo(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	cold, err := s.EnsureConversation(ctx, b.source, "cold", "Cold")
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(ctx, b.source, "cold", conversationpolicy.Cold))
	for key, room := range map[string]int64{"one": b.room, "two": b.room, "hidden": cold} {
		_, err = s.UpsertMessageContext(ctx, &store.Message{SourceID: b.source, ConversationID: room, SourceMessageID: key, MessageType: "beeper", SenderID: sql.NullInt64{Int64: b.id, Valid: true}})
		require.NoError(t, err)
	}
	before := ghostCount(t, s, "participant_contact_observations")
	preview := ghostPreview(t, s)
	require.Len(t, preview.Clusters, 1)
	assert.Equal(t, "x", preview.Clusters[0].Network)
	assert.Equal(t, []store.BeeperGhostParticipant{
		{ParticipantID: a.id, ComponentID: a.id, SourceIDs: []int64{a.source}, PersonID: person.ID},
		{ParticipantID: b.id, ComponentID: b.id, SourceIDs: []int64{b.source}, MessagesSent: 2},
	}, preview.Clusters[0].Participants)
	raw, err := json.Marshal(preview)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "twitter")
	assert.NotContains(t, string(raw), "Same name")
	assert.False(t, linkedPair(t, s, a.id, b.id))
	assert.Zero(t, ghostCount(t, s, "beeper_ghost_link_batches"))
	assert.Zero(t, ghostCount(t, s, "identity_match_candidates"))
	assert.Equal(t, before, ghostCount(t, s, "participant_contact_observations"))
	applied := ghostRun(t, s, store.BeeperGhostLinkOptions{ReviewToken: preview.ReviewToken})
	require.Positive(t, applied.BatchID)
	preview.BatchID = applied.BatchID
	assert.Equal(t, preview, applied)
	assert.Equal(t, 1, applied.Links)
	assert.Equal(t, 1, applied.Memberships)
	assert.True(t, linkedPair(t, s, a.id, b.id))
	assert.Equal(t, 2, ghostCount(t, s, "person_participants"))
	assert.Equal(t, before, ghostCount(t, s, "participant_contact_observations"))
	again := ghostApply(t, s)
	assert.Zero(t, again.BatchID)
	assert.Contains(t, again.Skipped, store.BeeperGhostSkip{Network: "x", Reason: "already_linked", Count: 1})
	assert.Equal(t, 1, ghostCount(t, s, "beeper_ghost_link_batches"))

	undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: applied.BatchID, DryRun: true}
	check := ghostRun(t, s, undo)
	assert.True(t, linkedPair(t, s, a.id, b.id))
	assert.Equal(t, 2, ghostCount(t, s, "person_participants"))
	undo.DryRun = false
	assert.Equal(t, check, ghostRun(t, s, undo))
	assert.Equal(t, 1, check.Links)
	assert.Equal(t, 1, check.Memberships)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	person, err = s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{a.id}, person.ParticipantIDs)
	assert.Zero(t, ghostRun(t, s, undo).Links)
	declined := ghostApply(t, s)
	require.Len(t, declined.Clusters, 1)
	assert.Equal(t, "declined", declined.Clusters[0].Conflict)
	assert.Zero(t, declined.BatchID)
}

func TestBeeperGhostLinksProvenance(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	preview := ghostPreview(t, s)
	require.NoError(t, s.SetConversationPolicyOverride(ctx, b.source, "room-new", conversationpolicy.Cold))
	_, err := s.LinkBeeperGhostParticipantsContext(ctx, store.BeeperGhostLinkOptions{ReviewToken: preview.ReviewToken})
	require.ErrorIs(t, err, store.ErrIdentityMatchReviewStale)
	assert.Zero(t, ghostCount(t, s, "beeper_ghost_link_batches"))
	wrong := addGhost(t, s, "other", "@twitter_123:beeper.com", "x", "")
	_, err = s.DB().ExecContext(ctx, s.Rebind("UPDATE participant_contact_observations SET source_ref=? WHERE participant_id=?"), "beeper:old:@twitter_123:beeper.com", wrong.id)
	require.NoError(t, err)
	addGhost(t, s, "no-service", "@sh-twitter_123:beeper.com", "", "")
	addGhost(t, s, "bad-service", "@sh-meta_123:beeper.com", "instagram", "")
	addGhost(t, s, "bad-key", "@sh-twitter_123:beeper.com", "x", store.ProviderIdentityKey("x", "account", "bad-key", "junk:3:123"))
	addGhost(t, s, "other-network", "@sh-discord_123:beeper.local", "discord", "")
	addGhost(t, s, "bad-id", "@sh-signal_12025550100:beeper.com", "signal", "")
	addGhost(t, s, "phone", "@_test_imessagecloud_12025550100:beeper.com", "imessage", "")
	_, err = s.EnsureParticipantByPhone(ctx, "+12025550100", "Same name", "imessage")
	require.NoError(t, err)
	_, err = s.EnsureParticipantByIdentifier("beeper", "@twitter_123:beeper.local", "Same name")
	require.NoError(t, err)
	r := ghostApply(t, s)
	assert.Empty(t, r.Clusters)
	assert.ElementsMatch(t, []store.BeeperGhostSkip{
		{Network: "x", Reason: "account_unproven", Count: 2}, {Network: "x", Reason: "service_unverified", Count: 1},
		{Network: "messenger", Reason: "service_mismatch", Count: 1}, {Network: "x", Reason: "native_id_disagrees", Count: 1},
		{Network: "signal", Reason: "unparsed", Count: 1}, {Reason: "unsupported_network", Count: 1}, {Reason: "no_account", Count: 1},
	}, r.Skipped)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	assert.Zero(t, ghostCount(t, s, "participant_links"))
}

func TestBeeperGhostLinksGroups(t *testing.T) {
	s, a, b := twitterGhosts(t)
	old := addGhost(t, s, "old", "@facebookgo_123:beeper.com", "facebook", "")
	current := addGhost(t, s, "new", "@sh-meta_123:beeper.local", "messenger", "")
	tg := addGhost(t, s, "old", "@telegram_123:beeper.com", "telegram", store.ProviderIdentityKey("telegram", "service", "", "123"))
	tg2 := addGhost(t, s, "new", "@sh-telegram_123:beeper.local", "telegram", "")
	first := ghostApply(t, s)
	assert.Equal(t, 3, first.Links)
	assert.True(t, linkedPair(t, s, old.id, current.id))
	assert.True(t, linkedPair(t, s, tg.id, tg2.id))
	assert.False(t, linkedPair(t, s, a.id, current.id))
	assert.Zero(t, ghostCount(t, s, "persons"))
	const signalID = "00abcdef-0000-4000-8000-000000000001"
	left := addGhost(t, s, "old", "@_example_signal_"+signalID+":beeper.com", "signal", "")
	right := addGhost(t, s, "new", "@sh-signal_"+signalID+":beeper.local", "signal", "")
	second := ghostApply(t, s)
	assert.Equal(t, 1, second.Links)
	assert.NotEqual(t, first.BatchID, second.BatchID)
	ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: first.BatchID})
	assert.True(t, linkedPair(t, s, left.id, right.id))
	assert.False(t, linkedPair(t, s, a.id, b.id))
}

func TestBeeperGhostLinksConflicts(t *testing.T) {
	for _, reason := range []string{"two_people", "multiple_keys", "declined"} {
		t.Run(reason, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			switch reason {
			case "two_people":
				for _, id := range []int64{a.id, b.id} {
					_, _, err := s.CreatePersonFromParticipantContext(ctx, id)
					require.NoError(t, err)
				}
			case "multiple_keys":
				other := addGhost(t, s, "third", "@telegram_123:beeper.local", "telegram", "")
				_, err := s.LinkParticipants(other.id, a.id)
				require.NoError(t, err)
			case "declined":
				c := upsertPairCandidate(t, s, a.id, b.id, store.IdentityMatchDisplayName)
				_, err := s.DecideIdentityMatchCandidateContext(ctx, c.ID, store.IdentityMatchStateRejected, "user", nil)
				require.NoError(t, err)
			}
			r := ghostApply(t, s)
			require.Len(t, r.Clusters, 1)
			assert.Equal(t, reason, r.Clusters[0].Conflict)
			assert.Zero(t, r.BatchID)
			assert.False(t, linkedPair(t, s, a.id, b.id))
		})
	}
}

func TestBeeperGhostLinksUndoPreservesLaterDecisions(t *testing.T) {
	for _, action := range []string{"confirm", "accept", "promote", "merge", "unlink", "replace", "reconnect", "reinsert"} {
		t.Run(action, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			var other int64
			if action == "reconnect" {
				other, err = s.EnsureParticipant("peer@example.test", "Peer", "example.test")
				require.NoError(t, err)
				_, err = s.LinkParticipants(a.id, other)
				require.NoError(t, err)
			}
			batch := ghostApply(t, s)
			require.Positive(t, batch.BatchID)
			var id int64
			require.NoError(t, s.DB().QueryRowContext(ctx, "SELECT candidate_id FROM beeper_ghost_link_edges").Scan(&id))
			switch action {
			case "confirm":
				_, err = s.LinkParticipants(a.id, b.id)
			case "accept":
				candidate, getErr := s.GetIdentityMatchReviewContext(ctx, id)
				require.NoError(t, getErr)
				_, _, err = s.DecideIdentityMatchReviewedContext(ctx, id, candidate.ReviewToken, store.IdentityMatchStateAccepted, new("confirmed"))
			case "promote":
				_, _, err = s.CreatePersonFromParticipantContext(ctx, b.id)
			case "merge":
				person, err = s.GetPersonContext(ctx, person.ID)
				require.NoError(t, err)
				survivor := mustPromotedPerson(ctx, t, s, "other@example.test", "Other")
				_, err = s.MergePersonsContext(ctx, store.PersonMergeRequest{
					SurvivorID: survivor.ID, AbsorbedID: person.ID, ExpectedSurvivorRevision: survivor.Revision,
					ExpectedAbsorbedRevision: person.Revision, IdempotencyKey: "ghost-merge", Actor: "test"})
				person = survivor
			case "unlink":
				_, err = s.UnlinkParticipants(a.id, b.id)
			case "replace", "reconnect":
				if other == 0 {
					other = a.id
				}
				c := upsertPairCandidate(t, s, other, b.id, store.IdentityMatchStableProviderID)
				_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, c.ID, "system", nil)
			case "reinsert":
				_, err = s.DB().ExecContext(ctx, s.Rebind("DELETE FROM person_participants WHERE participant_id=?"), b.id)
				require.NoError(t, err)
				_, err = s.DB().ExecContext(ctx, s.Rebind("INSERT INTO person_participants(person_id,participant_id) VALUES(?,?)"), person.ID, b.id)
			}
			require.NoError(t, err)
			undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
			preview := ghostRun(t, s, undo)
			undo.DryRun = false
			r := ghostRun(t, s, undo)
			assert.Equal(t, preview, r)
			assert.Zero(t, r.Memberships)
			confirmed := action == "confirm" || action == "accept" || action == "replace" || action == "reconnect"
			assert.Equal(t, confirmed, linkedPair(t, s, a.id, b.id))
			p, err := s.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			assert.Contains(t, p.ParticipantIDs, b.id)
			if action == "accept" {
				c, err := s.GetIdentityMatchCandidateContext(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, store.IdentityMatchStateAccepted, c.State)
				assert.Equal(t, "confirmed", *c.Notes)
			}
		})
	}
}

func TestBeeperGhostLinksAtomic(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	_, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	preview := ghostPreview(t, s)
	third := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	_, err = s.LinkBeeperGhostParticipantsContext(ctx, store.BeeperGhostLinkOptions{ReviewToken: preview.ReviewToken})
	require.ErrorIs(t, err, store.ErrIdentityMatchReviewStale)
	// The second edge hits a uniqueness failure after the first one has
	// already linked and extended the person.
	_, err = s.DB().ExecContext(ctx, "CREATE UNIQUE INDEX one_edge_per_batch ON beeper_ghost_link_edges(batch_id)")
	require.NoError(t, err)
	_, err = s.LinkBeeperGhostParticipantsContext(ctx, store.BeeperGhostLinkOptions{ReviewToken: ghostPreview(t, s).ReviewToken})
	require.Error(t, err)
	for _, table := range []string{"beeper_ghost_link_batches", "beeper_ghost_link_edges", "beeper_ghost_link_members", "identity_match_candidates", "participant_links"} {
		assert.Zero(t, ghostCount(t, s, table), table)
	}
	assert.Equal(t, 1, ghostCount(t, s, "person_participants"))
	_, err = s.DB().ExecContext(ctx, "DROP INDEX one_edge_per_batch")
	require.NoError(t, err)
	apply := ghostApply(t, s)
	assert.Equal(t, 2, apply.Links)
	assert.True(t, linkedPair(t, s, b.id, third.id))
	undo := ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: apply.BatchID})
	assert.Equal(t, 2, undo.Memberships)
	assert.Equal(t, 1, ghostCount(t, s, "person_participants"))
}

func TestBeeperGhostLinksUpgrade(t *testing.T) {
	s := testutil.NewTestStore(t)
	ctx := t.Context()
	for _, table := range []string{"beeper_ghost_link_members", "beeper_ghost_link_edges", "beeper_ghost_link_batches"} {
		_, err := s.DB().ExecContext(ctx, "DROP TABLE "+table)
		require.NoError(t, err)
	}
	_, err := s.DB().ExecContext(ctx, "UPDATE archive_metadata SET value='71' WHERE key='schema_version'")
	require.NoError(t, err)
	require.NoError(t, s.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(t, s.ValidateSchemaContext(ctx))
	assert.Empty(t, ghostPreview(t, s).Clusters)
	for _, table := range []string{"beeper_ghost_link_members", "beeper_ghost_link_edges", "beeper_ghost_link_batches"} {
		assert.Zero(t, ghostCount(t, s, table))
	}
}

func TestBeeperGhostLinksBoundLastAndSourceMerge(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	third := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	peer, err := s.EnsureParticipant("existing@example.test", "Other", "example.test")
	require.NoError(t, err)
	_, err = s.LinkParticipants(b.id, peer)
	require.NoError(t, err)
	person, _, err := s.CreatePersonFromParticipantContext(ctx, third.id)
	require.NoError(t, err)
	_, err = s.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: a.source, IntoSourceID: b.source})
	require.NoError(t, err)
	applied := ghostApply(t, s)
	require.Len(t, applied.Clusters, 1)
	require.Len(t, applied.Clusters[0].Participants, 4)
	assert.Equal(t, []int64{a.source}, applied.Clusters[0].Participants[0].SourceIDs)
	assert.Equal(t, 3, applied.Memberships)
	undo := ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: applied.BatchID})
	assert.Equal(t, 3, undo.Memberships)
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{third.id}, got.ParticipantIDs)
	assert.True(t, linkedPair(t, s, b.id, peer))
}
