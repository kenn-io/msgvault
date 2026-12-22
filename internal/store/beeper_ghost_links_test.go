package store_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type ghostFixture struct{ id, source, room int64 }

func addGhost(t *testing.T, s *store.Store, account, user, service, provider string) ghostFixture {
	t.Helper()
	ctx := t.Context()
	src, err := s.GetOrCreateSource("beeper", account)
	require.NoError(t, err)
	room := fullObservationTestRoom(t, s, src.ID)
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
			Source: store.ProvenanceArchiveObservation, SourceRef: new(beeperidentity.ObservationSourceRef(account, user))},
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

func assertGhostUndo(t *testing.T, s *store.Store, preview, actual *store.BeeperGhostLinkResult) {
	t.Helper()
	assert.Zero(t, preview.IdentityRevision)
	if actual.IdentityRevision != 0 {
		revision, err := s.IdentityRevisionContext(t.Context())
		require.NoError(t, err)
		assert.Equal(t, revision, actual.IdentityRevision)
	}
	want := *preview
	want.IdentityRevision = actual.IdentityRevision
	assert.Equal(t, &want, actual)
}

func ghostUndo(t *testing.T, s *store.Store, batch *store.BeeperGhostLinkResult) *store.BeeperGhostLinkResult {
	t.Helper()
	undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
	preview := ghostRun(t, s, undo)
	undo.DryRun = false
	actual := ghostRun(t, s, undo)
	assertGhostUndo(t, s, preview, actual)
	return actual
}

func TestBeeperGhostLinksPreviewApplyUndo(t *testing.T) {
	for _, opts := range []store.BeeperGhostLinkOptions{
		{},
		{BatchID: 3},
		{Undo: true},
		{Undo: true, BatchID: -1},
		{Undo: true, BatchID: 3, ReviewToken: "token"},
		{DryRun: true, BatchID: 3},
		{DryRun: true, ReviewToken: "token"},
	} {
		require.ErrorIs(t, opts.Validate(), store.ErrBeeperLinkOptions, "%+v", opts)
	}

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
	before := tableRowCount(t, s, "participant_contact_observations")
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
	assert.Zero(t, tableRowCount(t, s, "beeper_ghost_link_batches"))
	assert.Zero(t, tableRowCount(t, s, "identity_match_candidates"))
	assert.Equal(t, before, tableRowCount(t, s, "participant_contact_observations"))
	applied := ghostRun(t, s, store.BeeperGhostLinkOptions{ReviewToken: preview.ReviewToken})
	require.Positive(t, applied.BatchID)
	preview.BatchID = applied.BatchID
	preview.IdentityRevision = applied.IdentityRevision
	assert.Positive(t, applied.IdentityRevision)
	assert.Equal(t, preview, applied)
	assert.Equal(t, 1, applied.Links)
	assert.Equal(t, 1, applied.Memberships)
	assert.True(t, linkedPair(t, s, a.id, b.id))
	assert.Equal(t, 2, tableRowCount(t, s, "person_participants"))
	assert.Equal(t, before, tableRowCount(t, s, "participant_contact_observations"))
	again := ghostApply(t, s)
	assert.Zero(t, again.BatchID)
	assert.Contains(t, again.Skipped, store.BeeperGhostSkip{Network: "x", Reason: "already_linked", Count: 1})
	assert.Equal(t, 1, tableRowCount(t, s, "beeper_ghost_link_batches"))

	undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: applied.BatchID, DryRun: true}
	check := ghostRun(t, s, undo)
	assert.True(t, linkedPair(t, s, a.id, b.id))
	assert.Equal(t, 2, tableRowCount(t, s, "person_participants"))
	undo.DryRun = false
	assertGhostUndo(t, s, check, ghostRun(t, s, undo))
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
	require.NoError(t, s.SetConversationPolicyOverride(ctx, b.source, "identity-test-room", conversationpolicy.Cold))
	_, err := s.LinkBeeperGhostParticipantsContext(ctx, store.BeeperGhostLinkOptions{ReviewToken: preview.ReviewToken})
	require.ErrorIs(t, err, store.ErrIdentityMatchReviewStale)
	assert.Zero(t, tableRowCount(t, s, "beeper_ghost_link_batches"))
	wrong := addGhost(t, s, "other", "@twitter_123:beeper.com", "x", "")
	_, err = s.DB().ExecContext(ctx, s.Rebind("UPDATE participant_contact_observations SET source_ref=? WHERE participant_id=?"), "beeper:old:@twitter_123:beeper.com", wrong.id)
	require.NoError(t, err)
	addGhost(t, s, "no-service", "@sh-twitter_123:beeper.com", "", "")
	addGhost(t, s, "bad-service", "@sh-meta_123:beeper.com", "instagram", "")
	addGhost(t, s, "bad-key", "@sh-twitter_123:beeper.com", "x", store.ProviderIdentityKey("x", "account", "bad-key", "junk:3:123"))
	addGhost(t, s, "other-network", "@sh-discord_123:beeper.local", "discord", "")
	addGhost(t, s, "bad-id", "@sh-signal_12025550100:beeper.com", "signal", "")
	addGhost(t, s, "malformed", "@sh-signal_invalid:beeper.com", "signal", "")
	addGhost(t, s, "unsupported", "@instagram_123:beeper.local", "instagram", "")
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
		{Network: "signal", Reason: "unparsed", Count: 1}, {Reason: "unsupported_network", Count: 1},
		{Network: "signal", Reason: "phone_based", Count: 1}, {Reason: "phone_based", Count: 1}, {Reason: "no_account", Count: 1},
	}, r.Skipped)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	assert.Zero(t, tableRowCount(t, s, "participant_links"))
}

func TestBeeperGhostLinksAmbiguousMeta(t *testing.T) {
	s := testutil.NewTestStore(t)
	// An opaque account can register its bridge prefix as the service.
	_, _, err := s.EnsureCommunicationServiceContext(t.Context(), store.CommunicationServiceInput{
		Slug: "sh-meta", DisplayLabel: "Opaque", ScopePolicy: store.ScopePolicyOptional,
		Normalization: store.NormalizationNone, NormalizationVersion: 1,
	})
	require.NoError(t, err)
	old := addGhost(t, s, "old", "@facebookgo_42:beeper.com", "facebook", "")
	opaque := addGhost(t, s, "opaque", "@sh-meta_42:beeper.local", "sh-meta", "")
	assert.Empty(t, ghostPreview(t, s).Clusters)

	verified := addGhost(t, s, "verified", "@sh-meta_42:beeper.local", "messenger", "")
	assert.Equal(t, 1, ghostApply(t, s).Links)
	assert.True(t, linkedPair(t, s, old.id, verified.id))
	assert.False(t, linkedPair(t, s, old.id, opaque.id))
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
	assert.Zero(t, tableRowCount(t, s, "persons"))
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
				other := addGhost(t, s, "third", "@twitter_456:beeper.local", "x", "")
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

func TestBeeperGhostLinksGeneratedPeerConflicts(t *testing.T) {
	for _, tc := range []struct {
		kind  store.ContactAddressKind
		value string
	}{
		{store.ContactAddressEmail, "shared@example.test"},
		{store.ContactAddressPhone, "+12025550123"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			for i, ghost := range []ghostFixture{a, b} {
				peer, err := s.EnsureParticipantByIdentifier("example", fmt.Sprintf("peer-%d", i), "Peer")
				require.NoError(t, err)
				_, err = s.LinkParticipants(ghost.id, peer)
				require.NoError(t, err)
				result, err := s.RecordContactObservationContext(t.Context(), peer, store.ParticipantContactObservationInput{
					AddressKind: tc.kind, OriginalValue: tc.value,
					Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
				})
				require.NoError(t, err)
				require.Equal(t, i == 1, result.Conflicting)
			}
			preview := ghostPreview(t, s)
			require.Len(t, preview.Clusters, 1)
			assert.Equal(t, "declined", preview.Clusters[0].Conflict)
			assert.Zero(t, preview.Links)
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
			r := ghostUndo(t, s, batch)
			if action == "replace" || action == "reconnect" {
				assert.Zero(t, r.Links)
				assert.Positive(t, r.IdentityRevision)
			}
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
	for _, table := range []string{"beeper_ghost_link_batches", "beeper_ghost_link_edges", "identity_match_candidates", "participant_links"} {
		assert.Zero(t, tableRowCount(t, s, table), table)
	}
	assert.Zero(t, autoLinkedBindingCount(t, s))
	assert.Equal(t, 1, tableRowCount(t, s, "person_participants"))
	_, err = s.DB().ExecContext(ctx, "DROP INDEX one_edge_per_batch")
	require.NoError(t, err)
	apply := ghostApply(t, s)
	assert.Equal(t, 2, apply.Links)
	assert.True(t, linkedPair(t, s, b.id, third.id))
	undo := ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: apply.BatchID})
	assert.Equal(t, 2, undo.Memberships)
	assert.Equal(t, 1, tableRowCount(t, s, "person_participants"))
}

func TestBeeperGhostLinksUpgrade(t *testing.T) {
	s := testutil.NewTestStore(t)
	ctx := t.Context()
	for _, table := range []string{"beeper_ghost_link_edges", "beeper_ghost_link_batches"} {
		_, err := s.DB().ExecContext(ctx, "DROP TABLE "+table)
		require.NoError(t, err)
	}
	_, err := s.DB().ExecContext(ctx, "ALTER TABLE person_participants DROP COLUMN auto_link_person_id")
	require.NoError(t, err)
	_, err = s.DB().ExecContext(ctx, "UPDATE archive_metadata SET value='71' WHERE key='schema_version'")
	require.NoError(t, err)
	require.NoError(t, s.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(t, s.ValidateSchemaContext(ctx))
	assert.Empty(t, ghostPreview(t, s).Clusters)
	for _, table := range []string{"beeper_ghost_link_edges", "beeper_ghost_link_batches"} {
		assert.Zero(t, tableRowCount(t, s, table))
	}
	assert.Zero(t, autoLinkedBindingCount(t, s))
}

// autoLinkedBindingCount counts bindings that still carry a link batch's
// snapshot person, including ones a person merge has since moved.
func autoLinkedBindingCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM person_participants WHERE auto_link_person_id IS NOT NULL",
	).Scan(&count))
	return count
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
	undo := ghostUndo(t, s, applied)
	assert.Equal(t, 3, undo.Memberships)
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{third.id}, got.ParticipantIDs)
	assert.True(t, linkedPair(t, s, b.id, peer))
}

func TestBeeperGhostLinksLiveCounts(t *testing.T) {
	s, _, b := twitterGhosts(t)
	before := ghostPreview(t, s)
	_, err := s.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: b.source, ConversationID: b.room, SourceMessageID: "after-review", MessageType: "beeper",
		SenderID: sql.NullInt64{Int64: b.id, Valid: true},
	})
	require.NoError(t, err)
	applied := ghostRun(t, s, store.BeeperGhostLinkOptions{ReviewToken: before.ReviewToken})
	require.Equal(t, 1, applied.Links)
	assert.Equal(t, before.ReviewToken, applied.ReviewToken)
	assert.Equal(t, int64(1), applied.Clusters[0].Participants[1].MessagesSent)
}

func TestBeeperGhostLinksNetworkAmbiguity(t *testing.T) {
	s, a, b := twitterGhosts(t)
	tg := addGhost(t, s, "third", "@telegram_123:beeper.com", "telegram", "")
	_, err := s.LinkParticipants(tg.id, a.id)
	require.NoError(t, err)
	assert.Equal(t, 1, ghostApply(t, s).Links)
	assert.True(t, linkedPair(t, s, a.id, b.id))
}

func TestBeeperGhostLinksOverlappingGroups(t *testing.T) {
	s, a, b := twitterGhosts(t)
	tg := addGhost(t, s, "old", "@telegram_123:beeper.com", "telegram", "")
	peer := addGhost(t, s, "new", "@sh-telegram_123:beeper.local", "telegram", "")
	_, err := s.LinkParticipants(a.id, tg.id)
	require.NoError(t, err)
	unbound := ghostPreview(t, s)
	require.Len(t, unbound.Clusters, 2)
	assert.Equal(t, 1, unbound.Links)
	assert.Equal(t, "overlapping_cluster", unbound.Clusters[1].Conflict)
	for _, id := range []int64{b.id, peer.id} {
		_, _, err = s.CreatePersonFromParticipantContext(t.Context(), id)
		require.NoError(t, err)
	}
	// The shared component cannot be assigned to either person safely.
	r := ghostApply(t, s)
	require.Len(t, r.Clusters, 2)
	assert.Zero(t, r.BatchID)
	for _, cluster := range r.Clusters {
		assert.Equal(t, "two_people", cluster.Conflict)
	}
	assert.False(t, linkedPair(t, s, b.id, peer.id))
}

func TestBeeperGhostLinksPendingReacceptance(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	batch := ghostApply(t, s)
	var id int64
	require.NoError(t, s.DB().QueryRowContext(ctx, "SELECT candidate_id FROM beeper_ghost_link_edges").Scan(&id))
	ghostUndo(t, s, batch)

	// Interrupt a fresh review between the decision and link transactions.
	review, err := s.GetIdentityMatchReviewContext(ctx, id)
	require.NoError(t, err)
	decision, cancel := context.WithCancel(ctx)
	defer cancel()
	reset := s.SetIdentityMatchReviewAfterDecisionHookForTest(cancel)
	_, _, err = s.DecideIdentityMatchReviewedContext(decision, id, review.ReviewToken, store.IdentityMatchStateAccepted, nil)
	reset()
	require.ErrorIs(t, err, context.Canceled)
	r := ghostApply(t, s)
	require.Len(t, r.Clusters, 1)
	assert.Equal(t, "existing_candidate", r.Clusters[0].Conflict)
	assert.Zero(t, r.BatchID)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	applied, err := s.ApplyAcceptedIdentityMatchesContext(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, 1, applied)
	assert.True(t, linkedPair(t, s, a.id, b.id))
}

func TestBeeperGhostLinksCollapsedBatches(t *testing.T) {
	for _, order := range []string{"oldest first", "newest first"} {
		t.Run(order, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			_, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			first := ghostApply(t, s)
			c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
			second := ghostApply(t, s)
			require.Equal(t, 1, first.Memberships)
			require.Equal(t, 1, second.Memberships)
			require.NoError(t, s.MergeParticipantsContext(ctx, b.id, c.id))
			if order == "newest first" {
				first, second = second, first
			}
			for i, batch := range []*store.BeeperGhostLinkResult{first, second} {
				check := ghostUndo(t, s, batch)
				assert.Equal(t, i, check.Links)
				assert.Equal(t, i, check.Memberships)
				assert.Equal(t, i == 0, linkedPair(t, s, a.id, c.id))
				assert.Equal(t, 2-i, tableRowCount(t, s, "person_participants"))
			}
			assert.Zero(t, autoLinkedBindingCount(t, s))
		})
	}
}

func TestBeeperGhostLinksRedundantAssertion(t *testing.T) {
	for _, survivor := range []string{"manual peer", "batch member"} {
		t.Run(survivor, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
			d, err := s.EnsureParticipant("peer@example.test", "Peer", "example.test")
			require.NoError(t, err)
			_, err = s.LinkParticipants(b.id, d)
			require.NoError(t, err)
			_, _, err = s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			batch := ghostApply(t, s)
			require.Equal(t, 2, batch.Links)
			// The tree keeps A-B and the manual link. The redundant assertion
			// must not replace A-B, even if its own membership survived the merge.
			absorbed, kept := c.id, d
			if survivor == "batch member" {
				absorbed, kept = kept, absorbed
			}
			require.NoError(t, s.MergeParticipantsContext(ctx, absorbed, kept))
			check := ghostUndo(t, s, batch)
			assert.Equal(t, 1, check.Links)
			assert.Equal(t, 2, check.Memberships)
			assert.False(t, linkedPair(t, s, a.id, kept))
			assert.True(t, linkedPair(t, s, b.id, kept))
			assert.Equal(t, 1, tableRowCount(t, s, "person_participants"))
		})
	}
}

func TestBeeperGhostLinksUndoPromotedTracking(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	batch := ghostApply(t, s)
	person, _, err := s.CreatePersonFromParticipantContext(ctx, b.id)
	require.NoError(t, err)
	_, err = s.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	message, err := s.UpsertMessageContext(ctx, &store.Message{
		SourceID: a.source, ConversationID: a.room, SourceMessageID: "tracked", MessageType: "beeper",
		SenderID: sql.NullInt64{Int64: a.id, Valid: true},
	})
	require.NoError(t, err)
	insertProviderIdentity(t, s, person.ID, "test", "before-split")
	before := latestPersonSweepSequence(t, s)
	undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
	check := ghostRun(t, s, undo)
	assert.Equal(t, 1, providerIdentityCount(t, s, person.ID))
	assert.Equal(t, before, latestPersonSweepSequence(t, s))
	undo.DryRun = false
	assertGhostUndo(t, s, check, ghostRun(t, s, undo))
	assert.Equal(t, 1, check.Links)
	assert.Zero(t, check.Memberships)
	assert.Zero(t, providerIdentityCount(t, s, person.ID))
	changes := personSweepChangesAfter(t, s, person.ID, before)
	require.Len(t, changes, 1)
	assert.Equal(t, message, changes[0].MessageID)
	assert.Equal(t, peoplesweep.EvidenceEffectIdentityReassigned, changes[0].EvidenceEffect)
}

func TestBeeperGhostLinksUndoAutomaticSameAccountLink(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	batch := ghostApply(t, s)
	require.Equal(t, 1, batch.Memberships)

	// A later import matches C to B by their account-scoped provider ID.
	key := store.ProviderIdentityKey("x", "account", "new", "123")
	c := addGhost(t, s, "new", "@twitter_123:beeper.com", "x", key)
	candidate, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: b.id,
		RightKind: store.IdentityMatchParticipant, RightID: c.id,
		Basis: store.IdentityMatchStableProviderID, NormalizedValue: &key, ServiceSlug: new("x"),
		State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation, SourceID: &c.source,
	})
	require.NoError(t, err)
	_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", nil)
	require.NoError(t, err)
	before, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{a.id, b.id, c.id}, before.ParticipantIDs)

	actual := ghostUndo(t, s, batch)
	assert.Equal(t, 1, actual.Links)
	assert.Equal(t, 2, actual.Memberships)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	assert.True(t, linkedPair(t, s, b.id, c.id))
	after, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{a.id}, after.ParticipantIDs)
}

func TestBeeperGhostLinksAssignedAfterBatch(t *testing.T) {
	for _, action := range []string{"automatic link", "participant merge"} {
		t.Run(action, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			batch := ghostApply(t, s)
			require.Zero(t, batch.Memberships)
			person := mustPromotedPerson(ctx, t, s, "peer@example.test", "Peer")
			peer := person.ParticipantIDs[0]
			want := []int64{a.id}
			if action == "automatic link" {
				match := upsertPairCandidate(t, s, a.id, peer, store.IdentityMatchStableProviderID)
				_, _, err := s.AcceptIdentityMatchCandidateContext(ctx, match.ID, "system", nil)
				require.NoError(t, err)
				want = append(want, peer)
			} else {
				require.NoError(t, s.MergeParticipantsContext(ctx, peer, a.id))
			}
			before, err := s.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			require.Contains(t, before.ParticipantIDs, b.id)
			actual := ghostUndo(t, s, batch)
			assert.Equal(t, 1, actual.Memberships)
			after, err := s.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			assert.ElementsMatch(t, want, after.ParticipantIDs)
		})
	}
}

func TestBeeperGhostLinksUndoParticipantMerge(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		reverse, independent bool
	}{
		{name: "replace batch member"},
		{name: "absorb into batch member", reverse: true},
		{name: "independently assigned replacement", independent: true},
		{name: "independently assigned absorbed member", reverse: true, independent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			replacement, err := s.EnsureParticipant("replacement@example.test", "Replacement", "example.test")
			require.NoError(t, err)
			peer, err := s.EnsureParticipant("peer@example.test", "Peer", "example.test")
			require.NoError(t, err)
			_, err = s.LinkParticipants(replacement, peer)
			require.NoError(t, err)
			if tc.independent {
				_, err = s.LinkParticipants(a.id, replacement)
				require.NoError(t, err)
				_, err = s.UnlinkParticipants(a.id, replacement)
				require.NoError(t, err)
			}
			batch := ghostApply(t, s)
			require.Equal(t, 1, batch.Memberships)
			old, survivor := b.id, replacement
			if tc.reverse {
				old, survivor = survivor, old
			}
			require.NoError(t, s.MergeParticipantsContext(ctx, old, survivor))
			require.True(t, linkedPair(t, s, a.id, peer))
			undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
			preview := ghostRun(t, s, undo)
			require.Equal(t, 3, tableRowCount(t, s, "person_participants"))
			undo.DryRun = false
			assertGhostUndo(t, s, preview, ghostRun(t, s, undo))
			want := []int64{a.id}
			if tc.independent {
				want = append(want, survivor, peer)
			}
			assert.Equal(t, 3-len(want), preview.Memberships)
			got, err := s.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			assert.ElementsMatch(t, want, got.ParticipantIDs)
			assert.True(t, linkedPair(t, s, survivor, peer))
			assert.False(t, linkedPair(t, s, survivor, a.id))
		})
	}
}

func TestBeeperGhostLinksUndoCardDAV(t *testing.T) {
	s, account, book := newCardDAVResourceStore(t)
	ctx := t.Context()
	a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
	b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	peer, err := s.EnsureParticipant("peer@example.test", "Peer", "example.test")
	require.NoError(t, err)
	_, err = s.LinkParticipants(b.id, peer)
	require.NoError(t, err)
	batch := ghostApply(t, s)
	require.Equal(t, 3, batch.Memberships)

	// A later sync matches the person through the newly assigned peer.
	card := remoteResource(book.CanonicalURL+"peer.vcf", "peer", "Peer", "peer@example.test", "one")
	applyParticipantBindingCards(t, s, account, book, card)
	require.Equal(t, person.ID, bindingCardPerson(t, s, book, card.Href).ID)
	undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
	preview := ghostRun(t, s, undo)
	assert.Equal(t, 1, preview.Memberships)
	assert.False(t, bindingOwned(t, s, peer))
	assert.True(t, linkedPair(t, s, a.id, c.id))
	undo.DryRun = false
	assertGhostUndo(t, s, preview, ghostRun(t, s, undo))
	assert.True(t, linkedPair(t, s, b.id, peer))
	assert.False(t, linkedPair(t, s, a.id, b.id))
	got := bindingCardPerson(t, s, book, card.Href)
	require.ElementsMatch(t, []int64{a.id, b.id, peer}, got.ParticipantIDs)
	assert.False(t, bindingOwned(t, s, a.id))
	assert.True(t, bindingOwned(t, s, b.id))
	assert.True(t, bindingOwned(t, s, peer))
	reconcile, err := s.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{DryRun: true})
	require.NoError(t, err)
	assert.Zero(t, reconcile.ParticipantsBound)
	assert.Zero(t, reconcile.ParticipantsUnbound)
	_, err = s.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{Undo: true})
	require.NoError(t, err)
	assert.Equal(t, []int64{a.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
}

// An iMessage Cloud peer's only address is the phone inside its bridge ID.
// Undo reads the released members by ID and must still find it there.
func TestBeeperGhostLinksUndoKeepsIMessageCloudCard(t *testing.T) {
	s, account, book := newCardDAVResourceStore(t)
	ctx := t.Context()
	a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
	b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
	peer := addGhost(t, s, "phone", "@_alex_imessagecloud_+12025550100:beeper.com", "imessage", "")
	require.NoError(t, s.SetParticipantIdentifierContext(ctx, a.id, "email", "alex@example.test"))
	card := remoteResource(book.CanonicalURL+"alex.vcf", "alex", "Alex", "alex@example.test", "one")
	applyParticipantBindingCards(t, s, account, book, card)
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	require.Equal(t, person.ID, bindingCardPerson(t, s, book, card.Href).ID)
	_, err = s.LinkParticipants(b.id, peer.id)
	require.NoError(t, err)
	batch := ghostApply(t, s)
	require.Equal(t, 2, batch.Memberships)

	card.RemoteETag, card.SemanticHash = "two", "phone added"
	card.Phones = []string{"+12025550100"}
	card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:alex\r\nFN:Alex\r\nEMAIL:alex@example.test\r\nTEL:+12025550100\r\nEND:VCARD\r\n")
	applyParticipantBindingCards(t, s, account, book, card)
	require.False(t, bindingOwned(t, s, peer.id))

	assert.Zero(t, ghostUndo(t, s, batch).Memberships)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	assert.ElementsMatch(t, []int64{a.id, b.id, peer.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
	assert.True(t, bindingOwned(t, s, peer.id))
}

func recordGhostEmail(t *testing.T, s *store.Store, ghost ghostFixture, email string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, s.SetParticipantIdentifierContext(ctx, ghost.id, "email", email))
	_, err := s.RecordContactObservationContext(ctx, ghost.id, store.ParticipantContactObservationInput{
		SourceID: &ghost.source, ConversationID: &ghost.room, AddressKind: store.ContactAddressEmail,
		OriginalValue: email, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
}

func TestBeeperGhostLinksUndoUpdatedCard(t *testing.T) {
	for _, mode := range []string{"exact email", "shared email", "other holder", "cold alias"} {
		t.Run(mode, func(t *testing.T) {
			s, account, book := newCardDAVResourceStore(t)
			ctx := t.Context()
			a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
			b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
			require.NoError(t, s.SetParticipantIdentifierContext(ctx, a.id, "email", "old@example.test"))
			card := remoteResource(book.CanonicalURL+"old.vcf", "old", "Old", "old@example.test", "one")
			applyParticipantBindingCards(t, s, account, book, card)
			person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			require.Equal(t, person.ID, bindingCardPerson(t, s, book, card.Href).ID)
			batch := ghostApply(t, s)
			require.Equal(t, 1, batch.Memberships)

			if mode == "cold alias" {
				require.NoError(t, s.SetParticipantIdentifierContext(ctx, b.id, "imessage", "new@example.test"))
				require.NoError(t, s.SetConversationPolicyOverride(ctx, b.source, "identity-test-room", conversationpolicy.Cold))
			} else {
				recordGhostEmail(t, s, b, "new@example.test")
			}
			card.RemoteETag, card.SemanticHash = "two", "changed"
			card.Emails = append(card.Emails, "new@example.test")
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:old\r\nFN:Old\r\nEMAIL:old@example.test\r\nEMAIL:new@example.test\r\nEND:VCARD\r\n")
			cards := []store.CardDAVRemoteResource{card}
			if mode == "shared email" {
				cards = append(cards, remoteResource(book.CanonicalURL+"other.vcf", "other", "Other", "new@example.test", "one"))
			}
			applyParticipantBindingCards(t, s, account, book, cards...)
			if mode == "other holder" {
				// An independent person holds the same address outside the batch.
				other := mustPromotedPerson(ctx, t, s, "new@example.test", "Other")
				require.NotEqual(t, person.ID, other.ID)
			}
			undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
			preview := ghostRun(t, s, undo)
			require.False(t, bindingOwned(t, s, b.id))
			undo.DryRun = false
			assertGhostUndo(t, s, preview, ghostRun(t, s, undo))
			assert.False(t, linkedPair(t, s, a.id, b.id))
			if mode == "exact email" {
				assert.Zero(t, preview.Memberships)
				assert.True(t, bindingOwned(t, s, b.id))
			} else {
				assert.Equal(t, 1, preview.Memberships)
				got, err := s.PersonForParticipantsContext(ctx, []int64{b.id})
				require.NoError(t, err)
				assert.Nil(t, got)
			}
		})
	}
}

func TestBeeperGhostLinksUndoRestoresMergeLineage(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	absorbed, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	survivor := mustPromotedPerson(ctx, t, s, "survivor@example.test", "Survivor")
	merge, err := s.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID, ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision, IdempotencyKey: "merge-before-link", Actor: "test",
	})
	require.NoError(t, err)
	applied := ghostApply(t, s)
	require.Equal(t, 1, applied.Memberships)
	before, err := s.GetPersonMergeContext(ctx, merge.Merge.ID)
	require.NoError(t, err)
	require.Len(t, before.Participants, 3)
	undo := ghostUndo(t, s, applied)
	require.Equal(t, 1, undo.Memberships)
	current, err := s.GetPersonContext(ctx, survivor.ID)
	require.NoError(t, err)
	require.NotContains(t, current.ParticipantIDs, b.id)
	split, err := s.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: current.ID, MergeID: merge.Merge.ID, ParticipantIDs: []int64{a.id},
		ExpectedSourceRevision: current.Revision, IdempotencyKey: "split-after-undo", Actor: "test",
	})
	require.NoError(t, err)
	assert.True(t, split.ExactReversal)
	assert.Equal(t, []int64{a.id}, split.NewPerson.ParticipantIDs)
}

func TestBeeperGhostLinksIndependentPairs(t *testing.T) {
	s := testutil.NewTestStore(t)
	ctx := t.Context()
	left, err := s.EnsureParticipant("left@example.test", "Left", "example.test")
	require.NoError(t, err)
	right, err := s.EnsureParticipant("right@example.test", "Right", "example.test")
	require.NoError(t, err)
	candidate := upsertPairCandidate(t, s, left, right, store.IdentityMatchStableProviderID)
	_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", nil)
	require.NoError(t, err)
	const pairs = 4
	for i := 1; i <= pairs; i++ {
		addGhost(t, s, "old", fmt.Sprintf("@twitter_%d:beeper.com", i), "x", "")
		addGhost(t, s, "new", fmt.Sprintf("@sh-twitter_%d:beeper.local", i), "x", "")
	}
	batch := ghostApply(t, s)
	require.Equal(t, pairs, batch.Links)
	actual := ghostUndo(t, s, batch)
	require.Equal(t, pairs, actual.Links)
	assert.Equal(t, 1, tableRowCount(t, s, "participant_links"))
	assert.True(t, linkedPair(t, s, left, right))
}

func TestBeeperGhostLinksConsolidateSameBatch(t *testing.T) {
	s, a, b := twitterGhosts(t)
	third := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	_, _, err := s.CreatePersonFromParticipantContext(t.Context(), a.id)
	require.NoError(t, err)
	batch := ghostApply(t, s)
	require.Equal(t, 2, batch.Links)
	require.NoError(t, s.MergeParticipantsContext(t.Context(), b.id, third.id))
	undo := ghostUndo(t, s, batch)
	assert.Equal(t, 1, undo.Links)
	assert.Equal(t, 1, undo.Memberships)
	assert.False(t, linkedPair(t, s, a.id, third.id))
}

func TestBeeperGhostLinksUndoCollapsedDistinctKeys(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	left := addGhost(t, s, "old", "@telegram_123:beeper.com", "telegram", "")
	right := addGhost(t, s, "new", "@sh-telegram_123:beeper.local", "telegram", "")
	batch := ghostApply(t, s)
	require.Equal(t, 2, batch.Links)
	require.NoError(t, s.MergeParticipantsContext(ctx, left.id, a.id))
	require.NoError(t, s.MergeParticipantsContext(ctx, right.id, b.id))

	// Both provider assertions now support the same physical link.
	require.True(t, linkedPair(t, s, a.id, b.id))
	accepted, err := s.ListIdentityMatchCandidatesContext(ctx, []store.IdentityMatchState{store.IdentityMatchStateAccepted}, 0, 0)
	require.NoError(t, err)
	require.Len(t, accepted, 2)
	require.NotEqual(t, accepted[0].NormalizedValue, accepted[1].NormalizedValue)

	actual := ghostUndo(t, s, batch)
	assert.Equal(t, 1, actual.Links)
	assert.False(t, linkedPair(t, s, a.id, b.id))
	for _, candidate := range accepted {
		got, err := s.GetIdentityMatchCandidateContext(ctx, candidate.ID)
		require.NoError(t, err)
		assert.Equal(t, store.IdentityMatchStateRejected, got.State)
	}
}

func TestBeeperGhostLinksDeclineUntilRelink(t *testing.T) {
	s, a, b := twitterGhosts(t)
	batch := ghostApply(t, s)
	ghostUndo(t, s, batch)
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	_, err := s.LinkParticipants(a.id, c.id)
	require.NoError(t, err)
	blocked := ghostApply(t, s)
	require.Len(t, blocked.Clusters, 1)
	assert.Equal(t, "declined", blocked.Clusters[0].Conflict)
	assert.Zero(t, blocked.Links)
	assert.False(t, linkedPair(t, s, b.id, c.id))
	_, err = s.LinkParticipants(a.id, b.id)
	require.NoError(t, err)
	d := addGhost(t, s, "fourth", "@twitter_123:beeper.local", "x", "")
	require.Equal(t, 1, ghostApply(t, s).Links)
	assert.True(t, linkedPair(t, s, b.id, d.id))
}

func TestBeeperGhostLinksMergedNetworks(t *testing.T) {
	for _, order := range []string{"oldest first", "newest first"} {
		t.Run(order, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			first := ghostApply(t, s)
			alias := addGhost(t, s, "old", "@telegram_456:beeper.com", "telegram", "")
			require.NoError(t, s.MergeParticipantsContext(ctx, alias.id, b.id))
			c := addGhost(t, s, "new", "@sh-telegram_456:beeper.local", "telegram", "")
			second := ghostApply(t, s)
			require.Equal(t, 1, first.Memberships)
			require.Equal(t, 1, second.Memberships)
			// Two keys from separate batches now support the same A-B link.
			require.NoError(t, s.MergeParticipantsContext(ctx, c.id, a.id))
			if order == "newest first" {
				first, second = second, first
			}
			for i, batch := range []*store.BeeperGhostLinkResult{first, second} {
				actual := ghostUndo(t, s, batch)
				// Withdrawing only the non-owning assertion leaves the graph intact.
				assert.Equal(t, i == 1 || order == "oldest first", actual.IdentityRevision > 0)
				assert.Equal(t, i, actual.Links)
				assert.Equal(t, i, actual.Memberships)
				assert.Equal(t, i == 0, linkedPair(t, s, a.id, b.id))
				got, err := s.GetPersonContext(ctx, person.ID)
				require.NoError(t, err)
				if i == 0 {
					assert.ElementsMatch(t, []int64{a.id, b.id}, got.ParticipantIDs)
				} else {
					assert.Equal(t, []int64{a.id}, got.ParticipantIDs)
				}
			}
		})
	}
}

func TestBeeperGhostLinksPartialCardDAVGroup(t *testing.T) {
	for _, order := range []string{"bound group last", "bound group first"} {
		t.Run(order, func(t *testing.T) {
			s, account, book := newCardDAVResourceStore(t)
			ctx := t.Context()
			var ids []int64
			for _, account := range []string{"one", "two", "three"} {
				ids = append(ids, addGhost(t, s, account, "@twitter_123:beeper.com", "x", "").id)
			}
			c := ids[2]
			if order == "bound group first" {
				c = ids[0]
			}
			person := mustPromotedPerson(ctx, t, s, "peer@example.test", "Peer")
			peer := person.ParticipantIDs[0]
			require.NoError(t, s.SetParticipantIdentifierContext(ctx, c, "email", "alias@example.test"))
			card := remoteResource(book.CanonicalURL+"peer.vcf", person.VCardUID, "Peer", "peer@example.test", "one")
			card.Emails = append(card.Emails, "alias@example.test")
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + person.VCardUID + "\r\nFN:Peer\r\nEMAIL:peer@example.test\r\nEMAIL:alias@example.test\r\nEND:VCARD\r\n")
			applyParticipantBindingCards(t, s, account, book, card)
			require.True(t, bindingOwned(t, s, c))
			candidate := upsertPairCandidate(t, s, c, peer, store.IdentityMatchStableProviderID)
			_, _, err := s.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", nil)
			require.NoError(t, err)
			_, err = s.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{Undo: true})
			require.NoError(t, err)
			require.Equal(t, []int64{peer}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
			require.True(t, linkedPair(t, s, c, peer))

			batch := ghostApply(t, s)
			require.Equal(t, 3, batch.Memberships)
			actual := ghostUndo(t, s, batch)
			assert.Equal(t, 2, actual.Links)
			assert.Equal(t, 2, actual.Memberships)
			assert.ElementsMatch(t, []int64{peer, c}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
			assert.True(t, linkedPair(t, s, c, peer))
			assert.False(t, bindingOwned(t, s, peer))
			assert.Zero(t, autoLinkedBindingCount(t, s))
		})
	}
}

func TestBeeperGhostLinksUndoAfterCardDAVUndo(t *testing.T) {
	s, account, book := newCardDAVResourceStore(t)
	ctx := t.Context()
	a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
	b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	batch := ghostApply(t, s)
	require.Equal(t, 1, batch.Memberships)

	peer, err := s.EnsureParticipant("peer@example.test", "Peer", "example.test")
	require.NoError(t, err)
	card := remoteResource(book.CanonicalURL+"peer.vcf", person.VCardUID, "Peer", "peer@example.test", "one")
	applyParticipantBindingCards(t, s, account, book, card)
	require.True(t, bindingOwned(t, s, peer))
	candidate := upsertPairCandidate(t, s, b.id, peer, store.IdentityMatchStableProviderID)
	_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", nil)
	require.NoError(t, err)

	// CardDAV undo removes the peer's binding, leaving its link and exact
	// card match as the only support for B after the batch is undone.
	_, err = s.ReconcileCardDAVParticipantBindingsContext(ctx, store.CardDAVParticipantBindingOptions{Undo: true})
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{a.id, b.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
	undo := ghostUndo(t, s, batch)
	assert.Equal(t, 1, undo.Links)
	assert.Zero(t, undo.Memberships)
	assert.True(t, linkedPair(t, s, b.id, peer))
	assert.ElementsMatch(t, []int64{a.id, b.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
	assert.True(t, bindingOwned(t, s, b.id))
}

func TestBeeperGhostLinksDependentBatches(t *testing.T) {
	for _, order := range []string{"oldest first", "newest first"} {
		t.Run(order, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			person, _, err := s.CreatePersonFromParticipantContext(t.Context(), b.id)
			require.NoError(t, err)
			first := ghostApply(t, s)
			c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
			second := ghostApply(t, s)
			require.Equal(t, 1, first.Memberships)
			require.Equal(t, 1, second.Memberships)
			want := []int{2, 0}
			if order == "newest first" {
				first, second = second, first
				want = []int{1, 1}
			}
			for i, batch := range []*store.BeeperGhostLinkResult{first, second} {
				check := ghostUndo(t, s, batch)
				assert.Equal(t, want[i], check.Memberships)
				if i == 0 {
					assert.Equal(t, order == "oldest first", linkedPair(t, s, a.id, c.id))
					assert.Equal(t, 3-want[i], tableRowCount(t, s, "person_participants"))
				}
			}
			got, err := s.GetPersonContext(t.Context(), person.ID)
			require.NoError(t, err)
			assert.Equal(t, []int64{b.id}, got.ParticipantIDs)
			assert.Zero(t, autoLinkedBindingCount(t, s))
		})
	}
}

func TestBeeperGhostLinksUndoAfterManualUnlink(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	first := ghostApply(t, s)
	require.Equal(t, 1, first.Memberships)
	_, err = s.UnlinkParticipants(a.id, b.id)
	require.NoError(t, err)
	assert.Zero(t, ghostUndo(t, s, first).Memberships)
	assert.Zero(t, autoLinkedBindingCount(t, s))

	// A no longer participates in the proposal. B's retained assignment
	// supports C, and withdrawing B-C must only release C.
	require.NoError(t, s.SetConversationPolicyOverride(ctx, a.source, "identity-test-room", conversationpolicy.Cold))
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	second := ghostApply(t, s)
	require.Equal(t, 1, second.Memberships)
	require.True(t, linkedPair(t, s, b.id, c.id))
	assert.Equal(t, 1, ghostUndo(t, s, second).Memberships)
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{a.id, b.id}, got.ParticipantIDs)
}

func TestBeeperGhostLinksUndoPreservesIndependentCardDAVBinding(t *testing.T) {
	for _, mode := range []string{"unreadable", "conflicted"} {
		t.Run(mode, func(t *testing.T) {
			s, account, book := newCardDAVResourceStore(t)
			a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
			b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
			recordGhostEmail(t, s, a, "old@example.test")
			card := remoteResource(book.CanonicalURL+"old.vcf", "old", "Old", "old@example.test", "one")
			applyParticipantBindingCards(t, s, account, book, card)
			person := bindingCardPerson(t, s, book, card.Href)
			require.Equal(t, []int64{a.id}, person.ParticipantIDs)

			if mode == "conflicted" {
				remote := remoteResource(card.Href, card.RemoteUID, "Changed", "old@example.test", "two")
				recordBindingConflict(t, s, book.ID, card, person.ID, remote.RemoteBody)
			} else {
				card.RemoteETag, card.SemanticHash = "two", "unreadable"
				card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:old\r\nFN:Old\r\nEMAIL;CHARSET=NO-SUCH-CHARSET:old@example.test\r\nEND:VCARD\r\n")
				applyParticipantBindingCards(t, s, account, book, card)
			}
			require.True(t, bindingOwned(t, s, a.id))
			reconcile, err := s.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
			require.NoError(t, err)
			require.Zero(t, reconcile.ParticipantsUnbound)

			batch := ghostApply(t, s)
			require.Equal(t, 1, batch.Memberships)
			require.ElementsMatch(t, []int64{a.id, b.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
			undo := ghostUndo(t, s, batch)
			assert.Equal(t, 1, undo.Links)
			assert.Equal(t, 1, undo.Memberships)
			got, err := s.GetPersonContext(t.Context(), person.ID)
			require.NoError(t, err)
			assert.Equal(t, []int64{a.id}, got.ParticipantIDs)
		})
	}
}

func TestBeeperGhostLinksUndoUnreadableCardWithCompetingClaim(t *testing.T) {
	for _, tc := range []struct {
		name  string
		owned bool
	}{
		{name: "CardDAV owned", owned: true},
		{name: "batch only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, account, book := newCardDAVResourceStore(t)
			a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
			b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
			recordGhostEmail(t, s, a, "old@example.test")
			card := remoteResource(book.CanonicalURL+"old.vcf", "old", "Old", "old@example.test", "one")
			other := remoteResource(book.CanonicalURL+"other.vcf", "other", "Other", "new@example.test", "one")
			applyParticipantBindingCards(t, s, account, book, card, other)
			person := bindingCardPerson(t, s, book, card.Href)
			require.NotEqual(t, person.ID, bindingCardPerson(t, s, book, other.Href).ID)
			if !tc.owned {
				// Confirm A manually so B inherits only the batch assignment.
				_, _, err := s.CreatePersonFromParticipantContext(t.Context(), a.id)
				require.NoError(t, err)
			}
			batch := ghostApply(t, s)
			require.Equal(t, 1, batch.Memberships)

			recordGhostEmail(t, s, b, "new@example.test")
			card.RemoteETag, card.SemanticHash = "two", "unreadable"
			card.Emails = append(card.Emails, "new@example.test")
			card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:old\r\nFN:Old\r\nEMAIL:old@example.test\r\nEMAIL;CHARSET=NO-SUCH-CHARSET:new@example.test\r\nEND:VCARD\r\n")
			applyParticipantBindingCards(t, s, account, book, card)
			require.Equal(t, tc.owned, bindingOwned(t, s, b.id))
			require.Equal(t, 1, autoLinkedBindingCount(t, s))

			undo := ghostUndo(t, s, batch)
			assert.Zero(t, autoLinkedBindingCount(t, s))
			got, err := s.PersonForParticipantsContext(t.Context(), []int64{b.id})
			require.NoError(t, err)
			if tc.owned {
				assert.Zero(t, undo.Memberships)
				require.NotNil(t, got)
				assert.Equal(t, person.ID, got.ID)
				assert.True(t, bindingOwned(t, s, b.id))
			} else {
				assert.Equal(t, 1, undo.Memberships)
				assert.Nil(t, got)
			}
		})
	}
}

func TestBeeperGhostLinksUndoMovedCard(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		cardFirst, reverse, newestFirst bool
		removed                         []int
	}{
		{name: "batch first", removed: []int{1}},
		{name: "card first", cardFirst: true, removed: []int{1}},
		{name: "reverse participants", reverse: true, removed: []int{1}},
		{name: "oldest batch first", removed: []int{2, 0}},
		{name: "newest batch first", newestFirst: true, removed: []int{1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, account, book := newCardDAVResourceStore(t)
			a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
			b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
			if tc.reverse {
				a, b = b, a
			}
			recordGhostEmail(t, s, a, "old@example.test")
			recordGhostEmail(t, s, b, "new@example.test")
			card := remoteResource(book.CanonicalURL+"alias.vcf", "alias", "Alias", "old@example.test", "one")
			if tc.cardFirst {
				applyParticipantBindingCards(t, s, account, book, card)
			}
			batch := ghostApply(t, s)
			require.Equal(t, 1, batch.Links)
			if !tc.cardFirst {
				applyParticipantBindingCards(t, s, account, book, card)
			}
			person := bindingCardPerson(t, s, book, card.Href)
			require.ElementsMatch(t, []int64{a.id, b.id}, person.ParticipantIDs)
			batches := []*store.BeeperGhostLinkResult{batch}
			if len(tc.removed) == 2 {
				// The second batch joins C through A. Once the card moves to
				// B, removing A-B cuts off both A and any remaining peers.
				c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
				batches = append(batches, ghostApply(t, s))
				require.True(t, linkedPair(t, s, a.id, c.id))
				require.True(t, bindingOwned(t, s, c.id))
				if tc.newestFirst {
					batches[0], batches[1] = batches[1], batches[0]
				}
			}
			card = remoteResource(card.Href, card.RemoteUID, "Alias", "new@example.test", "two")
			card.SemanticHash = "changed"
			applyParticipantBindingCards(t, s, account, book, card)
			require.Equal(t, person.ID, bindingCardPerson(t, s, book, card.Href).ID)
			require.True(t, bindingOwned(t, s, a.id))
			require.True(t, bindingOwned(t, s, b.id))
			for i, undo := range batches {
				assert.Equal(t, tc.removed[i], ghostUndo(t, s, undo).Memberships)
				assert.True(t, bindingOwned(t, s, b.id))
			}
			assert.Equal(t, []int64{b.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
			assert.Zero(t, autoLinkedBindingCount(t, s))
			result, err := s.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{DryRun: true})
			require.NoError(t, err)
			assert.Zero(t, result.ParticipantsBound)
			assert.Zero(t, result.ParticipantsUnbound)
		})
	}
}

func TestBeeperGhostLinksCardDAVAfterUnassignedBatch(t *testing.T) {
	s, account, book := newCardDAVResourceStore(t)
	a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
	b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
	batch := ghostApply(t, s)
	require.Zero(t, batch.Memberships)
	recordGhostEmail(t, s, a, "alias@example.test")
	card := remoteResource(book.CanonicalURL+"alias.vcf", "alias", "Alias", "alias@example.test", "one")
	applyParticipantBindingCards(t, s, account, book, card)
	require.ElementsMatch(t, []int64{a.id, b.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
	actual := ghostUndo(t, s, batch)
	assert.Equal(t, 1, actual.Memberships)
	assert.Equal(t, []int64{a.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
	assert.True(t, bindingOwned(t, s, a.id))
}

func TestBeeperGhostLinksDependentCardDAV(t *testing.T) {
	s, account, book := newCardDAVResourceStore(t)
	ctx := t.Context()
	a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
	b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", "")
	person, _, err := s.CreatePersonFromParticipantContext(ctx, b.id)
	require.NoError(t, err)
	first := ghostApply(t, s)
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	second := ghostApply(t, s)
	// A's exact address supports A and C only while A-C remains linked.
	recordGhostEmail(t, s, a, "alias@example.test")
	card := remoteResource(book.CanonicalURL+"alias.vcf", person.VCardUID, "Alias", "alias@example.test", "one")
	applyParticipantBindingCards(t, s, account, book, card)
	require.Equal(t, person.ID, bindingCardPerson(t, s, book, card.Href).ID)
	for i, batch := range []*store.BeeperGhostLinkResult{first, second} {
		actual := ghostUndo(t, s, batch)
		assert.Equal(t, i, actual.Memberships)
		assert.Equal(t, i == 0, linkedPair(t, s, a.id, c.id))
	}
	assert.ElementsMatch(t, []int64{a.id, b.id}, bindingCardPerson(t, s, book, card.Href).ParticipantIDs)
	assert.True(t, bindingOwned(t, s, a.id))
	assert.False(t, bindingOwned(t, s, b.id))
	assert.Zero(t, autoLinkedBindingCount(t, s))
}

func TestBeeperGhostLinksDisconnectedChain(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	person, _, err := s.CreatePersonFromParticipantContext(ctx, b.id)
	require.NoError(t, err)
	first := ghostApply(t, s)
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	second := ghostApply(t, s)
	// Only C and D are eligible for the third batch. The chain now runs
	// B (independently promoted) — A — C — D.
	for _, source := range []int64{a.source, b.source} {
		require.NoError(t, s.SetConversationPolicyOverride(ctx, source, "identity-test-room", conversationpolicy.Cold))
	}
	d := addGhost(t, s, "fourth", "@twitter_123:beeper.local", "x", "")
	third := ghostApply(t, s)
	require.True(t, linkedPair(t, s, c.id, d.id))
	for i, batch := range []*store.BeeperGhostLinkResult{first, second, third} {
		actual := ghostUndo(t, s, batch)
		require.Equal(t, []int{3, 0, 0}[i], actual.Memberships)
	}
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{b.id}, got.ParticipantIDs)
}
