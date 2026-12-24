package analytics

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

func TestExploreGroupsAggregatesCompleteLogicalPopulation(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	first := b.AddSourceWithType("archive-a@example.com", "gmail")
	second := b.AddSourceWithType("archive-b@example.com", "imap")
	b.AddMessage(parquettest.MessageOpt{SourceID: first, Subject: "One", SizeEstimate: 100})
	b.AddMessage(parquettest.MessageOpt{SourceID: first, Subject: "Two", SizeEstimate: 200})
	b.AddMessage(parquettest.MessageOpt{SourceID: second, Subject: "Three", SizeEstimate: 300})

	result, err := buildEngine(b).ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "source",
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 1},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal(int64(2), result.TotalCount)
	assertions.Equal("1", result.Rows[0].Key)
	assertions.Equal(int64(2), result.Rows[0].Count)
	assertions.Equal(int64(300), result.Rows[0].EstimatedBytes)
	assertions.NotEmpty(result.CacheRevision)
}

func TestExploreGroupTimezoneValidationAndCalendarBuckets(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	groupBuilder := parquettest.NewBuilder(t)
	groupSource := groupBuilder.AddSourceWithType("archive@example.org", "gmail")
	for _, instant := range []string{"2024-05-30T02:00:00Z", "2024-05-31T02:00:00Z", "2024-06-01T02:00:00Z", "2024-07-01T02:00:00Z", "2025-01-01T02:00:00Z"} {
		at, err := time.Parse(time.RFC3339, instant)
		requirements.NoError(err)
		groupBuilder.AddMessage(parquettest.MessageOpt{SourceID: groupSource, SentAt: at})
	}
	groupEngine := buildEngine(groupBuilder)
	result, err := groupEngine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "source", Timezone: "Invalid/Zone"})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1)
	assertions.Equal(strconv.FormatInt(groupSource, 10), result.Rows[0].Key)
	assertions.Equal(int64(5), result.Rows[0].Count)
	for _, dimension := range []string{"day", "month", "year"} {
		for _, timezone := range []string{"Invalid/Zone", "Local"} {
			_, err := groupEngine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: dimension, Timezone: timezone})
			requirements.ErrorContains(err, "invalid timezone")
			requirements.ErrorIs(err, query.ErrInvalidExploreRequest)
		}
	}
	month := query.ExploreGroupRequest{Dimension: "month", Timezone: "America/New_York", Sort: query.SortSpec{Field: "key", Direction: "desc"}, Page: query.PageSpec{Limit: 1}}
	var total int64
	for offset := range 3 {
		month.Page.Offset = offset
		page, err := groupEngine.ExploreGroups(t.Context(), month)
		requirements.NoError(err)
		requirements.Len(page.Rows, 1)
		assertions.Equal(int64(5), page.Rows[0].TotalItems)
		total += page.Rows[0].Count
		if offset == 2 {
			assertions.Equal("2024-05", page.Rows[0].Key)
			assertions.Equal(int64(3), page.Rows[0].Count)
		}
	}
	assertions.Equal(int64(5), total)

	localYear, err := groupEngine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Dimension: "year", Timezone: "America/New_York", Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(localYear.Rows, 1)
	assertions.Equal("2024", localYear.Rows[0].Key)
}

func TestEmailInvitesAppearInExploreButNotActivity(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "gmail")
	organizer := b.AddParticipant("organizer@example.test", "example.test", "Organizer")
	attendee := b.AddParticipant("guest@other.test", "other.test", "Guest")
	b.AddOwnerParticipant(source, organizer)
	nativeSource := b.AddSourceWithType("calendar@example.test", "gcal")
	mail := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "email", SentAt: time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)})
	b.AddFrom(mail, organizer, "Organizer")
	b.AddTo(mail, attendee, "Guest")
	native := b.AddMessage(parquettest.MessageOpt{SourceID: nativeSource, MessageType: "calendar_event", SentAt: time.Date(2026, 7, 11, 12, 0, 0, 0, time.UTC)})
	b.AddFrom(native, organizer, "Organizer")
	b.AddTo(native, attendee, "Guest")
	event := b.AddMessage(parquettest.MessageOpt{SourceID: source, MessageType: "calendar_event", ArchiveOnly: true, SentAt: time.Date(2030, 7, 12, 12, 0, 0, 0, time.UTC)})
	b.AddFrom(event, organizer, "Organizer")
	b.AddTo(event, attendee, "Guest")
	engine := buildEngine(b)
	after := time.Date(2029, 1, 1, 0, 0, 0, 0, time.UTC)
	filter := query.ExploreRequest{Context: query.Context{MessageTypes: []string{"calendar_event"}, After: &after}, Page: query.PageSpec{Limit: 10}}
	people, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Explore: filter, Dimension: "participant", Page: query.PageSpec{Limit: 10}})
	requirements.NoError(err)
	requirements.Len(people.Rows, 2)
	assertions.ElementsMatch([]string{strconv.FormatInt(organizer, 10), strconv.FormatInt(attendee, 10)}, []string{people.Rows[0].Key, people.Rows[1].Key})
	domains, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Explore: filter, Dimension: "domain", Page: query.PageSpec{Limit: 10}})
	requirements.NoError(err)
	requirements.Len(domains.Rows, 2)
	assertions.ElementsMatch([]string{"example.test", "other.test"}, []string{domains.Rows[0].Key, domains.Rows[1].Key})
	filter.Context.ParticipantIDs = []int64{attendee}
	result, err := engine.Explore(t.Context(), filter)
	requirements.NoError(err)
	assertions.Equal(int64(1), result.TotalCount)
	filter.SentOnly = true
	result, err = engine.Explore(t.Context(), filter)
	requirements.NoError(err)
	assertions.Zero(result.TotalCount)
	filter.SentOnly = false
	filter.PersonInteractionsOnly = true
	result, err = engine.Explore(t.Context(), filter)
	requirements.NoError(err)
	assertions.Zero(result.TotalCount)
	for _, context := range []query.Context{{}, {After: new(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))}} {
		people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Explore: query.ExploreRequest{Context: context}, Query: "guest@other.test"})
		requirements.NoError(err)
		requirements.Len(people.Rows, 1)
		assertions.Equal(int64(2), people.Rows[0].ActivityCount)
		domains, err := engine.SearchDomains(t.Context(), query.DomainSearchRequest{Explore: query.ExploreRequest{Context: context}, Query: "other.test"})
		requirements.NoError(err)
		requirements.Len(domains.Rows, 1)
		assertions.Equal(int64(2), domains.Rows[0].ActivityCount)
	}
	timeline, err := engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{CanonicalID: attendee, Timezone: "UTC", Limit: 10})
	requirements.NoError(err)
	assertions.Len(timeline.Rows, 2)
	calendar, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: attendee, Year: 2026, Timezone: "UTC"})
	requirements.NoError(err)
	assertions.Equal("2026-07-11", calendar.EffectiveDate)
}

func TestPersonGroupLabelAvoidsParticipantPageProduct(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "gmail")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	b.AddOwnerParticipant(source, owner)
	for i := range 40 {
		person := b.AddParticipant("person"+strconv.Itoa(i)+"@example.test", "example.test", "Person "+strconv.Itoa(i))
		curated := "Curated person " + strconv.Itoa(i)
		addPersonOverride(b, person, int64(i+1), &curated)
		message := b.AddMessage(parquettest.MessageOpt{SourceID: source, IsFromMe: true})
		b.AddFrom(message, owner, "Owner")
		b.AddTo(message, person, "")
		b.AddAttachmentWithMIME(int64(1000+i), message, 10, "file.pdf", "application/pdf")
	}
	engine := buildEngine(b)
	for _, files := range []bool{false, true} {
		name := "messages"
		if files {
			name = "files"
		}
		t.Run(name, func(t *testing.T) {
			var groups int
			profile, err := profileQuery(t, engine, func() error {
				if files {
					result, err := engine.GroupFiles(t.Context(), query.FileGroupRequest{Dimension: "participant"})
					groups = len(result.Rows)
					return err
				}
				result, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
					Dimension: "participant", Page: query.PageSpec{Limit: 500},
				})
				groups = len(result.Rows)
				return err
			})
			require.NoError(t, err)
			require.Equal(t, 41, groups)
			assert.LessOrEqual(t, profile.maxCardinality(), 4*41, "label lookup must avoid pairing every participant with every page group")
		})
	}
}

func TestExploreAttachmentByteEstimates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, sourceType, messageType string
		sizeEstimate, wantBytes       int64
	}{
		{"beeper includes attachments", "beeper", "whatsapp", 12, 12},
		{"slack includes attachments", "slack", "slack", 12, 12},
		{"teams includes attachments", "teams", "teams", 12, 12},
		{"inline includes attachments", "inline", "inline", 12, 12},
		{"matrix includes attachments", "matrix", "matrix", 12, 12},
		{"known attachments bound incomplete estimates", "teams", "teams", 0, 7},
		{"body-only chat adds attachments", "imessage", "imessage", 5, 12},
		{"email accounting is unchanged", "gmail", "email", 100, 107},
	}
	b := parquettest.NewBuilder(t)
	sources := make([]int64, len(tests))
	for i, tt := range tests {
		sources[i] = b.AddSourceWithType("archive@example.com", tt.sourceType)
		message := b.AddMessage(parquettest.MessageOpt{
			SourceID: sources[i], MessageType: tt.messageType,
			SizeEstimate: tt.sizeEstimate, HasAttachments: true,
		})
		b.AddAttachment(message, 7, "image.png")
	}
	engine := buildEngine(b)
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			explore := query.ExploreRequest{Context: query.Context{SourceIDs: []int64{sources[i]}}}

			groups, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
				Explore: explore, Dimension: "source", Page: query.PageSpec{Limit: 10},
			})
			requirements.NoError(err)
			requirements.Len(groups.Rows, 1)
			assertions.Equal(tt.wantBytes, groups.Rows[0].EstimatedBytes)

			selection, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{Explore: explore})
			requirements.NoError(err)
			assertions.Equal(tt.wantBytes, selection.EstimatedBytes)
		})
	}
}

// TestExploreGroupsMailingListsPreserveAggregateDrillPopulation catches a
// mailing-list dimension that drops empty values, splits case variants into
// separate rows, or applies a broader-than-exact drill predicate.
func TestExploreGroupsMailingListsPreserveAggregateDrillPopulation(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	upper := "<Dev_1@Example.Test>"
	lower := "<dev_1@example.test>"
	digest := "<digest@example.test>"
	empty := ""
	b.AddMessage(parquettest.MessageOpt{Subject: "Upper", ListID: &upper, SizeEstimate: 100})
	b.AddMessage(parquettest.MessageOpt{Subject: "Lower", ListID: &lower, SizeEstimate: 200})
	b.AddMessage(parquettest.MessageOpt{Subject: "Digest", ListID: &digest, SizeEstimate: 50})
	b.AddMessage(parquettest.MessageOpt{Subject: "Empty", ListID: &empty, SizeEstimate: 400})
	b.AddMessage(parquettest.MessageOpt{Subject: "Missing", SizeEstimate: 800})
	engine := buildEngine(b)

	grouped, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "mailing_list",
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(grouped.Rows, 2, "NULL and empty List-Ids must not form groups")
	assertions.Equal(int64(2), grouped.TotalCount)
	assertions.Equal(upper, grouped.Rows[0].Key)
	assertions.Equal(upper, grouped.Rows[0].Label)
	assertions.Equal(int64(2), grouped.Rows[0].Count, "case variants must share one group")
	assertions.Equal(int64(300), grouped.Rows[0].EstimatedBytes)

	drilledFast, drilledLegacy := runExploreBothPaths(t, engine, query.ExploreRequest{
		Context: query.Context{MailingLists: []string{strings.ToUpper(grouped.Rows[0].Key)}},
		Page:    query.PageSpec{Limit: 10},
	})
	assertions.Equal(drilledLegacy, drilledFast)
	assertions.Equal(grouped.Rows[0].Count, drilledFast.TotalCount,
		"exact case-insensitive drill must reproduce the aggregate population")
	assertions.ElementsMatch([]string{"Upper", "Lower"}, []string{
		drilledFast.Rows[0].Title, drilledFast.Rows[1].Title,
	})
}

// TestExploreGroupsMessageTypeCollapsesLegacyRowsIntoEmail pins the grouping
// side of the legacy-row rule: rows imported before message_type existed
// carry a blank value and are email (see duckDBMessageTypeCondition and
// store.IsEmailMessageType), so the message-type dimension must fold them
// into the 'email' group instead of emitting a separate unlabeled row — and
// drilling into 'email' (the filter that group row applies) must reproduce
// the group row's count.
func TestExploreGroupsMessageTypeCollapsesLegacyRowsIntoEmail(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	base := time.Date(2024, 3, 1, 9, 0, 0, 0, time.UTC)
	b.AddMessage(parquettest.MessageOpt{Subject: "typed email", MessageType: query.MessageTypeEmail, SentAt: base})
	b.AddMessage(parquettest.MessageOpt{Subject: "legacy email", LegacyEmptyMessageType: true, SentAt: base.Add(time.Hour)})
	b.AddMessage(parquettest.MessageOpt{Subject: "calendar", MessageType: query.MessageTypeCalendar, SentAt: base.Add(2 * time.Hour)})
	engine := buildEngine(b)

	result, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: parquetviews.MessageTypeDimension,
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2, "legacy blank rows must fold into 'email', not form a third group")
	assertions.Equal(int64(2), result.TotalCount)
	assertions.Equal(query.MessageTypeEmail, result.Rows[0].Key)
	assertions.Equal(query.MessageTypeEmail, result.Rows[0].Label)
	assertions.Equal(int64(2), result.Rows[0].Count, "'email' group must include the legacy row")
	assertions.Equal(query.MessageTypeCalendar, result.Rows[1].Key)
	assertions.Equal(int64(1), result.Rows[1].Count)

	drilled, err := engine.Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{MessageTypes: []string{query.MessageTypeEmail}}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	assertions.Equal(result.Rows[0].Count, drilled.TotalCount, "drill-down filter must reproduce the group count")
}

func TestExploreMessageTypeGroupsUseLatestConversationMessage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	base := time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 101, Subject: "Older SMS", MessageType: "sms", SentAt: base})
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 101, Subject: "Newer MMS", MessageType: "mms", SentAt: base.Add(time.Hour)})
	engine := buildEngine(b)

	groups, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: parquetviews.MessageTypeDimension, Page: query.PageSpec{Limit: 50},
	})
	require.NoError(err)
	require.Len(groups.Rows, 1)
	assert.Equal("mms", groups.Rows[0].Key)
	assert.Equal(int64(1), groups.Rows[0].Count)

	entries, err := engine.Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{MessageTypes: []string{"sms"}}, Page: query.PageSpec{Limit: 50},
	})
	require.NoError(err)
	require.Len(entries.Rows, 1)
	assert.Equal("sms", entries.Rows[0].MessageType)
}

// TestExploreGroupsGroupKeyReturnsExactGroupRegardlessOfRank pins the
// exact-key lookup group detail hydration depends on: the requested group
// must be returned even when other groups outrank it, so a top-N page can
// never make a valid selection look unavailable.
func TestExploreGroupsGroupKeyReturnsExactGroupRegardlessOfRank(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	bob := b.AddParticipant("bob@example.net", "example.net", "Bob Example")
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "One", SizeEstimate: 100})
	b.AddTo(first, alice, "")
	second := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Two", SizeEstimate: 50})
	b.AddTo(second, alice, "")
	b.AddCc(second, bob, "")

	result, err := buildEngine(b).ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "participant", GroupKey: strconv.FormatInt(bob, 10),
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 1},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 1, "Alice outranks Bob at limit 1; group_key must still resolve Bob")
	assertions.Equal(int64(1), result.TotalCount, "total_count reports the matched-row count")
	assertions.Equal(strconv.FormatInt(bob, 10), result.Rows[0].Key)
	assertions.Equal("Bob Example", result.Rows[0].Label)
	assertions.Equal(int64(1), result.Rows[0].Count)
	assertions.Equal(int64(50), result.Rows[0].EstimatedBytes)
}

func TestExploreGroupsGroupKeyWithoutMatchReturnsZeroRows(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	b.AddSource("archive@example.com")
	b.AddMessage(parquettest.MessageOpt{Subject: "One"})

	result, err := buildEngine(b).ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "source", GroupKey: "999",
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	assertions.Empty(result.Rows)
	assertions.Equal(int64(0), result.TotalCount)
	assertions.NotEmpty(result.CacheRevision)
}

func TestExploreGroupsGroupKeyComposesWithContextFilters(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	first := b.AddSource("archive-a@example.com")
	second := b.AddSource("archive-b@example.com")
	bob := b.AddParticipant("bob@example.net", "example.net", "Bob Example")
	carol := b.AddParticipant("carol@example.net", "example.net", "Carol Example")
	inFirst := b.AddMessage(parquettest.MessageOpt{SourceID: first, Subject: "In first"})
	b.AddTo(inFirst, bob, "")
	inSecond := b.AddMessage(parquettest.MessageOpt{SourceID: second, Subject: "In second"})
	b.AddTo(inSecond, carol, "")
	engine := buildEngine(b)

	filtered, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore:   query.ExploreRequest{Context: query.Context{SourceIDs: []int64{first}}},
		Dimension: "domain", GroupKey: "example.net",
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(filtered.Rows, 1)
	assertions.Equal("example.net", filtered.Rows[0].Key)
	assertions.Equal(int64(1), filtered.Rows[0].Count, "the source filter must scope the keyed group's count")
	requirements.NotNil(filtered.Overview)
	var filteredActivity int64
	for _, bucket := range filtered.Overview.Activity {
		filteredActivity += bucket.Count
	}
	assertions.Equal(int64(1), filteredActivity)
	assertions.Equal([]query.ExploreGroupCoParticipant{{Key: strconv.FormatInt(bob, 10), Label: "Bob Example", Count: 1}}, filtered.Overview.CoParticipants)

	unfiltered, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "domain", GroupKey: "example.net",
		Sort: query.SortSpec{Field: "count", Direction: "desc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(unfiltered.Rows, 1)
	assertions.Equal(int64(2), unfiltered.Rows[0].Count)
}

func TestExploreGroupsParticipantLabelsUseDurableIdentityPrecedence(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice := b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	phone := b.AddPhoneParticipant("+15551234567", "")
	email := b.AddParticipant("email-only@example.net", "example.net", "")
	stableID := b.AddParticipant("", "", "")

	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &alice, Subject: "First"})
	b.AddFrom(first, alice, "Alice alias")
	b.AddTo(first, alice, "Alice duplicate membership")
	second := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Second"})
	b.AddTo(second, alice, "")
	third := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Phone"})
	b.AddTo(third, phone, "")
	fourth := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Email"})
	b.AddTo(fourth, email, "")
	fifth := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Stable ID"})
	b.AddTo(fifth, stableID, "")

	result, err := buildEngine(b).ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "participant",
		Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 4)
	assertions.Equal([]query.ExploreGroupRow{
		{Key: "1", Label: "Alice Example", Count: 2, LatestAt: result.Rows[0].LatestAt},
		{Key: "2", Label: "+15551234567", Count: 1, LatestAt: result.Rows[1].LatestAt},
		{Key: "3", Label: "email-only@example.net", Count: 1, LatestAt: result.Rows[2].LatestAt},
		{Key: "4", Label: "Unknown person #4", Count: 1, LatestAt: result.Rows[3].LatestAt},
	}, result.Rows)
}

// linkedParticipantExploreFixture builds an archive where alice and her work
// alias are one linked identity cluster (canonical = alice, the smallest
// member ID): one entry lists BOTH aliases, one entry lists only the alias,
// and one entry involves only the unlinked bob.
func linkedParticipantExploreFixture(t *testing.T) (b *parquettest.Builder, alice, alias int64) {
	t.Helper()
	b = parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("archive@example.com")
	alice = b.AddParticipant("alice@example.com", "example.com", "Alice Example")
	alias = b.AddParticipant("alice@work.example", "work.example", "Alice (Work)")
	bob := b.AddParticipant("bob@example.com", "example.com", "Bob Example")
	b.LinkCluster(alice, alias)

	both := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Both aliases", SizeEstimate: 100,
		SentAt: time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)})
	b.AddTo(both, alice, "")
	b.AddCc(both, alias, "")
	aliasOnly := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Alias only", SizeEstimate: 30,
		SentAt: time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)})
	b.AddTo(aliasOnly, alias, "")
	bobOnly := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Bob only", SizeEstimate: 7,
		SentAt: time.Date(2026, 7, 3, 10, 0, 0, 0, time.UTC)})
	b.AddTo(bobOnly, bob, "")
	return b, alice, alias
}

func TestExploreGroupsMergesLinkedParticipantIdentities(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b, _, _ := linkedParticipantExploreFixture(t)

	result, err := buildEngine(b).ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{}, Dimension: "participant",
		Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(result.Rows, 2, "linked aliases must merge into one canonical row")
	assertions.Equal(int64(2), result.TotalCount)
	// The entry listing both aliases counts ONCE; the alias-only entry merges
	// into the canonical row; the label follows the cluster best-name policy
	// (smallest named member), not the latest alias's own name.
	assertions.Equal([]query.ExploreGroupRow{
		{Key: "1", Label: "Alice Example", Count: 2, EstimatedBytes: 130, LatestAt: result.Rows[0].LatestAt},
		{Key: "3", Label: "Bob Example", Count: 1, EstimatedBytes: 7, LatestAt: result.Rows[1].LatestAt},
	}, result.Rows)
}

func TestExploreGroupsDraftOnlyClusterUsesCanonicalLabelPolicy(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, curated, want string
		files               bool
	}{
		{name: "named_alias", want: "Alice Alias"},
		{name: "curated_name", curated: "Alice Curated", want: "Alice Curated"},
		{name: "files_named_alias", want: "Alice Alias", files: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			b := parquettest.NewBuilder(t).WithRelationshipIndex()
			source := b.AddSourceWithType("owner@example.test", "gmail")
			owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
			b.AddOwnerParticipant(source, owner)
			canonical := b.AddParticipant("alice@example.test", "example.test", "")
			alias := b.AddParticipant("alias@example.test", "example.test", "Alice Alias")
			b.LinkCluster(canonical, alias)
			if tc.curated != "" {
				addPersonOverride(b, alias, 10, &tc.curated)
			}
			draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, IsFromMe: true})
			b.AddFrom(draft, owner, "Owner")
			b.AddTo(draft, alias, "Alice Alias")
			b.UnsentMessages = "(SELECT " + strconv.FormatInt(draft, 10) + "::BIGINT AS message_id)"
			b.AddAttachmentWithMIME(401, draft, 55, "draft.pdf", "application/pdf")
			engine := buildEngine(b)
			if tc.files {
				groups, err := engine.GroupFiles(t.Context(), query.FileGroupRequest{Dimension: "participant"})
				require.NoError(err)
				var label string
				for _, row := range groups.Rows {
					if row.Key == strconv.FormatInt(canonical, 10) {
						label = row.Label
						assert.Equal(int64(1), row.Count)
					}
				}
				assert.Equal(tc.want, label)
				return
			}
			groups, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
				Dimension: "participant", GroupKey: strconv.FormatInt(canonical, 10),
			})
			require.NoError(err)
			require.Len(groups.Rows, 1)
			assert.Equal(tc.want, groups.Rows[0].Label)
			assert.Equal(int64(1), groups.Rows[0].Count)
		})
	}
}

func TestExploreGroupsPreservesFilteredChatAndRosterMembership(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	b.AddSource("archive@example.test")
	alice := b.AddParticipant("alice@alpha.example.test", "alpha.example.test", "Alice")
	alias := b.AddParticipant("alice@beta.example.test", "beta.example.test", "Alice alias")
	bob := b.AddParticipant("bob@alpha.example.test", "alpha.example.test", "Bob")
	roster := b.AddParticipant("roster@roster.example.test", "roster.example.test", "Roster")
	excluded := b.AddParticipant("excluded@outside.example.test", "outside.example.test", "Excluded")
	b.LinkCluster(alice, alias)
	base := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
	email := b.AddMessage(parquettest.MessageOpt{ConversationID: 800, SenderID: &alice, SizeEstimate: 100, SentAt: base})
	b.AddTo(email, alias, "")
	b.AddCc(email, bob, "")
	b.AddConversationParticipant(800, roster)
	b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", ConversationType: "group_chat",
		ConversationID: 900, SenderID: &alice, SizeEstimate: 20, SentAt: base.Add(time.Hour)})
	b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", ConversationType: "group_chat",
		ConversationID: 900, SenderID: &alias, SizeEstimate: 30, SentAt: base.Add(2 * time.Hour)})
	b.AddMessage(parquettest.MessageOpt{MessageType: "imessage", ConversationType: "group_chat",
		ConversationID: 900, SenderID: &excluded, SizeEstimate: 80, SentAt: base.Add(4 * time.Hour)})
	b.AddConversationParticipant(900, roster)
	engine := buildEngine(b)
	before := base.Add(3 * time.Hour)
	for _, tc := range []struct {
		dimension string
		want      []query.ExploreGroupRow
	}{
		{"participant", []query.ExploreGroupRow{
			{Key: "1", Label: "Alice", Count: 2, EstimatedBytes: 150, LatestAt: base.Add(2 * time.Hour)},
			{Key: "3", Label: "Bob", Count: 1, EstimatedBytes: 100, LatestAt: base},
			{Key: "4", Label: "Roster", Count: 1, EstimatedBytes: 50, LatestAt: base.Add(2 * time.Hour)},
		}},
		{"domain", []query.ExploreGroupRow{
			{Key: "alpha.example.test", Label: "alpha.example.test", Count: 2, EstimatedBytes: 150, LatestAt: base.Add(2 * time.Hour)},
			{Key: "beta.example.test", Label: "beta.example.test", Count: 2, EstimatedBytes: 150, LatestAt: base.Add(2 * time.Hour)},
			{Key: "roster.example.test", Label: "roster.example.test", Count: 2, EstimatedBytes: 150, LatestAt: base.Add(2 * time.Hour)},
		}},
	} {
		t.Run(tc.dimension, func(t *testing.T) {
			result, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
				Explore: query.ExploreRequest{Context: query.Context{Before: &before}}, Dimension: tc.dimension,
				Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 10},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Rows)
		})
	}
}

func TestExploreParticipantFilterMatchesLinkedAliases(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b, alice, alias := linkedParticipantExploreFixture(t)
	engine := buildEngine(b)

	byCanonical, err := engine.Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{alice}}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	requirements.Len(byCanonical.Rows, 2, "canonical-ID filter must include alias-owned entries")
	assertions.Equal("source:1:message:msg2", byCanonical.Rows[0].Key, "alias-only entry")
	assertions.Equal("source:1:message:msg1", byCanonical.Rows[1].Key)

	byAlias, err := engine.Explore(t.Context(), query.ExploreRequest{
		Context: query.Context{ParticipantIDs: []int64{alias}}, Page: query.PageSpec{Limit: 10},
	})
	requirements.NoError(err)
	assertions.Len(byAlias.Rows, 2, "a member ID widens to its whole cluster")

	stats, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{Context: query.Context{ParticipantIDs: []int64{alice}}},
	})
	requirements.NoError(err)
	assertions.Equal(int64(2), stats.Count, "select-all preflight must match the merged group count")
}

func TestExploreSelectionStatsCoversPredicateAndExclusions(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "One", SizeEstimate: 100})
	b.AddAttachment(first, 10, "one.txt")
	b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Two", SizeEstimate: 200})

	result, err := buildEngine(b).ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{}, ExcludedKeys: []string{"source:1:message:msg1"},
	})
	require.NoError(t, err)
	assertions.Equal(int64(1), result.Count)
	assertions.Equal(int64(200), result.EstimatedBytes)
	assertions.NotEmpty(result.CacheRevision)
}

func TestExploreSelectionStatsCountsPerEntryActionSupport(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	gmail := b.AddSourceWithType("archive@example.com", "gmail")
	imap := b.AddSourceWithType("other@example.com", "imap")
	withFile := b.AddMessage(parquettest.MessageOpt{SourceID: gmail, Subject: "Exportable"})
	b.AddAttachment(withFile, 10, "message.txt")
	b.AddMessage(parquettest.MessageOpt{SourceID: gmail, Subject: "Open only"})
	b.AddMessage(parquettest.MessageOpt{SourceID: imap, Subject: "Neither"})

	result, err := buildEngine(b).ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{},
	})
	requirements.NoError(err)
	assertions.Equal(int64(3), result.Count)
	assertions.Equal(int64(1), result.ExportableCount)
	assertions.Equal(int64(2), result.OpenableCount)
}

func TestExploreSelectionStatsCanResolveExactDeletableMessageIDs(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "One"})
	second := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Two"})

	result, err := buildEngine(b).ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{}, ExcludedKeys: []string{"source:1:message:msg1"},
		IncludeDeletableMessageIDs: true,
	})
	requirements.NoError(err)
	assertions.Equal(int64(1), result.Count)
	assertions.Equal([]int64{second}, result.DeletableMessageIDs)
	assertions.NotContains(result.DeletableMessageIDs, first)
}

// Gmail and Graph mail can be deleted at the source. IMAP mail cannot.
func TestDeletionCoversGmailAndMSMailOnly(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	gmailMsg := b.AddMessage(parquettest.MessageOpt{SourceID: b.AddSource("g@example.com"), Subject: "One"})
	msmailMsg := b.AddMessage(parquettest.MessageOpt{SourceID: b.AddSourceWithType("g@example.com", "msmail"), Subject: "Two"})
	b.AddMessage(parquettest.MessageOpt{SourceID: b.AddSourceWithType("i@example.com", "imap"), Subject: "Three"})
	engine := buildEngine(b)

	result, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		IncludeDeletableMessageIDs: true,
	})
	requirements.NoError(err)
	assertions.ElementsMatch([]int64{gmailMsg, msmailMsg}, result.DeletableMessageIDs)
	assertions.Equal("g@example.com (gmail), g@example.com (msmail)", result.MixedDeletionAccounts)

	targets, err := engine.GetDeletionTargetsByFilter(t.Context(), query.MessageFilter{})
	requirements.NoError(err)
	ids := make([]string, len(targets))
	for i := range targets {
		ids[i] = targets[i].SourceMessageID
	}
	assertions.ElementsMatch([]string{"msg1", "msg2"}, ids)
}

func TestExploreSelectionStatsExcludesDedupHiddenDeletionTargets(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	live := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Live message"})
	hiddenAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Hidden duplicate", InternalDeletedAt: &hiddenAt})
	engine := buildEngine(b)
	for _, deletion := range []query.DeletionFilter{query.DeletionAny, query.DeletionActive} {
		t.Run(string(deletion), func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			stats, err := engine.ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
				Explore:                    query.ExploreRequest{Context: query.Context{Deletion: deletion}},
				IncludeDeletableMessageIDs: true,
			})
			requirements.NoError(err)
			assertions.Equal(int64(2), stats.Count, "the selection still includes both matching entries")
			assertions.Equal(int64(1), stats.DeletableCount, "only the live message can be staged")
			assertions.Equal([]int64{live}, stats.DeletableMessageIDs)

			targets, err := engine.GetDeletionTargetsByMessageIDs(t.Context(), stats.DeletableMessageIDs)
			requirements.NoError(err)
			requirements.Len(targets, 1)
			assertions.Equal(stats.DeletableCount, int64(len(targets)), "preflight and staging resolve the same subset")
		})
	}
}

func TestExploreSelectionStatsCanResolveExactRawExportMessageID(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "One"})
	b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Two"})

	result, err := buildEngine(b).ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{}, IncludedKeys: []string{"source:1:message:msg1"},
	})
	requirements.NoError(err)
	requirements.NotNil(result.RawExportMessageID)
	assertions.Equal(first, *result.RawExportMessageID)

	bulk, err := buildEngine(b).ExploreSelectionStats(t.Context(), query.ExploreSelectionRequest{
		Explore: query.ExploreRequest{},
	})
	requirements.NoError(err)
	assertions.Equal(int64(2), bulk.Count)
	assertions.Nil(bulk.RawExportMessageID, "bulk selections must not materialize raw message IDs")
}

func TestExploreFilesReturnsBoundedChronologicalAttachmentFacts(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	older := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Older", SentAt: time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)})
	b.AddAttachment(older, 10, "older.txt")
	newer := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Newer", SentAt: time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC)})
	b.AddAttachmentWithMIME(77, newer, 20, "newer.pdf", "application/pdf")

	result, err := buildEngine(b).ExploreFiles(t.Context(), query.ExploreFilesRequest{
		Explore: query.ExploreRequest{}, Page: query.PageSpec{Limit: 1},
	})
	requirements.NoError(err)
	requirements.Len(result.Files, 1)
	assertions.Equal(int64(2), result.TotalCount)
	assertions.Equal("newer.pdf", result.Files[0].Filename)
	assertions.Equal(int64(20), result.Files[0].Size)
	assertions.Equal(int64(77), result.Files[0].ID)
	assertions.Equal(newer, result.Files[0].MessageID)
	assertions.NotZero(result.Files[0].ConversationID)
	assertions.Equal("application/pdf", result.Files[0].MimeType)
	assertions.NotEmpty(result.CacheRevision)
}

func TestExploreFilesUsesDurableAttachmentIdentityForDuplicateMetadataPages(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSource("archive@example.com")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Duplicates"})
	b.AddAttachmentWithID(41, message, 10, "same.txt")
	b.AddAttachmentWithID(42, message, 10, "same.txt")
	engine := buildEngine(b)

	first, err := engine.ExploreFiles(t.Context(), query.ExploreFilesRequest{
		Explore: query.ExploreRequest{}, Page: query.PageSpec{Limit: 1},
	})
	requirements.NoError(err)
	requirements.Len(first.Files, 1)
	second, err := engine.ExploreFiles(t.Context(), query.ExploreFilesRequest{
		Explore: query.ExploreRequest{}, Page: query.PageSpec{Limit: 1, Offset: 1},
	})
	requirements.NoError(err)
	requirements.Len(second.Files, 1)

	assertions.Equal("source:1:message:msg1:file:41", first.Files[0].Key)
	assertions.Equal("source:1:message:msg1:file:42", second.Files[0].Key)
}

func TestExploreMatchCountsBatchesExactLogicalRowCounts(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("+15550000000", query.MessageTypeIMessage)
	const conversationID = int64(700)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversationID, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat"})
	second := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversationID, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat"})
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: conversationID, MessageType: query.MessageTypeIMessage, ConversationType: "direct_chat"})

	result, err := buildEngine(b).ExploreMatchCounts(t.Context(), query.ExploreMatchCountsRequest{
		Explore: query.ExploreRequest{Search: query.SearchSpec{
			Mode: query.SearchFullText, Query: "alpha", CandidateMessageIDs: []int64{first, second}, LexicalIndexRevision: "fts5:test",
		}},
		RowKeys: []string{"source:1:conversation:700"},
	})
	require.NoError(t, err)
	assertions.Equal(map[string]int64{"source:1:conversation:700": 2}, result.Counts)
	assertions.NotEmpty(result.CacheRevision)
}

func TestExploreDayGroupsCountSentMessagesBeforeChatCollapse(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.com", "slack")
	alice := b.AddParticipant("alice@example.net", "example.net", "Alice Example")
	bob := b.AddParticipant("bob@example.net", "example.net", "Bob Example")
	for _, instant := range []string{"2023-12-31T23:59:59Z", "2024-01-01T00:00:00Z", "2024-01-01T23:59:59Z", "2024-02-29T12:00:00Z", "2025-01-01T00:00:00Z"} {
		at, err := time.Parse(time.RFC3339, instant)
		require.NoError(err)
		id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 50, MessageType: "slack", SentAt: at, SizeEstimate: 10})
		b.AddFrom(id, alice, "Alice Example")
		b.AddTo(id, bob, "Bob Example")
		if instant == "2024-01-01T00:00:00Z" {
			b.AddAttachment(id, 15, "notes.txt")
		}
	}
	draft := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 50, MessageType: "slack", SentAt: time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)})
	b.AddFrom(draft, alice, "Alice Example")
	b.UnsentMessages = "(SELECT " + strconv.FormatInt(draft, 10) + "::BIGINT AS message_id)"
	engine := buildEngine(b)
	context := query.Context{Domains: []string{"example.net"}, After: new(time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)), Before: new(time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))}
	result, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{
		Explore: query.ExploreRequest{Context: context, SentOnly: true}, Dimension: "day",
		Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 366},
	})
	require.NoError(err)
	require.Len(result.Rows, 2)
	assert.Equal("2024-01-01", result.Rows[0].Key)
	assert.Equal(int64(2), result.Rows[0].Count)
	assert.Equal(int64(25), result.Rows[0].EstimatedBytes)
	assert.Equal("2024-02-29", result.Rows[1].Key)
	assert.Equal(int64(1), result.Rows[1].Count)
	local, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Explore: query.ExploreRequest{Context: context, SentOnly: true}, Dimension: "day", Timezone: "America/New_York", Sort: query.SortSpec{Field: "key", Direction: "asc"}, Page: query.PageSpec{Limit: 366}})
	require.NoError(err)
	require.Len(local.Rows, 3)
	assert.Equal("2023-12-31", local.Rows[0].Key)
}

func TestExploreGroupOverviewMembershipAndTimeBuckets(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.com", "gmail")
	other := b.AddSourceWithType("other@example.org", "gmail")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(source, owner)
	person := b.AddParticipant("person@example.net", "example.net", "Person Example")
	alias := b.AddParticipant("alias@example.net", "example.net", "Person Alias")
	b.LinkCluster(person, alias)
	silent := b.AddParticipant("silent@example.org", "example.org", "Silent Example")
	outsider := b.AddParticipant("outside@example.org", "example.org", "Outside Example")
	upper, lower := "<List@Example.com>", "<list@example.com>"
	at := time.Date(2024, 6, 1, 2, 0, 0, 0, time.UTC)
	first := b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: at, ListID: &upper, IsFromMe: true, SizeEstimate: 100})
	b.AddFrom(first, owner, "Owner")
	b.AddTo(first, person, "Person Example")
	second := b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: at.Add(-24 * time.Hour), ListID: &lower, IsFromMe: true, SizeEstimate: 200})
	b.AddFrom(second, owner, "Owner")
	b.AddTo(second, alias, "Person Alias")
	chat := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "chat", MessageType: "chat", SentAt: at.Add(-48 * time.Hour), SenderID: &person, SizeEstimate: 20})
	b.AddFrom(chat, person, "Person Example")
	speaker := b.AddParticipant("speaker@example.edu", "example.edu", "Other Speaker")
	b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "chat", MessageType: "chat", SentAt: at.Add(-47 * time.Hour), SenderID: &speaker, SizeEstimate: 30})
	b.AddConversationParticipant(900, silent)
	unrelated := b.AddMessage(parquettest.MessageOpt{SourceID: other, SentAt: at.AddDate(0, 1, 0)})
	b.AddFrom(unrelated, outsider, "Outside Example")
	engine := buildEngine(b)
	// Start with an unfiltered keyed source: its people must come from that source alone.
	sourceDetail, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "source", GroupKey: strconv.FormatInt(source, 10)})
	requirements.NoError(err)
	requirements.NotNil(sourceDetail.Overview)
	assertions.Equal(at.Add(-47*time.Hour), sourceDetail.Overview.FirstAt)
	assertions.Equal([]query.ExploreGroupCoParticipant{{Key: strconv.FormatInt(person, 10), Label: "Person Example", Count: 3}, {Key: strconv.FormatInt(silent, 10), Label: "Silent Example", Count: 1}, {Key: strconv.FormatInt(speaker, 10), Label: "Other Speaker", Count: 1}}, sourceDetail.Overview.CoParticipants)
	for _, dimension := range []string{"participant", "domain", "source", "kind", "message_type", "mailing_list", "year", "month"} {
		t.Run(dimension, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			request := query.ExploreGroupRequest{Dimension: dimension, Timezone: "America/New_York", Page: query.PageSpec{Limit: 100}}
			page, err := engine.ExploreGroups(t.Context(), request)
			require.NoError(err)
			require.NotEmpty(page.Rows)
			assert.Nil(page.Overview)
			foundHistorical := false
			for _, row := range page.Rows {
				request.GroupKey = row.Key
				detail, err := engine.ExploreGroups(t.Context(), request)
				require.NoError(err)
				require.NotNil(detail.Overview)
				if dimension == "domain" {
					unrestricted, err := engine.exploreGroups(t.Context(), request, false)
					require.NoError(err)
					assert.Equal(unrestricted, detail)
				}
				if dimension == "participant" && row.Key == strconv.FormatInt(person, 10) || dimension == "domain" && row.Key == "example.net" {
					foundHistorical = true
					require.Len(detail.Rows, 1)
					assert.Equal(row, detail.Rows[0])
					assert.Equal(int64(3), row.Count)
					assert.Equal(int64(350), row.EstimatedBytes)
					assert.Equal(at, row.LatestAt)
					assert.Equal(at.Add(-47*time.Hour), detail.Overview.FirstAt)
					assert.Equal([]query.ExploreGroupActivity{{Bucket: "2024-05", Count: 3}}, detail.Overview.Activity)
					assert.Contains(detail.Overview.CoParticipants, query.ExploreGroupCoParticipant{Key: strconv.FormatInt(speaker, 10), Label: "Other Speaker", Count: 1})
					assert.Contains(detail.Overview.CoParticipants, query.ExploreGroupCoParticipant{Key: strconv.FormatInt(silent, 10), Label: "Silent Example", Count: 1})
				}
				var count int64
				for _, bucket := range detail.Overview.Activity {
					count += bucket.Count
				}
				assert.Equal(row.Count, count)
				assert.False(detail.Overview.FirstAt.IsZero())
				assert.False(detail.Overview.FirstAt.After(row.LatestAt))
				for _, co := range detail.Overview.CoParticipants {
					assert.NotEqual(strconv.FormatInt(owner, 10), co.Key)
					if dimension == "participant" {
						assert.NotEqual(row.Key, co.Key)
					}
				}
			}
			if dimension == "participant" || dimension == "domain" {
				require.True(foundHistorical)
			}
		})
	}

	month := query.ExploreGroupRequest{Dimension: "month", Timezone: "America/New_York", GroupKey: "2024-05"}
	detail, err := engine.ExploreGroups(t.Context(), month)
	requirements.NoError(err)
	assertions.Equal(at.Add(-47*time.Hour), detail.Overview.FirstAt)
	assertions.Equal([]query.ExploreGroupActivity{{Bucket: "2024-05-29", Count: 1}, {Bucket: "2024-05-30", Count: 1}, {Bucket: "2024-05-31", Count: 1}}, detail.Overview.Activity)
}

func TestExploreDomainOverviewMatchesUnrestrictedPopulation(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSource("owner@example.test")
	alpha := b.AddParticipant("alpha@alpha.test", "alpha.test", "Alpha")
	beta := b.AddParticipant("beta@beta.test", "beta.test", "Beta")
	b.AddParticipant("relay@relay.test", "relay.test", "Relay")
	at := time.Date(2024, 1, 1, 12, 0, 0, 0, time.UTC)
	msg := b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &alpha, SentAt: at, SizeEstimate: 10})
	b.AddRecipientWithEnvelope(msg, alpha, "from", "Alpha", "relay@relay.test")
	b.Recipients[len(b.Recipients)-1].IsRelayed = true
	b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &alpha, SentAt: at.AddDate(0, 1, 0), SizeEstimate: 20, MessageType: "chat", ConversationType: "group_chat", ConversationID: 900})
	b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &beta, SentAt: at.AddDate(0, 1, 1), SizeEstimate: 30, MessageType: "chat", ConversationType: "group_chat", ConversationID: 900})
	b.AddConversationParticipant(900, beta)
	b.AddMessage(parquettest.MessageOpt{SourceID: source, SenderID: &beta, SentAt: at.AddDate(0, 2, 0), SizeEstimate: 40})
	engine := buildEngine(b)
	for _, domain := range []string{"alpha.test", "beta.test", "relay.test", "missing.test"} {
		for _, filter := range []query.Context{{}, {Domains: []string{"beta.test"}}} {
			request := query.ExploreGroupRequest{Dimension: "domain", GroupKey: domain, Explore: query.ExploreRequest{Context: filter}}
			got, err := engine.ExploreGroups(t.Context(), request)
			require.NoError(t, err)
			want, err := engine.exploreGroups(t.Context(), request, false)
			require.NoError(t, err)
			assert.Equal(t, want, got, "domain %s, context %+v", domain, filter)
		}
	}
}

func TestExploreCivilDayMidnightRollback(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "gmail")
	for _, instant := range []string{"2010-11-07T02:29:59Z", "2010-11-07T02:30:00Z", "2010-11-07T03:00:00Z", "2010-11-08T03:29:59Z", "2010-11-08T03:30:00Z"} {
		at, err := time.Parse(time.RFC3339, instant)
		require.NoError(t, err)
		b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: at})
	}
	engine := buildEngine(b)
	days, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "day", Timezone: "America/St_Johns", Sort: query.SortSpec{Field: "key", Direction: "asc"}})
	require.NoError(t, err)
	require.Len(t, days.Rows, 3)
	assert.Equal(t, []string{"2010-11-06", "2010-11-07", "2010-11-08"}, []string{days.Rows[0].Key, days.Rows[1].Key, days.Rows[2].Key})
	assert.Equal(t, []int64{1, 3, 1}, []int64{days.Rows[0].Count, days.Rows[1].Count, days.Rows[2].Count})
	month, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "month", Timezone: "America/St_Johns", GroupKey: "2010-11"})
	require.NoError(t, err)
	require.NotNil(t, month.Overview)
	assert.Equal(t, []query.ExploreGroupActivity{{Bucket: "2010-11-06", Count: 1}, {Bucket: "2010-11-07", Count: 3}, {Bucket: "2010-11-08", Count: 1}}, month.Overview.Activity)

	start, _ := time.Parse(time.RFC3339, "2010-11-07T03:00:00Z")
	end := start.Add(time.Second)
	filtered := query.ExploreRequest{Context: query.Context{After: &start, Before: &end}}
	for _, dimension := range []string{"day", "month"} {
		request := query.ExploreGroupRequest{Explore: filtered, Dimension: dimension, Timezone: "America/St_Johns"}
		if dimension == "month" {
			request.GroupKey = "2010-11"
		}
		got, err := engine.ExploreGroups(t.Context(), request)
		require.NoError(t, err)
		require.Len(t, got.Rows, 1)
		assert.Equal(t, int64(1), got.Rows[0].Count)
		if dimension == "day" {
			assert.Equal(t, "2010-11-07", got.Rows[0].Key)
		} else {
			require.NotNil(t, got.Overview)
			assert.Equal(t, []query.ExploreGroupActivity{{Bucket: "2010-11-07", Count: 1}}, got.Overview.Activity)
		}
	}
	utc, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "day", Timezone: "UTC", Sort: query.SortSpec{Field: "key", Direction: "asc"}})
	require.NoError(t, err)
	require.Len(t, utc.Rows, 2)
	assert.Equal(t, []int64{3, 2}, []int64{utc.Rows[0].Count, utc.Rows[1].Count})
}

func TestExploreCivilDayRollbackAcrossMonth(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "gmail")
	for _, instant := range []string{"2009-11-01T02:29:59Z", "2009-11-01T02:30:00Z", "2009-11-01T03:00:00Z"} {
		at, err := time.Parse(time.RFC3339, instant)
		require.NoError(t, err)
		b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: at})
	}
	engine := buildEngine(b)
	months, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "month", Timezone: "America/St_Johns", Sort: query.SortSpec{Field: "key", Direction: "asc"}})
	require.NoError(t, err)
	require.Len(t, months.Rows, 2)
	assert.Equal(t, []string{"2009-10", "2009-11"}, []string{months.Rows[0].Key, months.Rows[1].Key})
	assert.Equal(t, []int64{1, 2}, []int64{months.Rows[0].Count, months.Rows[1].Count})
	month, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "month", Timezone: "America/St_Johns", GroupKey: "2009-11"})
	require.NoError(t, err)
	require.NotNil(t, month.Overview)
	assert.Equal(t, []query.ExploreGroupActivity{{Bucket: "2009-11-01", Count: 2}}, month.Overview.Activity)
	wantActivity := []query.ExploreGroupActivity{{Bucket: "2009-10", Count: 1}, {Bucket: "2009-11", Count: 2}}
	for _, request := range []query.ExploreGroupRequest{
		{Dimension: "year", GroupKey: "2009", Timezone: "America/St_Johns"},
		{Dimension: "source", GroupKey: strconv.FormatInt(source, 10), Timezone: "America/St_Johns"},
	} {
		got, err := engine.ExploreGroups(t.Context(), request)
		require.NoError(t, err)
		require.NotNil(t, got.Overview)
		assert.Equal(t, wantActivity, got.Overview.Activity)
	}
}

func TestExploreCivilDayOrdinaryDST(t *testing.T) {
	b := parquettest.NewBuilder(t)
	source := b.AddSourceWithType("archive@example.test", "gmail")
	for _, instant := range []string{"2024-03-10T04:59:59Z", "2024-03-10T05:00:00Z", "2024-03-11T03:59:59Z", "2024-03-11T04:00:00Z"} {
		at, err := time.Parse(time.RFC3339, instant)
		require.NoError(t, err)
		b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: at})
	}
	days, err := buildEngine(b).ExploreGroups(t.Context(), query.ExploreGroupRequest{Dimension: "day", Timezone: "America/New_York", Sort: query.SortSpec{Field: "key", Direction: "asc"}})
	require.NoError(t, err)
	require.Len(t, days.Rows, 3)
	assert.Equal(t, []string{"2024-03-09", "2024-03-10", "2024-03-11"}, []string{days.Rows[0].Key, days.Rows[1].Key, days.Rows[2].Key})
	assert.Equal(t, []int64{1, 2, 1}, []int64{days.Rows[0].Count, days.Rows[1].Count, days.Rows[2].Count})
}
