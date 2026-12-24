package analytics

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

const relationshipTestTimezoneUTCPlus14 = "Pacific/Kiritimati"

func TestRelationshipCalendarReturnsLocalDaysAndCachedTemperatureSummary(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine, canonicalID, _, _ := buildTimelineFixture(t)

	response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
		CanonicalID: canonicalID,
		Year:        2026,
		Timezone:    "America/Chicago",
	})
	require.NoError(err)
	assert.Equal(canonicalID, response.CanonicalID)
	assert.Equal(2026, response.Year)
	assert.Equal("America/Chicago", response.Timezone)
	assert.Equal("UTC", response.ScoringTimezone)
	assert.Equal(identityindex.RelationshipScoreVersion, response.ScoreVersion)
	assert.NotEmpty(response.CacheRevision)
	assert.Equal(100, response.Current.Temperature)
	assert.Equal(int64(1), response.Current.Rank)
	assert.Equal(int64(1), response.Current.Population)
	assert.Equal(100, response.PeakTemperature)
	assert.Equal(2026, response.PeakYear)
	require.NotEmpty(response.Annual)
	people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{
		Page: query.PageSpec{Limit: 25},
	})
	require.NoError(err)
	var person *query.PersonSummary
	for index := range people.Rows {
		if people.Rows[index].ID == canonicalID {
			person = &people.Rows[index]
			break
		}
	}
	require.NotNil(person, "the indexed people directory includes the cluster")
	assert.Equal(100, person.CurrentRelationshipTemperature)
	assert.Equal(100, person.PeakRelationshipTemperature)
	assert.Equal(2026, person.PeakRelationshipYear)
	legacyFallback, err := engine.GetPerson(t.Context(), canonicalID, query.Context{}, nil)
	require.NoError(err)
	require.NotNil(legacyFallback)
	assert.Equal(person.CurrentRelationshipTemperature,
		legacyFallback.CurrentRelationshipTemperature,
		"cluster-drift fallback retains the compact graph temperature")

	byDate := make(map[string]query.RelationshipCalendarDay, len(response.Days))
	for _, day := range response.Days {
		byDate[day.Date] = day
	}
	assert.Equal(query.RelationshipCalendarDay{
		Date: "2026-07-11", Meetings: 1, Total: 1,
		ModalityMask: identityindex.ModalityMeeting,
		Level:        identityindex.HeatFirstQuartile,
	}, byDate["2026-07-11"])
	assert.Equal(int64(1), byDate["2026-07-12"].Received)
	assert.Equal(int64(1), byDate["2026-07-12"].Email)
	assert.Equal(identityindex.HeatFirstQuartile, byDate["2026-07-12"].Level)
	assert.Equal(int64(3), byDate["2026-07-13"].Received)
	assert.Equal(int64(3), byDate["2026-07-13"].Chat)
	assert.Equal(int64(3), byDate["2026-07-13"].Total)
	assert.Equal(identityindex.HeatThirdQuartile, byDate["2026-07-13"].Level)
	assert.Equal(identityindex.HeatNone, byDate["2026-01-01"].Level)
	assert.Equal("2026-07-13", response.Days[len(response.Days)-1].Date,
		"future local dates after the exact published snapshot remain absent")
}

func TestRelationshipCalendarValidatesIdentityYearAndTimezone(t *testing.T) {
	t.Parallel()
	engine := buildEngine(parquettest.NewBuilder(t))
	tests := []query.RelationshipCalendarRequest{
		{CanonicalID: 0, Year: 2026, Timezone: "UTC"},
		{CanonicalID: 1, Year: 1969, Timezone: "UTC"},
		{CanonicalID: 1, Year: 2026, Timezone: "Mars/Olympus_Mons"},
	}
	for _, request := range tests {
		_, err := engine.RelationshipCalendar(t.Context(), request)
		assert.ErrorIs(t, err, query.ErrInvalidExploreRequest, request)
	}
}

func TestRelationshipCalendarValidationUsesRequestedTimezoneYear(t *testing.T) {
	t.Parallel()
	now := time.Date(2025, time.December, 31, 10, 30, 0, 0, time.UTC)
	_, _, err := validateRelationshipCalendarRequestAt(query.RelationshipCalendarRequest{
		CanonicalID: 1, Year: 2026, Timezone: relationshipTestTimezoneUTCPlus14,
	}, now)
	require.NoError(t, err, "UTC+14 is already in the next local year")

	_, _, err = validateRelationshipCalendarRequestAt(query.RelationshipCalendarRequest{
		CanonicalID: 1, Year: 2027, Timezone: relationshipTestTimezoneUTCPlus14,
	}, now)
	assert.ErrorIs(t, err, query.ErrInvalidRelationshipYear)
}

func TestRelationshipCalendarAllowsCurrentYearBeyondStaleCacheWatermark(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	currentYear := time.Now().UTC().Year()
	effectiveAt := time.Date(currentYear-1, time.December, 31, 12, 0, 0, 0, time.UTC)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "imessage")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	personID := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(sourceID, ownerID)
	messageID := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, ConversationID: 902,
		MessageType: "imessage", ConversationType: "direct_chat", SentAt: effectiveAt,
	})
	b.AddFrom(messageID, personID, "Person")
	b.AddTo(messageID, ownerID, "Owner")
	b.AddConversationParticipant(902, personID)
	b.AddConversationParticipant(902, ownerID)
	engine := buildEngine(b)

	response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
		CanonicalID: personID, Year: currentYear, Timezone: "UTC",
	})
	require.NoError(err)
	assert.Equal(effectiveAt.Format(time.DateOnly), response.EffectiveDate)
	assert.Empty(response.Days, "a stale cache has no current-year days through its watermark")
	assert.NotZero(response.Current.Temperature, "the compact relationship summary remains available")
}

func TestRelationshipCalendarReadsBothUTCPartitionsAtLocalYearBoundary(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "imessage")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	personID := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(sourceID, ownerID)
	for index, when := range []time.Time{
		time.Date(2025, time.December, 31, 23, 30, 0, 0, time.UTC),
		time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC),
	} {
		messageID := b.AddMessage(parquettest.MessageOpt{
			SourceID: sourceID, ConversationID: int64(700 + index),
			MessageType: "imessage", ConversationType: "direct_chat", SentAt: when,
		})
		b.AddFrom(messageID, personID, "Person")
		b.AddTo(messageID, ownerID, "Owner")
		b.AddConversationParticipant(int64(700+index), personID)
		b.AddConversationParticipant(int64(700+index), ownerID)
	}
	engine := buildEngine(b)

	response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
		CanonicalID: personID, Year: 2026, Timezone: "Asia/Tokyo",
	})
	require.NoError(t, err)
	byDate := make(map[string]query.RelationshipCalendarDay, len(response.Days))
	for _, day := range response.Days {
		byDate[day.Date] = day
	}
	assert.Equal(t, int64(1), byDate["2026-01-01"].Total,
		"the local-year query includes the preceding UTC-year shard")
	assert.Equal(t, int64(1), byDate["2026-01-02"].Total)
}

func TestRelationshipCalendarUsesArchiveWideMeetingCopyForAnnualScore(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		personOnFirstCopy    bool
		wantCalendarMeetings int64
		wantAnnual2025       bool
	}{
		{name: "earlier copy represents the group", personOnFirstCopy: true, wantCalendarMeetings: 0, wantAnnual2025: true},
		{name: "person only appears on selected copy", personOnFirstCopy: false, wantCalendarMeetings: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := parquettest.NewBuilder(t).WithRelationshipIndex()
			firstSource := b.AddSourceWithType("first@example.test", "granola")
			secondSource := b.AddSourceWithType("second@example.test", "zoom")
			owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
			person := b.AddParticipant("person@example.test", "example.test", "Person")
			b.AddOwnerParticipant(firstSource, owner)
			b.AddOwnerParticipant(secondSource, owner)
			first := b.AddMessage(parquettest.MessageOpt{
				SourceID: firstSource, MessageType: "meeting_transcript",
				SentAt: time.Date(2025, time.December, 31, 23, 0, 0, 0, time.UTC),
			})
			second := b.AddMessage(parquettest.MessageOpt{
				SourceID: secondSource, MessageType: "meeting_transcript",
				SentAt: time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
			})
			b.AddFrom(first, owner, "Owner")
			if tc.personOnFirstCopy {
				b.AddTo(first, person, "Person")
			}
			b.AddTo(second, person, "Person")
			b.MeetingGroups = fmt.Sprintf(
				"(SELECT %d::BIGINT AS message_id, %d::BIGINT AS group_id UNION ALL SELECT %d, %d)",
				first, first, second, first,
			)
			engine := buildEngine(b)

			calendar, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
				CanonicalID: person, Year: 2026, Timezone: "UTC",
			})
			require.NoError(t, err)
			var calendarMeetings int64
			for _, day := range calendar.Days {
				calendarMeetings += day.Meetings
			}
			assert.Equal(t, tc.wantCalendarMeetings, calendarMeetings)

			var annual2025 *identityindex.AnnualTemperatureSummary
			for index := range calendar.Annual {
				if calendar.Annual[index].Year == 2025 {
					annual2025 = &calendar.Annual[index]
					break
				}
			}
			if tc.wantAnnual2025 {
				require.NotNil(t, annual2025)
				assert.InDelta(t, 1.0, annual2025.Signals.MeetingSignal, 0,
					"the annual score keeps the archive-wide selected copy in its year")
			} else {
				assert.Nil(t, annual2025)
			}
		})
	}
}

func TestRelationshipCalendarUsesSnapshotInstantForLatestLocalDay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	effectiveAt := time.Date(2025, time.December, 31, 23, 30, 0, 0, time.UTC)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "imessage")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	personID := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(sourceID, ownerID)
	messageID := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, ConversationID: 901,
		MessageType: "imessage", ConversationType: "direct_chat", SentAt: effectiveAt,
	})
	b.AddFrom(messageID, personID, "Person")
	b.AddTo(messageID, ownerID, "Owner")
	b.AddConversationParticipant(901, personID)
	b.AddConversationParticipant(901, ownerID)
	engine := buildEngine(b)
	state, err := cachepub.ReadCacheSyncState(engine.AnalyticsDir())
	require.NoError(err)
	state.LastSyncAt = effectiveAt
	state.PublishedAt = effectiveAt.Add(time.Minute)
	stateJSON, err := json.Marshal(state)
	require.NoError(err)
	require.NoError(os.WriteFile(cachepub.CacheStatePath(engine.AnalyticsDir()), stateJSON, 0o600))

	response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
		CanonicalID: personID, Year: 2026, Timezone: relationshipTestTimezoneUTCPlus14,
	})
	require.NoError(err)
	require.Len(response.Days, 1)
	assert.Equal(query.RelationshipCalendarDay{
		Date: "2026-01-01", Received: 1, Chat: 1, Total: 1,
		ModalityMask: identityindex.ModalityChat,
		Level:        identityindex.HeatFirstQuartile,
	}, response.Days[0])
	assert.Equal("2025-12-31", response.EffectiveDate,
		"score years stay pegged to UTC while the calendar uses local days")
}

func TestRelationshipCalendarRejectsMissingAndOwnerPeople(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "gmail")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	personID := b.AddParticipant("person@example.test", "example.test", "Person")
	draftRecipient := b.AddParticipant("draft@example.test", "example.test", "Draft recipient")
	b.AddOwnerParticipant(sourceID, ownerID)
	messageID := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, MessageType: "email",
		SentAt: time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC),
	})
	b.AddFrom(messageID, ownerID, "Owner")
	b.AddTo(messageID, personID, "Person")
	draft := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, MessageType: "email", IsFromMe: true,
		SentAt: time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC),
	})
	b.AddFrom(draft, ownerID, "Owner")
	b.AddTo(draft, draftRecipient, "Draft recipient")
	b.UnsentMessages = fmt.Sprintf("(SELECT %d::BIGINT AS message_id)", draft)
	engine := buildEngine(b)

	for _, canonicalID := range []int64{ownerID, 999_999, draftRecipient} {
		_, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
			CanonicalID: canonicalID, Year: 2026, Timezone: "UTC",
		})
		assert.ErrorIs(err, query.ErrRelationshipPersonNotFound, canonicalID)
	}
}

func TestRelationshipCalendarHandlesExtremeOffsetsDSTFractionalOffsetsAndLeapDays(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "imessage")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	personID := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(sourceID, ownerID)
	addInbound := func(when time.Time) {
		messageID := b.AddMessage(parquettest.MessageOpt{
			SourceID: sourceID, ConversationType: "direct_chat",
			MessageType: "imessage", SentAt: when,
		})
		b.AddFrom(messageID, personID, "Person")
		b.AddTo(messageID, ownerID, "Owner")
	}
	for _, when := range []time.Time{
		time.Date(2024, time.February, 29, 12, 0, 0, 0, time.UTC),
		time.Date(2025, time.December, 31, 10, 30, 0, 0, time.UTC),
		time.Date(2025, time.December, 31, 18, 20, 0, 0, time.UTC),
		time.Date(2026, time.January, 1, 8, 30, 0, 0, time.UTC),
		time.Date(2026, time.March, 8, 7, 30, 0, 0, time.UTC),
		time.Date(2026, time.March, 8, 8, 30, 0, 0, time.UTC),
	} {
		addInbound(when)
	}
	engine := buildEngine(b)

	queryDay := func(year int, timezone, date string) query.RelationshipCalendarDay {
		response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
			CanonicalID: personID, Year: year, Timezone: timezone,
		})
		require.NoError(t, err)
		for _, day := range response.Days {
			if day.Date == date {
				return day
			}
		}
		require.FailNow(t, "calendar date missing", "%s in %s", date, timezone)
		return query.RelationshipCalendarDay{}
	}

	assert.Equal(int64(3), queryDay(2026, relationshipTestTimezoneUTCPlus14, "2026-01-01").Total,
		"UTC+14 reads the preceding UTC-year partition")
	assert.Equal(int64(3), queryDay(2025, "America/Adak", "2025-12-31").Total,
		"UTC-10 reads the following UTC-year partition")
	assert.Equal(int64(2), queryDay(2026, "Asia/Kathmandu", "2026-01-01").Total,
		"fractional UTC offsets preserve local dates")
	assert.Equal(int64(2), queryDay(2026, "America/Chicago", "2026-03-08").Total,
		"both sides of the DST jump stay on the same local day")

	leap, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
		CanonicalID: personID, Year: 2024, Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Len(leap.Days, 366)
	assert.Equal(int64(1), queryDay(2024, "UTC", "2024-02-29").Total)
}

func TestRelationshipCalendarDeduplicatesLinkedAliasEdgesPerMessage(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	sourceID := b.AddSourceWithType("owner@example.test", "gmail")
	ownerID := b.AddParticipant("owner@example.test", "example.test", "Owner")
	primaryID := b.AddParticipant("person@example.test", "example.test", "Person")
	aliasID := b.AddParticipant("person@work.example", "work.example", "Person Work")
	b.LinkCluster(primaryID, aliasID)
	b.AddOwnerParticipant(sourceID, ownerID)
	messageID := b.AddMessage(parquettest.MessageOpt{
		SourceID: sourceID, MessageType: "email",
		SentAt: time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC),
	})
	b.AddFrom(messageID, primaryID, "Person")
	b.AddTo(messageID, ownerID, "Owner")
	b.AddCc(messageID, aliasID, "Person Work")
	engine := buildEngine(b)

	response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{
		CanonicalID: min(primaryID, aliasID), Year: 2026, Timezone: "UTC",
	})
	require.NoError(err)
	for _, day := range response.Days {
		if day.Date == "2026-05-01" {
			assert.Equal(int64(1), day.Total)
			assert.Equal(int64(1), day.Received)
			return
		}
	}
	require.Fail("calendar day missing")
}

func TestRelationshipCalendarAndTimelineReadOnlySubjectAndOwnerRows(t *testing.T) {
	const rosterSize = 4
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "imessage")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	b.AddOwnerParticipant(source, owner)
	members := []int64{owner}
	for i := range rosterSize {
		member := b.AddParticipant(fmt.Sprintf("person-%d@example.test", i), "example.test", "Person")
		members = append(members, member)
	}
	for _, member := range members {
		b.AddConversationParticipant(900, member)
	}
	start := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	const messages = 7 // Owner and subject each send twice, three others once.
	for i := range messages {
		sender := members[i%(rosterSize+1)]
		id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "group_chat",
			MessageType: "imessage", SentAt: start.Add(time.Duration(i) * time.Minute), IsFromMe: sender == owner, SenderID: &sender})
		b.AddFrom(id, sender, "Sender")
		if sender == owner {
			b.AddTo(id, members[1], "Person")
		}
	}
	engine := buildEngine(b)
	// Each message can join at most two roster entries before aggregation,
	// one for the subject and one for the owner.
	const maxActivityRows = 2 * messages
	t.Run("Calendar", func(t *testing.T) {
		profile, err := profileQuery(t, engine, func() error {
			response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: members[1], Year: 2025})
			if err == nil {
				require.NotEmpty(t, response.Days)
				assert.Equal(t, int64(4), response.Days[0].Total)
				assert.Equal(t, int64(2), response.Days[0].Sent)
				assert.Equal(t, int64(2), response.Days[0].Received)
				assert.Equal(t, int64(4), response.Days[0].Chat)
			}
			return err
		})
		require.NoError(t, err)
		require.Positive(t, profile.maxCardinality())
		assert.LessOrEqual(t, profile.maxCardinality(), maxActivityRows)
	})
	t.Run("Timeline", func(t *testing.T) {
		profile, err := profileQuery(t, engine, func() error {
			_, err := engine.RelationshipTimeline(t.Context(), query.RelationshipTimelineRequest{CanonicalID: members[1]})
			return err
		})
		require.NoError(t, err)
		require.Positive(t, profile.maxCardinality())
		assert.LessOrEqual(t, profile.maxCardinality(), maxActivityRows)
	})
}

func TestRelationshipCalendarKeepsSourceNativeOwnerWithoutOwnerParticipants(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("archive@example.test", "imessage")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	subject := b.AddParticipant("person@example.test", "example.test", "Person")
	start := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := range 2 {
		id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, ConversationType: "direct_chat",
			MessageType: "imessage", SentAt: start.AddDate(0, 0, i), IsFromMe: true, SenderID: &owner})
		b.AddFrom(id, owner, "Owner")
		b.AddTo(id, subject, "Person")
	}
	b.AddConversationParticipant(900, owner)
	b.AddConversationParticipant(900, subject)
	engine := buildEngine(b)
	calendar, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: subject, Year: 2025})
	require.NoError(err)
	require.Len(calendar.Days, 2)
	for _, day := range calendar.Days {
		assert.Equal(int64(1), day.Sent)
		assert.Equal(int64(1), day.Total)
	}
}

func TestRelationshipCalendarCivilDateTransitions(t *testing.T) {
	for _, tc := range []struct {
		name, zone, activity, bucket, cutoff, skipped string
	}{
		{"skipped midnight", "America/Santiago", "2026-09-06T04:30:00Z", "2026-09-06", "2026-09-08T12:00:00Z", ""},
		{"repeated midnight Havana", "America/Havana", "2026-11-01T05:30:00Z", "2026-11-01", "2026-11-03T12:00:00Z", ""},
		{"repeated midnight St Johns", "America/St_Johns", "2010-11-07T02:30:00Z", "2010-11-07", "2010-11-09T12:00:00Z", ""},
		{"skipped date", "Pacific/Apia", "2011-12-30T10:30:00Z", "2011-12-31", "2011-12-31T09:00:00Z", "2011-12-30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activity, err := time.Parse(time.RFC3339, tc.activity)
			require.NoError(t, err)
			cutoff, err := time.Parse(time.RFC3339, tc.cutoff)
			require.NoError(t, err)
			location, err := time.LoadLocation(tc.zone)
			require.NoError(t, err)
			b := parquettest.NewBuilder(t).WithRelationshipIndex()
			source := b.AddSourceWithType("owner@example.test", "imessage")
			owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
			person := b.AddParticipant("person@example.test", "example.test", "Person")
			b.AddOwnerParticipant(source, owner)
			for _, when := range []time.Time{activity, cutoff} {
				id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, MessageType: "imessage", ConversationType: "direct_chat", SentAt: when})
				b.AddFrom(id, person, "Person")
				b.AddTo(id, owner, "Owner")
			}
			b.AddConversationParticipant(900, person)
			b.AddConversationParticipant(900, owner)
			engine := buildEngine(b)
			response, err := engine.RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: person, Year: activity.In(location).Year(), Timezone: tc.zone})
			require.NoError(t, err)
			last := cutoff.In(location).Format(time.DateOnly)
			first := time.Date(activity.In(location).Year(), time.January, 1, 0, 0, 0, 0, time.UTC)
			require.NotEmpty(t, response.Days)
			assert.Equal(t, last, response.Days[len(response.Days)-1].Date)
			byDate := make(map[string]query.RelationshipCalendarDay, len(response.Days))
			for index, day := range response.Days {
				assert.Equal(t, first.AddDate(0, 0, index).Format(time.DateOnly), day.Date)
				byDate[day.Date] = day
			}
			wantTotal := int64(1)
			if tc.skipped != "" {
				wantTotal = 2
			}
			assert.Equal(t, wantTotal, byDate[tc.bucket].Total)
			if tc.skipped != "" {
				day, ok := byDate[tc.skipped]
				require.True(t, ok)
				assert.Equal(t, query.RelationshipCalendarDay{Date: tc.skipped, Level: identityindex.HeatNone}, day)
			}
		})
	}
}

func TestRelationshipCalendarStopsAtLocalDateDuringMidnightRollback(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "imessage")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	person := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(source, owner)
	id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, MessageType: "imessage", ConversationType: "direct_chat", SentAt: time.Date(2010, time.November, 7, 2, 31, 0, 0, time.UTC)})
	b.AddFrom(id, person, "Person")
	b.AddTo(id, owner, "Owner")
	b.AddConversationParticipant(900, person)
	b.AddConversationParticipant(900, owner)
	response, err := buildEngine(b).RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: person, Year: 2010, Timezone: "America/St_Johns"})
	require.NoError(t, err)
	require.NotEmpty(t, response.Days)
	assert.Equal(t, "2010-11-06", response.Days[len(response.Days)-1].Date)
}

func TestRelationshipCalendarIncludesActivityBeforeMidnightRollback(t *testing.T) {
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "imessage")
	owner := b.AddParticipant("owner@example.test", "example.test", "Owner")
	person := b.AddParticipant("person@example.test", "example.test", "Person")
	b.AddOwnerParticipant(source, owner)
	for _, when := range []time.Time{
		time.Date(2010, time.November, 7, 2, 30, 30, 0, time.UTC),
		time.Date(2010, time.November, 7, 2, 31, 0, 0, time.UTC),
	} {
		id := b.AddMessage(parquettest.MessageOpt{SourceID: source, ConversationID: 900, MessageType: "imessage", ConversationType: "direct_chat", SentAt: when})
		b.AddFrom(id, person, "Person")
		b.AddTo(id, owner, "Owner")
	}
	b.AddConversationParticipant(900, person)
	b.AddConversationParticipant(900, owner)
	response, err := buildEngine(b).RelationshipCalendar(t.Context(), query.RelationshipCalendarRequest{CanonicalID: person, Year: 2010, Timezone: "America/St_Johns"})
	require.NoError(t, err)
	require.NotEmpty(t, response.Days)
	last := response.Days[len(response.Days)-1]
	assert.Equal(t, "2010-11-07", last.Date)
	assert.Equal(t, int64(1), last.Total)
}

func TestRelationshipCalendarSkipsUnrelatedMidnightEvents(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	src := b.AddSource("owner@example.com")
	owner := b.AddParticipant("owner@example.com", "example.com", "Owner")
	b.AddOwnerParticipant(src, owner)
	pat := b.AddParticipant("pat@example.com", "example.com", "Pat")
	sam := b.AddParticipant("sam@example.com", "example.com", "Sam")
	for i, person := range []int64{pat, sam} {
		id := b.AddMessage(parquettest.MessageOpt{SourceID: src, MessageType: "calendar_event", SentAt: time.Date(2026, 7, 11, 9-i*9, 0, 0, 0, time.UTC)})
		b.AddFrom(id, owner, "Owner")
		b.AddTo(id, person, "")
	}
	dir, cleanup := b.Build()
	t.Cleanup(cleanup)
	st := liveExploreFixture(t).store
	state, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(t, err)
	state.ConversationPolicyRevision, err = st.ConversationPolicyRevision(t.Context())
	require.NoError(t, err)
	parquettest.WritePolicyCacheState(t, dir, state)
	engine, err := Open(t.Context(), dir, "", st.DB(), query.DuckDBOptions{PolicyStore: st})
	require.NoError(t, err)
	t.Cleanup(func() { _ = engine.Close() })
	// Pat's timed meeting needs no all-day lookup, even if Sam's does.
	_, err = st.DB().ExecContext(t.Context(), "DROP TABLE calendar_events")
	require.NoError(t, err)
	days, err := engine.relationshipCalendarDays(t.Context(), query.RelationshipCalendarRequest{CanonicalID: pat, Year: 2026, Timezone: "America/Chicago"}, time.FixedZone("CDT", -5*3600), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	var meetings int64
	for _, day := range days {
		meetings += day.Meetings
	}
	require.Equal(t, int64(1), meetings)
}
