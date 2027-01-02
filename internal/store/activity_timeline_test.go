package store_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestTimelinePersonExactUnicodeName(t *testing.T) {
	for _, saved := range []bool{true, false} {
		t.Run(fmt.Sprintf("saved=%t", saved), func(t *testing.T) {
			f := storetest.New(t)
			id := f.EnsureParticipant("elodie@example.test", "Élodie", "example.test")
			f.EnsureParticipant("elodie.smith@example.test", "Élodie Smith", "example.test")
			var personID int64
			if saved {
				person, _, err := f.Store.CreatePersonFromParticipant(id)
				require.NoError(t, err)
				personID = person.ID
				id = 0
			}

			matches, err := f.Store.ResolveTimelinePersonContext(t.Context(), "name", "élodie", 10)
			require.NoError(t, err)
			require.Len(t, matches, 1)
			assert.Equal(t, personID, matches[0].PersonID)
			assert.Equal(t, id, matches[0].ParticipantID)
		})
	}
}

// Names that differ only by accents must each still pick their own record.
func TestTimelinePersonTypedSpellingWins(t *testing.T) {
	f := storetest.New(t)
	accented := f.EnsureParticipant("accented@example.test", "Zoë", "example.test")
	plain := f.EnsureParticipant("plain@example.test", "Zoe", "example.test")

	for query, want := range map[string]int64{"Zoë": accented, "zoë": accented, "Zoe": plain} {
		matches, err := f.Store.ResolveTimelinePersonContext(t.Context(), "name", query, 10)
		require.NoError(t, err)
		require.Len(t, matches, 1, query)
		assert.Equal(t, want, matches[0].ParticipantID, query)
	}
}

func TestTimelineUnsavedLinkedNames(t *testing.T) {
	f := storetest.New(t)
	home := f.EnsureParticipant("home@example.test", "Ana Silva", "example.test")
	work := f.EnsureParticipant("work@example.test", "Ana Silva", "example.test")
	_, err := f.Store.LinkParticipants(home, work)
	require.NoError(t, err)

	matches, err := f.Store.ResolveTimelinePersonContext(t.Context(), "name", "Ana Silva", 2)
	require.NoError(t, err)
	require.Len(t, matches, 1)

	other := f.EnsureParticipant("other@example.test", "Ana Silva", "example.test")
	matches, err = f.Store.ResolveTimelinePersonContext(t.Context(), "name", "Silva", 2)
	require.NoError(t, err)
	require.Len(t, matches, 2)
	assert.Equal(t, other, matches[1].ParticipantID)
}

func TestTimelinePersonLinkedName(t *testing.T) {
	f := storetest.New(t)
	work := f.EnsureParticipant("work@example.test", "Robert Smith", "example.test")
	home := f.EnsureParticipant("home@example.test", "Bobby Smith", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(work)
	require.NoError(t, err)
	_, err = f.Store.LinkParticipants(work, home)
	require.NoError(t, err)

	for _, name := range []string{"Bobby", "Smith", "bobby smith"} {
		matches, err := f.Store.ResolveTimelinePersonContext(t.Context(), "name", name, 10)
		require.NoError(t, err)
		require.Len(t, matches, 1, name)
		assert.Equal(t, person.ID, matches[0].PersonID)
		assert.Equal(t, "Robert Smith", matches[0].DisplayName)
	}
}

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

	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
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
	assert.Equal([]store.TimelineCounterpart{{ParticipantID: alice, DisplayName: "Alice", Address: "alice@example.test"}}, scoped.Bursts[0].Counterparts,
		"a scoped caller sees who wrote the message, not the owner's profile")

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
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE participants SET display_name = 'Alice Private' WHERE id = ?`), alice)
	require.NoError(err)
	_ = insertEmail(second.ID, convC, "m-5", "Private Alice", "Hidden", alice, otherOwner, false, day.Add(3*time.Hour))
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	// Delegated read scoped to f.Source must not leak aaa.private@example.test.
	scopedAfter, err := f.Store.ListTimelineBurstsContext(scopedCtx, store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", Limit: 20,
	})
	require.NoError(err)
	require.Len(scopedAfter.Bursts, 1)
	require.Len(scopedAfter.Bursts[0].Counterparts, 1)
	assert.Zero(scopedAfter.Bursts[0].Counterparts[0].PersonID)
	assert.Equal("alice@example.test", scopedAfter.Bursts[0].Counterparts[0].Address)
	assert.Empty(scopedAfter.Bursts[0].Counterparts[0].DisplayName, "another account may have provided the name")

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

	pmPage, err := f.Store.ListTimelinePersonMeetingsContext(t.Context(), store.TimelinePersonMeetingQuery{
		PersonID: alicePerson.ID, FromDate: "2026-10-14", ToDate: "2026-10-23", Location: time.UTC, Now: day, Limit: 20,
	})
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

	carolHome := f.EnsureParticipant("carol.home@example.test", "Carol", "example.test")
	_, err = f.Store.LinkParticipants(carol, carolHome)
	require.NoError(err)
	carolPage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		ParticipantID: carolHome, Descending: true, Limit: 10,
	})
	require.NoError(err)
	require.Len(carolPage.Bursts, 1)
	assert.Equal("Dinner at 7", carolPage.Bursts[0].Snippet)
	var waNames []string
	for _, c := range carolPage.Bursts[0].Counterparts {
		waNames = append(waNames, c.DisplayName)
	}
	assert.Contains(waNames, "Carol")
	assert.Contains(waNames, "Dave")

	davePage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		ParticipantID: dave, Descending: true, Limit: 10,
	})
	require.NoError(err)
	require.Len(davePage.Bursts, 1)
	assert.Equal("Dinner at 7", davePage.Bursts[0].Snippet)

	// Linked transcripts must not consume separate slots against the person meeting limit.
	trSrc, err := f.Store.GetOrCreateSource("granola", "owner@example.test")
	require.NoError(err)
	bobPerson, _, err := f.Store.CreatePersonFromParticipant(bob)
	require.NoError(err)
	pairBase := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	for i := range 11 {
		st := pairBase.Add(time.Duration(i) * 24 * time.Hour)
		en := st.Add(30 * time.Minute)
		evKey := fmt.Sprintf("evt-pair-%d", i)
		rawEv := fmt.Sprintf(`{"id":%q,"status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"},"attendees":[{"email":"bob@example.test","displayName":"Bob"}]}`,
			evKey, st.Format(time.RFC3339), en.Format(time.RFC3339))
		evID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        calSrc.ID,
				SourceMessageID: evKey,
				MessageType:     "calendar_event",
				SentAt:          sql.NullTime{Time: st, Valid: true},
				Subject:         sql.NullString{String: fmt.Sprintf("Bob Sync %d", i), Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: evKey,
				ConversationType:     "calendar",
				Title:                fmt.Sprintf("Bob Sync %d", i),
			},
			RawMIME:   []byte(rawEv),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(evID, "to", []int64{bob}, []string{"Bob"}))

		trKey := fmt.Sprintf("tr-pair-%d", i)
		trID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        trSrc.ID,
				SourceMessageID: trKey,
				MessageType:     "meeting_transcript",
				SentAt:          sql.NullTime{Time: st, Valid: true},
				Subject:         sql.NullString{String: fmt.Sprintf("Bob Sync %d", i), Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: trKey,
				ConversationType:     "meeting",
				Title:                fmt.Sprintf("Bob Sync %d", i),
			},
			RawMIME:   []byte(`{"summary_text":"Notes"}`),
			RawFormat: "granola_json",
		})
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(trID, "to", []int64{bob}, []string{"Bob"}))
		evRef, err := meetinglink.Parse(fmt.Sprintf("evt:%d", evID))
		require.NoError(err)
		trRef, err := meetinglink.Parse(fmt.Sprintf("msg:%d", trID))
		require.NoError(err)
		_, err = f.Store.DecideMeetingLinkContext(t.Context(), evRef, trRef, "link")
		require.NoError(err)
	}
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	pairPage, err := f.Store.ListTimelinePersonMeetingsContext(t.Context(), store.TimelinePersonMeetingQuery{
		PersonID: bobPerson.ID, FromDate: "2026-11-01", ToDate: "2026-11-30", Location: time.UTC, Now: pairBase.AddDate(0, 0, 15), Limit: 20,
	})
	require.NoError(err)
	assert.False(pairPage.Truncated)
	require.Len(pairPage.Meetings, 11, "all 11 logical meetings must survive when 11 linked transcripts share timestamps")
	for _, m := range pairPage.Meetings {
		require.NotNil(m.Occurrence)
		assert.Len(m.LinkedTranscriptIDs, 1)
	}

	// Valid keyed single-event reference (evt:<id>@<key>) must resolve, while a wrong key must fail.
	firstEv := pairPage.Meetings[len(pairPage.Meetings)-1]
	keyedRef := fmt.Sprintf("evt:%d@%s", firstEv.MessageID, firstEv.OccurredAt.UTC().Format("20060102T150405Z"))
	gotOcc, err := f.Store.GetCalendarOccurrenceContext(t.Context(), keyedRef)
	require.NoError(err)
	assert.Equal(firstEv.MessageID, gotOcc.MessageID)
	_, err = f.Store.GetCalendarOccurrenceContext(t.Context(), fmt.Sprintf("evt:%d@20990101T000000Z", firstEv.MessageID))
	require.ErrorIs(err, store.ErrCalendarOccurrenceNotFound)

	// Mixed saved person + unbound participant on one message must return both without duplicating the saved person.
	eve := f.EnsureParticipant("eve@example.test", "Eve", "example.test")
	mixedConv, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "thread-mixed", "Mixed Thread")
	require.NoError(err)
	mixedMsg := f.NewMessage().WithSourceMessageID("mixed-1").WithSubject("Mixed Thread").WithSentAt(day.Add(6 * time.Hour)).Build()
	mixedMsg.SourceID, mixedMsg.ConversationID = f.Source.ID, mixedConv
	mixedMsg.SenderID = sql.NullInt64{Int64: alice, Valid: true}
	mixedMsg.Snippet = sql.NullString{String: "Looping in Eve", Valid: true}
	mixedID, err := f.Store.UpsertMessage(mixedMsg)
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(mixedID, "from", []int64{alice}, nil))
	require.NoError(f.Store.ReplaceMessageRecipients(mixedID, "to", []int64{owner, eve}, nil))
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	mixedPage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", ConversationID: mixedConv, Limit: 5,
	})
	require.NoError(err)
	require.Len(mixedPage.Bursts, 1)
	var hasAlicePerson, hasEveParticipant bool
	for _, c := range mixedPage.Bursts[0].Counterparts {
		if c.PersonID == alicePerson.ID {
			hasAlicePerson = true
		}
		if c.ParticipantID == eve {
			hasEveParticipant = true
		}
		assert.NotEqual(alice, c.ParticipantID, "saved person's participant must not be duplicated as unbound")
	}
	assert.True(hasAlicePerson, "saved person Alice must appear in counterparts")
	assert.True(hasEveParticipant, "unbound participant Eve must also appear in counterparts")

	// Merged recurring calendar series anchor using former series ID must resolve
	// to the surviving series occurrence while rejecting invalid occurrence keys.
	oldSeriesID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "cal-weekly-old",
			MessageType:     "calendar_event",
			SentAt:          sql.NullTime{Time: time.Date(2026, 10, 15, 14, 0, 0, 0, time.UTC), Valid: true},
			Subject:         sql.NullString{String: "Weekly Sync", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "cal-weekly-old",
			ConversationType:     "calendar",
			Title:                "Weekly Sync",
		},
		RawMIME:   []byte(rawSeries),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO source_merge_archive_only_messages (message_id, original_source_message_id) VALUES (?, ?)`), oldSeriesID, "cal-weekly-old")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO source_merge_messages (message_id, original_source_id, survivor_message_id, archive_only) VALUES (?, ?, ?, TRUE)`), oldSeriesID, calSrc.ID, seriesID)
	require.NoError(err)

	mergedOcc, err := f.Store.GetCalendarOccurrenceContext(t.Context(), fmt.Sprintf("evt:%d@20261015T150000Z", oldSeriesID))
	require.NoError(err)
	assert.Equal(seriesID, mergedOcc.MessageID)
	assert.Equal(fmt.Sprintf("evt:%d@20261015T150000Z", seriesID), mergedOcc.Ref)
	_, err = f.Store.GetCalendarOccurrenceContext(t.Context(), fmt.Sprintf("evt:%d@20261016T150000Z", oldSeriesID))
	require.ErrorIs(err, store.ErrCalendarOccurrenceNotFound)

	// Unbound participant meetings: calendar events and standalone transcripts
	// must be returned when ParticipantID > 0 and PersonID == 0.
	frank := f.EnsureParticipant("frank@example.test", "Frank", "example.test")
	frankEvStart := time.Date(2026, 10, 21, 15, 0, 0, 0, time.UTC)
	frankEvRaw := fmt.Sprintf(`{"id":"evt-frank","status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"},"attendees":[{"email":"frank@example.test","displayName":"Frank"}]}`,
		frankEvStart.Format(time.RFC3339), frankEvStart.Add(30*time.Minute).Format(time.RFC3339))
	frankEvID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "evt-frank",
			MessageType:     "calendar_event",
			SentAt:          sql.NullTime{Time: frankEvStart, Valid: true},
			Subject:         sql.NullString{String: "Frank Intro", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "evt-frank",
			ConversationType:     "calendar",
			Title:                "Frank Intro",
		},
		RawMIME:   []byte(frankEvRaw),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(frankEvID, "to", []int64{frank}, []string{"Frank"}))

	frankTrStart := time.Date(2026, 10, 22, 16, 0, 0, 0, time.UTC)
	frankTrID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        trSrc.ID,
			SourceMessageID: "tr-frank",
			MessageType:     "meeting_transcript",
			SentAt:          sql.NullTime{Time: frankTrStart, Valid: true},
			Subject:         sql.NullString{String: "Frank Follow-up", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "tr-frank",
			ConversationType:     "meeting",
			Title:                "Frank Follow-up",
		},
		RawMIME:   []byte(`{"summary_text":"Notes with Frank"}`),
		RawFormat: "granola_json",
	})
	require.NoError(err)
	frankWork := f.EnsureParticipant("frank.work@example.test", "Frank", "example.test")
	_, err = f.Store.LinkParticipants(frank, frankWork)
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(frankTrID, "to", []int64{frankWork}, []string{"Frank"}))
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	frankPage, err := f.Store.ListTimelinePersonMeetingsContext(t.Context(), store.TimelinePersonMeetingQuery{
		ParticipantID: frank, FromDate: "2026-10-20", ToDate: "2026-10-23", Location: time.UTC, Now: day, Limit: 20,
	})
	require.NoError(err)
	require.Len(frankPage.Meetings, 2)
	assert.Equal(frankTrID, frankPage.Meetings[0].MessageID)
	assert.Nil(frankPage.Meetings[0].Occurrence)
	assert.Equal(frankEvID, frankPage.Meetings[1].MessageID)
	require.NotNil(frankPage.Meetings[1].Occurrence)

	// Sparse recurring-event cancellation (originalStartTime, no start/end) must
	// expand with its related master to inherit non-zero bounds; an orphan without
	// a master must return ErrInvalidActivityRequest instead of zero timestamps.
	cancelOrig := time.Date(2026, 10, 22, 15, 0, 0, 0, time.UTC)
	rawSparseCancel := fmt.Sprintf(`{"id":"evt-weekly-alice_20261022T150000Z","recurringEventId":"evt-weekly-alice","status":"cancelled","originalStartTime":{"dateTime":%q,"timeZone":"UTC"}}`, cancelOrig.Format(time.RFC3339))
	sparseCancelID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "cal-weekly-alice-cancel",
			MessageType:     "calendar_event",
			Subject:         sql.NullString{String: "", Valid: false},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "cal-weekly-alice",
			ConversationType:     "calendar",
			Title:                "Weekly Alice 1:1",
		},
		RawMIME:   []byte(rawSparseCancel),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)

	cancelOcc, err := f.Store.GetCalendarOccurrenceContext(t.Context(), fmt.Sprintf("evt:%d", sparseCancelID))
	require.NoError(err)
	assert.False(cancelOcc.Start.IsZero(), "sparse cancellation must inherit non-zero start from master")
	assert.Equal(cancelOrig, cancelOcc.Start.UTC())
	assert.Equal("cancelled", cancelOcc.Status)

	rawOrphanCancel := fmt.Sprintf(`{"id":"evt-missing-master_20261022T150000Z","recurringEventId":"evt-missing-master","status":"cancelled","originalStartTime":{"dateTime":%q,"timeZone":"UTC"}}`, cancelOrig.Format(time.RFC3339))
	orphanCancelID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "cal-orphan-cancel",
			MessageType:     "calendar_event",
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "cal-orphan-cancel",
			ConversationType:     "calendar",
			Title:                "Orphan",
		},
		RawMIME:   []byte(rawOrphanCancel),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	_, err = f.Store.GetCalendarOccurrenceContext(t.Context(), fmt.Sprintf("evt:%d", orphanCancelID))
	require.ErrorIs(err, store.ErrInvalidActivityRequest)

	// Owner exclusion on fallback counterparts:
	// 1) Outbound WhatsApp message (source_is_from_me=true) without matching account_identities
	//    must exclude the owner sender while retaining non-owner group members.
	// 2) An alias linked to the owner's saved person profile must also be excluded.
	waSelf := f.EnsureParticipant("self-wa@s.whatsapp.net", "Self WA", "s.whatsapp.net")
	waConvOut, err := f.Store.EnsureConversationWithType(waSrc.ID, "wa-room-out", "group", "Self Outbound Chat")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO conversation_participants (conversation_id, participant_id, role) VALUES (?, ?, 'member'), (?, ?, 'member')`), waConvOut, waSelf, waConvOut, dave)
	require.NoError(err)
	waOutMsg := f.NewMessage().WithSourceMessageID("wa-msg-out-1").WithSubject("Self Outbound Chat").WithSentAt(day.Add(7 * time.Hour)).Build()
	waOutMsg.SourceID, waOutMsg.ConversationID, waOutMsg.MessageType = waSrc.ID, waConvOut, "whatsapp"
	waOutMsg.SenderID = sql.NullInt64{Int64: waSelf, Valid: true}
	waOutMsg.IsFromMe = true
	waOutMsg.Snippet = sql.NullString{String: "On my way", Valid: true}
	_, err = f.Store.UpsertMessage(waOutMsg)
	require.NoError(err)

	ownerAlias := f.EnsureParticipant("owner-alias@example.test", "Owner Alias", "example.test")
	ownerPerson, _, err := f.Store.CreatePersonFromParticipant(owner)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO person_participants (person_id, participant_id) VALUES (?, ?)`), ownerPerson.ID, ownerAlias)
	require.NoError(err)
	aliasConv, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "thread-owner-alias", "Alias Check")
	require.NoError(err)
	aliasMsg := f.NewMessage().WithSourceMessageID("alias-msg-1").WithSubject("Alias Check").WithSentAt(day.Add(8 * time.Hour)).Build()
	aliasMsg.SourceID, aliasMsg.ConversationID = f.Source.ID, aliasConv
	aliasMsg.SenderID = sql.NullInt64{Int64: eve, Valid: true}
	aliasMsg.Snippet = sql.NullString{String: "Sent to your alias", Valid: true}
	aliasMsgID, err := f.Store.UpsertMessage(aliasMsg)
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(aliasMsgID, "from", []int64{eve}, nil))
	require.NoError(f.Store.ReplaceMessageRecipients(aliasMsgID, "to", []int64{ownerAlias}, nil))

	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	waOutPage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", ConversationID: waConvOut, Limit: 5,
	})
	require.NoError(err)
	require.Len(waOutPage.Bursts, 1)
	for _, c := range waOutPage.Bursts[0].Counterparts {
		assert.NotEqual(waSelf, c.ParticipantID, "source_is_from_me owner sender must not appear in counterparts")
	}
	require.Len(waOutPage.Bursts[0].Counterparts, 1)
	assert.Equal(dave, waOutPage.Bursts[0].Counterparts[0].ParticipantID)

	aliasPage, err := f.Store.ListTimelineBurstsContext(t.Context(), store.TimelineBurstQuery{
		FromDate: "2026-10-22", ToDate: "2026-10-22", ConversationID: aliasConv, Limit: 5,
	})
	require.NoError(err)
	require.Len(aliasPage.Bursts, 1)
	for _, c := range aliasPage.Bursts[0].Counterparts {
		assert.NotEqual(ownerAlias, c.ParticipantID, "alias linked to owner profile must not appear in counterparts")
		assert.NotEqual(ownerPerson.ID, c.PersonID)
	}
	require.Len(aliasPage.Bursts[0].Counterparts, 1)
	assert.Equal(eve, aliasPage.Bursts[0].Counterparts[0].ParticipantID)

	// All-day cutoff ordering: with differing calendar (UTC) and view
	// (America/New_York) timezones, a 2026-10-23 all-day event (00:00Z) must
	// outrank a 2026-10-22 21:00 EDT timed meeting (2026-10-23T01:00Z) under
	// Limit=1 while preserving its original UTC timestamp.
	nyLoc, err := time.LoadLocation("America/New_York")
	require.NoError(err)
	heidi := f.EnsureParticipant("heidi@example.test", "Heidi", "example.test")
	heidiPerson, _, err := f.Store.CreatePersonFromParticipant(heidi)
	require.NoError(err)

	timedStart := time.Date(2026, 10, 23, 1, 0, 0, 0, time.UTC) // Oct 22 21:00 EDT
	timedRaw := fmt.Sprintf(`{"id":"evt-heidi-timed","status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"},"attendees":[{"email":"heidi@example.test","displayName":"Heidi"}]}`,
		timedStart.Format(time.RFC3339), timedStart.Add(30*time.Minute).Format(time.RFC3339))
	timedID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: "cal-heidi-timed", MessageType: "calendar_event", SentAt: sql.NullTime{Time: timedStart, Valid: true}, Subject: sql.NullString{String: "Oct 22 Evening Call", Valid: true}},
		Conversation: &store.ConversationPersistData{SourceConversationID: "cal-heidi-timed", ConversationType: "calendar", Title: "Oct 22 Evening Call"},
		RawMIME:      []byte(timedRaw), RawFormat: "gcal_json",
		Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(timedID, "to", []int64{heidi}, []string{"Heidi"}))

	allDayStart := time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC) // Oct 23 all-day on UTC calendar
	allDayRaw := `{"id":"evt-heidi-allday","status":"confirmed","start":{"date":"2026-10-23"},"end":{"date":"2026-10-24"},"attendees":[{"email":"heidi@example.test","displayName":"Heidi"}]}`
	allDayID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: "cal-heidi-allday", MessageType: "calendar_event", SentAt: sql.NullTime{Time: allDayStart, Valid: true}, Subject: sql.NullString{String: "Oct 23 Summit", Valid: true}},
		Conversation: &store.ConversationPersistData{SourceConversationID: "cal-heidi-allday", ConversationType: "calendar", Title: "Oct 23 Summit"},
		RawMIME:      []byte(allDayRaw), RawFormat: "gcal_json",
		Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(allDayID, "to", []int64{heidi}, []string{"Heidi"}))

	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	cutoffPage, err := f.Store.ListTimelinePersonMeetingsContext(t.Context(), store.TimelinePersonMeetingQuery{
		PersonID: heidiPerson.ID,
		FromDate: "2026-10-22",
		ToDate:   "2026-10-23",
		Location: nyLoc,
		Now:      timedStart,
		Limit:    1,
	})
	require.NoError(err)
	assert.True(cutoffPage.Truncated)
	require.Len(cutoffPage.Meetings, 1)
	assert.Equal(allDayID, cutoffPage.Meetings[0].MessageID, "newer Oct 23 all-day event must win Limit=1 over Oct 22 evening timed meeting")
	assert.Equal(allDayStart, cutoffPage.Meetings[0].OccurredAt)
	require.NotNil(cutoffPage.Meetings[0].Occurrence)
	assert.Equal(allDayStart, cutoffPage.Meetings[0].Occurrence.Start.UTC())
}

func TestTimelineShowsAddressesOnlyFromGrantedAccounts(t *testing.T) {
	st := testutil.NewTestStore(t)
	const phone, email = "+15550100", "alex@example.test"
	day := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		// identifier is the service that knows the number.
		identifier string
		scoped     bool
		// merged adds an email address that only the other account knows.
		merged bool
		// recorded is the address on the messages, if they have one.
		recorded string
		// The stored name is the number itself, and no message has it.
		wantName, wantAddress string
	}{
		{"another account has the number", "signal", true, false, "", "", ""},
		{"the granted account has the number", "whatsapp", true, false, "", "", phone},
		{"another account has the email address", "whatsapp", true, true, "", "", phone},
		{"another account has all addresses", "signal", true, true, "", "", ""},
		{"the message has another address", "signal", true, true, "old@example.test", "", "old@example.test"},
		{"the owner reads the profile", "signal", false, false, "", phone, ""},
		{"the owner reads the profile with an email address", "whatsapp", false, true, "", phone, email},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.EmptyArchiveForTest(t, st)
			f := storetest.NewOn(t, st)
			contact, err := f.Store.EnsureParticipantByPhone(t.Context(), phone, phone, tc.identifier)
			require.NoError(t, err)
			if tc.merged {
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE participants SET email_address = ? WHERE id = ?`), email, contact)
				require.NoError(t, err)
			}
			_, _, err = f.Store.CreatePersonFromParticipant(contact)
			require.NoError(t, err)
			var granted int64
			for i, kind := range []string{"whatsapp", "signal_export"} {
				source, err := f.Store.GetOrCreateSource(kind, "owner-"+kind)
				require.NoError(t, err)
				if i == 0 {
					granted = source.ID
				}
				_, err = f.Store.PersistMessage(&store.MessagePersistData{
					Message: &store.Message{
						SourceID: source.ID, SourceMessageID: kind, MessageType: "whatsapp",
						SenderID: sql.NullInt64{Int64: contact, Valid: true}, SentAt: sql.NullTime{Time: day, Valid: true},
					},
					Conversation: &store.ConversationPersistData{SourceConversationID: kind},
					Recipients:   []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{contact}, DisplayNames: []string{""}, EmailAddresses: []string{tc.recorded}}},
				})
				require.NoError(t, err)
			}
			projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
			require.NoError(t, err)
			_, err = projector.RunOnce(t.Context())
			require.NoError(t, err)

			ctx := t.Context()
			if tc.scoped {
				ctx = sourcescope.WithSourceIDs(ctx, []int64{granted})
			}
			page, err := f.Store.ListTimelineBurstsContext(ctx, store.TimelineBurstQuery{FromDate: "2026-10-22", ToDate: "2026-10-22", Limit: 20})
			require.NoError(t, err)
			require.NotEmpty(t, page.Bursts)
			require.Len(t, page.Bursts[0].Counterparts, 1)
			got := page.Bursts[0].Counterparts[0]
			assert.Equal(t, tc.wantAddress, got.Address)
			assert.Equal(t, tc.wantName, got.DisplayName)
		})
	}
}
