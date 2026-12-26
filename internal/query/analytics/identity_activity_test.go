package analytics

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestIdentityActivityPreservesNonChatConversationEdgeSemantics(t *testing.T) {
	t.Parallel()
	requirementsForTest := require.New(t)
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := builder.AddSourceWithType("archive@example.com", "gmail")
	direct := builder.AddParticipant("direct@example.com", "direct.example", "Direct")
	conversationOnly := builder.AddParticipant(
		"member@community.example",
		"community.example",
		"Conversation Member",
	)
	messageID := builder.AddMessage(parquettest.MessageOpt{
		SourceID:       sourceID,
		ConversationID: 901,
		Subject:        "Non-chat membership",
		SentAt:         time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC),
		MessageType:    "email",
	})
	builder.AddFrom(messageID, direct, "Direct")
	builder.AddConversationParticipant(901, conversationOnly)
	engine := buildEngine(builder)

	request := query.PersonSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{
			ParticipantIDs: []int64{conversationOnly},
		}},
		Page: query.PageSpec{Limit: 25},
	}
	people, err := engine.SearchPeople(t.Context(), request)
	requirementsForTest.NoError(err)
	requirementsForTest.Len(people.Rows, 1)
	assert.Equal(t, direct, people.Rows[0].ID,
		"conversation membership qualifies the fact filter but not non-chat people fan-out")
	engine.identityCandidateFastPathDisabled = true
	logicalPeople, err := engine.SearchPeople(t.Context(), request)
	requirementsForTest.NoError(err)
	assert.Equal(t, logicalPeople, people)
	engine.identityCandidateFastPathDisabled = false

	domains, err := engine.SearchDomains(t.Context(), query.DomainSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{
			ParticipantIDs: []int64{conversationOnly},
		}},
		Sort: query.SortSpec{Field: "display_label", Direction: "asc"},
		Page: query.PageSpec{Limit: 25},
	})
	requirementsForTest.NoError(err)
	requirementsForTest.Len(domains.Rows, 2)
	assert.Equal(t,
		[]string{"community.example", "direct.example"},
		[]string{domains.Rows[0].Domain, domains.Rows[1].Domain},
		"non-chat domain fan-out includes direct and conversation edges")
}

func TestUnfilteredIdentityIndexMatchesLegacyPeopleAndDomains(t *testing.T) {
	t.Parallel()
	requirementsForTest := require.New(t)
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	mailSource := builder.AddSourceWithType("archive-a@example.com", "gmail")
	chatSource := builder.AddSourceWithType("archive-b@example.com", "whatsapp")
	alice := builder.AddParticipant("alice@example.com", "example.com", "Alice")
	bob := builder.AddParticipant("bob@example.net", "example.net", "Bob")
	start := time.Date(2026, 7, 20, 8, 0, 0, 0, time.UTC)
	mail := builder.AddMessage(parquettest.MessageOpt{
		SourceID: mailSource, ConversationID: 910, Subject: "Mail", SentAt: start,
	})
	builder.AddFrom(mail, alice, "Alice")
	builder.AddTo(mail, bob, "Bob")
	builder.AddAttachmentWithMIME(1, mail, 100, "mail.pdf", "application/pdf")
	chat := builder.AddMessage(parquettest.MessageOpt{
		SourceID: chatSource, ConversationID: 911, SentAt: start.Add(time.Hour),
		MessageType: "whatsapp", ConversationType: "group_chat",
	})
	builder.AddFrom(chat, bob, "Bob")
	builder.AddConversationParticipant(911, alice)
	builder.AddConversationParticipant(911, bob)
	engine := buildEngine(builder)

	peopleRequest := query.PersonSearchRequest{
		Sort: query.SortSpec{Field: "display_label", Direction: "asc"},
		Page: query.PageSpec{Limit: 25},
	}
	gotPeople, err := engine.SearchPeople(t.Context(), peopleRequest)
	requirementsForTest.NoError(err)
	wantPeople, err := engine.searchPeopleLegacy(
		t.Context(),
		peopleRequest,
		nil,
		nil,
		false,
	)
	requirementsForTest.NoError(err)
	assert.Equal(t, wantPeople, gotPeople)

	domainRequest := query.DomainSearchRequest{
		Sort: query.SortSpec{Field: "display_label", Direction: "asc"},
		Page: query.PageSpec{Limit: 25},
	}
	gotDomains, err := engine.SearchDomains(t.Context(), domainRequest)
	requirementsForTest.NoError(err)
	wantDomains, err := engine.searchDomainsLegacy(
		t.Context(),
		domainRequest,
		"",
	)
	requirementsForTest.NoError(err)
	assert.Equal(t, wantDomains, gotDomains)
}

func TestSourceOnlyPeopleRollupFastPathMatchesLogicalReduction(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	selectedSource := builder.AddSourceWithType("selected@example.com", "gmail")
	otherSource := builder.AddSourceWithType("other@example.com", "gmail")
	selectedPerson := builder.AddParticipant(
		"selected-person@example.com",
		"example.com",
		"Selected Person",
	)
	otherPerson := builder.AddParticipant(
		"other-person@example.com",
		"example.com",
		"Other Person",
	)
	selectedMessage := builder.AddMessage(parquettest.MessageOpt{
		SourceID: selectedSource,
		Subject:  "Selected",
		SentAt:   time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC),
	})
	builder.AddFrom(selectedMessage, selectedPerson, "Selected Person")
	builder.AddAttachmentWithMIME(
		1,
		selectedMessage,
		100,
		"selected.pdf",
		"application/pdf",
	)
	otherMessage := builder.AddMessage(parquettest.MessageOpt{
		SourceID: otherSource,
		Subject:  "Other",
		SentAt:   time.Date(2026, 7, 21, 10, 0, 0, 0, time.UTC),
	})
	builder.AddFrom(otherMessage, otherPerson, "Other Person")
	engine := buildEngine(builder)

	request := query.PersonSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{
			SourceIDs: []int64{selectedSource},
		}},
		Sort: query.SortSpec{Field: "display_label", Direction: "asc"},
		Page: query.PageSpec{Limit: 25},
	}
	fast, err := engine.SearchPeople(t.Context(), request)
	requirements.NoError(err)
	engine.sourceRollupFastPathDisabled = true
	logical, err := engine.SearchPeople(t.Context(), request)
	requirements.NoError(err)

	assertions.Equal(logical, fast)
	requirements.Len(fast.Rows, 1)
	assertions.Equal(selectedPerson, fast.Rows[0].ID)
	assertions.Equal(int64(1), fast.Rows[0].ActivityCount)
	assertions.Equal(int64(1), fast.Rows[0].FileCount)
	assertions.Equal([]query.SourceCount{{SourceType: "gmail", Count: 1}},
		fast.Rows[0].SourceCounts)
}

func TestIdentityActivityAppliesFactFilters(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	selectedSource := builder.AddSourceWithType("selected@example.com", "gmail")
	otherSource := builder.AddSourceWithType("other@example.com", "gmail")
	start := time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	deletedAt := start.Add(12 * time.Hour)

	add := func(
		email string,
		sourceID int64,
		occurredAt time.Time,
		messageType string,
		deleted bool,
	) int64 {
		personID := builder.AddParticipant(email, "example.com", email)
		opt := parquettest.MessageOpt{
			SourceID:    sourceID,
			Subject:     email,
			SentAt:      occurredAt,
			MessageType: messageType,
		}
		if deleted {
			opt.DeletedFromSourceAt = &deletedAt
		}
		messageID := builder.AddMessage(opt)
		builder.AddFrom(messageID, personID, email)
		return messageID
	}

	target := add("target@example.com", selectedSource, start.Add(12*time.Hour), "email", true)
	add("wrong-source@example.com", otherSource, start.Add(12*time.Hour), "email", true)
	add("too-early@example.com", selectedSource, start.Add(-time.Hour), "email", true)
	add("too-late@example.com", selectedSource, end, "email", true)
	add("wrong-type@example.com", selectedSource, start.Add(12*time.Hour), "sms", true)
	add("active@example.com", selectedSource, start.Add(12*time.Hour), "email", false)
	add(
		"not-candidate@example.com",
		selectedSource,
		start.Add(12*time.Hour),
		"email",
		true,
	)
	engine := buildEngine(builder)

	response, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
		Explore: query.ExploreRequest{
			Context: query.Context{
				SourceIDs:    []int64{selectedSource},
				MessageTypes: []string{"email"},
				After:        &start,
				Before:       &end,
				Deletion:     query.DeletionDeleted,
			},
			Search: query.SearchSpec{
				Mode:                 query.SearchFullText,
				Query:                "target",
				CandidateMessageIDs:  []int64{target},
				LexicalIndexRevision: "fts5:identity-facts",
			},
		},
		Page: query.PageSpec{Limit: 25},
	})
	requirements.NoError(err)
	requirements.Len(response.Rows, 1)
	assertions.Equal("target@example.com", response.Rows[0].DisplayLabel)
	assertions.Equal(
		query.SearchProvenance{LexicalIndexRevision: "fts5:identity-facts"},
		response.SearchProvenance,
	)
}

func TestIdentityActivityDeletionScopesMatchLegacyPeopleAndDomains(t *testing.T) {
	t.Parallel()
	requirementsForTest := require.New(t)
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := builder.AddSourceWithType("archive@example.com", "gmail")
	activePerson := builder.AddParticipant(
		"active@example.com",
		"active.example",
		"Active",
	)
	deletedPerson := builder.AddParticipant(
		"deleted@example.com",
		"deleted.example",
		"Deleted",
	)
	activeID := builder.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID,
		Subject:  "Active",
		SentAt:   time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC),
	})
	builder.AddFrom(activeID, activePerson, "Active")
	deletedAt := time.Date(2026, 7, 21, 12, 0, 0, 0, time.UTC)
	deletedID := builder.AddMessage(parquettest.MessageOpt{
		SourceID:            sourceID,
		Subject:             "Deleted",
		SentAt:              time.Date(2026, 7, 21, 10, 0, 0, 0, time.UTC),
		DeletedFromSourceAt: &deletedAt,
	})
	builder.AddFrom(deletedID, deletedPerson, "Deleted")
	engine := buildEngine(builder)

	for _, deletion := range []query.DeletionFilter{query.DeletionActive, query.DeletionDeleted} {
		peopleRequest := query.PersonSearchRequest{
			Explore: query.ExploreRequest{Context: query.Context{Deletion: deletion}},
			Sort:    query.SortSpec{Field: "display_label", Direction: "asc"},
			Page:    query.PageSpec{Limit: 25},
		}
		gotPeople, err := engine.SearchPeople(t.Context(), peopleRequest)
		requirementsForTest.NoError(err)
		wantPeople, err := engine.searchPeopleLegacy(
			t.Context(),
			peopleRequest,
			nil,
			nil,
			false,
		)
		requirementsForTest.NoError(err)
		assert.Equal(t, wantPeople, gotPeople, deletion)

		domainRequest := query.DomainSearchRequest{
			Explore: query.ExploreRequest{Context: query.Context{Deletion: deletion}},
			Sort:    query.SortSpec{Field: "display_label", Direction: "asc"},
			Page:    query.PageSpec{Limit: 25},
		}
		gotDomains, err := engine.SearchDomains(t.Context(), domainRequest)
		requirementsForTest.NoError(err)
		wantDomains, err := engine.searchDomainsLegacy(
			t.Context(),
			domainRequest,
			"",
		)
		requirementsForTest.NoError(err)
		assert.Equal(t, wantDomains, gotDomains, deletion)
	}
}

func TestIdentityActivityDateFiltersBindUTCWallClock(t *testing.T) {
	t.Parallel()
	assertionsForTest := assert.New(t)
	zone := time.FixedZone("fixture-offset", -4*60*60)
	after := time.Date(2026, 7, 20, 9, 30, 0, 0, zone)
	before := after.Add(2 * time.Hour)

	_, args := buildIdentityFactConditions(query.ExploreRequest{
		Context: query.Context{After: &after, Before: &before},
	})
	require.Len(t, args, 2)
	assertionsForTest.Equal("2026-07-20 13:30:00", args[0])
	assertionsForTest.Equal("2026-07-20 15:30:00", args[1])
}

func TestIdentityCandidateNarrowingRetainsScalarFilters(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	builder := parquettest.NewBuilder(t)
	selectedSource := builder.AddSourceWithType("selected@example.com", "gmail")
	otherSource := builder.AddSourceWithType("other@example.com", "gmail")
	personID := builder.AddParticipant("person@example.com", "example.com", "Person")
	selectedMessage := builder.AddMessage(parquettest.MessageOpt{
		SourceID:    selectedSource,
		MessageType: "email",
		SentAt:      time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC),
	})
	builder.AddFrom(selectedMessage, personID, "Person")
	otherMessage := builder.AddMessage(parquettest.MessageOpt{
		SourceID:    otherSource,
		MessageType: "email",
		SentAt:      time.Date(2026, 7, 20, 11, 0, 0, 0, time.UTC),
	})
	builder.AddFrom(otherMessage, personID, "Person")
	engine := buildEngine(builder)

	request := query.ExploreRequest{Context: query.Context{
		SourceIDs:      []int64{selectedSource},
		ParticipantIDs: []int64{personID},
		MessageTypes:   []string{"email"},
		Deletion:       query.DeletionActive,
	}}
	narrowed, err := engine.narrowIdentityFactCandidates(
		t.Context(),
		request,
	)
	requirements.NoError(err)
	assertions.Equal([]int64{selectedMessage}, narrowed.Search.CandidateMessageIDs)
	assertions.Empty(narrowed.Context.ParticipantIDs)
	assertions.Equal(request.Context.SourceIDs, narrowed.Context.SourceIDs)
	assertions.Equal(request.Context.MessageTypes, narrowed.Context.MessageTypes)
	assertions.Equal(request.Context.Deletion, narrowed.Context.Deletion)
}

func TestIdentityCandidateNarrowingSaturationFallsBackExactly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := builder.AddSourceWithType("archive@example.com", "gmail")
	personID := builder.AddParticipant("person@example.com", "example.com", "Person")
	sentAt := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	const candidateCap = 20
	for index := range candidateCap + 1 {
		messageID := builder.AddMessage(parquettest.MessageOpt{
			SourceID:       sourceID,
			ConversationID: 901,
			MessageType:    "email",
			SentAt:         sentAt.Add(time.Duration(index) * time.Second),
		})
		builder.AddFrom(messageID, personID, "Person")
	}
	engine := buildEngine(builder)
	engine.maxExploreCandidateMessageIDs = candidateCap
	request := query.PersonSearchRequest{
		Explore: query.ExploreRequest{Context: query.Context{
			ParticipantIDs: []int64{personID},
		}},
		Sort: query.SortSpec{Field: "activity_count", Direction: "desc"},
		Page: query.PageSpec{Limit: 25},
	}

	narrowed, err := engine.narrowIdentityFactCandidates(
		t.Context(),
		request.Explore,
	)
	require.NoError(err)
	assert.Nil(narrowed.Search.CandidateMessageIDs)
	assert.Equal(request.Explore.Context.ParticipantIDs, narrowed.Context.ParticipantIDs)

	saturatedFallback, err := engine.SearchPeople(t.Context(), request)
	require.NoError(err)
	engine.identityCandidateFastPathDisabled = true
	generic, err := engine.SearchPeople(t.Context(), request)
	require.NoError(err)
	assert.Equal(generic, saturatedFallback)
}

func TestMailingListFilterLimitsPeopleAndRelationships(t *testing.T) {
	t.Parallel()
	builder := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := builder.AddSource("owner@owner.example")
	owner := builder.AddParticipant("owner@owner.example", "owner.example", "Owner")
	builder.AddOwnerParticipant(sourceID, owner)
	alice := builder.AddParticipant("alice@alpha.example", "alpha.example", "Alice")
	bob := builder.AddParticipant("bob@beta.example", "beta.example", "Bob")
	list := "<list@example.test>"
	at := time.Date(2026, 7, 20, 10, 0, 0, 0, time.UTC)
	mail := func(from int64, listID *string) int64 {
		id := builder.AddMessage(parquettest.MessageOpt{SourceID: sourceID, MessageType: "email", SentAt: at, ListID: listID})
		builder.AddFrom(id, from, "")
		builder.AddTo(id, owner, "Owner")
		return id
	}
	onList := mail(alice, &list)
	mail(alice, nil)
	mail(bob, nil)
	engine := buildEngine(builder)

	for _, tc := range []struct {
		name   string
		filter query.Context
	}{
		{"list", query.Context{MailingLists: []string{"<LIST@example.test>"}}},
		{"narrowed to a list", query.Context{AdditionalMailingListGroups: [][]string{{"<LIST@example.test>"}}}},
		{"list in one account", query.Context{SourceIDs: []int64{sourceID}, MailingLists: []string{"<LIST@example.test>"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			explore := query.ExploreRequest{Context: tc.filter}

			people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Explore: explore})
			require.NoError(err)
			activity := map[int64]int64{}
			for _, row := range people.Rows {
				activity[row.ID] = row.ActivityCount
			}
			assert.Equal(map[int64]int64{owner: 1, alice: 1}, activity)

			domains, err := engine.SearchDomains(t.Context(), query.DomainSearchRequest{Explore: explore})
			require.NoError(err)
			var names []string
			for _, row := range domains.Rows {
				names = append(names, row.Domain)
			}
			assert.ElementsMatch([]string{"owner.example", "alpha.example"}, names)

			relationships, err := engine.Relationships(t.Context(), query.RelationshipsRequest{
				Context: tc.filter, ShowAll: true, Now: at.AddDate(0, 0, 1), Limit: 10,
			})
			require.NoError(err)
			require.Len(relationships.Rows, 1)
			assert.Equal(alice, relationships.Rows[0].CanonicalID)

			person, err := engine.GetPerson(t.Context(), alice, tc.filter, nil)
			require.NoError(err)
			require.NotNil(person)
			assert.EqualValues(1, person.ActivityCount)

			timeline, err := engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{
				CanonicalID: alice, Limit: 10, Context: tc.filter,
			})
			require.NoError(err)
			require.Len(timeline.Rows, 1)
			assert.Equal("message:"+strconv.FormatInt(onList, 10), timeline.Rows[0].Key)
		})
	}
}
