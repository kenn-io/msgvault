package analytics

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func newPeopleRankingFixture(t *testing.T) (engine *Engine, exact, prefix, substring int64, when time.Time) {
	t.Helper()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "gmail")
	exact = b.AddParticipant("exact@example.test", "example.test", "Alice")
	prefix = b.AddParticipant("prefix@example.test", "example.test", "Alice Example")
	substring = b.AddParticipant("substring@example.test", "example.test", "Malice Stone")
	b.AddParticipantIdentifier(exact, "slack", "alice", "@alice", true)
	when = time.Date(2026, 8, 22, 9, 0, 0, 0, time.UTC)
	for index, participantID := range []int64{exact, prefix, substring} {
		message := b.AddMessage(parquettest.MessageOpt{
			SourceID: source, ConversationID: int64(100 + index),
			Subject: "people ranking fixture", SentAt: when.Add(time.Duration(index) * time.Minute),
		})
		b.AddFrom(message, participantID, "")
	}
	return buildEngine(b), exact, prefix, substring, when
}

func TestSearchPeopleRelayedSender(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	b.AddSource("owner@example.test")
	author := b.AddParticipant("", "", "Alice")
	b.AddParticipantIdentifier(author, "github", "alice", "alice", true)
	id := b.AddMessage(parquettest.MessageOpt{SenderID: &author})
	b.AddRecipientWithEnvelope(id, author, "from", "Alice", "notifications@github.com")
	b.Recipients[len(b.Recipients)-1].IsRelayed = true
	engine := buildEngine(b)
	for _, tc := range []struct {
		query string
		want  int64
	}{{"alice", 1}, {"notifications@github.com", 0}} {
		response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: tc.query, Page: query.PageSpec{Limit: 25}})
		require.NoError(t, err)
		assert.Equal(t, tc.want, response.TotalCount, tc.query)
	}
}

func TestSearchPeopleRanksExactPrefixAndSubstring(t *testing.T) {
	t.Parallel()
	engine, exact, prefix, substring, _ := newPeopleRankingFixture(t)
	for _, test := range []struct {
		query string
		want  []int64
	}{
		{query: "  ALICE  ", want: []int64{exact, prefix, substring}},
		{query: "Alice Example", want: []int64{prefix}},
	} {
		t.Run(test.query, func(t *testing.T) {
			response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
				Query: test.query, Page: query.PageSpec{Limit: 25},
			})
			require.NoError(t, err)
			got := make([]int64, 0, len(response.Rows))
			for _, row := range response.Rows {
				got = append(got, row.ID)
			}
			assert.Equal(t, test.want, got)
			assert.Equal(t, int64(len(test.want)), response.TotalCount)
		})
	}
}

func TestSearchPeopleRanksAtPrefixedUsername(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "gmail")
	var participants []int64
	// Vary recency so equal text matches have a visible order.
	for index, person := range []struct {
		email    string
		username string
	}{
		{email: "exact@example.test", username: "alice"},
		{email: "prefix@example.test", username: "alice.example"},
		{email: "substring@example.test", username: "malice"},
	} {
		participant := b.AddParticipant(person.email, "example.test", "")
		participants = append(participants, participant)
		b.AddParticipantIdentifier(participant, "slack", person.username, "@"+person.username, false)
		message := b.AddMessage(parquettest.MessageOpt{
			SourceID: source, SentAt: time.Date(2026, 8, 22, 9, index, 0, 0, time.UTC),
		})
		b.AddFrom(message, participant, "")
	}
	engine := buildEngine(b)
	assert := assert.New(t)
	want := []int64{participants[0], participants[1]}
	response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
		Query: "@alice", Page: query.PageSpec{Limit: 25},
	})
	require.NoError(t, err)
	got := make([]int64, 0, len(response.Rows))
	for _, row := range response.Rows {
		got = append(got, row.ID)
	}
	assert.Equal(want, got)
	assert.NotContains(got, participants[2], "@alice excludes @malice")
	assert.Equal(int64(len(want)), response.TotalCount)
}

func TestRoomPersonEligibilityAndExploreRosterGroups(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "beeper")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	room := b.AddParticipant("room@resource.calendar.google.com", "resource.calendar.google.com", "Room 4B")
	otherRoom := b.AddParticipant("room@floor.resource.calendar.google.com", "floor.resource.calendar.google.com", "Room 5B")
	b.LinkCluster(room, otherRoom)
	unlinkedRoom := b.AddParticipant("unlinked@resource.calendar.google.com", "resource.calendar.google.com", "Unlinked Room")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 201, MessageType: "chat", ConversationType: "group_chat"})
	b.AddFrom(message, alice, "Alice")
	for _, id := range []int64{room, otherRoom, unlinkedRoom} {
		b.AddConversationParticipant(201, id)
	}
	engine := buildEngine(b)
	for _, dimension := range []string{"participant", "domain"} {
		groups, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: dimension, Page: query.PageSpec{Limit: 25}})
		requirements.NoError(err)
		requirements.Len(groups.Rows, 1, dimension)
		assertions.Equal(int64(1), groups.Rows[0].Count)
		if dimension == "domain" {
			assertions.Equal("example.com", groups.Rows[0].Key)
		}
	}
	for _, tc := range []struct {
		id      int64
		members []int64
	}{{room, []int64{room, otherRoom}}, {unlinkedRoom, nil}} {
		detail, err := engine.GetPerson(t.Context(), tc.id, query.Context{}, tc.members)
		requirements.NoError(err)
		assertions.Nil(detail)
	}
}

func TestLinkedRoomActivityStaysWithPerson(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	room := b.AddParticipant("room@resource.calendar.google.com", "resource.calendar.google.com", "Room")
	b.Participants[len(b.Participants)-1].PhoneNumber = "+1 (202) 555-0199"
	b.LinkCluster(room, alice)
	humanMessage := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 301})
	b.AddTo(humanMessage, alice, "Alice")
	roomMessage := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 302})
	b.AddTo(roomMessage, room, "Room")
	engine := buildEngine(b)
	people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Page: query.PageSpec{Limit: 10}})
	requirements.NoError(err)
	requirements.Len(people.Rows, 1)
	assertions.Equal(alice, people.Rows[0].ID)
	assertions.Equal("Alice", people.Rows[0].DisplayLabel)
	assertions.Equal(int64(2), people.Rows[0].ActivityCount)
	want := []query.PersonIdentifier{{Type: "email", Value: "alice@example.com", IsPrimary: true, Provenance: "participants", ParticipantID: alice}}
	assertions.Equal(want, people.Rows[0].Identifiers)
	indexed, found, err := engine.indexedPersonSummary(t.Context(), alice, []int64{alice, room})
	requirements.NoError(err)
	requirements.True(found)
	assertions.Equal(want, indexed.Identifiers)
	legacy, err := engine.searchPeopleLegacy(t.Context(), query.PersonSearchRequest{Page: query.PageSpec{Limit: 10}}, nil, nil, false)
	requirements.NoError(err)
	requirements.Len(legacy.Rows, 1)
	assertions.Equal(want, legacy.Rows[0].Identifiers)
	detail, err := engine.GetPerson(t.Context(), alice, query.Context{SourceIDs: []int64{source}}, []int64{alice, room})
	requirements.NoError(err)
	requirements.NotNil(detail)
	assertions.Equal(want, detail.Identifiers)
}

func TestSearchPeopleKeepsSameNamePeopleSeparateAndUnifiesExplicitIdentifiers(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	emailSource := b.AddSourceWithType("archive-a@example.com", "gmail")
	chatSource := b.AddSourceWithType("archive-b@example.com", "apple_messages")
	first := b.AddParticipant("shared-one@example.com", "example.com", "Shared Name")
	second := b.AddParticipant("shared-two@example.com", "example.com", "Shared Name")
	b.AddParticipantIdentifier(first, "email", "shared-one@example.com", "shared-one@example.com", true)
	b.AddParticipantIdentifier(first, "phone", "+15550100001", "+1 555 010 0001", false)
	b.AddParticipantIdentifier(second, "email", "shared-two@example.com", "shared-two@example.com", true)

	oldest := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	firstMail := b.AddMessage(parquettest.MessageOpt{SourceID: emailSource, ConversationID: 101, Subject: "First person mail", SentAt: oldest})
	b.AddFrom(firstMail, first, "Shared Name")
	b.AddAttachmentWithMIME(501, firstMail, 100, "first.pdf", "application/pdf")
	secondMail := b.AddMessage(parquettest.MessageOpt{SourceID: emailSource, ConversationID: 102, Subject: "Second person mail", SentAt: oldest.Add(time.Hour)})
	b.AddFrom(secondMail, second, "Shared Name")
	chat := b.AddMessage(parquettest.MessageOpt{SourceID: chatSource, ConversationID: 103, Subject: "", SentAt: oldest.Add(2 * time.Hour), MessageType: "imessage", ConversationType: "direct_chat"})
	b.AddFrom(chat, first, "Shared Name")
	b.AddConversationParticipant(103, first)

	result, err := buildEngine(b).SearchPeople(t.Context(), query.PersonSearchRequest{
		Query: "Shared Name", Sort: query.SortSpec{Field: "display_label", Direction: "asc"},
		Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.Equal(int64(2), result.TotalCount)
	assertions.Equal([]int64{first, second}, []int64{result.Rows[0].ID, result.Rows[1].ID})
	assertions.Equal(int64(2), result.Rows[0].ActivityCount)
	assertions.Equal(int64(1), result.Rows[0].FileCount)
	assertions.Equal([]query.SourceCount{{SourceType: "apple_messages", Count: 1}, {SourceType: "gmail", Count: 1}}, result.Rows[0].SourceCounts)
	assertions.Equal(oldest, result.Rows[0].FirstAt)
	assertions.Equal(oldest.Add(2*time.Hour), result.Rows[0].LastAt)
	assertions.Equal([]query.PersonIdentifier{
		{Type: "email", Value: "shared-one@example.com", DisplayValue: "shared-one@example.com", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: first},
		{Type: "phone", Value: "+15550100001", DisplayValue: "+1 555 010 0001", Provenance: "participant_identifiers", ParticipantID: first},
	}, result.Rows[0].Identifiers)
	assertions.NotEqual(result.Rows[0].ID, result.Rows[1].ID, "display-name equality must never merge people")
	assertions.NotEmpty(result.CacheRevision)
}

// TestSearchPeopleAggregatesLinkedIdentitiesAsOneCanonicalRow pins the
// cluster-aware people search: a term matching only ONE member of a linked
// identity returns a single row keyed by the canonical (smallest member) ID
// with cluster-wide counts, files, date range, identifiers, and the shared
// best-name label — identical to the same identity's row in the unfiltered
// list. An entry naming several members counts once, and unlinked
// participants are unaffected.
func TestSearchPeopleAggregatesLinkedIdentitiesAsOneCanonicalRow(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b, _, alicePrimary, aliceAlias, bob, start := linkedPeopleFixture(t)
	engine := buildEngine(b)
	ctx := t.Context()

	searched, err := engine.SearchPeople(ctx, query.PersonSearchRequest{Query: "other.example", Page: query.PageSpec{Limit: 25}})
	requirements.NoError(err)
	requirements.Len(searched.Rows, 1, "a term matching one member must return the whole cluster once, never a split alias row")
	assertions.Equal(int64(1), searched.TotalCount)
	row := searched.Rows[0]
	assertions.Equal(alicePrimary, row.ID, "the row keys on the canonical (smallest member) participant ID")
	assertions.Equal("Alice Example", row.DisplayLabel, "the best name across the cluster labels the row")
	assertions.False(row.PartialLabel)
	assertions.Equal(int64(3), row.ActivityCount, "counts span every member; the entry naming both members counts once")
	assertions.Equal(int64(1), row.FileCount)
	assertions.Equal(start, row.FirstAt)
	assertions.Equal(start.Add(2*time.Hour), row.LastAt)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 3}}, row.SourceCounts)
	assertions.Equal([]query.PersonIdentifier{
		{Type: "email", Value: "alice@example.com", DisplayValue: "alice@example.com", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: alicePrimary},
		{Type: "email", Value: "alice@other.example", DisplayValue: "alice@other.example", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: aliceAlias},
	}, row.Identifiers, "identifiers span every cluster member, as the person detail does")

	unfiltered, err := engine.SearchPeople(ctx, query.PersonSearchRequest{Page: query.PageSpec{Limit: 25}})
	requirements.NoError(err)
	requirements.Len(unfiltered.Rows, 2, "the unfiltered list holds the cluster row and the unlinked participant")
	var unfilteredCluster *query.PersonSummary
	for i := range unfiltered.Rows {
		if unfiltered.Rows[i].ID == alicePrimary {
			unfilteredCluster = &unfiltered.Rows[i]
		}
	}
	requirements.NotNil(unfilteredCluster)
	assertions.Equal(*unfilteredCluster, row, "the searched row is identical to the unfiltered list's row for the same identity")

	bobSearch, err := engine.SearchPeople(ctx, query.PersonSearchRequest{Query: "bob", Page: query.PageSpec{Limit: 25}})
	requirements.NoError(err)
	requirements.Len(bobSearch.Rows, 1)
	assertions.Equal(bob, bobSearch.Rows[0].ID, "unlinked participants search exactly as before")
	assertions.Equal("Bob Example", bobSearch.Rows[0].DisplayLabel)
	assertions.Equal(int64(1), bobSearch.Rows[0].ActivityCount)
}

func TestPeopleMeetingCountsAcrossFilters(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	firstSource := b.AddSourceWithType("first@example.test", "granola")
	secondSource := b.AddSourceWithType("second@example.test", "zoom")
	alice := b.AddParticipant("alice@example.test", "example.test", "Alice")
	bob := b.AddParticipant("bob@example.test", "example.test", "Bob")
	start := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	deleted := start.Add(time.Hour)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: firstSource, MessageType: "meeting_transcript", SentAt: start, DeletedFromSourceAt: &deleted})
	second := b.AddMessage(parquettest.MessageOpt{SourceID: secondSource, MessageType: "meeting_transcript", SentAt: start.Add(2 * time.Hour)})
	b.AddTo(first, alice, "Alice")
	b.AddTo(second, alice, "Alice")
	b.AddTo(second, bob, "Bob")
	firstAfter := b.AddMessage(parquettest.MessageOpt{SourceID: firstSource, MessageType: "imessage", SentAt: start.Add(2 * time.Hour)})
	b.AddTo(firstAfter, alice, "Alice")
	secondBefore := b.AddMessage(parquettest.MessageOpt{SourceID: secondSource, MessageType: "imessage", SentAt: start.Add(-time.Hour)})
	b.AddTo(secondBefore, alice, "Alice")
	secondDeletedAt := start.Add(4 * time.Hour)
	secondDeleted := b.AddMessage(parquettest.MessageOpt{SourceID: secondSource, MessageType: "imessage", SentAt: start.Add(3 * time.Hour), DeletedFromSourceAt: &secondDeletedAt})
	b.AddTo(secondDeleted, alice, "Alice")
	calendar := b.AddMessage(parquettest.MessageOpt{SourceID: firstSource, MessageType: "calendar_event", SentAt: start})
	b.AddTo(calendar, alice, "Alice")
	b.MeetingGroups = fmt.Sprintf("(SELECT %d::BIGINT AS message_id, %d::BIGINT AS group_id UNION ALL SELECT %d, %d)", first, first, second, first)
	engine := buildEngine(b)
	detail, err := engine.GetPerson(t.Context(), alice, query.Context{}, nil)
	require.NoError(t, err)
	require.NotNil(t, detail)
	require.Equal(t, int64(6), detail.ActivityCount)
	require.Equal(t, int64(1), detail.MeetingCount)
	bobDetail, err := engine.GetPerson(t.Context(), bob, query.Context{}, nil)
	require.NoError(t, err)
	require.NotNil(t, bobDetail)
	require.Equal(t, int64(1), bobDetail.MeetingCount)
	cutoff := start.Add(time.Hour)
	generation := int64(1)
	for _, tc := range []struct {
		name   string
		filter query.Context
		mode   query.SearchMode
		want   [3]int64
	}{
		{"none", query.Context{}, query.SearchNone, [3]int64{1, 1, 1}},
		{"after", query.Context{After: &cutoff}, query.SearchNone, [3]int64{0, 1, 1}},
		{"before", query.Context{Before: &cutoff}, query.SearchNone, [3]int64{1, 0, 1}},
		{"active", query.Context{Deletion: query.DeletionActive}, query.SearchNone, [3]int64{0, 1, 1}},
		{"deleted", query.Context{Deletion: query.DeletionDeleted}, query.SearchNone, [3]int64{1, 0, 1}},
		{"full text", query.Context{}, query.SearchFullText, [3]int64{1, 1, 1}},
		{"semantic", query.Context{}, query.SearchSemantic, [3]int64{1, 1, 1}},
		{"hybrid", query.Context{}, query.SearchHybrid, [3]int64{1, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			sources := [][]int64{{firstSource}, {secondSource}, {firstSource, secondSource}}
			counts := [3][3]int64{}
			for i, sourceIDs := range sources {
				filter := tc.filter
				filter.SourceIDs = sourceIDs
				search := query.SearchSpec{Mode: tc.mode}
				if tc.mode != query.SearchNone {
					search.Query = "match"
					search.CandidateMessageIDs = []int64{first, second}
					if tc.mode != query.SearchFullText && i < 2 {
						search.CandidateMessageIDs = []int64{[]int64{first, second}[i]}
					}
					if tc.mode != query.SearchSemantic {
						search.LexicalIndexRevision = "fts5:test"
					}
					if tc.mode != query.SearchFullText {
						search.VectorGeneration = &generation
					}
				}
				explore := query.ExploreRequest{Context: filter, Search: search}
				request := query.PersonSearchRequest{Query: "Alice", Explore: explore}
				indexed, err := engine.SearchPeople(t.Context(), request)
				requirements.NoError(err)
				requirements.Len(indexed.Rows, 1)
				counts[0][i] = indexed.Rows[0].MeetingCount
				summary, err := engine.GetPersonSummary(t.Context(), alice, explore, nil)
				requirements.NoError(err)
				requirements.Len(summary.Rows, 1)
				counts[1][i] = summary.Rows[0].MeetingCount
				if tc.mode != query.SearchNone {
					continue // A person's detail takes no search.
				}
				detail, err := engine.GetPerson(t.Context(), alice, filter, nil)
				requirements.NoError(err)
				requirements.NotNil(detail)
				counts[2][i] = detail.MeetingCount
			}
			assertions.Equal(tc.want, counts[0], "people search")
			assertions.Equal(tc.want, counts[1], "person summary")
			if tc.mode == query.SearchNone {
				assertions.Equal(tc.want, counts[2], "person detail")
			}
		})
	}
	t.Run("without the source rollup", func(t *testing.T) {
		// Only a people search limited to sources reads the rollup.
		engine.sourceRollupFastPathDisabled = true
		for _, sourceIDs := range [][]int64{{firstSource}, {secondSource}, {firstSource, secondSource}} {
			found, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: "Alice", Explore: query.ExploreRequest{Context: query.Context{SourceIDs: sourceIDs}}})
			require.NoError(t, err)
			require.Len(t, found.Rows, 1)
			assert.Equal(t, int64(1), found.Rows[0].MeetingCount, "sources %v", sourceIDs)
		}
	})
	t.Run("retained cache membership", testPersonMeetingCountsUseLiveMembershipWithRetainedCache)
}

func TestPeopleAndDomainsExcludeUnsentActivity(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b, source, alicePrimary, aliceAlias, _, start := linkedPeopleFixture(t)
	owner := b.AddParticipant("archive@example.com", "example.com", "Archive Owner")
	b.AddOwnerParticipant(source, owner)
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Unsent", SentAt: start.Add(3 * time.Hour), IsFromMe: true})
	b.AddFrom(draft, owner, "Archive Owner")
	b.AddTo(draft, alicePrimary, "Alice Example")
	b.AddTo(draft, aliceAlias, "")
	carol := b.AddParticipant("carol@draft.example", "draft.example", "Carol Example")
	b.AddTo(draft, carol, "Carol Example")
	b.UnsentMessages = fmt.Sprintf("(SELECT %d::BIGINT AS message_id)", draft)
	engine := buildEngine(b)
	ctx := t.Context()
	// A date filter takes the logical-entry path instead of the source rollup.
	after := start.Add(-time.Minute)
	dateContext := query.Context{After: &after}
	dateFiltered, err := engine.SearchPeople(ctx, query.PersonSearchRequest{
		Explore: query.ExploreRequest{Context: dateContext}, Query: "other.example",
	})
	requirements.NoError(err)
	requirements.Len(dateFiltered.Rows, 1)
	assertions.Equal(int64(3), dateFiltered.Rows[0].ActivityCount)
	assertions.Equal(start.Add(2*time.Hour), dateFiltered.Rows[0].LastAt)

	domains, err := engine.SearchDomains(ctx, query.DomainSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{SourceIDs: []int64{source}}}, Query: "example.com",
	})
	requirements.NoError(err)
	requirements.Len(domains.Rows, 1)
	assertions.Equal(int64(2), domains.Rows[0].ActivityCount)
	assertions.Equal(start.Add(2*time.Hour), domains.Rows[0].LastAt)
	domain, err := engine.GetDomainSummary(ctx, "example.com", query.ExploreRequest{})
	requirements.NoError(err)
	requirements.Len(domain.Rows, 1)
	assertions.Equal(int64(2), domain.Rows[0].ActivityCount)
	assertions.Equal(start.Add(2*time.Hour), domain.Rows[0].LastAt)
	matching, err := engine.GetDomainSummary(ctx, "draft.example", query.ExploreRequest{
		Context: query.Context{SourceIDs: []int64{source}},
		Search:  query.SearchSpec{Mode: query.SearchFullText, Query: "Unsent", CandidateMessageIDs: []int64{draft}, LexicalIndexRevision: "fts5:draft"},
	})
	requirements.NoError(err)
	assertions.Empty(matching.Rows)
}

func TestGetPersonDraftOnlyLinkedAlias(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.com", "gmail")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(source, owner)
	primary := b.AddParticipant("draft@example.org", "example.org", "Draft recipient")
	alias := b.AddParticipant("alias@example.org", "example.org", "Draft alias")
	b.AddParticipantIdentifier(primary, "email", "draft@example.org", "draft@example.org", true)
	b.AddParticipantIdentifier(alias, "email", "alias@example.org", "alias@example.org", true)
	b.LinkCluster(primary, alias)
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, IsFromMe: true, SentAt: time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)})
	b.AddFrom(draft, owner, "Owner")
	b.AddTo(draft, primary, "Draft recipient")
	b.AddTo(draft, alias, "Draft alias")
	b.UnsentMessages = fmt.Sprintf("(SELECT %d::BIGINT AS message_id)", draft)
	engine := buildEngine(b)

	detail, err := engine.GetPerson(t.Context(), alias, query.Context{}, []int64{primary, alias})
	require.NoError(err)
	require.NotNil(detail)
	assert.Equal(alias, detail.ID)
	assert.Zero(detail.ActivityCount)
	assert.Zero(detail.FileCount)
	assert.True(detail.FirstAt.IsZero())
	assert.True(detail.LastAt.IsZero())
	assert.Len(detail.Identifiers, 2)
}

func TestGetPersonDoesNotJoinChatThroughUnsentRecipient(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.com", "synctech_sms")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(source, owner)
	member := b.AddParticipant("member@example.net", "example.net", "Member")
	draftRecipient := b.AddParticipant("draft@example.org", "example.org", "Draft recipient")
	b.AddParticipantIdentifier(draftRecipient, "email", "draft@example.org", "draft@example.org", true)
	b.AddConversationParticipant(710, owner)
	b.AddConversationParticipant(710, member)
	start := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	sent := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 710, ConversationType: "group_chat", MessageType: "mms", SentAt: start})
	b.AddFrom(sent, member, "Member")
	b.AddTo(sent, owner, "Owner")
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 710, ConversationType: "group_chat", MessageType: "mms", SentAt: start.Add(time.Hour), IsFromMe: true})
	b.AddFrom(draft, owner, "Owner")
	b.AddTo(draft, draftRecipient, "Draft recipient")
	b.UnsentMessages = fmt.Sprintf("(SELECT %d::BIGINT AS message_id)", draft)
	engine := buildEngine(b)

	detail, err := engine.GetPerson(t.Context(), draftRecipient, query.Context{}, nil)
	require.NoError(err)
	require.NotNil(detail)
	assert.Equal("Draft recipient", detail.DisplayLabel)
	assert.Zero(detail.ActivityCount)
	assert.True(detail.FirstAt.IsZero())
	assert.True(detail.LastAt.IsZero())
	assert.NotEmpty(detail.Identifiers)

	detail, err = engine.GetPerson(t.Context(), 9999, query.Context{}, nil)
	require.NoError(err)
	assert.Nil(detail)
	detail, err = engine.GetPerson(t.Context(), draftRecipient, query.Context{SourceIDs: []int64{source}}, nil)
	require.NoError(err)
	assert.Nil(detail)

	summary, err := engine.GetPersonSummary(t.Context(), draftRecipient, query.ExploreRequest{Context: query.Context{SourceIDs: []int64{source}}}, nil)
	require.NoError(err)
	assert.Empty(summary.Rows)
	timeline, err := engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{CanonicalID: draftRecipient})
	require.NoError(err)
	assert.Empty(timeline.Rows)
	assert.Zero(timeline.TotalCount)
}

func linkedPeopleFixture(t *testing.T) (*parquettest.Builder, int64, int64, int64, int64, time.Time) {
	t.Helper()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "gmail")
	alicePrimary := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	aliceAlias := b.AddParticipant("alice@other.example", "other.example", "")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob Example")
	b.AddParticipantIdentifier(alicePrimary, "email", "alice@example.com", "alice@example.com", true)
	b.AddParticipantIdentifier(aliceAlias, "email", "alice@other.example", "alice@other.example", true)
	b.LinkCluster(alicePrimary, aliceAlias)

	start := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	primaryMail := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 401, Subject: "From primary", SentAt: start})
	b.AddFrom(primaryMail, alicePrimary, "Alice Example")
	aliasMail := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 402, Subject: "From alias", SentAt: start.Add(time.Hour)})
	b.AddFrom(aliasMail, aliceAlias, "")
	b.AddAttachmentWithMIME(901, aliasMail, 100, "alias.pdf", "application/pdf")
	// One entry addressed to BOTH members must count once for the cluster.
	bothMail := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 403, Subject: "To both", SentAt: start.Add(2 * time.Hour)})
	b.AddFrom(bothMail, bob, "Bob Example")
	b.AddTo(bothMail, alicePrimary, "Alice Example")
	b.AddTo(bothMail, aliceAlias, "")
	return b, source, alicePrimary, aliceAlias, bob, start
}

func testPersonMeetingCountsUseLiveMembershipWithRetainedCache(t *testing.T) {
	for _, linkedAtBuild := range []bool{false, true} {
		t.Run(fmt.Sprintf("linked_at_build=%v", linkedAtBuild), func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			b := parquettest.NewBuilder(t).WithRelationshipIndex()
			firstSource := b.AddSourceWithType("first@example.test", "granola")
			secondSource := b.AddSourceWithType("second@example.test", "zoom")
			primary := b.AddParticipant("primary@example.test", "example.test", "Primary")
			alias := b.AddParticipant("alias@example.test", "example.test", "Alias")
			if linkedAtBuild {
				b.LinkCluster(primary, alias)
			}
			start := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
			first := b.AddMessage(parquettest.MessageOpt{SourceID: firstSource, MessageType: "meeting_transcript", SentAt: start})
			second := b.AddMessage(parquettest.MessageOpt{SourceID: secondSource, MessageType: "meeting_transcript", SentAt: start.Add(2 * time.Hour)})
			other := b.AddMessage(parquettest.MessageOpt{SourceID: secondSource, MessageType: "meeting_transcript", SentAt: start.Add(3 * time.Hour)})
			firstActivity := b.AddMessage(parquettest.MessageOpt{SourceID: firstSource, MessageType: "imessage", SentAt: start.Add(30 * time.Minute)})
			deletedAt := start.Add(5 * time.Hour)
			deletedActivity := b.AddMessage(parquettest.MessageOpt{SourceID: secondSource, MessageType: "imessage", SentAt: start.Add(4 * time.Hour), DeletedFromSourceAt: &deletedAt})
			b.AddTo(first, primary, "Primary")
			b.AddTo(second, alias, "Alias")
			b.AddTo(second, primary, "Primary")
			b.AddTo(other, alias, "Alias")
			b.AddTo(firstActivity, alias, "Alias")
			b.AddTo(deletedActivity, alias, "Alias")
			b.MeetingGroups = fmt.Sprintf("(SELECT %d::BIGINT AS message_id, %d::BIGINT AS group_id UNION ALL SELECT %d, %d)", first, first, second, first)
			engine := buildEngine(b)
			members := []int64{primary, alias}
			if linkedAtBuild {
				members = nil // The cache still contains the link that was removed.
			}
			firstWant, secondWant := int64(1), int64(2)
			if linkedAtBuild {
				firstWant, secondWant = 0, 2
			}
			cutoff := start.Add(time.Hour)
			for _, tc := range []struct {
				name   string
				filter query.Context
				want   int64
			}{
				{"all", query.Context{}, 2},
				{"first source", query.Context{SourceIDs: []int64{firstSource}}, firstWant},
				{"second source", query.Context{SourceIDs: []int64{secondSource}}, secondWant},
				{"before", query.Context{Before: &cutoff}, firstWant},
				{"after", query.Context{After: &cutoff}, secondWant},
				{"active", query.Context{Deletion: query.DeletionActive}, 2},
				{"deleted", query.Context{Deletion: query.DeletionDeleted}, 0},
			} {
				t.Run(tc.name, func(t *testing.T) {
					assertions, requirements := assert.New(t), require.New(t)
					detail, err := engine.GetPerson(t.Context(), alias, tc.filter, members)
					requirements.NoError(err)
					requirements.NotNil(detail)
					assertions.Equal(tc.want, detail.MeetingCount)
					summary, err := engine.GetPersonSummary(t.Context(), alias, query.ExploreRequest{Context: tc.filter}, members)
					requirements.NoError(err)
					requirements.Len(summary.Rows, 1)
					assertions.Equal(tc.want, summary.Rows[0].MeetingCount)
				})
			}
			searchCases := []struct{ id, want int64 }{{second, 1}}
			if !linkedAtBuild {
				searchCases = append(searchCases, struct{ id, want int64 }{first, firstWant})
			}
			for _, tc := range searchCases {
				summary, err := engine.GetPersonSummary(t.Context(), alias, query.ExploreRequest{Search: query.SearchSpec{Mode: query.SearchFullText, Query: "meeting", CandidateMessageIDs: []int64{tc.id}, LexicalIndexRevision: "fts5:test"}}, members)
				requirements.NoError(err)
				requirements.Len(summary.Rows, 1)
				assertions.Equal(tc.want, summary.Rows[0].MeetingCount)
			}
		})
	}
}

func TestGetPersonUsesLiveMembershipAfterUnlinkWithRetainedCache(t *testing.T) {
	t.Parallel()
	b, source, primary, alias, _, start := linkedPeopleFixture(t)
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Unsent", SentAt: start.Add(3 * time.Hour)})
	b.AddFrom(draft, primary, "Alice Example")
	b.AddTo(draft, alias, "")
	b.AddAttachmentWithMIME(902, draft, 100, "draft.pdf", "application/pdf")
	b.UnsentMessages = fmt.Sprintf("(SELECT %d::BIGINT AS message_id)", draft)
	engine := buildEngine(b)

	linked, err := engine.GetPerson(t.Context(), alias, query.Context{}, []int64{primary, alias})
	require.NoError(t, err)
	require.NotNil(t, linked)
	require.Equal(t, int64(3), linked.ActivityCount)

	// After unlinking, the caller supplies no linked members while a failed
	// identity refresh leaves the committed Parquet cluster unchanged.
	for _, tc := range []struct {
		name    string
		id      int64
		files   int64
		firstAt time.Time
	}{
		{name: "former canonical", id: primary, firstAt: start},
		{name: "former alias", id: alias, files: 1, firstAt: start.Add(time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			detail, err := engine.GetPerson(t.Context(), tc.id, query.Context{}, nil)
			require.NoError(err)
			require.NotNil(detail)
			summary, err := engine.GetPersonSummary(t.Context(), tc.id, query.ExploreRequest{
				Context: query.Context{SourceIDs: []int64{source}},
			}, nil)
			require.NoError(err)
			require.Len(summary.Rows, 1)
			for _, row := range []query.PersonSummary{*detail, summary.Rows[0]} {
				assert.Equal(tc.id, row.ID)
				assert.Equal(int64(2), row.ActivityCount, "count only this participant's sent activity")
				assert.Equal(tc.files, row.FileCount)
				assert.Equal(tc.firstAt, row.FirstAt)
				assert.Equal(start.Add(2*time.Hour), row.LastAt)
			}
		})
	}
}

func TestSearchPeopleShowsPartialIdentityLabelsHonestly(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "beeper")
	person := b.AddParticipant("", "", "   ")
	b.AddParticipantIdentifier(person, "matrix", "@user:example.invalid", "", true)
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Unlabeled activity", SentAt: time.Date(2026, 7, 11, 9, 0, 0, 0, time.UTC), MessageType: "matrix"})
	b.AddFrom(message, person, "")

	result, err := buildEngine(b).SearchPeople(t.Context(), query.PersonSearchRequest{Page: query.PageSpec{Limit: 25}})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal("@user:example.invalid", result.Rows[0].DisplayLabel)
	assertions.True(result.Rows[0].PartialLabel)
	assertions.Equal("   ", result.Rows[0].DisplayName)
}

func TestSearchDomainsSpansSourcesAndModalitiesWithoutOrganizationClaims(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	emailSource := b.AddSourceWithType("archive-a@example.com", "gmail")
	chatSource := b.AddSourceWithType("archive-b@example.com", "whatsapp")
	first := b.AddParticipant("one@example.com", "example.com", "One")
	second := b.AddParticipant("two@example.com", "example.com", "Two")
	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	mail := b.AddMessage(parquettest.MessageOpt{SourceID: emailSource, ConversationID: 201, Subject: "Mail", SentAt: when})
	b.AddFrom(mail, first, "One")
	chat := b.AddMessage(parquettest.MessageOpt{SourceID: chatSource, ConversationID: 202, SentAt: when.Add(time.Hour), MessageType: "whatsapp", ConversationType: "group_chat"})
	b.AddFrom(chat, second, "Two")
	b.AddConversationParticipant(202, second)
	b.AddAttachmentWithMIME(601, chat, 200, "photo.jpg", "image/jpeg")

	result, err := buildEngine(b).SearchDomains(t.Context(), query.DomainSearchRequest{
		Query: "EXAMPLE", Sort: query.SortSpec{Field: "activity_count", Direction: "desc"}, Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal("example.com", result.Rows[0].Domain)
	assertions.Equal(int64(2), result.Rows[0].ActivityCount)
	assertions.Equal(int64(2), result.Rows[0].PersonCount)
	assertions.Equal(int64(1), result.Rows[0].FileCount)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 1}, {SourceType: "whatsapp", Count: 1}}, result.Rows[0].SourceCounts)
	assertions.Equal(when, result.Rows[0].FirstAt)
	assertions.Equal(when.Add(time.Hour), result.Rows[0].LastAt)
	assertions.NotEmpty(result.CacheRevision)
}

// TestSearchDomainsCountsLinkedAliasesAsOnePerson pins the cluster-aware
// domain person_count: two linked addresses on the same domain are ONE
// identity, so the domain counts them once — matching the cluster-aware
// People and Relationships views — while unlinked participants still count
// individually and per-entry metrics stay per-entry.
func TestSearchDomainsCountsLinkedAliasesAsOnePerson(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "gmail")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	aliceAlias := b.AddParticipant("alice2@example.com", "example.com", "")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob Example")
	b.LinkCluster(alice, aliceAlias)

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	toAlice := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 601, Subject: "To alice", SentAt: when})
	b.AddTo(toAlice, alice, "Alice Example")
	toAlias := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 602, Subject: "To alias", SentAt: when.Add(time.Hour)})
	b.AddTo(toAlias, aliceAlias, "")
	toBob := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 603, Subject: "To bob", SentAt: when.Add(2 * time.Hour)})
	b.AddTo(toBob, bob, "Bob Example")

	result, err := buildEngine(b).SearchDomains(t.Context(), query.DomainSearchRequest{Page: query.PageSpec{Limit: 25}})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal("example.com", result.Rows[0].Domain)
	assertions.Equal(int64(2), result.Rows[0].PersonCount, "linked same-domain aliases are one identity, not two")
	assertions.Equal(int64(3), result.Rows[0].ActivityCount, "activity stays per-entry")
}

// TestSearchDomainsCountsClusterWithCanonicalOnAnotherDomain guards the
// canonicalization order: a cluster whose canonical (smallest-ID) member is
// on ANOTHER domain still counts on this domain, because membership is the
// participant's own address — canonical resolution must never drop it.
func TestSearchDomainsCountsClusterWithCanonicalOnAnotherDomain(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "gmail")
	// Created first, so the work address is the smallest ID — the canonical.
	aliceWork := b.AddParticipant("alice@work.example", "work.example", "Alice (Work)")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	b.LinkCluster(aliceWork, alice)

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	toAlice := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 701, Subject: "To personal", SentAt: when})
	b.AddTo(toAlice, alice, "Alice Example")
	toWork := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 702, Subject: "To work", SentAt: when.Add(time.Hour)})
	b.AddTo(toWork, aliceWork, "Alice (Work)")

	result, err := buildEngine(b).SearchDomains(t.Context(), query.DomainSearchRequest{
		Sort: query.SortSpec{Field: "display_label", Direction: "asc"}, Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2)
	assertions.Equal("example.com", result.Rows[0].Domain)
	assertions.Equal(int64(1), result.Rows[0].PersonCount, "the identity counts here through its address on this domain")
	assertions.Equal("work.example", result.Rows[1].Domain)
	assertions.Equal(int64(1), result.Rows[1].PersonCount)
}

func TestGetPersonAndDomainAreExactAndBounded(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	person := b.AddParticipant("person@example.com", "example.com", "Person")
	b.AddParticipantIdentifier(person, "email", "person@example.com", "Person <person@example.com>", true)
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "One", SentAt: time.Date(2026, 7, 13, 9, 0, 0, 0, time.UTC)})
	b.AddFrom(message, person, "Person")
	engine := buildEngine(b)

	personResult, err := engine.GetPerson(t.Context(), person, query.Context{}, nil)
	requirements.NoError(err)
	requirements.NotNil(personResult)
	assertions.Equal(person, personResult.ID)
	assertions.Equal("email", personResult.Identifiers[0].Type)

	domainResult, err := engine.GetDomain(t.Context(), "EXAMPLE.COM", query.Context{})
	requirements.NoError(err)
	requirements.NotNil(domainResult)
	assertions.Equal("example.com", domainResult.Domain)
	legacy, err := engine.searchDomainsLegacy(t.Context(), query.DomainSearchRequest{Page: query.PageSpec{Limit: 1}}, "example.com")
	requirements.NoError(err)
	requirements.Len(legacy.Rows, 1)
	assertions.Equal(legacy.Rows[0], *domainResult)

	missingPerson, err := engine.GetPerson(t.Context(), 9999, query.Context{}, nil)
	requirements.NoError(err)
	assertions.Nil(missingPerson)
	missingDomain, err := engine.GetDomain(t.Context(), "missing.example", query.Context{})
	requirements.NoError(err)
	assertions.Nil(missingDomain)
}

func TestPersonSummaryCountsMeetingTranscriptsWithoutLoadingMeetingRows(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "granola")
	person := b.AddParticipant("alice@example.test", "example.test", "Alice Example")
	when := time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)
	meeting := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 701, Subject: "Weekly sync", SentAt: when,
		MessageType: "meeting_transcript", ConversationType: "meeting",
	})
	b.AddFrom(meeting, person, "Alice Example")
	chat := b.AddMessage(parquettest.MessageOpt{
		SourceID: source, ConversationID: 702, SentAt: when.Add(time.Hour),
		MessageType: "whatsapp", ConversationType: "direct_chat",
	})
	b.AddFrom(chat, person, "Alice Example")
	b.AddConversationParticipant(702, person)
	engine := buildEngine(b)

	result, err := engine.GetPerson(t.Context(), person, query.Context{}, nil)
	require.NoError(err)
	require.NotNil(result)
	assert.Equal(int64(2), result.ActivityCount)
	assert.Equal(int64(1), result.MeetingCount)
}

func TestGetPersonWithClusterMemberIDsSpansIdentifiersAndMetricsAcrossCluster(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	mailSource := b.AddSourceWithType("archive-a@example.com", "gmail")
	chatSource := b.AddSourceWithType("archive-b@example.com", "whatsapp")
	primary := b.AddParticipant("primary@example.com", "example.com", "Primary")
	secondary := b.AddParticipant("secondary@example.com", "example.com", "Secondary")
	b.AddParticipantIdentifier(primary, "email", "primary@example.com", "Primary <primary@example.com>", true)
	b.AddParticipantIdentifier(secondary, "phone", "+15550100002", "+1 555 010 0002", true)
	primaryAt := time.Date(2026, 7, 16, 9, 0, 0, 0, time.UTC)
	message := b.AddMessage(parquettest.MessageOpt{SourceID: mailSource, ConversationID: 301, Subject: "Cluster", SentAt: primaryAt})
	b.AddFrom(message, primary, "Primary")
	// Activity and an attachment owned only by the linked alias, in a
	// different source, before and after the primary's single message.
	aliasEarlier := b.AddMessage(parquettest.MessageOpt{SourceID: mailSource, ConversationID: 302, Subject: "Alias earlier", SentAt: primaryAt.Add(-time.Hour)})
	b.AddFrom(aliasEarlier, secondary, "Secondary")
	b.AddAttachmentWithMIME(801, aliasEarlier, 100, "alias.pdf", "application/pdf")
	aliasLater := b.AddMessage(parquettest.MessageOpt{SourceID: chatSource, ConversationID: 303, SentAt: primaryAt.Add(time.Hour), MessageType: "whatsapp", ConversationType: "direct_chat"})
	b.AddFrom(aliasLater, secondary, "Secondary")
	b.AddConversationParticipant(303, secondary)
	engine := buildEngine(b)

	solo, err := engine.GetPerson(t.Context(), primary, query.Context{}, nil)
	requirements.NoError(err)
	requirements.NotNil(solo)
	requirements.Len(solo.Identifiers, 1, "without cluster member IDs, identifiers stay scoped to the requested participant")
	assertions.Equal(int64(1), solo.ActivityCount, "without cluster member IDs, metrics stay scoped to the requested participant")
	assertions.Equal(int64(0), solo.FileCount)
	assertions.Equal(primaryAt, solo.FirstAt)
	assertions.Equal(primaryAt, solo.LastAt)

	clustered, err := engine.GetPerson(t.Context(), primary, query.Context{}, []int64{primary, secondary})
	requirements.NoError(err)
	requirements.NotNil(clustered)
	requirements.Len(clustered.Identifiers, 3, "with cluster member IDs, identifiers span every member")
	byParticipant := map[string]query.PersonIdentifier{}
	for _, identifier := range clustered.Identifiers {
		byParticipant[fmt.Sprintf("%d:%s", identifier.ParticipantID, identifier.Type)] = identifier
	}
	assertions.Contains(byParticipant, fmt.Sprintf("%d:email", primary))
	assertions.Contains(byParticipant, fmt.Sprintf("%d:email", secondary))
	assertions.Contains(byParticipant, fmt.Sprintf("%d:phone", secondary))
	// Metrics aggregate every member: counts, files, date range, and source
	// coverage all include activity owned only by the linked alias, matching
	// what the cluster-aware relationship timeline shows.
	assertions.Equal(primary, clustered.ID)
	assertions.Equal(int64(3), clustered.ActivityCount)
	assertions.Equal(int64(1), clustered.FileCount)
	assertions.Equal(primaryAt.Add(-time.Hour), clustered.FirstAt)
	assertions.Equal(primaryAt.Add(time.Hour), clustered.LastAt)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 2}, {SourceType: "whatsapp", Count: 1}}, clustered.SourceCounts)

	// The filtered shape (an analytical context present) must widen the same
	// way: scoped to the mail source, the alias's mail entry still counts.
	filtered, err := engine.GetPerson(t.Context(), primary, query.Context{SourceIDs: []int64{mailSource}}, []int64{primary, secondary})
	requirements.NoError(err)
	requirements.NotNil(filtered)
	assertions.Equal(int64(2), filtered.ActivityCount)
	assertions.Equal(int64(1), filtered.FileCount)
	assertions.Equal(primaryAt.Add(-time.Hour), filtered.FirstAt)
	assertions.Equal(primaryAt, filtered.LastAt)
}

// TestGetPersonClusterLabelPrefersNamedMember pins the shared cluster label
// policy on the person header: with cluster member IDs supplied, the display
// label is the best non-empty display_name across ALL members (smallest
// participant ID wins ties deterministically) and PartialLabel turns false;
// with no named member the requested row's identifier fallback is unchanged;
// an unlinked participant is unaffected.
func TestGetPersonClusterLabelPrefersNamedMember(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")

	primary := b.AddParticipant("old@example.com", "example.com", "")
	alias := b.AddParticipant("new@example.com", "example.com", "Real Name")
	namelessA := b.AddParticipant("nameless-a@example.com", "example.com", "")
	namelessB := b.AddParticipant("nameless-b@example.com", "example.com", "")
	namedFirst := b.AddParticipant("named-first@example.com", "example.com", "First Name")
	namedSecond := b.AddParticipant("named-second@example.com", "example.com", "Second Name")

	sentAt := time.Date(2026, 7, 16, 9, 0, 0, 0, time.UTC)
	for _, senderID := range []int64{primary, namelessA, namedSecond} {
		message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Activity", SentAt: sentAt})
		b.AddFrom(message, senderID, "")
	}
	engine := buildEngine(b)
	ctx := t.Context()

	clustered, err := engine.GetPerson(ctx, primary, query.Context{}, []int64{primary, alias})
	requirements.NoError(err)
	requirements.NotNil(clustered)
	assertions.Equal("Real Name", clustered.DisplayLabel,
		"an unnamed member linked to a named alias must show the alias's name")
	assertions.False(clustered.PartialLabel, "a real cluster name is not a partial label")

	solo, err := engine.GetPerson(ctx, primary, query.Context{}, nil)
	requirements.NoError(err)
	requirements.NotNil(solo)
	assertions.Equal("old@example.com", solo.DisplayLabel, "an unlinked participant keeps its own fallback label")
	assertions.True(solo.PartialLabel)

	nameless, err := engine.GetPerson(ctx, namelessA, query.Context{}, []int64{namelessA, namelessB})
	requirements.NoError(err)
	requirements.NotNil(nameless)
	assertions.Equal("nameless-a@example.com", nameless.DisplayLabel,
		"with no named member, the requested row's identifier fallback is unchanged")
	assertions.True(nameless.PartialLabel)

	bothNamed, err := engine.GetPerson(ctx, namedSecond, query.Context{}, []int64{namedFirst, namedSecond})
	requirements.NoError(err)
	requirements.NotNil(bothNamed)
	assertions.Equal("First Name", bothNamed.DisplayLabel,
		"with several named members, the smallest participant ID's name wins deterministically")
	assertions.False(bothNamed.PartialLabel)
}

func TestContextualPersonAndDomainSummariesUseTheExactCanonicalPopulation(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	mail := b.AddSourceWithType("mail@example.com", "gmail")
	chat := b.AddSourceWithType("chat@example.com", "matrix")
	person := b.AddParticipant("person@example.com", "example.com", "Person")
	firstAt := time.Date(2026, 7, 15, 9, 0, 0, 0, time.UTC)
	mailMessage := b.AddMessage(parquettest.MessageOpt{SourceID: mail, Subject: "Included", SentAt: firstAt})
	chatMessage := b.AddMessage(parquettest.MessageOpt{SourceID: chat, Subject: "Excluded", SentAt: firstAt.Add(time.Hour)})
	b.AddFrom(mailMessage, person, "Person")
	b.AddFrom(chatMessage, person, "Person")
	b.AddAttachmentWithMIME(701, mailMessage, 100, "included.pdf", "application/pdf")
	b.AddAttachmentWithMIME(702, chatMessage, 100, "excluded.pdf", "application/pdf")
	engine := buildEngine(b)
	explore := query.ExploreRequest{Search: query.SearchSpec{
		Mode: query.SearchFullText, Query: "Included", CandidateMessageIDs: []int64{mailMessage}, LexicalIndexRevision: "fts5:context",
	}}

	people, err := engine.GetPersonSummary(t.Context(), person, explore, nil)
	requirements.NoError(err)
	requirements.Len(people.Rows, 1)
	assertions.Equal(int64(1), people.Rows[0].ActivityCount)
	assertions.Equal(int64(1), people.Rows[0].FileCount)
	assertions.Equal(firstAt, people.Rows[0].FirstAt)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 1}}, people.Rows[0].SourceCounts)
	assertions.Equal(query.SearchProvenance{LexicalIndexRevision: "fts5:context"}, people.SearchProvenance)

	domains, err := engine.GetDomainSummary(t.Context(), "EXAMPLE.COM", explore)
	requirements.NoError(err)
	requirements.Len(domains.Rows, 1)
	assertions.Equal(int64(1), domains.Rows[0].ActivityCount)
	assertions.Equal(int64(1), domains.Rows[0].FileCount)
	assertions.Equal(firstAt, domains.Rows[0].FirstAt)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 1}}, domains.Rows[0].SourceCounts)
	assertions.Equal(query.SearchProvenance{LexicalIndexRevision: "fts5:context"}, domains.SearchProvenance)
}

// TestGetPersonSummaryWithClusterMemberIDsCountsAliasOnlyActivity pins the
// cluster-aware contextual summary: when the analytical predicate matches
// activity owned ONLY by a linked alias, the summary for the canonical ID
// must still report that activity — with the cluster best-name label and
// cluster-wide identifiers — instead of returning no rows (a false 404).
// Without cluster member IDs the summary stays scoped to the requested
// participant alone, matching pre-cluster-aware behavior.
func TestGetPersonSummaryWithClusterMemberIDsCountsAliasOnlyActivity(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	mailSource := b.AddSourceWithType("archive-a@example.com", "gmail")
	chatSource := b.AddSourceWithType("archive-b@example.com", "whatsapp")
	alicePrimary := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	aliceAlias := b.AddParticipant("alice@other.example", "other.example", "")
	b.AddParticipantIdentifier(alicePrimary, "email", "alice@example.com", "alice@example.com", true)
	b.AddParticipantIdentifier(aliceAlias, "email", "alice@other.example", "alice@other.example", true)

	start := time.Date(2026, 7, 10, 9, 0, 0, 0, time.UTC)
	primaryChat := b.AddMessage(parquettest.MessageOpt{SourceID: chatSource, ConversationID: 501, SentAt: start, MessageType: "whatsapp", ConversationType: "direct_chat"})
	b.AddFrom(primaryChat, alicePrimary, "Alice Example")
	b.AddConversationParticipant(501, alicePrimary)
	// The predicate (mail source only) matches activity owned ONLY by the
	// linked alias, in a different source than the primary's chat message.
	aliasMail := b.AddMessage(parquettest.MessageOpt{SourceID: mailSource, ConversationID: 502, Subject: "From alias", SentAt: start.Add(time.Hour)})
	b.AddFrom(aliasMail, aliceAlias, "")
	b.AddAttachmentWithMIME(902, aliasMail, 100, "alias.pdf", "application/pdf")
	engine := buildEngine(b)
	ctx := t.Context()
	explore := query.ExploreRequest{Context: query.Context{SourceIDs: []int64{mailSource}}}

	clustered, err := engine.GetPersonSummary(ctx, alicePrimary, explore, []int64{alicePrimary, aliceAlias})
	requirements.NoError(err)
	requirements.Len(clustered.Rows, 1, "alias-only activity must keep the canonical identity present in the context")
	row := clustered.Rows[0]
	assertions.Equal(alicePrimary, row.ID)
	assertions.Equal("Alice Example", row.DisplayLabel, "the best name across the cluster labels the summary")
	assertions.False(row.PartialLabel)
	assertions.Equal(int64(1), row.ActivityCount, "the alias's in-context entry counts toward the canonical identity")
	assertions.Equal(int64(1), row.FileCount)
	assertions.Equal(start.Add(time.Hour), row.FirstAt)
	assertions.Equal(start.Add(time.Hour), row.LastAt)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 1}}, row.SourceCounts)
	assertions.Equal([]query.PersonIdentifier{
		{Type: "email", Value: "alice@example.com", DisplayValue: "alice@example.com", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: alicePrimary},
		{Type: "email", Value: "alice@other.example", DisplayValue: "alice@other.example", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: aliceAlias},
	}, row.Identifiers, "identifiers span every cluster member, as the person detail does")

	solo, err := engine.GetPersonSummary(ctx, alicePrimary, explore, nil)
	requirements.NoError(err)
	assertions.Empty(solo.Rows, "without cluster member IDs the summary stays scoped to the requested participant")
}

func TestPeopleAndDomainSearchRejectUnboundedOrUnknownSorts(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	engine := buildEngine(parquettest.NewBuilder(t))
	_, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Page: query.PageSpec{Limit: 501}})
	requirements.ErrorIs(err, query.ErrInvalidExploreRequest)
	_, err = engine.SearchDomains(t.Context(), query.DomainSearchRequest{Sort: query.SortSpec{Field: "sql", Direction: "asc"}})
	requirements.ErrorIs(err, query.ErrInvalidExploreRequest)
}

func TestSearchPeopleProjectsResolvedCanonicalSearchCandidates(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	first := b.AddParticipant("first@example.com", "example.com", "Shared Name")
	second := b.AddParticipant("second@example.com", "example.com", "Shared Name")
	firstMessage := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "First", SentAt: time.Date(2026, 7, 14, 9, 0, 0, 0, time.UTC)})
	secondMessage := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Second", SentAt: time.Date(2026, 7, 14, 10, 0, 0, 0, time.UTC)})
	b.AddFrom(firstMessage, first, "Shared Name")
	b.AddFrom(secondMessage, second, "Shared Name")
	engine := buildEngine(b)
	generation := int64(17)

	for _, test := range []struct {
		name       string
		search     query.SearchSpec
		provenance query.SearchProvenance
	}{
		{name: "full text", search: query.SearchSpec{Mode: query.SearchFullText, Query: "Second", CandidateMessageIDs: []int64{secondMessage}, LexicalIndexRevision: "fts5:test"}, provenance: query.SearchProvenance{LexicalIndexRevision: "fts5:test"}},
		{name: "semantic", search: query.SearchSpec{Mode: query.SearchSemantic, Query: "Second", CandidateMessageIDs: []int64{secondMessage}, VectorGeneration: &generation}, provenance: query.SearchProvenance{VectorGeneration: &generation}},
		{name: "hybrid", search: query.SearchSpec{Mode: query.SearchHybrid, Query: "Second", CandidateMessageIDs: []int64{secondMessage}, LexicalCandidateMessageIDs: []int64{firstMessage, secondMessage}, LexicalIndexRevision: "fts5:test", VectorGeneration: &generation}, provenance: query.SearchProvenance{LexicalIndexRevision: "fts5:test", VectorGeneration: &generation}},
	} {
		t.Run(test.name, func(t *testing.T) {
			result, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
				Explore: query.ExploreRequest{Search: test.search}, Query: "Shared Name", Page: query.PageSpec{Limit: 25},
			})
			requirements.NoError(err)
			requirements.Len(result.Rows, 1)
			assertions.Equal(second, result.Rows[0].ID, "same-name participant outside candidates must remain excluded")
			assertions.Equal(test.provenance, result.SearchProvenance)
		})
	}

	empty, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
		Explore: query.ExploreRequest{Search: query.SearchSpec{Mode: query.SearchFullText, Query: "none", CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:empty"}},
		Page:    query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	assertions.Empty(empty.Rows)
	assertions.Equal(int64(0), empty.TotalCount)
}

func TestSearchDomainsProjectsResolvedCanonicalSearchCandidates(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	first := b.AddParticipant("first@example.com", "example.com", "First")
	second := b.AddParticipant("second@other.example", "other.example", "Second")
	firstMessage := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "First", SentAt: time.Date(2026, 7, 14, 9, 0, 0, 0, time.UTC)})
	secondMessage := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Second", SentAt: time.Date(2026, 7, 14, 10, 0, 0, 0, time.UTC)})
	b.AddFrom(firstMessage, first, "First")
	b.AddFrom(secondMessage, second, "Second")

	result, err := buildEngine(b).SearchDomains(t.Context(), query.DomainSearchRequest{
		Explore: query.ExploreRequest{Search: query.SearchSpec{Mode: query.SearchFullText, Query: "Second", CandidateMessageIDs: []int64{secondMessage}, LexicalIndexRevision: "fts5:domain"}},
		Page:    query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal("other.example", result.Rows[0].Domain)
	assertions.Equal(query.SearchProvenance{LexicalIndexRevision: "fts5:domain"}, result.SearchProvenance)
}

// TestGetPersonSummarySecondaryParticipantFilterExpandsClusters guards the
// person-detail path's secondary participant Context filter: viewing a
// person's summary while scoping to a linked counterpart cluster must count
// activity recorded under any cluster member. Filtering by the counterpart's
// canonical ID and by its alias ID must agree and both include alias-owned
// entries, matching Explore/Files.
func TestGetPersonSummarySecondaryParticipantFilterExpandsClusters(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	subject := b.AddParticipant("subject@example.com", "example.com", "Subject")
	canonical := b.AddParticipant("peer@example.com", "example.com", "Peer")
	alias := b.AddParticipant("peer@work.example", "work.example", "Peer (Work)")
	b.LinkCluster(canonical, alias)

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	withCanonical := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 901, Subject: "With canonical", SentAt: when})
	b.AddTo(withCanonical, subject, "Subject")
	b.AddCc(withCanonical, canonical, "Peer")
	for i := range 2 {
		withAlias := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: int64(902 + i), Subject: "With alias", SentAt: when.Add(time.Duration(i+1) * time.Hour)})
		b.AddTo(withAlias, subject, "Subject")
		b.AddCc(withAlias, alias, "Peer (Work)")
	}
	engine := buildEngine(b)
	ctx := t.Context()

	byCanonical, err := engine.GetPersonSummary(ctx, subject,
		query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{canonical}}}, nil)
	requirements.NoError(err)
	requirements.Len(byCanonical.Rows, 1)
	assertions.Equal(int64(3), byCanonical.Rows[0].ActivityCount,
		"a canonical-ID secondary filter must count entries recorded under a linked alias")

	byAlias, err := engine.GetPersonSummary(ctx, subject,
		query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{alias}}}, nil)
	requirements.NoError(err)
	requirements.Len(byAlias.Rows, 1)
	assertions.Equal(byCanonical.Rows[0].ActivityCount, byAlias.Rows[0].ActivityCount,
		"filtering by the alias ID must agree with the canonical ID")
}

// TestGetDomainSummaryMatchesDomainListPersonCount pins the domain-detail
// person_count to the relationship_domains pairing rule: non-chat entries
// pair people with a domain through direct edges only, so a participant whose
// only tie to the domain is conversation-roster membership on an email must
// not appear in the count — opening a domain from the list must never change
// its displayed person count.
func TestGetDomainSummaryMatchesDomainListPersonCount(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice")
	dave := b.AddParticipant("dave@roster.example", "roster.example", "Dave")
	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	mail := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 971, Subject: "Mail", SentAt: when})
	b.AddFrom(mail, alice, "Alice")
	b.AddConversationParticipant(971, alice)
	b.AddConversationParticipant(971, dave)

	engine := buildEngine(b)
	ctx := t.Context()

	list, err := engine.SearchDomains(ctx, query.DomainSearchRequest{
		Query: "roster.example", Sort: query.SortSpec{Field: "activity_count", Direction: "desc"}, Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(list.Rows, 1, "roster domains still produce domain activity rows")
	assertions.Equal(int64(0), list.Rows[0].PersonCount,
		"the index pairs people with non-chat domains through direct edges only")

	detail, err := engine.GetDomainSummary(ctx, "roster.example", query.ExploreRequest{})
	requirements.NoError(err)
	requirements.Len(detail.Rows, 1)
	assertions.Equal(list.Rows[0].PersonCount, detail.Rows[0].PersonCount,
		"domain detail must report the same person count as the list")
	assertions.Equal(list.Rows[0].ActivityCount, detail.Rows[0].ActivityCount)
}

// TestGetDomainSummaryParticipantFilterExpandsClusters guards the
// domain-detail path's participant Context filter: a domain summary scoped to
// a linked counterpart cluster must count activity recorded under any cluster
// member. Filtering by the counterpart's canonical ID and by its alias ID
// must agree and both include alias-owned entries, matching Explore/Files.
func TestGetDomainSummaryParticipantFilterExpandsClusters(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	onDomain := b.AddParticipant("target@target.example", "target.example", "Target")
	canonical := b.AddParticipant("peer@example.com", "example.com", "Peer")
	alias := b.AddParticipant("peer@work.example", "work.example", "Peer (Work)")
	b.LinkCluster(canonical, alias)

	when := time.Date(2026, 7, 12, 9, 0, 0, 0, time.UTC)
	withCanonical := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 951, Subject: "With canonical", SentAt: when})
	b.AddTo(withCanonical, onDomain, "Target")
	b.AddCc(withCanonical, canonical, "Peer")
	for i := range 2 {
		withAlias := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: int64(952 + i), Subject: "With alias", SentAt: when.Add(time.Duration(i+1) * time.Hour)})
		b.AddTo(withAlias, onDomain, "Target")
		b.AddCc(withAlias, alias, "Peer (Work)")
	}
	engine := buildEngine(b)
	ctx := t.Context()

	byCanonical, err := engine.GetDomainSummary(ctx, "target.example",
		query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{canonical}}})
	requirements.NoError(err)
	requirements.Len(byCanonical.Rows, 1)
	assertions.Equal(int64(3), byCanonical.Rows[0].ActivityCount,
		"a canonical-ID filter must count domain activity recorded under a linked alias")

	byAlias, err := engine.GetDomainSummary(ctx, "target.example",
		query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{alias}}})
	requirements.NoError(err)
	requirements.Len(byAlias.Rows, 1)
	assertions.Equal(byCanonical.Rows[0].ActivityCount, byAlias.Rows[0].ActivityCount,
		"filtering by the alias ID must agree with the canonical ID")
}

func TestSearchPeopleHonorsRequestedSortAndDefaultRelevance(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "gmail")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	hotID := b.AddParticipant("hot@example.test", "example.test", "Alex A Hot")
	coldID := b.AddParticipant("cold@example.test", "example.test", "Alex Z Cold")
	b.AddOwnerParticipant(sourceID, ownerID)
	for index := range 4 {
		messageID := b.AddMessage(parquettest.MessageOpt{
			SourceID: sourceID, MessageType: "email", IsFromMe: true,
			SentAt: time.Date(2026, time.January, 1+index, 12, 0, 0, 0, time.UTC),
		})
		b.AddFrom(messageID, ownerID, "Owner")
		b.AddTo(messageID, hotID, "Alex A Hot")
	}
	for range 5 {
		newerColdMessage := b.AddMessage(parquettest.MessageOpt{
			SourceID: sourceID, MessageType: "email", IsFromMe: true,
			SentAt: time.Date(2026, time.February, 1, 12, 0, 0, 0, time.UTC),
		})
		b.AddFrom(newerColdMessage, ownerID, "Owner")
		b.AddTo(newerColdMessage, coldID, "Alex Z Cold")
	}
	engine := buildEngine(b)

	for _, test := range []struct {
		name    string
		context query.Context
	}{
		{name: "unfiltered"},
		{name: "source rollup", context: query.Context{SourceIDs: []int64{sourceID}}},
		{name: "logical filter", context: query.Context{MessageTypes: []string{"email"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, order := range []struct {
				name  string
				sort  query.SortSpec
				first int64
			}{
				{name: "default relevance", sort: query.SortSpec{}, first: hotID},
				{name: "most recent", sort: query.SortSpec{Field: "latest_at", Direction: "desc"}, first: coldID},
			} {
				t.Run(order.name, func(t *testing.T) {
					response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
						Explore: query.ExploreRequest{Context: test.context}, Query: "alex",
						Sort: order.sort, Page: query.PageSpec{Limit: 1},
					})
					require.NoError(t, err)
					require.Len(t, response.Rows, 1)
					assert.Equal(t, int64(2), response.TotalCount)
					assert.Equal(t, order.first, response.Rows[0].ID, "sort applies before the first page is selected")
					if order.name == "default relevance" {
						assert.Equal(t, 100, response.Rows[0].CurrentRelationshipTemperature)
					}
				})
			}
		})
	}
}

func TestGetPersonByAliasUsesCanonicalRelationshipTemperature(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "gmail")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	canonicalID := b.AddParticipant("person@example.test", "example.test", "Person")
	aliasID := b.AddParticipant("person@work.example", "work.example", "Person Work")
	b.LinkCluster(canonicalID, aliasID)
	b.AddOwnerParticipant(sourceID, ownerID)
	for index := range 3 {
		messageID := b.AddMessage(parquettest.MessageOpt{
			SourceID: sourceID, MessageType: "email", IsFromMe: true,
			SentAt: time.Date(2026, time.January, 1+index, 12, 0, 0, 0, time.UTC),
		})
		b.AddFrom(messageID, ownerID, "Owner")
		b.AddTo(messageID, aliasID, "Person Work")
	}
	engine := buildEngine(b)
	members := []int64{canonicalID, aliasID}

	canonical, err := engine.GetPerson(t.Context(), canonicalID, query.Context{}, members)
	require.NoError(err)
	require.NotNil(canonical)
	require.NotZero(canonical.CurrentRelationshipTemperature)

	for _, context := range []query.Context{{}, {SourceIDs: []int64{sourceID}}} {
		alias, err := engine.GetPerson(t.Context(), aliasID, context, members)
		require.NoError(err)
		require.NotNil(alias)
		assert.Equal(aliasID, alias.ID, "person detail retains the requested alias ID")
		assert.Equal(canonical.CurrentRelationshipTemperature,
			alias.CurrentRelationshipTemperature)
		assert.Equal(canonical.PeakRelationshipTemperature,
			alias.PeakRelationshipTemperature)
		assert.Equal(canonical.PeakRelationshipYear, alias.PeakRelationshipYear)
	}
}

func TestObservedEmailInSearchAndDetail(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "gmail")
	person := b.AddParticipant("Alice@example.com", "example.com", "Alice")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source})
	b.AddFrom(message, person, "Alice")
	engine := buildEngine(b)
	want := []query.PersonIdentifier{{Type: "email", Value: "alice@example.com", IsPrimary: true, Provenance: "participants", ParticipantID: person}}
	response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: "alice@example.com", Page: query.PageSpec{Limit: 25}})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.Equal(t, want, response.Rows[0].Identifiers)
	for _, ctx := range []query.Context{{}, {SourceIDs: []int64{source}}} {
		detail, err := engine.GetPerson(t.Context(), person, ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, detail)
		assert.Equal(t, want, detail.Identifiers)
	}
}

func TestObservedEmailLinkedToChat(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "gmail")
	email := b.AddParticipant("alice@example.com", "example.com", "Alice")
	chat := b.AddPhoneParticipant("+12025550102", "Alice Chat")
	b.AddParticipantIdentifier(chat, "whatsapp", "+12025550102", "Alice Chat", true)
	b.LinkCluster(email, chat)
	b.AddFrom(b.AddMessage(parquettest.MessageOpt{SourceID: source}), email, "Alice")
	engine := buildEngine(b)
	want := []query.PersonIdentifier{
		{Type: "email", Value: "alice@example.com", IsPrimary: true, Provenance: "participants", ParticipantID: email},
		{Type: "phone", Value: "+12025550102", IsPrimary: true, Provenance: "participants", ParticipantID: chat},
		{Type: "whatsapp", Value: "+12025550102", DisplayValue: "Alice Chat", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: chat},
	}
	response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: "alice@example.com", Page: query.PageSpec{Limit: 25}})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.ElementsMatch(t, want, response.Rows[0].Identifiers)
	for _, ctx := range []query.Context{{}, {SourceIDs: []int64{source}}} {
		detail, err := engine.GetPerson(t.Context(), email, ctx, []int64{email, chat})
		require.NoError(t, err)
		require.NotNil(t, detail)
		assert.ElementsMatch(t, want, detail.Identifiers)
	}
}

func TestObservedAddressesDeduplicateWithinMember(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "gmail")
	const formatted = "+44 (0)20 7946 0018"
	email := b.AddParticipant("Alice@example.com", "example.com", "Alice")
	phone := b.AddPhoneParticipant("+1 (202) 555-0101", "Alice Chat")
	other := b.AddPhoneParticipant("+12025550101", "Alice Other")
	legacy := b.AddPhoneParticipant(formatted+"  ", "Legacy")
	stored := b.AddPhoneParticipant("+1 (202) 555-0103", "Stored")
	alias := b.AddParticipant("alias@example.com", "example.com", "Alice Alias")
	b.AddParticipantIdentifier(email, "email", "alice@EXAMPLE.com", "Alice mail", false)
	b.AddParticipantIdentifier(email, "whatsapp", "alice@example.com", "", false)
	b.AddParticipantIdentifier(phone, "whatsapp", "+12025550101", "", true)
	b.AddParticipantIdentifier(other, "username", "+1202.555.0101", "", false)
	b.AddParticipantIdentifier(legacy, "phone", "+442079460018", "", false)
	b.AddParticipantIdentifier(stored, "phone", "+12025550103", "", false)
	b.AddParticipantIdentifier(alias, "imessage", "Alias@example.com", "", true)
	b.LinkCluster(email, phone, other, legacy, stored, alias)
	msg := b.AddMessage(parquettest.MessageOpt{SourceID: source})
	b.AddFrom(msg, email, "Alice")
	engine := buildEngine(b)
	want := []query.PersonIdentifier{
		{Type: "email", Value: "alice@EXAMPLE.com", DisplayValue: "Alice mail", Provenance: "participant_identifiers", ParticipantID: email},
		{Type: "whatsapp", Value: "alice@example.com", Provenance: "participant_identifiers", ParticipantID: email},
		{Type: "whatsapp", Value: "+12025550101", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: phone},
		{Type: "phone", Value: "+1 (202) 555-0101", IsPrimary: true, Provenance: "participants", ParticipantID: phone},
		{Type: "phone", Value: "+12025550101", IsPrimary: true, Provenance: "participants", ParticipantID: other},
		{Type: "username", Value: "+1202.555.0101", Provenance: "participant_identifiers", ParticipantID: other},
		{Type: "phone", Value: "+442079460018", Provenance: "participant_identifiers", ParticipantID: legacy},
		{Type: "phone", Value: "+12025550103", Provenance: "participant_identifiers", ParticipantID: stored},
		{Type: "imessage", Value: "Alias@example.com", IsPrimary: true, Provenance: "participant_identifiers", ParticipantID: alias},
		{Type: "email", Value: "alias@example.com", IsPrimary: true, Provenance: "participants", ParticipantID: alias},
	}
	response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: formatted, Page: query.PageSpec{Limit: 25}})
	require.NoError(t, err)
	require.Len(t, response.Rows, 1)
	assert.ElementsMatch(t, want, response.Rows[0].Identifiers)
	members := []int64{email, phone, other, legacy, stored, alias}
	indexed, found, err := engine.indexedPersonSummary(t.Context(), email, members)
	require.NoError(t, err)
	require.True(t, found)
	assert.ElementsMatch(t, want, indexed.Identifiers)
	legacyRows, err := engine.searchPeopleLegacy(t.Context(), query.PersonSearchRequest{Query: formatted, Page: query.PageSpec{Limit: 25}}, nil, nil, false)
	require.NoError(t, err)
	require.Len(t, legacyRows.Rows, 1)
	assert.ElementsMatch(t, want, legacyRows.Rows[0].Identifiers)
	for _, ctx := range []query.Context{{}, {SourceIDs: []int64{source}}} {
		detail, err := engine.GetPerson(t.Context(), email, ctx, members)
		require.NoError(t, err)
		require.NotNil(t, detail)
		assert.ElementsMatch(t, want, detail.Identifiers)
	}
}

func TestSearchPeopleAndFilesFoldText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query, text string
		match       int
	}{
		{"muller", "Müller", 1},
		{"отчет", "ОТЧЁТ", 1},
		{"strasse", "Straße", 1},
		{"и", "Зайка", 0},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			b := parquettest.NewBuilder(t).WithRelationshipIndex()
			source := b.AddSourceWithType("archive@example.test", "gmail")
			person := b.AddParticipant("name@example.test", "example.test", tc.text)
			message := b.AddMessage(parquettest.MessageOpt{SourceID: source})
			b.AddFrom(message, person, "")
			b.AddAttachment(message, 1, tc.text+".pdf")
			engine := buildEngine(b)

			people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: tc.query, Page: query.PageSpec{Limit: 10}})
			require.NoError(t, err)
			assert.Len(t, people.Rows, tc.match, "people")
			files, err := engine.SearchFiles(t.Context(), query.FileSearchRequest{
				FilenameQuery: tc.query, Sort: query.SortSpec{Field: "filename", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
			})
			require.NoError(t, err)
			assert.Len(t, files.Files, tc.match, "files")
		})
	}
}
