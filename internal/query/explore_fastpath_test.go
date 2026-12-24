package query

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/parquettest"
)

// buildFastPathEquivalenceEngine assembles an archive exercising every shape
// the two-phase listing fast paths must reproduce: emails with recipients and
// per-message display names, a participant-less message, calendar/meeting
// entries, source-deleted rows, direct and group chat conversations with
// senders, conversation participants and titles, phone-only and empty-label
// participants, owner participants with a clustered alias (counterpart
// resolution), and attachments across MIME families on both email and chat
// messages.
func buildFastPathEquivalenceEngine(t *testing.T) (*DuckDBEngine, fastPathFixtureIDs) {
	t.Helper()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	gmail := b.AddSource("owner@example.com")
	chats := b.AddSourceWithType("+15550001111", "imessage")

	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Adams")
	bob := b.AddParticipant("bob@corp.example", "corp.example", "")
	carol := b.AddPhoneParticipant("+15550002222", "Carol")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	ownerAlias := b.AddPhoneParticipant("+15550001111", "")
	b.AddOwnerParticipant(gmail, owner)
	b.LinkCluster(owner, ownerAlias)

	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	email1 := b.AddMessage(parquettest.MessageOpt{Subject: "Quarterly report", SentAt: base, SizeEstimate: 100, SourceID: gmail, SenderID: &alice})
	b.AddFrom(email1, alice, "Alice Adams")
	b.AddTo(email1, owner, "")
	b.AddAttachmentWithMIME(1, email1, 2048, "report.pdf", "application/pdf")
	b.AddAttachmentWithMIME(2, email1, 512, "notes.txt", "text/plain")

	email2 := b.AddMessage(parquettest.MessageOpt{Snippet: "hello there", SentAt: base.Add(time.Hour), SourceID: gmail, SenderID: &bob})
	b.AddFrom(email2, bob, "")
	b.AddTo(email2, owner, "")
	b.AddCc(email2, alice, "")

	deletedAt := base.Add(30 * time.Minute)
	emailDeleted := b.AddMessage(parquettest.MessageOpt{
		Subject: "Old thread", SentAt: base.Add(2 * time.Hour), SourceID: gmail, DeletedFromSourceAt: &deletedAt,
	})
	b.AddFrom(emailDeleted, alice, "")
	b.AddAttachmentWithMIME(3, emailDeleted, 9000, "archive.zip", "application/zip")

	b.AddMessage(parquettest.MessageOpt{Subject: "Orphan draft", SentAt: base.Add(3 * time.Hour), SourceID: gmail})

	event := b.AddMessage(parquettest.MessageOpt{
		Subject: "Standup", MessageType: messageTypeCalendar, SentAt: base.Add(4 * time.Hour), SourceID: gmail,
	})
	b.AddFrom(event, alice, "")
	b.AddMessage(parquettest.MessageOpt{
		Subject: "Weekly sync", MessageType: "meeting_transcript", SentAt: base.Add(5 * time.Hour), SourceID: gmail,
	})

	const directConv = int64(900)
	chat1 := b.AddMessage(parquettest.MessageOpt{
		Snippet: "yo", MessageType: messageTypeIMessage, ConversationType: "direct_chat",
		ConversationID: directConv, SourceID: chats, SenderID: &carol, SentAt: base.Add(10 * time.Minute),
	})
	chat2 := b.AddMessage(parquettest.MessageOpt{
		Snippet: "hey!", MessageType: messageTypeIMessage, ConversationType: "direct_chat",
		ConversationID: directConv, SourceID: chats, SenderID: &ownerAlias, IsFromMe: true,
		SentAt: base.Add(20 * time.Minute),
	})
	b.AddAttachmentWithMIME(4, chat2, 4096, "photo.jpg", "image/jpeg")
	b.AddConversationParticipant(directConv, carol)
	b.AddConversationParticipant(directConv, ownerAlias)

	const groupConv = int64(901)
	group1 := b.AddMessage(parquettest.MessageOpt{
		Snippet: "dinner?", MessageType: messageTypeIMessage, ConversationType: "group_chat",
		ConversationID: groupConv, ConversationTitle: "Family", SourceID: chats,
		SenderID: &carol, SentAt: base.Add(6 * time.Hour),
	})
	b.AddMessage(parquettest.MessageOpt{
		Snippet: "sure", MessageType: messageTypeIMessage, ConversationType: "group_chat",
		ConversationID: groupConv, SourceID: chats, SenderID: &ownerAlias, IsFromMe: true,
		SentAt: base.Add(6*time.Hour + time.Minute),
	})
	b.AddConversationParticipant(groupConv, carol)
	b.AddConversationParticipant(groupConv, ownerAlias)
	b.AddConversationParticipant(groupConv, alice)

	engine := BuildEngine(b)
	return engine, fastPathFixtureIDs{
		gmailSource: gmail, chatSource: chats, alice: alice,
		email1: email1, email2: email2, chat1: chat1, chat2: chat2, group1: group1,
		base: base,
	}
}

type fastPathFixtureIDs struct {
	gmailSource int64
	chatSource  int64
	alice       int64
	email1      int64
	email2      int64
	chat1       int64
	chat2       int64
	group1      int64
	base        time.Time
}

// runExploreBothPaths executes the same request through the fast two-phase
// listing query and the legacy single-pass query on the same engine.
func runExploreBothPaths(t *testing.T, engine *DuckDBEngine, request ExploreRequest) (fast, legacy *ExploreResponse) {
	t.Helper()
	engine.exploreFastPathDisabled = false
	fast, err := engine.Explore(t.Context(), request)
	require.NoError(t, err)
	engine.exploreFastPathDisabled = true
	legacy, err = engine.Explore(t.Context(), request)
	require.NoError(t, err)
	engine.exploreFastPathDisabled = false
	return fast, legacy
}

func TestExploreListingFastPathMatchesLegacy(t *testing.T) {
	t.Parallel()
	engine, ids := buildFastPathEquivalenceEngine(t)
	generation := int64(4)
	after := ids.base.Add(30 * time.Minute)
	before := ids.base.Add(5 * time.Hour)

	tests := []struct {
		name    string
		request ExploreRequest
	}{
		{name: "full listing", request: ExploreRequest{Page: PageSpec{Limit: 50}}},
		{name: "first single row", request: ExploreRequest{Page: PageSpec{Limit: 1}}},
		{name: "second single row", request: ExploreRequest{Page: PageSpec{Limit: 1, Offset: 1}}},
		{name: "empty domain", request: ExploreRequest{Context: Context{Domains: []string{""}}, Page: PageSpec{Limit: 50}}},
		{name: "identity sender", request: ExploreRequest{Context: Context{Identity: &IdentityPredicate{SourceID: ids.gmailSource, ParticipantIDs: []int64{ids.alice}, Direction: IdentityDirectionSender}}, Page: PageSpec{Limit: 50}}},
		{name: "small page", request: ExploreRequest{Page: PageSpec{Limit: 3}}},
		{name: "offset page", request: ExploreRequest{Page: PageSpec{Limit: 3, Offset: 2}}},
		{name: "offset beyond end", request: ExploreRequest{Page: PageSpec{Limit: 3, Offset: 500}}},
		{name: "source filter", request: ExploreRequest{
			Context: Context{SourceIDs: []int64{ids.chatSource}}, Page: PageSpec{Limit: 50},
		}},
		{name: "domain sender recipient and roster membership", request: ExploreRequest{
			Context: Context{Domains: []string{"example.com"}}, Page: PageSpec{Limit: 50},
		}},
		{name: "domain intersection", request: ExploreRequest{
			Context: Context{Domains: []string{"example.com"}, AdditionalDomainGroups: [][]string{{"corp.example"}}},
			Page:    PageSpec{Limit: 50},
		}},
		{name: "participant sender recipient and roster membership", request: ExploreRequest{
			Context: Context{ParticipantIDs: []int64{ids.alice}}, Page: PageSpec{Limit: 50},
		}},
		{name: "participant small page", request: ExploreRequest{
			Context: Context{ParticipantIDs: []int64{ids.alice}}, Page: PageSpec{Limit: 2, Offset: 1},
		}},
		{name: "domain page beyond end", request: ExploreRequest{
			Context: Context{Domains: []string{"example.com"}}, Page: PageSpec{Limit: 3, Offset: 500},
		}},
		{name: "message type filter", request: ExploreRequest{
			Context: Context{MessageTypes: []string{"email"}}, Page: PageSpec{Limit: 50},
		}},
		{name: "time range filter", request: ExploreRequest{
			Context: Context{After: &after, Before: &before}, Page: PageSpec{Limit: 50},
		}},
		{name: "deletion active", request: ExploreRequest{
			Context: Context{Deletion: DeletionActive}, Page: PageSpec{Limit: 50},
		}},
		{name: "deletion deleted", request: ExploreRequest{
			Context: Context{Deletion: DeletionDeleted}, Page: PageSpec{Limit: 50},
		}},
		{name: "no matches", request: ExploreRequest{
			Context: Context{MessageTypes: []string{"telegram"}}, Page: PageSpec{Limit: 50},
		}},
		{name: "full text candidates", request: ExploreRequest{
			Search: SearchSpec{
				Mode: SearchFullText, Query: "report",
				CandidateMessageIDs:  []int64{ids.email1, ids.chat1, ids.chat2},
				LexicalIndexRevision: "fts5:test",
			},
			Page: PageSpec{Limit: 50},
		}},
		{name: "empty candidates", request: ExploreRequest{
			Search: SearchSpec{
				Mode: SearchFullText, Query: "nothing",
				CandidateMessageIDs: []int64{}, LexicalIndexRevision: "fts5:test",
			},
			Page: PageSpec{Limit: 50},
		}},
		{name: "oldest first", request: ExploreRequest{
			Sort: []SortSpec{{Field: "sent_at", Direction: sortDirectionAsc}}, Page: PageSpec{Limit: 50},
		}},
		{name: "oldest first offset page", request: ExploreRequest{
			Sort: []SortSpec{{Field: "sent_at", Direction: sortDirectionAsc}}, Page: PageSpec{Limit: 3, Offset: 2},
		}},
		{name: "oldest first domain filter", request: ExploreRequest{
			Context: Context{Domains: []string{"example.com"}},
			Sort:    []SortSpec{{Field: "sent_at", Direction: sortDirectionAsc}}, Page: PageSpec{Limit: 50},
		}},
		{name: "domain filter with ranked semantic candidates", request: ExploreRequest{
			Context: Context{Domains: []string{"example.com"}},
			Search: SearchSpec{
				Mode: SearchSemantic, Query: "photos",
				CandidateMessageIDs: []int64{ids.group1, ids.email2, ids.email1},
				VectorGeneration:    &generation,
			},
			Page: PageSpec{Limit: 2, Offset: 1},
		}},
		{name: "semantic strongest match inside chat group", request: ExploreRequest{
			Search: SearchSpec{
				Mode: SearchSemantic, Query: "photos",
				CandidateMessageIDs: []int64{ids.chat2, ids.chat1, ids.group1},
				VectorGeneration:    &generation,
			},
			Page: PageSpec{Limit: 50},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fast, legacy := runExploreBothPaths(t, engine, tt.request)
			assert.Equal(t, legacy, fast)
			assert.NotNil(t, fast.Rows)
		})
	}
}

// TestExploreListingFastPathPagesTileFullListing pins that fast-path
// LIMIT/OFFSET pages concatenate into exactly the full listing, so
// offset-based cursors keep working across pages.
func TestExploreListingFastPathPagesTileFullListing(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine, _ := buildFastPathEquivalenceEngine(t)
	full, err := engine.Explore(t.Context(), ExploreRequest{Page: PageSpec{Limit: 100}})
	require.NoError(err)
	require.NotEmpty(full.Rows)

	var tiled []EntryRow
	for offset := 0; ; offset += 3 {
		page, err := engine.Explore(t.Context(), ExploreRequest{Page: PageSpec{Limit: 3, Offset: offset}})
		require.NoError(err)
		if len(page.Rows) == 0 {
			break
		}
		assert.Equal(full.TotalCount, page.TotalCount)
		tiled = append(tiled, page.Rows...)
	}
	assert.Equal(full.Rows, tiled)
}

// TestExploreOldestFirstPagesTileReversedListing pins that oldest-first
// pages concatenate into the newest-first listing in reverse time order, with
// the source and entry-key tie-breakers unchanged, so offset cursors walk the
// whole result in either direction.
func TestExploreOldestFirstPagesTileReversedListing(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine, _ := buildFastPathEquivalenceEngine(t)
	newest, err := engine.Explore(t.Context(), ExploreRequest{Page: PageSpec{Limit: 100}})
	require.NoError(err)
	require.NotEmpty(newest.Rows)

	oldestFirst := []SortSpec{{Field: "sent_at", Direction: sortDirectionAsc}}
	var tiled []EntryRow
	for offset := 0; ; offset += 3 {
		page, err := engine.Explore(t.Context(), ExploreRequest{Sort: oldestFirst, Page: PageSpec{Limit: 3, Offset: offset}})
		require.NoError(err)
		if len(page.Rows) == 0 {
			break
		}
		assert.Equal(newest.TotalCount, page.TotalCount)
		tiled = append(tiled, page.Rows...)
	}
	want := slices.Clone(newest.Rows)
	slices.SortStableFunc(want, func(a, b EntryRow) int {
		if order := a.OccurredAt.Compare(b.OccurredAt); order != 0 {
			return order
		}
		if order := cmp.Compare(a.SourceID, b.SourceID); order != 0 {
			return order
		}
		return strings.Compare(a.Key, b.Key)
	})
	assert.Equal(want, tiled)
	assert.NotEqual(newest.Rows, tiled, "the fixture must have more than one distinct time")
}

// runSearchFilesBothPaths executes the same request through the fast
// two-phase file page query and the legacy single-pass query.
func runSearchFilesBothPaths(t *testing.T, engine *DuckDBEngine, request FileSearchRequest) (fast, legacy *FileSearchResponse) {
	t.Helper()
	engine.exploreFastPathDisabled = false
	fast, err := engine.SearchFiles(t.Context(), request)
	require.NoError(t, err)
	engine.exploreFastPathDisabled = true
	legacy, err = engine.SearchFiles(t.Context(), request)
	require.NoError(t, err)
	engine.exploreFastPathDisabled = false
	return fast, legacy
}

func TestSearchFilesFastPathMatchesLegacy(t *testing.T) {
	t.Parallel()
	engine, ids := buildFastPathEquivalenceEngine(t)
	before := ids.base.Add(90 * time.Minute)

	tests := []struct {
		name    string
		request FileSearchRequest
	}{
		{name: "full listing", request: FileSearchRequest{Page: PageSpec{Limit: 50}}},
		{name: "small page", request: FileSearchRequest{Page: PageSpec{Limit: 2}}},
		{name: "offset page", request: FileSearchRequest{Page: PageSpec{Limit: 2, Offset: 1}}},
		{name: "filename ascending", request: FileSearchRequest{
			Sort: SortSpec{Field: "filename", Direction: "asc"}, Page: PageSpec{Limit: 50},
		}},
		{name: "size descending", request: FileSearchRequest{
			Sort: SortSpec{Field: "size", Direction: "desc"}, Page: PageSpec{Limit: 50},
		}},
		{name: "occurred ascending", request: FileSearchRequest{
			Sort: SortSpec{Field: "occurred_at", Direction: "asc"}, Page: PageSpec{Limit: 50},
		}},
		{name: "filename query", request: FileSearchRequest{
			FilenameQuery: "RepOrt", Page: PageSpec{Limit: 50},
		}},
		{name: "mime family filter", request: FileSearchRequest{
			MIMEFamilies: []FileMIMEFamily{FileMIMEImage, FileMIMEPDF}, Page: PageSpec{Limit: 50},
		}},
		{name: "explore source filter", request: FileSearchRequest{
			Explore: ExploreRequest{Context: Context{SourceIDs: []int64{ids.chatSource}}},
			Page:    PageSpec{Limit: 50},
		}},
		{name: "explore time filter", request: FileSearchRequest{
			Explore: ExploreRequest{Context: Context{Before: &before}},
			Page:    PageSpec{Limit: 50},
		}},
		{name: "explore participant filter", request: FileSearchRequest{
			Explore: ExploreRequest{Context: Context{ParticipantIDs: []int64{ids.alice}}},
			Page:    PageSpec{Limit: 50},
		}},
		{name: "explore deletion filter", request: FileSearchRequest{
			Explore: ExploreRequest{Context: Context{Deletion: DeletionActive}},
			Page:    PageSpec{Limit: 50},
		}},
		{name: "no matches", request: FileSearchRequest{
			FilenameQuery: "does-not-exist", Page: PageSpec{Limit: 50},
		}},
		{name: "person listing", request: FileSearchRequest{
			Person: &PersonFileScope{
				ParticipantIDs: []int64{ids.alice},
				Directions: []PersonFileDirection{
					PersonFileFromPerson, PersonFileToPerson, PersonFileGroup,
				},
			},
			Page: PageSpec{Limit: 50},
		}},
		{name: "person small page", request: FileSearchRequest{
			Person: &PersonFileScope{
				ParticipantIDs: []int64{ids.alice},
				Directions:     []PersonFileDirection{PersonFileFromPerson},
			},
			Page: PageSpec{Limit: 1},
		}},
		{name: "person source-deleted listing", request: FileSearchRequest{
			Explore: ExploreRequest{Context: Context{Deletion: DeletionDeleted}},
			Person: &PersonFileScope{
				ParticipantIDs: []int64{ids.alice},
				Directions:     []PersonFileDirection{PersonFileFromPerson},
			},
			Page: PageSpec{Limit: 50},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fast, legacy := runSearchFilesBothPaths(t, engine, tt.request)
			assert.Equal(t, legacy, fast)
			assert.NotNil(t, fast.Files)
		})
	}
}

func TestExploreFastPathBoundsParticipantEnrichment(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("owner@example.com")
	person := b.AddParticipant("person@example.com", "example.com", "Person")
	other := b.AddParticipant("other@example.org", "example.org", "Other")
	at := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	for i := range 3 {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &person, SentAt: at.Add(time.Duration(i) * time.Minute)})
	}
	for range 32 {
		b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &other, SentAt: at.Add(3 * time.Minute)})
	}
	engine := BuildEngine(b)
	request := ExploreRequest{Context: Context{ParticipantIDs: []int64{person}}, Page: PageSpec{Limit: 1}}
	profile, err := profileDomainPopulation(t, engine, request)
	require.NoError(err)
	matchedOperators := 0
	var check func(domainPopulationProfile)
	check = func(operator domainPopulationProfile) {
		if strings.Contains(fmt.Sprint(operator.ExtraInfo["Aggregates"]), "list(") {
			matchedOperators++
			assert.LessOrEqual(operator.IntermediateRows, int64(1), "participant lists must be enriched only for the selected page")
		}
		for _, child := range operator.Children {
			check(child)
		}
	}
	check(profile)
	require.Positive(matchedOperators, "profile must include participant list enrichment")
}

// A participant filter matches the participant as sender, as recipient, and
// as a conversation roster member, and nothing else.
func TestExploreRelayedSenderDomain(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	b.AddSource("owner@example.test")
	author := b.AddParticipant("alice@work.test", "work.test", "Alice")
	id := b.AddMessage(parquettest.MessageOpt{Subject: "Relay", SenderID: &author})
	b.AddRecipientWithEnvelope(id, author, "from", "Alice", "notifications@github.com")
	b.Recipients[len(b.Recipients)-1].IsRelayed = true
	engine := BuildEngine(b)
	for _, tc := range []struct {
		domain string
		want   int64
	}{{"github.com", 1}, {"work.test", 0}} {
		result, err := engine.Explore(t.Context(), ExploreRequest{Context: Context{Domains: []string{tc.domain}}, Page: PageSpec{Limit: 50}})
		require.NoError(t, err)
		assert.Equal(t, tc.want, result.TotalCount, tc.domain)
	}
}

func TestExploreParticipantFilterMatchesSenderRecipientAndRoster(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine, ids := buildFastPathEquivalenceEngine(t)
	response, err := engine.Explore(t.Context(), ExploreRequest{
		Context: Context{ParticipantIDs: []int64{ids.alice}},
		Page:    PageSpec{Limit: 50},
	})
	require.NoError(t, err)
	titles := make([]string, 0, len(response.Rows))
	for _, row := range response.Rows {
		assert.Contains(row.ParticipantIDs, ids.alice, "row %s must include the filtered participant", row.Key)
		titles = append(titles, row.Title)
	}
	// Sender of the report, the deleted thread, and the event; cc on "hello
	// there"; roster member of the Family group chat. The direct chat and
	// the participant-less draft and meeting do not involve Alice.
	assert.ElementsMatch([]string{"Quarterly report", "hello there", "Old thread", "Standup", "Family"}, titles)
	assert.Equal(int64(5), response.TotalCount)
}
