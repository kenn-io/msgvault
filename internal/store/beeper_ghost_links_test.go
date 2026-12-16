package store_test

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type ghostFixture struct{ id, source, room int64 }

func addGhost(t testing.TB, s *store.Store, account, user, service, provider string) ghostFixture {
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

func ghostRun(t testing.TB, s *store.Store, o store.BeeperGhostLinkOptions) *store.BeeperGhostLinkResult {
	t.Helper()
	r, err := s.LinkBeeperGhostParticipantsContext(t.Context(), o)
	require.NoError(t, err)
	return r
}

func ghostPreview(t testing.TB, s *store.Store) *store.BeeperGhostLinkResult {
	t.Helper()
	return ghostRun(t, s, store.BeeperGhostLinkOptions{DryRun: true})
}

func ghostApply(t testing.TB, s *store.Store) *store.BeeperGhostLinkResult {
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
			assertGhostUndo(t, s, preview, r)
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
	for _, table := range []string{"beeper_ghost_link_batches", "beeper_ghost_link_edges", "beeper_ghost_link_members", "identity_match_candidates", "participant_links"} {
		assert.Zero(t, tableRowCount(t, s, table), table)
	}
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
		assert.Zero(t, tableRowCount(t, s, table))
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

	other := addGhost(t, s, "third", "@telegram_456:beeper.com", "telegram", "")
	_, err = s.LinkParticipants(tg.id, other.id)
	require.NoError(t, err)
	addGhost(t, s, "fourth", "@sh-telegram_123:beeper.local", "telegram", "")
	r := ghostApply(t, s)
	require.Len(t, r.Clusters, 1)
	assert.Equal(t, "multiple_keys", r.Clusters[0].Conflict)
	assert.Zero(t, r.BatchID)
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

func ghostCandidate(t *testing.T, s *store.Store, left, right int64) int64 {
	t.Helper()
	candidate, created, err := s.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: left, RightKind: store.IdentityMatchParticipant, RightID: right,
		Basis: store.IdentityMatchStableProviderID, NormalizedValue: new(store.ProviderIdentityKey("x", "network", "", "123")),
		State: store.IdentityMatchStateCandidate, Source: store.ProvenanceSystem,
	})
	require.NoError(t, err)
	require.True(t, created)
	return candidate.ID
}

func TestBeeperGhostLinksExistingDecision(t *testing.T) {
	s, a, b := twitterGhosts(t)
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	// An existing B-C decision must also block the proposed A-B, A-C star.
	id := ghostCandidate(t, s, b.id, c.id)
	for _, state := range []string{"candidate", "accepted"} {
		if state == "accepted" {
			_, err := s.DecideIdentityMatchCandidateContext(t.Context(), id, store.IdentityMatchStateAccepted, "system", nil)
			require.NoError(t, err)
		}
		r := ghostApply(t, s)
		require.Len(t, r.Clusters, 1)
		assert.Equal(t, "existing_candidate", r.Clusters[0].Conflict)
		assert.Zero(t, r.BatchID)
		assert.False(t, linkedPair(t, s, a.id, b.id))
	}
}

func TestBeeperGhostLinksCandidateConsolidation(t *testing.T) {
	for _, state := range []string{"candidate", "accepted"} {
		t.Run(state, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			survivor, err := s.EnsureParticipant("survivor@example.test", "Survivor", "example.test")
			require.NoError(t, err)
			id := ghostCandidate(t, s, a.id, survivor)
			_, _, err = s.CreatePersonFromParticipantContext(ctx, a.id)
			require.NoError(t, err)
			apply := ghostApply(t, s)
			require.Equal(t, 1, apply.Memberships)
			if state == "accepted" {
				_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, id, "system", nil)
				require.NoError(t, err)
			}
			require.NoError(t, s.MergeParticipantsContext(ctx, b.id, survivor))
			require.True(t, linkedPair(t, s, a.id, survivor))
			undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: apply.BatchID, DryRun: true}
			check := ghostRun(t, s, undo)
			undo.DryRun = false
			assertGhostUndo(t, s, check, ghostRun(t, s, undo))
			if state == "accepted" {
				assert.True(t, linkedPair(t, s, a.id, survivor))
				assert.Zero(t, check.Memberships)
			} else {
				assert.False(t, linkedPair(t, s, a.id, survivor))
				assert.Equal(t, 1, check.Links)
				assert.Equal(t, 1, check.Memberships)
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
	undo := ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: applied.BatchID})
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

// serial: uses the process-wide SQL trace to count streamed queries.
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
	undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
	preview := ghostRun(t, s, undo)
	require.Equal(t, pairs, preview.Links)

	var trace bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&trace, nil)))
	store.ConfigureSQLLogging(store.SQLLogOptions{FullTrace: true})
	t.Cleanup(func() {
		store.ConfigureSQLLogging(store.SQLLogOptions{})
		slog.SetDefault(previous)
	})
	undo.DryRun = false
	assertGhostUndo(t, s, preview, ghostRun(t, s, undo))
	queries := strings.Count(trace.String(), `"kind":"query"`)
	t.Logf("%d pairs, %d streamed undo queries", pairs, queries)
	require.Positive(t, queries)
	// Independent pairs need no scan for indirect replacement paths.
	assert.LessOrEqual(t, queries, 3*pairs+6)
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
	undo := ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID})
	assert.Equal(t, 1, undo.Links)
	assert.Equal(t, 1, undo.Memberships)
	assert.False(t, linkedPair(t, s, a.id, third.id))
}

func TestBeeperGhostLinksDeclineUntilRelink(t *testing.T) {
	s, a, b := twitterGhosts(t)
	batch := ghostApply(t, s)
	ghostRun(t, s, store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID})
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
			want := []int{0, 2}
			if order == "newest first" {
				first, second = second, first
				want = []int{1, 1}
			}
			for i, batch := range []*store.BeeperGhostLinkResult{first, second} {
				undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
				check := ghostRun(t, s, undo)
				assert.Equal(t, want[i], check.Memberships)
				undo.DryRun = false
				actual := ghostRun(t, s, undo)
				assertGhostUndo(t, s, check, actual)
				if i == 0 {
					assert.Equal(t, order == "oldest first", linkedPair(t, s, a.id, c.id))
					assert.Equal(t, 3-want[i], tableRowCount(t, s, "person_participants"))
				}
			}
			got, err := s.GetPersonContext(t.Context(), person.ID)
			require.NoError(t, err)
			assert.Equal(t, []int64{b.id}, got.ParticipantIDs)
			assert.Zero(t, tableRowCount(t, s, "beeper_ghost_link_members"))
		})
	}
}

func TestBeeperGhostLinksTransferredMemberSplit(t *testing.T) {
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
		undo := store.BeeperGhostLinkOptions{Undo: true, BatchID: batch.BatchID, DryRun: true}
		preview := ghostRun(t, s, undo)
		require.Equal(t, []int{0, 1, 2}[i], preview.Memberships)
		undo.DryRun = false
		assertGhostUndo(t, s, preview, ghostRun(t, s, undo))
	}
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{b.id}, got.ParticipantIDs)
}

// Compare a fixed one-pair undo preview before and after unrelated batches.
// Keep the larger fixture out of the default test suite.
func BenchmarkBeeperGhostLinks(b *testing.B) {
	s, err := store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "ghosts.db"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = s.Close() })
	require.NoError(b, s.InitSchema())
	addPair := func(i int) {
		addGhost(b, s, "old", fmt.Sprintf("@twitter_%d:beeper.com", i), "x", "")
		addGhost(b, s, "new", fmt.Sprintf("@sh-twitter_%d:beeper.local", i), "x", "")
	}
	addPair(1)
	batch := ghostApply(b, s)
	require.Equal(b, 1, batch.Links)
	undo := store.BeeperGhostLinkOptions{Undo: true, DryRun: true, BatchID: batch.BatchID}
	previewUndo := func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			r, err := s.LinkBeeperGhostParticipantsContext(b.Context(), undo)
			require.NoError(b, err)
			require.Equal(b, 1, r.Links)
		}
	}
	b.Run("undo", previewUndo)
	const pairs = 512
	for i := 2; i <= pairs+1; i++ {
		addPair(i)
	}
	b.Run("plan512", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			require.Equal(b, pairs, ghostPreview(b, s).Links)
		}
	})
	require.Equal(b, pairs, ghostApply(b, s).Links)
	b.Run("undoWith512Unrelated", previewUndo)
}
