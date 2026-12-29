package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/meetinglink"
)

func TestListPersonRecentMeetingsContextIncludesRecurringSeriesAndParticipated(t *testing.T) {
	st := openTestStore(t)
	ctx := t.Context()

	src, err := st.GetOrCreateSourceContext(ctx, "gcal", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-meet-1", "Meetings")
	require.NoError(t, err)
	partID, err := st.EnsureParticipantContext(ctx, "carol@example.com", "Carol", "example.com")
	require.NoError(t, err)

	tParticipated := time.Date(2026, 6, 10, 15, 0, 0, 0, time.UTC)
	tSingle := time.Date(2026, 6, 12, 16, 0, 0, 0, time.UTC)
	tSeriesStart := time.Date(2024, 1, 1, 14, 0, 0, 0, time.UTC)

	// Participated meeting_transcript message.
	var meetingMsgID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'meet-1', 'meeting_transcript', ?, 'Design Review', ?)
		RETURNING id`), src.ID, convID, partID, tParticipated).Scan(&meetingMsgID)
	require.NoError(t, err)

	// Single invited calendar event.
	var singleEvtID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-1', 'calendar_event', 'Q3 Kickoff', ?)
		RETURNING id`), src.ID, convID, tSingle).Scan(&singleEvtID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash1', 'pevt-1', 'single', 'confirmed', ?, ?, 'UTC', 'UTC')`),
		singleEvtID, tSingle, tSingle.Add(time.Hour))
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'Carol@Example.com', 'Carol', 'attendee', 'accepted')`), singleEvtID)
	require.NoError(t, err)

	// Recurring weekly series whose master start_at is 2+ years before the window.
	var seriesEvtID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-series', 'calendar_event', 'Weekly 1:1', ?)
		RETURNING id`), src.ID, convID, tSeriesStart).Scan(&seriesEvtID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone, recurrence_json)
		VALUES (?, 1, 'hash-series', 'pseries-1', 'series', 'confirmed', ?, ?, 'UTC', 'UTC', '["RRULE:FREQ=WEEKLY"]')`),
		seriesEvtID, tSeriesStart, tSeriesStart.Add(30*time.Minute))
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'carol@example.com', 'Carol', 'attendee', 'accepted')`), seriesEvtID)
	require.NoError(t, err)

	// Cancelled recurring series with a confirmed exception must stay excluded.
	var cancelledSeriesID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-cancelled-series', 'calendar_event', 'Cancelled Series', ?)
		RETURNING id`), src.ID, convID, tSeriesStart).Scan(&cancelledSeriesID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone, recurrence_json)
		VALUES (?, 1, 'hash-cs', 'pseries-cancelled', 'series', 'cancelled', ?, ?, 'UTC', 'UTC', '["RRULE:FREQ=WEEKLY"]')`),
		cancelledSeriesID, tSeriesStart, tSeriesStart.Add(30*time.Minute))
	require.NoError(t, err)
	var excEvtID int64
	tExc := time.Date(2026, 6, 14, 14, 0, 0, 0, time.UTC)
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-cancelled-exc', 'calendar_event', 'Edited Occurrence of Cancelled Series', ?)
		RETURNING id`), src.ID, convID, tExc).Scan(&excEvtID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, series_provider_id, kind, original_start_at, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash-exc', 'pseries-cancelled_20260614T140000Z', 'pseries-cancelled', 'exception', ?, 'confirmed', ?, ?, 'UTC', 'UTC')`),
		excEvtID, tExc, tExc, tExc.Add(30*time.Minute))
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'carol@example.com', 'Carol', 'attendee', 'accepted')`), excEvtID)
	require.NoError(t, err)

	// Cancelled standalone event newer than valid meetings must not consume limit slots.
	var cancelledSingleID int64
	tCancelSingle := time.Date(2026, 6, 15, 20, 0, 0, 0, time.UTC)
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-cancel-single', 'calendar_event', 'Cancelled Standup', ?)
		RETURNING id`), src.ID, convID, tCancelSingle).Scan(&cancelledSingleID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash-cancel', 'pcancel-1', 'single', 'cancelled', ?, ?, 'UTC', 'UTC')`),
		cancelledSingleID, tCancelSingle, tCancelSingle.Add(30*time.Minute))
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'carol@example.com', 'Carol', 'attendee', 'accepted')`), cancelledSingleID)
	require.NoError(t, err)

	from := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 15, 23, 59, 59, 0, time.UTC)
	res, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"carol@example.com"}, from, to, 5)
	require.NoError(t, err)
	assert.False(t, res.Truncated)

	// Expect: Weekly 1:1 on June 15 (occurrence-specific ref), Q3 Kickoff on June 12,
	// Design Review on June 10, Weekly 1:1 on June 8 & June 1. Both cancelled entries excluded.
	require.Len(t, res.Items, 5)
	assert.Equal(t, "Weekly 1:1", res.Items[0].Title)
	assert.Contains(t, res.Items[0].Ref, "@", "recurring occurrence must preserve occurrence-specific ref")
	assert.Equal(t, time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC), res.Items[0].Start)
	assert.True(t, res.Items[0].Invited)
	assert.Equal(t, "Q3 Kickoff", res.Items[1].Title)
	assert.True(t, res.Items[1].Invited)
	assert.Equal(t, "Design Review", res.Items[2].Title)
	assert.True(t, res.Items[2].Participated)
	require.NotNil(t, res.LastInvitedAt)
	assert.Equal(t, time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC), *res.LastInvitedAt)
	require.NotNil(t, res.LastMetAt)
	assert.Equal(t, tParticipated, *res.LastMetAt)

	// Capping combined history at 2 drops Design Review (June 10) from Items,
	// but LastMetAt must still report it instead of turning nil.
	capped, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"carol@example.com"}, from, to, 2)
	require.NoError(t, err)
	assert.True(t, capped.Truncated)
	require.Len(t, capped.Items, 2)
	assert.True(t, capped.Items[0].Invited)
	assert.True(t, capped.Items[1].Invited)
	require.NotNil(t, capped.LastMetAt, "newer invitations must not erase LastMetAt")
	assert.Equal(t, tParticipated, *capped.LastMetAt)
	require.NotNil(t, capped.LastInvitedAt)
	assert.Equal(t, time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC), *capped.LastInvitedAt)

	// Reverse direction: newer participated meetings displacing an older invitation
	// must still preserve LastInvitedAt.
	tNewerMeet := time.Date(2026, 6, 15, 21, 0, 0, 0, time.UTC)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'meet-newer', 'meeting_transcript', ?, 'Late Sync', ?)`), src.ID, convID, partID, tNewerMeet)
	require.NoError(t, err)
	revCapped, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"carol@example.com"}, from, to, 1)
	require.NoError(t, err)
	assert.True(t, revCapped.Truncated)
	require.Len(t, revCapped.Items, 1)
	assert.True(t, revCapped.Items[0].Participated)
	require.NotNil(t, revCapped.LastMetAt)
	assert.Equal(t, tNewerMeet, *revCapped.LastMetAt)
	require.NotNil(t, revCapped.LastInvitedAt, "newer participated meeting must not erase LastInvitedAt")
	assert.Equal(t, time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC), *revCapped.LastInvitedAt)

	// Linking Design Review (participated) to Q3 Kickoff (invited) must coalesce
	// them into one entry before counting and capping (5 -> 4 unique meetings,
	// freeing a slot instead of double-counting).
	_, err = st.DecideMeetingLinkContext(ctx,
		meetinglink.Ref{Kind: "evt", MessageID: singleEvtID},
		meetinglink.Ref{Kind: "msg", MessageID: meetingMsgID},
		"link",
	)
	require.NoError(t, err)
	linkedRes, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"carol@example.com"}, from, to, 5)
	require.NoError(t, err)
	assert.False(t, linkedRes.Truncated)
	// 6 raw meetings (Late Sync, June 15 1:1, Q3 Kickoff, Design Review, June 8 1:1, June 1 1:1)
	// coalesce to 5 unique meetings so limit=5 fits without truncation!
	require.Len(t, linkedRes.Items, 5)
	var foundCoalesced bool
	for _, item := range linkedRes.Items {
		assert.NotEqual(t, "Q3 Kickoff", item.Title, "linked calendar invite must coalesce into its participated transcript")
		if item.Title == "Design Review" {
			foundCoalesced = true
			assert.True(t, item.Participated)
			assert.True(t, item.Invited)
		}
	}
	assert.True(t, foundCoalesced)

	// Edited recurring occurrence (exception row overriding June 8 occurrence,
	// emitted as evt:<seriesID>@20260608T140000Z) linked to a transcript must
	// also coalesce into one meeting.
	tOrigJune8 := time.Date(2026, 6, 8, 14, 0, 0, 0, time.UTC)
	tMovedJune8 := time.Date(2026, 6, 8, 16, 0, 0, 0, time.UTC)
	var editedExcID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-series-exc-june8', 'calendar_event', 'Weekly 1:1 (Moved)', ?)
		RETURNING id`), src.ID, convID, tMovedJune8).Scan(&editedExcID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, series_provider_id, kind, original_start_at, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash-exc-j8', 'pseries-1_20260608T140000Z', 'pseries-1', 'exception', ?, 'confirmed', ?, ?, 'UTC', 'UTC')`),
		editedExcID, tOrigJune8, tMovedJune8, tMovedJune8.Add(30*time.Minute))
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'carol@example.com', 'Carol', 'attendee', 'accepted')`), editedExcID)
	require.NoError(t, err)
	var june8TranscriptID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'meet-june8', 'meeting_transcript', ?, 'June 8 Transcript', ?)
		RETURNING id`), src.ID, convID, partID, tMovedJune8.Add(5*time.Minute)).Scan(&june8TranscriptID)
	require.NoError(t, err)
	occRef, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20260608T140000Z", seriesEvtID))
	require.NoError(t, err)
	_, err = st.DecideMeetingLinkContext(ctx, occRef, meetinglink.Ref{Kind: "msg", MessageID: june8TranscriptID}, "link")
	require.NoError(t, err)

	editedRes, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"carol@example.com"}, from, to, 10)
	require.NoError(t, err)
	assert.False(t, editedRes.Truncated)
	require.Len(t, editedRes.Items, 5, "edited recurring occurrence must coalesce with its linked transcript")
	var foundJune8 bool
	for _, item := range editedRes.Items {
		assert.NotEqual(t, "Weekly 1:1 (Moved)", item.Title)
		if item.Title == "June 8 Transcript" {
			foundJune8 = true
			assert.True(t, item.Participated)
			assert.True(t, item.Invited)
		}
	}
	assert.True(t, foundJune8)
}

func TestListPersonRecentMeetingsContextMultiDayOverlapAndBudgetOverflow(t *testing.T) {
	origSeries := personCardCalendarSeriesBudget
	origExc := personCardCalendarExceptionBudget
	t.Cleanup(func() {
		personCardCalendarSeriesBudget = origSeries
		personCardCalendarExceptionBudget = origExc
	})

	st := openTestStore(t)
	ctx := t.Context()

	src, err := st.GetOrCreateSourceContext(ctx, "gcal", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-meet-2", "Calendar")
	require.NoError(t, err)
	partID, err := st.EnsureParticipantContext(ctx, "dana@example.com", "Dana", "example.com")
	require.NoError(t, err)

	from := time.Date(2026, 6, 10, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 6, 20, 23, 59, 59, 0, time.UTC)

	// Multi-day standalone event starting 5 days before the window (>28h margin)
	// and ending inside the window must be included.
	multiStart := time.Date(2026, 6, 5, 9, 0, 0, 0, time.UTC)
	multiEnd := time.Date(2026, 6, 12, 17, 0, 0, 0, time.UTC)
	var multiID int64
	err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'evt-multiday', 'calendar_event', 'Annual Offsite', ?)
		RETURNING id`), src.ID, convID, multiStart).Scan(&multiID)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_events
			(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone)
		VALUES (?, 1, 'hash-multi', 'pmulti-1', 'single', 'confirmed', ?, ?, 'UTC', 'UTC')`),
		multiID, multiStart, multiEnd)
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
		VALUES (?, 0, 'dana@example.com', 'Dana', 'attendee', 'accepted')`), multiID)
	require.NoError(t, err)

	// Participated transcript inside window must survive calendar budget overflow.
	tMet := time.Date(2026, 6, 15, 10, 0, 0, 0, time.UTC)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'meet-dana', 'meeting_transcript', ?, '1:1 Notes', ?)`), src.ID, convID, partID, tMet)
	require.NoError(t, err)

	res, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"dana@example.com"}, from, to, 10)
	require.NoError(t, err)
	assert.False(t, res.Truncated)
	require.Len(t, res.Items, 2)
	assert.Equal(t, "1:1 Notes", res.Items[0].Title)
	assert.Equal(t, "Annual Offsite", res.Items[1].Title)
	require.NotNil(t, res.LastInvitedAt)
	assert.Equal(t, multiStart, *res.LastInvitedAt)

	// Two overlapping series with budget=1 must report Truncated=true and fail
	// closed on invited occurrences while keeping participated meetings intact.
	for i, pid := range []string{"ps-1", "ps-2"} {
		sStart := time.Date(2025, 1, 1+i, 10, 0, 0, 0, time.UTC)
		var sid int64
		err = st.db.QueryRowContext(ctx, st.dialect.Rebind(`
			INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
			VALUES (?, ?, ?, 'calendar_event', 'Recurring', ?)
			RETURNING id`), src.ID, convID, "evt-"+pid, sStart).Scan(&sid)
		require.NoError(t, err)
		_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
			INSERT INTO calendar_events
				(message_id, projection_version, content_hash, provider_event_id, kind, status, start_at, end_at, event_time_zone, calendar_time_zone, recurrence_json)
			VALUES (?, 1, ?, ?, 'series', 'confirmed', ?, ?, 'UTC', 'UTC', '["RRULE:FREQ=WEEKLY"]')`),
			sid, "hash-"+pid, pid, sStart, sStart.Add(time.Hour))
		require.NoError(t, err)
		_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
			INSERT INTO calendar_event_attendees (message_id, ordinal, email, display_name, role, rsvp)
			VALUES (?, 0, 'dana@example.com', 'Dana', 'attendee', 'accepted')`), sid)
		require.NoError(t, err)
	}
	personCardCalendarSeriesBudget = 1
	overflow, err := st.ListPersonRecentMeetingsContext(ctx, []int64{partID}, []string{"dana@example.com"}, from, to, 10)
	require.NoError(t, err)
	assert.True(t, overflow.Truncated)
	require.Len(t, overflow.Items, 1)
	assert.True(t, overflow.Items[0].Participated)
	assert.Nil(t, overflow.LastInvitedAt)
}

func TestResolveEmailMatchesContextCombinesCuratedObservedAndLinkedClusters(t *testing.T) {
	st := openTestStore(t)
	ctx := t.Context()

	// 1. Saved contact on person A + archived participant bound to person B -> ambiguous [A, B].
	partA, err := st.EnsureParticipantContext(ctx, "a-primary@example.com", "Person A", "example.com")
	require.NoError(t, err)
	personA, _, err := st.CreatePersonFromParticipantContext(ctx, partA)
	require.NoError(t, err)
	partB, err := st.EnsureParticipantContext(ctx, "conflict@example.com", "Person B", "example.com")
	require.NoError(t, err)
	personB, _, err := st.CreatePersonFromParticipantContext(ctx, partB)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, personA.ID, PersonContactPointInput{
		AddressKind:   ContactAddressEmail,
		OriginalValue: "conflict@example.com",
		Envelope:      ValueEnvelopeInput{Source: ProvenanceUser},
	})
	require.NoError(t, err)

	conflict, err := st.ResolveEmailMatchesContext(ctx, "conflict@example.com")
	require.NoError(t, err)
	assert.Equal(t, []int64{personA.ID, personB.ID}, conflict.PersonIDs)
	assert.Empty(t, conflict.ParticipantIDs)
	require.Len(t, conflict.Candidates, 2)

	// 2. Saved contact on person C + redundant unbound participant -> unique C.
	partC, err := st.EnsureParticipantContext(ctx, "c-primary@example.com", "Person C", "example.com")
	require.NoError(t, err)
	personC, _, err := st.CreatePersonFromParticipantContext(ctx, partC)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, personC.ID, PersonContactPointInput{
		AddressKind:   ContactAddressEmail,
		OriginalValue: "redundant@example.com",
		Envelope:      ValueEnvelopeInput{Source: ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.EnsureParticipantContext(ctx, "redundant@example.com", "Unbound", "example.com")
	require.NoError(t, err)

	unique, err := st.ResolveEmailMatchesContext(ctx, "redundant@example.com")
	require.NoError(t, err)
	assert.Equal(t, []int64{personC.ID}, unique.PersonIDs)
	assert.Empty(t, unique.ParticipantIDs)

	// 3. Two linked unbound participants -> single representative participant ID.
	l1, err := st.EnsureParticipantContext(ctx, "linked-obs@example.com", "Linked One", "example.com")
	require.NoError(t, err)
	l2, err := st.EnsureParticipantContext(ctx, "linked-other@example.com", "Linked Two", "example.com")
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value, is_primary)
		VALUES (?, 'email', 'Linked-Obs@Example.com', FALSE)`), l2)
	require.NoError(t, err)
	_, err = st.LinkParticipants(l1, l2)
	require.NoError(t, err)

	linked, err := st.ResolveEmailMatchesContext(ctx, "linked-obs@example.com")
	require.NoError(t, err)
	assert.Empty(t, linked.PersonIDs)
	assert.Equal(t, []int64{min(l1, l2)}, linked.ParticipantIDs)

	// 4. Two unrelated unbound participants -> ambiguous participant candidates.
	u1, err := st.EnsureParticipantContext(ctx, "unlinked-obs@example.com", "Unlinked One", "example.com")
	require.NoError(t, err)
	u2, err := st.EnsureParticipantContext(ctx, "unlinked-other@example.com", "Unlinked Two", "example.com")
	require.NoError(t, err)
	_, err = st.db.ExecContext(ctx, st.dialect.Rebind(`
		INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value, is_primary)
		VALUES (?, 'email', 'Unlinked-Obs@Example.com', FALSE)`), u2)
	require.NoError(t, err)

	unlinked, err := st.ResolveEmailMatchesContext(ctx, "unlinked-obs@example.com")
	require.NoError(t, err)
	assert.Empty(t, unlinked.PersonIDs)
	assert.Equal(t, []int64{u1, u2}, unlinked.ParticipantIDs)
	require.Len(t, unlinked.Candidates, 2)
	assert.Equal(t, u1, unlinked.Candidates[0].ParticipantID)
	assert.Equal(t, u2, unlinked.Candidates[1].ParticipantID)

	// 5. Observed contact detail in participant_contact_observations resolves too.
	obsPart, err := st.EnsureParticipantContext(ctx, "obs-handle@matrix.example", "Obs Matrix", "matrix.example")
	require.NoError(t, err)
	obsPerson, _, err := st.CreatePersonFromParticipantContext(ctx, obsPart)
	require.NoError(t, err)
	_, err = st.RecordContactObservationContext(ctx, obsPart, ParticipantContactObservationInput{
		AddressKind:   ContactAddressEmail,
		OriginalValue: "Observed-Only-Detail@Example.com",
		Envelope:      ValueEnvelopeInput{Source: ProvenanceArchiveObservation},
	})
	require.NoError(t, err)

	obsMatch, err := st.ResolveEmailMatchesContext(ctx, "observed-only-detail@example.com")
	require.NoError(t, err)
	assert.Equal(t, []int64{obsPerson.ID}, obsMatch.PersonIDs)

	// 6. Service-formatted saved contact (e.g. Matrix keeping case) resolves too.
	svcPart, err := st.EnsureParticipantContext(ctx, "svc-primary@example.com", "Svc User", "example.com")
	require.NoError(t, err)
	svcPerson, _, err := st.CreatePersonFromParticipantContext(ctx, svcPart)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, svcPerson.ID, PersonContactPointInput{
		AddressKind:   ContactAddressEmail,
		ServiceSlug:   new("matrix"),
		ScopeKind:     new("server"),
		ScopeValue:    new("matrix.example.com"),
		OriginalValue: "MixedCase.Matrix@Example.com",
		Envelope:      ValueEnvelopeInput{Source: ProvenanceUser},
	})
	require.NoError(t, err)

	svcMatch, err := st.ResolveEmailMatchesContext(ctx, "mixedcase.matrix@example.com")
	require.NoError(t, err)
	assert.Equal(t, []int64{svcPerson.ID}, svcMatch.PersonIDs)
}

func TestPersonRecentMeetingsDistinctBeforeLimit(t *testing.T) {
	f := newMeetingQueryFixture(t)
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	review := start.Add(24 * time.Hour)
	f.persistMeeting(t, f.sourceOne, "visit", "Site visit", &start, "{}")
	a := f.persistMeeting(t, f.sourceOne, "notes", "Review notes", &review, "{}")
	b := f.persistMeeting(t, f.sourceOne, "recording", "Review recording", &review, "{}")
	_, err := f.store.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: a}, meetinglink.Ref{Kind: "msg", MessageID: b}, "link")
	require.NoError(t, err)
	page, err := f.store.ListPersonRecentMeetingsContext(t.Context(), []int64{f.attendee}, nil, start.Add(-time.Hour), review.Add(time.Hour), 2)
	require.NoError(t, err)
	assert.False(t, page.Truncated)
	require.Len(t, page.Items, 2)
	assert.Equal(t, "Site visit", page.Items[1].Title)
}

func TestPersonRecentMeetingsLinkedInvitations(t *testing.T) {
	st := openTestStore(t)
	const raw = `{"id":"review","start":{"dateTime":"2026-01-02T10:00:00Z"},"end":{"dateTime":"2026-01-02T11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`
	_, a := calendarFixture(t, st, "a", raw, "a@example.org")
	_, b := calendarFixture(t, st, "b", raw, "b@example.org")
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: a}, meetinglink.Ref{Kind: "evt", MessageID: b}, "link")
	require.NoError(t, err)
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	page, err := st.ListPersonRecentMeetingsContext(t.Context(), nil, []string{"guest@example.org"}, start, start.Add(24*time.Hour), 2)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
	assert.False(t, page.Truncated)
}

func TestPersonRecentMeetingsTokyoAllDay(t *testing.T) {
	st := openTestStore(t)
	calendarFixture(t, st, "tokyo", `{"id":"tokyo","start":{"date":"2026-06-01","timeZone":"Asia/Tokyo"},"end":{"date":"2026-06-02","timeZone":"Asia/Tokyo"},"attendees":[{"email":"guest@example.org"}]}`)
	date := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	page, err := st.ListPersonRecentMeetingsContext(t.Context(), nil, []string{"guest@example.org"}, date.Add(-24*time.Hour), date.Add(24*time.Hour), 2)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, date, page.Items[0].Start)
	assert.Equal(t, &date, page.LastInvitedAt)
}

func TestPersonRecentMeetingsNewestLinkedInvitation(t *testing.T) {
	st := openTestStore(t)
	var ids []int64
	for day := 1; day <= 3; day++ {
		raw := fmt.Sprintf(`{"id":"day%[1]d","start":{"dateTime":"2026-01-0%[1]dT10:00:00Z"},"end":{"dateTime":"2026-01-0%[1]dT11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`, day)
		_, id := calendarFixture(t, st, fmt.Sprintf("day%d", day), raw)
		ids = append(ids, id)
	}
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: ids[0]}, meetinglink.Ref{Kind: "evt", MessageID: ids[2]}, "link")
	require.NoError(t, err)
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	page, err := st.ListPersonRecentMeetingsContext(t.Context(), nil, []string{"guest@example.org"}, start.Add(-time.Hour), start.AddDate(0, 0, 3), 2)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.False(t, page.Truncated)
	assert.Equal(t, start.AddDate(0, 0, 2), page.Items[0].Start)
	assert.Equal(t, start.AddDate(0, 0, 1), page.Items[1].Start)
}

func TestPersonRecentMeetingsBoundLinkCandidates(t *testing.T) {
	f := newMeetingQueryFixture(t)
	start := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	old := f.persistMeeting(t, f.sourceOne, "old", "Old transcript", &start, "{}")
	calendarFixture(t, f.store, "daily", `{"id":"daily","start":{"dateTime":"2027-01-02T10:00:00Z","timeZone":"UTC"},"end":{"dateTime":"2027-01-02T11:00:00Z","timeZone":"UTC"},"recurrence":["RRULE:FREQ=DAILY;COUNT=2"],"attendees":[{"email":"guest@example.org"}]}`)
	_, latest := calendarFixture(t, f.store, "latest", `{"id":"latest","start":{"dateTime":"2027-12-01T10:00:00Z"},"end":{"dateTime":"2027-12-01T11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`)
	_, err := f.store.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: old}, meetinglink.Ref{Kind: "evt", MessageID: latest}, "link")
	require.NoError(t, err)
	const candidateLimit = 3
	candidates := 0
	coalesce := func(ctx context.Context, meetings []PersonMeetingSummary) ([]PersonMeetingSummary, bool, error) {
		candidates += len(meetings)
		return f.store.coalescePersonMeetings(ctx, meetings)
	}
	page, err := f.store.listPersonRecentMeetings(t.Context(), []int64{f.attendee}, []string{"guest@example.org"}, start.Add(-time.Hour), start.AddDate(1, 0, 0), 1, candidateLimit, coalesce)
	require.NoError(t, err)
	assert.Equal(t, candidateLimit, candidates)
	require.Len(t, page.Items, 1)
	assert.Equal(t, start.AddDate(0, 11, 0), page.Items[0].Start)
	assert.Equal(t, &start, page.LastMetAt)
	assert.True(t, page.Truncated)
}

func TestPersonRecentMeetingsCombinedKeepsNewestStart(t *testing.T) {
	f := newMeetingQueryFixture(t)
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	notes := f.persistMeeting(t, f.sourceOne, "notes", "Transcript", &start, "{}")
	_, invite := calendarFixture(t, f.store, "invite", `{"id":"invite","start":{"dateTime":"2026-01-03T10:00:00Z"},"end":{"dateTime":"2026-01-03T11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`)
	calendarFixture(t, f.store, "other", `{"id":"other","start":{"dateTime":"2026-01-02T10:00:00Z"},"end":{"dateTime":"2026-01-02T11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`)
	_, err := f.store.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: notes}, meetinglink.Ref{Kind: "evt", MessageID: invite}, "link")
	require.NoError(t, err)
	page, err := f.store.ListPersonRecentMeetingsContext(t.Context(), []int64{f.attendee}, []string{"guest@example.org"}, start.Add(-time.Hour), start.AddDate(0, 0, 3), 1)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	assert.Equal(t, fmt.Sprintf("meeting:%d", notes), page.Items[0].Ref)
	assert.Equal(t, start.AddDate(0, 0, 2), page.Items[0].Start)
}

type countingSQLReader struct {
	SQLReader

	reads *int
}

func (r countingSQLReader) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	*r.reads++
	return r.SQLReader.QueryContext(ctx, query, args...)
}

func (r countingSQLReader) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	*r.reads++
	return r.SQLReader.QueryRowContext(ctx, query, args...)
}

func TestPersonRecentMeetingsUnrelatedInvitationsAddNoLinkReads(t *testing.T) {
	st := openTestStore(t)
	start := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	added := 0
	readsWith := func(invitations int) int {
		for ; added < invitations; added++ {
			day := start.AddDate(0, 0, added).Format(time.DateOnly)
			calendarFixture(t, st, day, fmt.Sprintf(`{"id":"e%[1]d","iCalUID":"e%[1]d@example.org","start":{"dateTime":"%[2]sT10:00:00Z"},"end":{"dateTime":"%[2]sT11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`, added, day))
		}
		reads := 0
		ctx := WithReadSnapshotReaderContext(t.Context(), st.db.DB, countingSQLReader{SQLReader: st.db.DB, reads: &reads})
		page, err := st.ListPersonRecentMeetingsContext(ctx, nil, []string{"guest@example.org"}, start.Add(-time.Hour), start.AddDate(0, 1, 0), 50)
		require.NoError(t, err)
		require.Len(t, page.Items, invitations)
		return reads
	}
	assert.Equal(t, readsWith(2), readsWith(10))
}

func TestPersonRecentMeetingsAutomaticCopies(t *testing.T) {
	st := openTestStore(t)
	const raw = `{"id":"review","iCalUID":"review@example.org","start":{"dateTime":"2026-01-02T10:00:00Z"},"end":{"dateTime":"2026-01-02T11:00:00Z"},"attendees":[{"email":"guest@example.org"}]}`
	calendarFixture(t, st, "a", raw, "a@example.org")
	calendarFixture(t, st, "b", raw, "b@example.org")
	start := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	page, err := st.ListPersonRecentMeetingsContext(t.Context(), nil, []string{"guest@example.org"}, start, start.Add(24*time.Hour), 2)
	require.NoError(t, err)
	assert.Len(t, page.Items, 1)
}
