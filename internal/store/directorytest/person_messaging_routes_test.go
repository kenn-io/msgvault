package directorytest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func messagingPerson(t *testing.T, st *store.Store, key string) (*store.Person, int64) {
	t.Helper()
	id, err := st.EnsureParticipantByIdentifier("email", key+"@example.test", "Avery Example")
	require.NoError(t, err)
	p, _, err := st.CreatePersonFromParticipant(id)
	require.NoError(t, err)
	return p, id
}
func messagingConversation(t *testing.T, st *store.Store, account, chat, kind string, peer int64) (int64, int64) {
	t.Helper()
	src, err := st.GetOrCreateSource("beeper", account)
	require.NoError(t, err)
	id, err := st.EnsureConversationWithType(src.ID, chat, kind, "Synthetic chat")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(id, peer, "member"))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), src.ID)
	require.NoError(t, err)
	// An approval covers only the chats that were archived before it.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET created_at=? WHERE id=?`), time.Now().Add(-time.Hour).UTC(), id)
	require.NoError(t, err)
	route := store.MessagingRouteEvidence{ChatID: chat, AccountID: account, Network: "whatsapp", ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer}, SelfParticipantIDs: []int64{}, MemberChatIDs: []string{}}
	writeMessagingEvidence(t, st, id, route)
	return src.ID, id
}
func writeMessagingEvidence(t *testing.T, st *store.Store, id int64, e store.MessagingRouteEvidence) {
	t.Helper()
	data, err := json.Marshal(map[string]any{"messaging_route": e, "member_count": len(e.ParticipantIDs)})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMetadata(id, sql.NullString{Valid: true, String: string(data)}))
}

func TestMessagingRoutesRespectAccountsTypesAndPagination(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "route-peer")
	_, direct := messagingConversation(t, f.Store, "account-a", "!same:example.test", "direct_chat", peer)
	_, group := messagingConversation(t, f.Store, "account-b", "!same:example.test", "group_chat", peer)
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Limit: 1})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal(direct, page.Routes.Items[0].ConversationID)
	assertions.Equal("account-a", page.Routes.Items[0].AccountID)
	assertions.Equal("archive_verified", page.Routes.Items[0].Status)
	assertions.True(page.Routes.HasMore)
	next, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, AfterConversationID: page.Routes.NextAfterID})
	requirements.NoError(err)
	requirements.Len(next.Routes.Items, 1)
	assertions.Equal(group, next.Routes.Items[0].ConversationID)
	assertions.Equal("group_context", next.Routes.Items[0].Status)
	assertions.Equal("archive_only", next.Freshness)
}

func TestMessagingRoutesDoNotTurnCuratedOrSharedPhonesIntoRoutes(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, _ := messagingPerson(t, f.Store, "curated-peer")
	other, peer := messagingPerson(t, f.Store, "unrelated-peer")
	for _, p := range []*store.Person{person, other} {
		_, err := f.Store.AddPersonContactPointContext(t.Context(), p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550123", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
		requirements.NoError(err)
	}
	messagingConversation(t, f.Store, "shared-account", "!other:example.test", "direct_chat", peer)
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	assertions.Empty(page.Routes.Items)
	requirements.Len(page.ContactPoints.Items, 1)
	assertions.Equal("+12025550123", page.ContactPoints.Items[0].OriginalValue)
}

func TestMessagingRoutesExcludeNonMessagingHistoryBeforePagination(t *testing.T) {
	for _, network := range []string{"", "whatsapp"} {
		t.Run("network="+network, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			f := storetest.New(t)
			person, peer := messagingPerson(t, f.Store, "non-messaging-peer")
			for _, history := range []struct{ sourceType, conversationType string }{
				{"meeting", "meeting"},
				{"gcal", "calendar"},
				{"gcal", "calendar_event"},
				{"gmail", "email_thread"},
				{"gmail", "email"},
			} {
				source, err := f.Store.GetOrCreateSource(history.sourceType, "account-a")
				requirements.NoError(err)
				id, err := f.Store.EnsureConversationWithType(source.ID, history.conversationType, history.conversationType, "Synthetic history")
				requirements.NoError(err)
				requirements.NoError(f.Store.EnsureConversationParticipant(id, peer, "member"))
			}
			query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Network: network, Limit: 1}
			page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			assertions.Empty(page.Routes.Items)
			assertions.False(page.Routes.HasMore)
			assertions.Zero(page.Routes.NextAfterID)
			if network == "" {
				assertions.Contains(page.Warnings, "no_archived_routes")
			}

			source, err := f.Store.GetOrCreateSource("beeper", "account-a")
			requirements.NoError(err)
			chat, err := f.Store.EnsureConversationWithType(source.ID, "!unknown-network:example.test", "direct_chat", "Synthetic chat")
			requirements.NoError(err)
			requirements.NoError(f.Store.EnsureConversationParticipant(chat, peer, "member"))
			page, err = f.Store.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(page.Routes.Items, 1)
			assertions.Equal(chat, page.Routes.Items[0].ConversationID, "non-messaging history must not consume the page")
			assertions.Equal("unresolved", page.Routes.Items[0].Status)
			assertions.Empty(page.Routes.Items[0].Network, "unknown-network chats remain visible")
			assertions.False(page.Routes.HasMore)
		})
	}
}

func TestMessagingRoutesFailClosedOnEvidenceProblems(t *testing.T) {
	for _, test := range []struct {
		name, reason string
		mutate       func(*store.MessagingRouteEvidence)
	}{
		{"incomplete", "membership_incomplete", func(e *store.MessagingRouteEvidence) { e.MembershipComplete = false }},
		{"account mismatch", "account_binding_mismatch", func(e *store.MessagingRouteEvidence) { e.AccountID = "wrong" }},
		{"chat mismatch", "chat_binding_mismatch", func(e *store.MessagingRouteEvidence) { e.ChatID = "wrong" }},
		{"network label only", "network_unverified", func(e *store.MessagingRouteEvidence) {
			e.Network = ""
			e.NetworkLabel = "WhatsApp"
			e.Failure = "network_unverified"
		}},
		{"stale", "evidence_stale", func(e *store.MessagingRouteEvidence) { e.ObservedAt = time.Now().Add(-8 * 24 * time.Hour) }},
		{"interrupted roster", "roster_changed", func(e *store.MessagingRouteEvidence) { e.ParticipantIDs = []int64{999} }},
		{"service failure", "account_lookup_failed", func(e *store.MessagingRouteEvidence) { e.Failure = "account_lookup_failed" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			f := storetest.New(t)
			p, peer := messagingPerson(t, f.Store, "bad-evidence")
			_, id := messagingConversation(t, f.Store, "account", "!chat:example.test", "direct_chat", peer)
			e := store.MessagingRouteEvidence{ChatID: "!chat:example.test", AccountID: "account", Network: "whatsapp", ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer}}
			test.mutate(&e)
			writeMessagingEvidence(t, f.Store, id, e)
			page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID, Network: "whatsapp"})
			requirements.NoError(err)
			requirements.Len(page.Routes.Items, 1)
			assertions.Equal("unresolved", page.Routes.Items[0].Status)
			assertions.Contains(page.Routes.Items[0].Reasons, test.reason)
			assertions.Len(testutil.MakeSet(page.Routes.Items[0].Reasons...), len(page.Routes.Items[0].Reasons))
		})
	}
}

func TestMessagingRoutesFailClosedWhenMemberCountIsUnknown(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "unknown-roster")
	_, conversationID := messagingConversation(t, f.Store, "unknown-roster-account", "!unknown-roster:example.test", "direct_chat", peer)
	requirements.NoError(f.Store.MarkConversationMemberCountUnknown(conversationID))

	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal("unresolved", page.Routes.Items[0].Status)
	assertions.False(page.Routes.Items[0].MembershipComplete)
	assertions.Contains(page.Routes.Items[0].Reasons, "membership_incomplete")
}

func TestMessagingRoutesApplySourceAccountLookupFailureToQuietRoutes(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "quiet-route")
	sourceID, first := messagingConversation(t, f.Store, "quiet-route-account", "!quiet-one:example.test", "direct_chat", peer)
	_, second := messagingConversation(t, f.Store, "quiet-route-account", "!quiet-two:example.test", "direct_chat", peer)
	requirements.NoError(f.Store.SetSourceMessagingRouteFailureContext(t.Context(), sourceID, "account_lookup_failed"))

	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 2)
	for _, route := range page.Routes.Items {
		assertions.Contains([]int64{first, second}, route.ConversationID)
		assertions.Equal("unresolved", route.Status)
		assertions.Contains(route.Reasons, "account_lookup_failed")
	}
	requirements.NoError(f.Store.SetSourceMessagingRouteFailureContext(t.Context(), sourceID, ""))
	cleared, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	for _, route := range cleared.Routes.Items {
		assertions.Equal("archive_verified", route.Status)
		assertions.NotContains(route.Reasons, "account_lookup_failed")
	}
}

func TestMessagingRoutesUIDAliasesAndErrors(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "alias-peer")
	messagingConversation(t, f.Store, "account", "!chat:example.test", "direct_chat", peer)
	testutil.InsertPersonUIDAlias(t, f.Store, "retired-synthetic", &person.ID, "merge")
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: "retired-synthetic"})
	requirements.NoError(err)
	assertions.Equal(person.VCardUID, page.PersonUID)
	assertions.Equal("merge", page.AliasReason)
	testutil.InsertPersonUIDAlias(t, f.Store, "gone-synthetic", nil, "deleted")
	_, err = f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: "gone-synthetic"})
	requirements.ErrorIs(err, store.ErrPersonUIDGone)
	_, err = f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: "missing-synthetic"})
	requirements.ErrorIs(err, store.ErrPersonNotFound)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = f.Store.GetPersonMessagingRoutesContext(ctx, store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	assertions.ErrorIs(err, context.Canceled)
}

func TestMessagingRoutesSelfOnlyAndMergedContainers(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "self-peer")
	_, id := messagingConversation(t, f.Store, "account", "!container:example.test", "direct_chat", peer)
	e := store.MessagingRouteEvidence{ChatID: "!container:example.test", AccountID: "account", Network: "whatsapp", ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer}, SelfParticipantIDs: []int64{peer}}
	writeMessagingEvidence(t, f.Store, id, e)
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal("unresolved", page.Routes.Items[0].Status)
	assertions.Contains(page.Routes.Items[0].Reasons, "self_only")
	e.SelfParticipantIDs = nil
	e.Merged = true
	e.MemberChatIDs = []string{"!missing:example.test"}
	writeMessagingEvidence(t, f.Store, id, e)
	page, err = f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal("merged_container", page.Routes.Items[0].Status)
	assertions.Equal([]string{"!missing:example.test"}, page.Routes.Items[0].MissingMemberChatIDs)
}

func TestMessagingRoutesRejectInvalidQuery(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	for _, q := range []store.PersonMessagingRouteQuery{{}, {PersonUID: "x", Limit: 101}, {PersonUID: "x", AfterObservationID: -1}, {PersonUID: "x", Network: "Whats App"}} {
		_, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), q)
		assert.ErrorIs(t, err, store.ErrInvalidContactLookup, fmt.Sprint(q))
	}
}

func TestMessagingRoutesKeepSuggestionsSeparateAndPageContactEvidence(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "section-peer")
	other, err := f.Store.EnsureParticipantByIdentifier("email", "suggestion@example.test", "Avery Example")
	requirements.NoError(err)
	for i := range 3 {
		_, err := f.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: fmt.Sprintf("point%d@example.test", i), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
		requirements.NoError(err)
		_, err = f.Store.RecordContactObservationContext(t.Context(), peer, store.ParticipantContactObservationInput{AddressKind: store.ContactAddressEmail, OriginalValue: fmt.Sprintf("observation%d@example.test", i), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation}})
		requirements.NoError(err)
	}
	candidate, _, err := f.Store.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: peer, RightKind: store.IdentityMatchParticipant, RightID: other, Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation})
	requirements.NoError(err)
	messagingConversation(t, f.Store, "suggested-account", "!suggested:example.test", "direct_chat", other)
	first, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Limit: 1})
	requirements.NoError(err)
	assertions.Empty(first.Routes.Items)
	requirements.Len(first.UnreviewedSuggestions.Items, 1)
	assertions.Equal(candidate.ID, first.UnreviewedSuggestions.Items[0].ID)
	assertions.True(first.ContactPoints.HasMore)
	assertions.True(first.Observations.HasMore)
	next, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, AfterContactPointID: first.ContactPoints.NextAfterID, AfterObservationID: first.Observations.NextAfterID, AfterSuggestionID: first.UnreviewedSuggestions.NextAfterID})
	requirements.NoError(err)
	assertions.Len(next.ContactPoints.Items, 2)
	assertions.Len(next.Observations.Items, 2)
	assertions.Empty(next.UnreviewedSuggestions.Items)
}

func TestMessagingRoutesFollowRealMergeAndSplit(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	survivor, left := messagingPerson(t, f.Store, "merge-left")
	absorbed, right := messagingPerson(t, f.Store, "merge-right")
	_, leftChat := messagingConversation(t, f.Store, "left-account", "!left:example.test", "direct_chat", left)
	_, rightChat := messagingConversation(t, f.Store, "right-account", "!right:example.test", "direct_chat", right)
	merged, err := f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{SurvivorID: survivor.ID, AbsorbedID: absorbed.ID, ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision, IdempotencyKey: "route-merge", Actor: "test"})
	requirements.NoError(err)
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: absorbed.VCardUID})
	requirements.NoError(err)
	assertions.Equal(survivor.VCardUID, page.PersonUID)
	assertions.Len(page.Routes.Items, 2)
	split, err := f.Store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: survivor.ID, MergeID: merged.Merge.ID, ParticipantIDs: []int64{right}, ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "route-split", Actor: "test"})
	requirements.NoError(err)
	page, err = f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: absorbed.VCardUID})
	requirements.NoError(err)
	assertions.Equal(split.NewPerson.VCardUID, page.PersonUID)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal(rightChat, page.Routes.Items[0].ConversationID)
	leftPage, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: survivor.VCardUID})
	requirements.NoError(err)
	requirements.Len(leftPage.Routes.Items, 1)
	assertions.Equal(leftChat, leftPage.Routes.Items[0].ConversationID)
}

func TestMessagingRoutesMissingMetadataStaleSourceAndReadOnly(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	p, peer := messagingPerson(t, f.Store, "read-only-peer")
	src, id := messagingConversation(t, f.Store, "account", "!archive:example.test", "direct_chat", peer)
	requirements.NoError(f.Store.SetConversationMetadata(id, sql.NullString{}))
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().Add(-8*24*time.Hour), src)
	requirements.NoError(err)
	var before, after int64
	if !f.Store.IsPostgreSQL() {
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT total_changes()`).Scan(&before))
	}
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Contains(page.Routes.Items[0].Reasons, "route_metadata_missing")
	assertions.Contains(page.Routes.Items[0].Reasons, "source_stale")
	if !f.Store.IsPostgreSQL() {
		requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT total_changes()`).Scan(&after))
		assertions.Equal(before, after, "route discovery must not write")
	}
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM sources WHERE id=?`), src)
	requirements.NoError(err)
	page, err = f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID})
	requirements.NoError(err)
	assertions.Empty(page.Routes.Items)
	assertions.Contains(page.Warnings, "no_archived_routes")
}

func TestMessagingRoutesEvidenceBoundsAndFilteredPaging(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	p, peer := messagingPerson(t, f.Store, "bounded-peer")
	_, first := messagingConversation(t, f.Store, "account-a", "!bounded:example.test", "direct_chat", peer)
	secondSource, second := messagingConversation(t, f.Store, "account-b", "!matrix:example.test", "direct_chat", peer)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sources SET source_type='matrix' WHERE id=?`), secondSource)
	requirements.NoError(err)
	requirements.NoError(f.Store.SetConversationMetadata(second, sql.NullString{}))
	unrelatedSource, err := f.Store.GetOrCreateSource("beeper", "unrelated-account")
	requirements.NoError(err)
	filtered, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID, SourceID: unrelatedSource.ID})
	requirements.NoError(err)
	assertions.Empty(filtered.Routes.Items)
	assertions.Contains(filtered.Warnings, "no_routes_on_page")
	assertions.NotContains(filtered.Warnings, "no_archived_routes")
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID, Network: "matrix", Limit: 1})
	requirements.NoError(err)
	assertions.Empty(page.Routes.Items)
	assertions.True(page.Routes.HasMore)
	assertions.Equal(first, page.Routes.NextAfterID)
	assertions.Contains(page.Warnings, "no_routes_on_page")
	next, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID, Network: "matrix", Limit: 1, AfterConversationID: page.Routes.NextAfterID})
	requirements.NoError(err)
	requirements.Len(next.Routes.Items, 1)
	assertions.Equal("matrix", next.Routes.Items[0].Network)
	assertions.Equal("unresolved", next.Routes.Items[0].Status)
	assertions.Contains(next.Routes.Items[0].Reasons, "route_metadata_missing")
	for i := range 101 {
		pid, err := f.Store.EnsureParticipantByIdentifier("email", fmt.Sprintf("roster-%d@example.test", i), "Synthetic Member")
		requirements.NoError(err)
		requirements.NoError(f.Store.EnsureConversationParticipant(first, pid, "member"))
	}
	large, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID})
	requirements.NoError(err)
	requirements.Len(large.Routes.Items, 2)
	assertions.True(large.Routes.Items[0].EvidenceTruncated)
	assertions.Equal("unresolved", large.Routes.Items[0].Status)
	assertions.Contains(large.Routes.Items[0].Reasons, "evidence_truncated")
	requirements.NoError(f.Store.SetConversationMetadata(first, sql.NullString{Valid: true, String: `{"padding":"` + strings.Repeat("🙂", 18000) + `"}`}))
	oversized, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: p.VCardUID})
	requirements.NoError(err)
	assertions.Contains(oversized.Routes.Items[0].Reasons, "route_metadata_oversized")
}

func TestMessagingRoutesIncludeSuggestionsForBoundCardDAVResource(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	st := testutil.NewTestStore(t)
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example.test/dav", Username: "synthetic-owner", PrincipalURL: "https://contacts.example.test/principal/", HomeURL: "https://contacts.example.test/books/", Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example.test/books/personal/", DisplayName: "Synthetic Contacts", CanCreate: new(true)}},
	})
	requirements.NoError(err)
	requirements.Len(books, 1)
	book := books[0]
	input := carddavrecord.RemoteResource{Href: book.CanonicalURL + "avery.vcf", RemoteUID: "route-card-uid", RemoteETag: `"one"`, SemanticHash: "route-card-semantic", DisplayName: "Avery Example", Emails: []string{"avery-card@example.test"}, RemoteBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:route-card-uid\r\nFN:Avery Example\r\nEMAIL:avery-card@example.test\r\nEND:VCARD\r\n")}
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{input}})
	requirements.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, input.Href)
	requirements.NoError(err)
	requirements.NotNil(resource.PersonID)
	person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
	requirements.NoError(err)
	other, err := st.EnsureParticipantByIdentifier("email", "unreviewed-card@example.test", "Avery Example")
	requirements.NoError(err)
	candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchCardDAVResource, LeftID: resource.ID, RightKind: store.IdentityMatchParticipant, RightID: other, Basis: store.IdentityMatchDisplayName, State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation})
	requirements.NoError(err)
	messagingConversation(t, st, "card-suggestion-account", "!card-suggested:example.test", "direct_chat", other)
	page, err := st.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.UnreviewedSuggestions.Items, 1)
	assertions.Equal(candidate.ID, page.UnreviewedSuggestions.Items[0].ID)
	assertions.Empty(page.Routes.Items)
}

func TestMessagingRoutesRejectDirectChatWithUnboundMember(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "direct-peer")
	other, err := f.Store.EnsureParticipantByIdentifier("email", "unbound@example.test", "Blake Example")
	requirements.NoError(err)
	_, id := messagingConversation(t, f.Store, "account", "!direct:example.test", "direct_chat", peer)
	requirements.NoError(f.Store.EnsureConversationParticipant(id, other, "member"))
	writeMessagingEvidence(t, f.Store, id, store.MessagingRouteEvidence{
		ChatID: "!direct:example.test", AccountID: "account", Network: "whatsapp", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer, other},
	})

	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal("unresolved", page.Routes.Items[0].Status)
	assertions.Equal([]string{"direct_chat_has_unbound_member"}, page.Routes.Items[0].Reasons)
}

// Two provider users can resolve to one archived participant through a shared
// phone or email. The provider's member count then exceeds the unique roster,
// which must not read as a changed roster.
func TestMessagingRoutesVerifyWhenProviderUsersShareParticipant(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "shared-peer")
	_, id := messagingConversation(t, f.Store, "account", "!shared:example.test", "direct_chat", peer)
	requirements.NoError(f.Store.SetConversationMemberCount(id, 2))

	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal("archive_verified", page.Routes.Items[0].Status, "reasons: %v", page.Routes.Items[0].Reasons)
}

func TestMessagingRoutesNetworkFilterMatchesNativeAndBeeperRoutes(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "network-peer")
	nativeConversation := func(sourceType, chat string) int64 {
		src, err := f.Store.GetOrCreateSource(sourceType, sourceType+"-workspace")
		requirements.NoError(err)
		id, err := f.Store.EnsureConversationWithType(src.ID, chat, "direct_chat", "Synthetic chat")
		requirements.NoError(err)
		requirements.NoError(f.Store.EnsureConversationParticipant(id, peer, "member"))
		return id
	}
	// Created first, so an unfiltered page of one would return only Slack.
	nativeConversation("slack", "D-slack")
	googleChatID := nativeConversation("google_chat", "DM synthetic")
	native := nativeConversation("discord", "D-discord")
	_, bridged := messagingConversation(t, f.Store, "discordgo", "!bridged:example.test", "direct_chat", peer)
	writeMessagingEvidence(t, f.Store, bridged, store.MessagingRouteEvidence{
		ChatID: "!bridged:example.test", AccountID: "discordgo", Network: "discord", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer},
	})

	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Network: "discord", Limit: 1}
	page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1, "the Slack route is skipped without consuming the page")
	assertions.Equal(native, page.Routes.Items[0].ConversationID)
	query.AfterConversationID = page.Routes.NextAfterID
	next, err := f.Store.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(next.Routes.Items, 1)
	assertions.Equal(bridged, next.Routes.Items[0].ConversationID)
	assertions.Equal("discord", next.Routes.Items[0].Network)
	assertions.Equal("archive_verified", next.Routes.Items[0].Status)

	exported := nativeConversation("slackdump", "D-export")
	slack, err := f.Store.GetPersonMessagingRoutesContext(t.Context(),
		store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Network: "slack"})
	requirements.NoError(err)
	networks := map[int64]string{}
	for _, route := range slack.Routes.Items {
		networks[route.ConversationID] = route.Network
	}
	assertions.Equal("slack", networks[exported], "Slack exports belong to the slack network")
	assertions.Len(networks, 2, "only the Slack and Slack export routes match")

	telegramID := nativeConversation("telegram", "user42")
	signalID := nativeConversation("signal_export", "aci:01010101-0101-0101-0101-010101010101")
	for _, tc := range []struct {
		network string
		id      int64
	}{{"telegram", telegramID}, {"google-chat", googleChatID}, {"signal", signalID}} {
		page, err := f.Store.GetPersonMessagingRoutesContext(t.Context(),
			store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Network: tc.network})
		requirements.NoError(err)
		requirements.Len(page.Routes.Items, 1)
		assertions.Equal(tc.id, page.Routes.Items[0].ConversationID)
		assertions.Equal(tc.network, page.Routes.Items[0].Network)
	}
}

func TestMessagingRoutesKeepDeletionSignalAfterArchiveGC(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	st := testutil.NewSQLiteTestStore(t)
	person, peer := messagingPerson(t, st, "gc-peer")
	sourceID, conversationID := messagingConversation(t, st, "account", "!gc:example.test", "direct_chat", peer)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO messages (conversation_id, source_id, source_message_id, message_type)
		VALUES (?, ?, 'gc-message', 'email')`, conversationID, sourceID)
	requirements.NoError(err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(verified.Routes.Items, 1)
	requirements.Equal("archive_verified", verified.Routes.Items[0].Status)

	requirements.NoError(st.MarkMessageDeleted(sourceID, "gc-message"))
	deleted, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(deleted.Routes.Items, 1)
	assertions.Equal("unresolved", deleted.Routes.Items[0].Status)
	assertions.Contains(deleted.Routes.Items[0].Reasons, "source_messages_deleted")

	plan, err := st.PlanGCContext(t.Context(), store.GCFilter{})
	requirements.NoError(err)
	purged, err := st.ExecuteGCContext(t.Context(), plan)
	requirements.NoError(err)
	requirements.Equal(int64(1), purged)
	collected, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(collected.Routes.Items, 1)
	assertions.Equal("unresolved", collected.Routes.Items[0].Status)
	assertions.Contains(collected.Routes.Items[0].Reasons, "source_messages_deleted")
}

func TestMessagingRoutesMergedSenderRequiresLiveInboundEvidence(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"left", "left before", "left after", "self", "unbound", "deleted", "remote deletion", "plain", "group", "missing", "mismatch", "truncated", "owner history"} {
		t.Run(kind, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			person, peer := messagingPerson(t, st, "sender")
			_, other := messagingPerson(t, st, "other")
			src, err := st.GetOrCreateSource("beeper", "signal")
			require.NoError(t, err)
			id, err := st.EnsureConversationWithType(src.ID, kind, "direct_chat", kind)
			require.NoError(t, err)
			e := store.MessagingRouteEvidence{ChatID: kind, AccountID: "beeper", Network: "signal", ProviderType: "single", Merged: true, ObservedAt: time.Now().UTC()}
			sender := peer
			switch kind {
			case "left", "left before", "left after":
				require.NoError(t, st.EnsureConversationParticipant(id, peer, "member"))
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversation_participants SET left_at=CURRENT_TIMESTAMP WHERE conversation_id=?`), id)
				require.NoError(t, err)
			case "self":
				e.SelfParticipantIDs = []int64{peer}
			case "unbound":
				sender = other
			case "plain":
				e.Merged = false
			case "group":
				e.ProviderType = "group"
			case "mismatch":
				e.ChatID = "another"
			case "truncated":
				e.Truncated = true
			}
			if kind != "missing" {
				require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), id, e))
			}
			message := &store.Message{SourceID: src.ID, SourceMessageID: kind, ConversationID: id, MessageType: "beeper",
				SenderID: sql.NullInt64{Int64: sender, Valid: true}}
			if kind == "left before" || kind == "left after" {
				delta := -time.Hour
				if kind == "left after" {
					delta = time.Hour
				}
				message.SentAt = sql.NullTime{Time: time.Now().UTC().Add(delta), Valid: true}
			}
			mid, err := st.UpsertMessageContext(t.Context(), message)
			require.NoError(t, err)
			switch kind {
			case "deleted":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET deleted_at=CURRENT_TIMESTAMP WHERE id=?`), mid)
				require.NoError(t, err)
			case "remote deletion":
				require.NoError(t, st.MarkMessageDeleted(src.ID, kind))
			case "owner history":
				message.SourceMessageID = "mine"
				message.IsFromMe = true
				_, err = st.UpsertMessageContext(t.Context(), message)
				require.NoError(t, err)
			}
			page, err := st.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
			require.NoError(t, err)
			if kind == "left after" {
				require.Len(t, page.Routes.Items, 1)
				assert.Contains(t, page.Routes.Items[0].Reasons, "sender_only")
			} else {
				assert.Empty(t, page.Routes.Items)
			}
		})
	}
}

func TestMessagingRoutesReadOnlyPendingSender(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(t, err)
	id, err := st.EnsureConversationWithType(source.ID, "pending", "direct_chat", "Pending")
	require.NoError(t, err)
	person, peer := messagingPerson(t, st, "pending")
	_, err = st.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: source.ID, SourceMessageID: "incoming", ConversationID: id,
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: peer, Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), id, store.MessagingRouteEvidence{
		ChatID: "pending", ProviderType: "single", Merged: true,
	}))
	reader, err := store.OpenReadOnlyContext(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reader.Close()) })
	page, err := reader.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	require.NoError(t, err)
	require.Len(t, page.Routes.Items, 1)
	assert.Contains(t, page.Routes.Items[0].Reasons, "sender_only")
}

func TestMessagingRoutesMergedSenderPagingAndRecovery(t *testing.T) {
	for _, containerFirst := range []bool{false, true} {
		for _, inbound := range []bool{false, true} {
			t.Run(fmt.Sprintf("containerFirst=%t/inbound=%t", containerFirst, inbound), func(t *testing.T) {
				st := testutil.NewTestStore(t)
				person, peer := messagingPerson(t, st, "sender")
				source, err := st.GetOrCreateSource("beeper", "signal")
				require.NoError(t, err)
				var old, container int64
				addOld := func() {
					old, err = st.EnsureConversationWithType(source.ID, "old", "direct_chat", "old")
					require.NoError(t, err)
					require.NoError(t, st.EnsureConversationParticipant(old, peer, "member"))
				}
				addContainer := func() {
					container, err = st.EnsureConversationWithType(source.ID, "container", "direct_chat", "container")
					require.NoError(t, err)
				}
				if containerFirst {
					addContainer()
					addOld()
				} else {
					addOld()
					addContainer()
				}
				evidence := store.MessagingRouteEvidence{ChatID: "container", AccountID: "signal", Network: "signal", ProviderType: "single", Merged: true, MemberChatIDs: []string{"old"}, ObservedAt: time.Now().UTC()}
				require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), container, evidence))
				if inbound {
					_, err = st.UpsertMessageContext(t.Context(), &store.Message{SourceID: source.ID, SourceMessageID: "incoming", ConversationID: container, MessageType: "beeper", SenderID: sql.NullInt64{Int64: peer, Valid: true}})
					require.NoError(t, err)
				}
				other, err := st.GetOrCreateSource("beeper", "other")
				require.NoError(t, err)
				otherOld, err := st.EnsureConversationWithType(other.ID, "old", "direct_chat", "old")
				require.NoError(t, err)
				require.NoError(t, st.EnsureConversationParticipant(otherOld, peer, "member"))
				require.NoError(t, st.RefreshChatMembersContext(t.Context()))
				read := func() []int64 {
					t.Helper()
					q := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Limit: 1}
					var ids []int64
					for {
						page, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
						require.NoError(t, err)
						for _, route := range page.Routes.Items {
							ids = append(ids, route.ConversationID)
						}
						if !page.Routes.HasMore {
							break
						}
						q.AfterConversationID = page.Routes.NextAfterID
					}
					return ids
				}
				ids := read()
				assert.Contains(t, ids, otherOld)
				if inbound {
					assert.Contains(t, ids, container)
					assert.NotContains(t, ids, old)
				} else {
					assert.Contains(t, ids, old)
					assert.NotContains(t, ids, container)
				}
				require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), old, store.MessagingRouteEvidence{ChatID: "old"}))
				if inbound {
					assert.NotContains(t, read(), old)
				}
			})
		}
	}
}

func TestMessagingRoutesRetireMergedMembers(t *testing.T) {
	for _, roster := range []bool{true, false} {
		t.Run(fmt.Sprintf("roster=%t", roster), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			person, peer := messagingPerson(t, st, "merged-member")
			source, err := st.GetOrCreateSource("beeper", "signal")
			require.NoError(t, err)
			old, err := st.EnsureConversationWithType(source.ID, "old", "direct_chat", "old")
			require.NoError(t, err)
			if roster {
				require.NoError(t, st.EnsureConversationParticipant(old, peer, "member"))
			} else {
				require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), old, store.MessagingRouteEvidence{ChatID: "old", ProviderType: "single", Merged: true}))
				_, err = st.UpsertMessageContext(t.Context(), &store.Message{SourceID: source.ID, SourceMessageID: "old-message", ConversationID: old, MessageType: "beeper", SenderID: sql.NullInt64{Int64: peer, Valid: true}})
				require.NoError(t, err)
			}
			container, err := st.EnsureConversationWithType(source.ID, "new", "direct_chat", "new")
			require.NoError(t, err)
			if roster {
				require.NoError(t, st.EnsureConversationParticipant(container, peer, "member"))
			}
			require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), container, store.MessagingRouteEvidence{ChatID: "new", ProviderType: "single", Merged: true, MemberChatIDs: []string{"old"}}))
			_, err = st.UpsertMessageContext(t.Context(), &store.Message{SourceID: source.ID, SourceMessageID: "new-message", ConversationID: container, MessageType: "beeper", SenderID: sql.NullInt64{Int64: peer, Valid: true}})
			require.NoError(t, err)
			page, err := st.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
			require.NoError(t, err)
			require.Len(t, page.Routes.Items, 1)
			assert.Equal(t, container, page.Routes.Items[0].ConversationID)
		})
	}
}

func TestMessagingRoutesKeepVerifiedMergedMember(t *testing.T) {
	st := testutil.NewTestStore(t)
	person, peer := messagingPerson(t, st, "verified-member")
	sourceID, direct := messagingConversation(t, st, "signal", "member", "direct_chat", peer)
	q := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	before, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, before.Routes.Items, 1)
	require.Equal(t, "archive_verified", before.Routes.Items[0].Status)
	container, err := st.EnsureConversationWithType(sourceID, "container", "direct_chat", "container")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), container, store.MessagingRouteEvidence{ChatID: "container", AccountID: "signal", Network: "signal", ProviderType: "single", Merged: true, MemberChatIDs: []string{"member"}, ObservedAt: time.Now().UTC()}))
	_, err = st.UpsertMessageContext(t.Context(), &store.Message{SourceID: sourceID, SourceMessageID: "incoming", ConversationID: container, MessageType: "beeper", SenderID: sql.NullInt64{Int64: peer, Valid: true}})
	require.NoError(t, err)
	page, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	require.NoError(t, err)
	var found bool
	for _, route := range page.Routes.Items {
		if route.ConversationID == direct && route.Status == "archive_verified" {
			found = true
		}
	}
	assert.True(t, found, "verified member endpoint must remain listed")
}

func TestMessagingRoutesGoneLastAndRelisted(t *testing.T) {
	st := testutil.NewTestStore(t)
	person, peer := messagingPerson(t, st, "gone-route")
	source, gone := messagingConversation(t, st, "signal", "gone", "direct_chat", peer)
	_, current := messagingConversation(t, st, "signal", "current", "direct_chat", peer)
	require.NoError(t, st.MarkSourceConversationMessagingRouteGoneContext(t.Context(), source, "gone"))
	q := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID, Limit: 1}
	first, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, first.Routes.Items, 1)
	assert.Equal(t, current, first.Routes.Items[0].ConversationID)
	q.AfterConversationID = first.Routes.NextAfterID
	second, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, second.Routes.Items, 1)
	assert.Equal(t, gone, second.Routes.Items[0].ConversationID)
	assert.Contains(t, second.Routes.Items[0].Reasons, "chat_gone")
	q.AfterConversationID = 999999999
	_, err = st.GetPersonMessagingRoutesContext(t.Context(), q)
	require.NoError(t, err)
	require.NoError(t, st.ClearSourceConversationMessagingRouteGoneContext(t.Context(), source, "gone"))
	q.AfterConversationID = 0
	relisted, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, relisted.Routes.Items, 1)
	assert.Equal(t, gone, relisted.Routes.Items[0].ConversationID)
	assert.NotContains(t, relisted.Routes.Items[0].Reasons, "chat_gone")
}
