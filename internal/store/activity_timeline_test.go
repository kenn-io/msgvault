package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestTimelineStoreBurstsScopeAndResolution(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	alice := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	aliceTwo := f.EnsureParticipant("alice.b@example.test", "Alice", "example.test")
	bob := f.EnsureParticipant("bob@example.test", "Bob", "example.test")

	alicePerson, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	_, _, err = f.Store.CreatePersonFromParticipant(aliceTwo)
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.test", "manual"))

	second, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(second.ID, "other@example.test", "manual"))
	otherOwner := f.EnsureParticipant("other@example.test", "Other", "example.test")

	day := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)
	convA, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "thread-a", "Q4 Budget")
	require.NoError(err)
	convB, err := f.Store.EnsureConversation(t.Context(), second.ID, "thread-b", "Private Thread")
	require.NoError(err)

	insertEmail := func(sourceID, convID int64, key, subject, snippet string, from, to int64, outbound bool, at time.Time) int64 {
		m := f.NewMessage().WithSourceMessageID(key).WithSubject(subject).WithSentAt(at).Build()
		m.SourceID, m.ConversationID, m.IsFromMe = sourceID, convID, outbound
		m.SenderID = sql.NullInt64{Int64: from, Valid: true}
		m.Snippet = sql.NullString{String: snippet, Valid: true}
		id, err := f.Store.UpsertMessage(m)
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(id, "from", []int64{from}, nil))
		require.NoError(f.Store.ReplaceMessageRecipients(id, "to", []int64{to}, nil))
		return id
	}

	id1 := insertEmail(f.Source.ID, convA, "m-1", "Q4 Budget", "Draft attached", alice, owner, false, day)
	id2 := insertEmail(f.Source.ID, convA, "m-2", "Re: Q4 Budget", "Looks good", owner, alice, true, day.Add(30*time.Minute))
	_ = insertEmail(second.ID, convB, "m-3", "Private Thread", "Top secret", bob, otherOwner, false, day.Add(time.Hour))

	projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	// Owner sees both bursts grouped by conversation x local_date.
	page, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", Limit: 20,
	})
	require.NoError(err)
	assert.False(page.Truncated)
	require.Len(page.Bursts, 2)
	assert.Equal(1, page.Bursts[0].Inbound)
	assert.Equal(1, page.Bursts[0].Outbound)
	assert.Equal(id2, page.Bursts[0].AnchorMessageID)
	assert.Equal("Looks good", page.Bursts[0].Snippet)
	require.Len(page.Bursts[0].Counterparts, 1)
	assert.Equal(alicePerson.ID, page.Bursts[0].Counterparts[0].PersonID)

	// Source-scoped context hides the second source completely.
	scopedCtx := sourcescope.WithSourceIDs(t.Context(), []int64{f.Source.ID})
	scoped, err := f.Store.ListTimelineBurstsContext(scopedCtx, store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", Limit: 20,
	})
	require.NoError(err)
	require.Len(scoped.Bursts, 1)
	assert.Equal(f.Source.ID, scoped.Bursts[0].SourceID)

	// Person filter hits activity_event_persons directly.
	byPerson, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		PersonID: alicePerson.ID, Descending: true, Limit: 10,
	})
	require.NoError(err)
	require.Len(byPerson.Bursts, 1)
	assert.Equal(convA, byPerson.Bursts[0].ConversationID)

	// Anchor message and latest-in-conversation respect scope.
	msg, err := f.Store.GetTimelineMessageContext(scopedCtx, id1)
	require.NoError(err)
	assert.Equal(id1, msg.ID)
	assert.Equal("Draft attached", msg.Snippet)

	latestID, err := f.Store.LatestTimelineMessageInConversationContext(scopedCtx, convA)
	require.NoError(err)
	assert.Equal(id2, latestID)

	_, err = f.Store.LatestTimelineMessageInConversationContext(scopedCtx, convB)
	require.ErrorIs(err, store.ErrMessageNotFound)

	// Person resolution: ambiguous name returns both candidates; email resolves uniquely.
	ambig, err := f.Store.ResolveTimelinePersonContext(t.Context(), "name", "Alice", 10)
	require.NoError(err)
	assert.Len(ambig, 2)

	exact, err := f.Store.ResolveTimelinePersonContext(t.Context(), "email", "alice@example.test", 10)
	require.NoError(err)
	require.Len(exact, 1)
	assert.Equal(alicePerson.ID, exact[0].PersonID)

	// Cross-source private email isolation: bind a private email sorting before
	// alice@example.test to alicePerson on the excluded second source.
	alicePrivate := f.EnsureParticipant("aaa.private@example.test", "Alice", "example.test")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)`), alicePerson.ID, alicePrivate)
	require.NoError(err)
	convC, err := f.Store.EnsureConversation(t.Context(), second.ID, "thread-c", "Private Alice")
	require.NoError(err)
	_ = insertEmail(second.ID, convC, "m-4", "Private Alice", "Hidden", alicePrivate, otherOwner, false, day.Add(2*time.Hour))
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	// Delegated read scoped to f.Source must not leak aaa.private@example.test.
	scopedAfter, err := f.Store.ListTimelineBurstsContext(scopedCtx, store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", Limit: 20,
	})
	require.NoError(err)
	require.Len(scopedAfter.Bursts, 1)
	require.Len(scopedAfter.Bursts[0].Counterparts, 1)
	assert.Equal("alice@example.test", scopedAfter.Bursts[0].Counterparts[0].Address)
	assert.NotEqual("aaa.private@example.test", scopedAfter.Bursts[0].Counterparts[0].Address)

	// Out-of-order ingestion: an older message backfilled AFTER a newer one gets
	// a larger message_id, but the burst anchor must still be the newest occurred_at.
	convBackfill, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "thread-backfill", "Backfill")
	require.NoError(err)
	newerID := insertEmail(f.Source.ID, convBackfill, "bf-newer", "Backfill", "Newest snippet", alice, owner, false, day.Add(4*time.Hour))
	olderID := insertEmail(f.Source.ID, convBackfill, "bf-older", "Backfill", "Older backfilled snippet", alice, owner, false, day.Add(3*time.Hour))
	require.Greater(olderID, newerID)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	bfPage, err := f.Store.ListTimelineBurstsContext(scopedCtx, store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", ConversationID: convBackfill, Limit: 10,
	})
	require.NoError(err)
	require.Len(bfPage.Bursts, 1)
	assert.Equal(newerID, bfPage.Bursts[0].AnchorMessageID)
	assert.Equal("Newest snippet", bfPage.Bursts[0].Snippet)

	// Person recurring meetings: a weekly series starting before the window must
	// expand every occurrence inside the window without collapsing by message_id.
	calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
	require.NoError(err)
	require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), calSrc.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))
	seriesStart := time.Date(2026, 10, 1, 15, 0, 0, 0, time.UTC)
	seriesEnd := seriesStart.Add(30 * time.Minute)
	rawSeries := `{"id":"evt-weekly-alice","status":"confirmed","start":{"dateTime":"` + seriesStart.Format(time.RFC3339) + `","timeZone":"UTC"},"end":{"dateTime":"` + seriesEnd.Format(time.RFC3339) + `","timeZone":"UTC"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=5"],"attendees":[{"email":"alice@example.test","displayName":"Alice"}]}`
	seriesID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "cal-weekly-alice",
			MessageType:     "calendar_event",
			SentAt:          sql.NullTime{Time: seriesStart, Valid: true},
			Subject:         sql.NullString{String: "Weekly Alice 1:1", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "cal-weekly-alice",
			ConversationType:     "calendar",
			Title:                "Weekly Alice 1:1",
		},
		RawMIME:   []byte(rawSeries),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(seriesID, "to", []int64{alice}, []string{"Alice"}))
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	pmPage, err := f.Store.ListTimelinePersonMeetingsContext(t.Context(), alicePerson.ID, "2026-10-14", "2026-10-23", time.UTC, day, 20)
	require.NoError(err)
	assert.False(pmPage.Truncated)
	require.Len(pmPage.Meetings, 2)
	assert.Equal("2026-10-22", pmPage.Meetings[0].LocalDate)
	assert.Equal("2026-10-15", pmPage.Meetings[1].LocalDate)
	require.NotNil(pmPage.Meetings[0].Occurrence)
	require.NotNil(pmPage.Meetings[1].Occurrence)
	assert.NotEqual(pmPage.Meetings[0].Occurrence.Ref, pmPage.Meetings[1].Occurrence.Ref)

	// Unbound participant fallback: WhatsApp-style chat messages without
	// message_recipients rows must match via sender_id and conversation_participants.
	waSrc, err := f.Store.GetOrCreateSource("whatsapp", "wa-owner")
	require.NoError(err)
	carol := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	dave := f.EnsureParticipant("dave@example.test", "Dave", "example.test")
	waConv, err := f.Store.EnsureConversationWithType(waSrc.ID, "wa-room-1", "group", "Family Chat")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO conversation_participants (conversation_id, participant_id, role) VALUES (?, ?, 'member')`), waConv, dave)
	require.NoError(err)
	waMsg := f.NewMessage().WithSourceMessageID("wa-msg-1").WithSubject("Family Chat").WithSentAt(day.Add(5 * time.Hour)).Build()
	waMsg.SourceID, waMsg.ConversationID, waMsg.MessageType = waSrc.ID, waConv, "whatsapp"
	waMsg.SenderID = sql.NullInt64{Int64: carol, Valid: true}
	waMsg.Snippet = sql.NullString{String: "Dinner at 7", Valid: true}
	_, err = f.Store.UpsertMessage(waMsg)
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	carolPage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		ParticipantID: carol, Descending: true, Limit: 10,
	})
	require.NoError(err)
	require.Len(carolPage.Bursts, 1)
	assert.Equal("Dinner at 7", carolPage.Bursts[0].Snippet)

	davePage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		ParticipantID: dave, Descending: true, Limit: 10,
	})
	require.NoError(err)
	require.Len(davePage.Bursts, 1)
	assert.Equal("Dinner at 7", davePage.Bursts[0].Snippet)
}
