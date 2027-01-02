package timeline_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/timeline"
)

func seedTimelineArchive(t *testing.T) (*storetest.Fixture, timeline.Sources, int64, int64, int64, string) {
	t.Helper()
	require := require.New(t)
	f := storetest.New(t)

	owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	alice := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	aliceTwo := f.EnsureParticipant("alice.two@example.test", "Alice", "example.test")
	alicePerson, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	_, _, err = f.Store.CreatePersonFromParticipant(aliceTwo)
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.test", "manual"))

	convID, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "conv-budget", "Q4 Budget")
	require.NoError(err)
	day := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)

	insertEmail := func(key, subject, snippet string, from, to int64, outbound bool, at time.Time) int64 {
		m := f.NewMessage().WithSourceMessageID(key).WithSubject(subject).WithSentAt(at).Build()
		m.ConversationID = convID
		m.IsFromMe = outbound
		m.SenderID = sql.NullInt64{Int64: from, Valid: true}
		m.Snippet = sql.NullString{String: snippet, Valid: true}
		id, err := f.Store.UpsertMessage(m)
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(id, "from", []int64{from}, nil))
		require.NoError(f.Store.ReplaceMessageRecipients(id, "to", []int64{to}, nil))
		return id
	}

	msg1 := insertEmail("tl-1", "Q4 Budget", "Draft attached", alice, owner, false, day)
	msg2 := insertEmail("tl-2", "Re: Q4 Budget", "Looks great", owner, alice, true, day.Add(30*time.Minute))

	// Insert a current (version 1) person brief for Alice.
	const fp64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	var genID int64
	err = f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		INSERT INTO person_fact_generations (
			person_id, generation_key, source_cursors_json, program_id, program_version,
			program_fingerprint, catalog_fingerprint, provider, provider_version,
			model, model_version, provider_policy_fingerprint, resolved_at
		) VALUES (?, 'gen-1', '{}', 'p', '1', ?, ?, 'test', '1', 'm', '1', 'pfp', CURRENT_TIMESTAMP)
		RETURNING id`),
		alicePerson.ID, fp64, fp64).Scan(&genID)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		INSERT INTO person_briefs (
			person_id, version, generation_id, status, program_id, program_version,
			program_fingerprint, provider, provider_version, model, model_version,
			provider_policy_fingerprint, boundary_json, structured_json, rendered_text,
			renderer_policy, dropped_item_count, generated_at
		) VALUES (?, 1, ?, 'current', 'p', '1', ?, 'test', '1', 'm', '1', 'pfp', '{}', '{}', 'Current Alice brief', 'v1', 0, CURRENT_TIMESTAMP)`),
		alicePerson.ID, genID, fp64)
	require.NoError(err)

	// Insert a daily note linked to Alice on 2026-10-22.
	_, err = f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
		LocalDate: "2026-10-22",
		Body:      "Met Alice about Q4 targets",
		Author:    "owner",
		PersonIDs: []int64{alicePerson.ID},
	})
	require.NoError(err)

	// Insert one archived calendar event on the same day with Alice as attendee.
	calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
	require.NoError(err)
	require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), calSrc.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))
	evtStart := day.Add(2 * time.Hour)
	evtEnd := evtStart.Add(30 * time.Minute)
	rawEvt := `{"id":"evt-budget-sync","status":"confirmed","start":{"dateTime":"` + evtStart.Format(time.RFC3339) + `"},"end":{"dateTime":"` + evtEnd.Format(time.RFC3339) + `"},"attendees":[{"email":"alice@example.test","displayName":"Alice"}]}`
	evtID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "cal-1",
			MessageType:     "calendar_event",
			SentAt:          sql.NullTime{Time: evtStart, Valid: true},
			Subject:         sql.NullString{String: "Budget Sync", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "cal-1",
			ConversationType:     "calendar",
			Title:                "Budget Sync",
		},
		RawMIME:   []byte(rawEvt),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(evtID, "to", []int64{alice}, []string{"Alice"}))

	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	src, err := timeline.NewStoreSources(f.Store, cfg)
	require.NoError(err)
	src.Clock = func() time.Time { return day.Add(time.Hour) }
	return f, src, alicePerson.ID, msg1, msg2, "evt:" + strconv.FormatInt(evtID, 10)
}

func TestTimelineDuringFirstIndexAndTimezoneRebuild(t *testing.T) {
	f := storetest.New(t)
	day := time.Date(2024, 2, 1, 12, 0, 0, 0, time.UTC)
	for _, date := range []time.Time{day, day.AddDate(0, 0, 1)} {
		f.PersistEmail(storetest.EmailSpec{From: "sender@example.test", To: []string{storetest.OwnerAddress}, Body: "Receipt.", SentAt: date})
	}
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	_, _, err := f.Store.CreatePersonFromParticipant(sender)
	require.NoError(t, err)
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC", BatchSize: 1, MaxBatches: 1})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.ErrorIs(t, err, activity.ErrWorkRemaining)

	src := timeline.Sources{Store: f.Store, Location: time.UTC}
	scope := timeline.Scope{Owner: true}
	tl, err := timeline.Build(t.Context(), src, timeline.Request{Date: day.Format(time.DateOnly), Scope: scope})
	require.NoError(t, err)
	assert.True(t, tl.ActivityUninitialized)
	assert.True(t, tl.ActivityPending)
	require.Len(t, tl.Days, 1)
	assert.NotEmpty(t, tl.Days[0].Bursts)

	tl, err = timeline.Build(t.Context(), src, timeline.Request{Scope: scope})
	require.NoError(t, err)
	require.Len(t, tl.History, 1)
	assert.Equal(t, day.Format(time.DateOnly), tl.History[0].Time.Format(time.DateOnly))

	tl, err = timeline.Build(t.Context(), src, timeline.Request{With: "sender@example.test", Scope: scope})
	require.NoError(t, err)
	require.NotNil(t, tl.Person)
	assert.Positive(t, tl.Person.PersonID)
	assert.Zero(t, tl.Person.InteractionCount)
	assert.Nil(t, tl.Person.LastContactAt)
	assert.Empty(t, tl.Person.CadenceStatus)

	for range 15 {
		_, err = projector.RunOnce(t.Context())
		if err == nil {
			break
		}
		require.ErrorIs(t, err, activity.ErrWorkRemaining)
	}
	require.NoError(t, err)
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	_, err = activityrepo.New(f.Store).ClaimActivityTimezoneTransitionContext(t.Context(), ny.String())
	require.NoError(t, err)
	src.Location = ny
	_, err = timeline.Build(t.Context(), src, timeline.Request{Scope: scope})
	require.ErrorIs(t, err, timeline.ErrActivityRebuildRequired)
}

func TestTimelinePartialPersonHandle(t *testing.T) {
	f := storetest.New(t)
	id := f.EnsureParticipant("alice@example.test", "@alice", "example.test")
	src := timeline.Sources{Store: f.Store}
	result, err := timeline.Build(t.Context(), src, timeline.Request{With: "@ali", Scope: timeline.Scope{Owner: true}})
	require.NoError(t, err)
	require.NotNil(t, result.Person)
	assert.Equal(t, id, result.Person.ParticipantID)
}

func TestTimelinePartialPersonName(t *testing.T) {
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	alicePerson, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(t, err)
	alicia := f.EnsureParticipant("alicia@example.test", "Alicia", "example.test")
	src := timeline.Sources{Store: f.Store}
	request := timeline.Request{With: "Ali", Scope: timeline.Scope{Owner: true}}
	_, err = timeline.Build(t.Context(), src, request)
	var ambiguous *timeline.ErrAmbiguousReference
	require.ErrorAs(t, err, &ambiguous)
	require.Len(t, ambiguous.Candidates, 2)
	assert.Equal(t, alicePerson.ID, ambiguous.Candidates[0].PersonID)
	assert.Equal(t, alicia, ambiguous.Candidates[1].ParticipantID)

	f.EnsureParticipant("alice.smith@example.test", "Alice Smith", "example.test")
	for _, ref := range []string{fmt.Sprintf("person:%d", alicePerson.ID), fmt.Sprintf("participant:%d", alicia), "Alice"} {
		request.With = ref
		result, err := timeline.Build(t.Context(), src, request)
		require.NoError(t, err, ref)
		require.NotNil(t, result.Person)
		if ref == fmt.Sprintf("participant:%d", alicia) {
			assert.Equal(t, alicia, result.Person.ParticipantID)
		} else {
			assert.Equal(t, alicePerson.ID, result.Person.PersonID)
		}
	}

	request.With = "ali%"
	_, err = timeline.Build(t.Context(), src, request)
	assert.ErrorIs(t, err, timeline.ErrUnknownReference)
}

func TestTimelinePartialUnicodePersonName(t *testing.T) {
	f := storetest.New(t)
	elodie := f.EnsureParticipant("elodie@example.test", "Élodie", "example.test")
	elodiePerson, _, err := f.Store.CreatePersonFromParticipant(elodie)
	require.NoError(t, err)
	elona := f.EnsureParticipant("elona@example.test", "Élona", "example.test")

	_, err = timeline.Build(t.Context(), timeline.Sources{Store: f.Store}, timeline.Request{With: "élo", Scope: timeline.Scope{Owner: true}})
	var ambiguous *timeline.ErrAmbiguousReference
	require.ErrorAs(t, err, &ambiguous)
	require.Len(t, ambiguous.Candidates, 2)
	assert.Equal(t, elodiePerson.ID, ambiguous.Candidates[0].PersonID)
	assert.Equal(t, elona, ambiguous.Candidates[1].ParticipantID)
}

func TestTimelineAnchorDailyNotes(t *testing.T) {
	f, src, _, msg1, msg2, _ := seedTimelineArchive(t)
	for _, date := range []string{"2026-10-20", "2026-10-21"} {
		_, err := f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
			LocalDate: date, Body: "Note for " + date, Author: "owner",
		})
		require.NoError(t, err)
	}

	tl, err := timeline.Build(t.Context(), src, timeline.Request{
		Around: "2026-10-21",
		Scope:  timeline.Scope{Owner: true},
	})
	require.NoError(t, err)
	var bodies []string
	var mailIDs []int64
	for _, entry := range tl.History {
		if entry.Burst != nil {
			mailIDs = append(mailIDs, entry.Burst.AnchorMessageID)
		}
		if entry.Note != nil {
			bodies = append(bodies, entry.Note.Body.Text)
		}
	}
	assert.NotEmpty(t, mailIDs)
	assert.Subset(t, []int64{msg1, msg2}, mailIDs)
	assert.Equal(t, []string{"Note for 2026-10-21", "Met Alice about Q4 targets"}, bodies)
}

func TestTimelineAnchorSkippedDate(t *testing.T) {
	f := storetest.New(t)
	loc, err := time.LoadLocation("Pacific/Apia")
	require.NoError(t, err)
	for _, date := range []string{"2011-12-30", "2011-12-31"} {
		_, err := f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
			LocalDate: date, Body: date, Author: "owner",
		})
		require.NoError(t, err)
	}
	tl, err := timeline.Build(t.Context(), timeline.Sources{Store: f.Store, Location: loc}, timeline.Request{
		Around: "2011-12-30", Scope: timeline.Scope{Owner: true},
	})
	require.NoError(t, err)
	require.Len(t, tl.History, 1)
	require.NotNil(t, tl.History[0].Note)
	assert.Equal(t, "2011-12-30", tl.History[0].Note.Body.Text)

	// Mail on the 31st brings in both notes, which share the same midnight.
	at := time.Date(2011, 12, 31, 14, 0, 0, 0, loc)
	f.NewMessage().WithSourceMessageID("apia-mail").WithSentAt(at).Create(t, f.Store)
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: loc.String()})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	for range 100 {
		tl, err := timeline.Build(t.Context(), timeline.Sources{Store: f.Store, Location: loc}, timeline.Request{
			Around: "2011-12-30", Scope: timeline.Scope{Owner: true},
		})
		require.NoError(t, err)
		var bodies []string
		for _, entry := range tl.History {
			if entry.Note != nil {
				bodies = append(bodies, entry.Note.Body.Text)
			}
		}
		require.Equal(t, []string{"2011-12-30", "2011-12-31"}, bodies)
	}
}

func TestTimelineAnchorEqualTimeNoteOrder(t *testing.T) {
	f := storetest.New(t)
	const day = "2001-01-01"
	// Backdated notes share midnight. Include IDs on both sides of 10.
	for i := 1; i <= 10; i++ {
		_, err := f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
			LocalDate: day, Body: strconv.Itoa(i), Author: "owner",
		})
		require.NoError(t, err)
	}
	tl, err := timeline.Build(t.Context(), timeline.Sources{Store: f.Store}, timeline.Request{
		Around: day, Scope: timeline.Scope{Owner: true},
	})
	require.NoError(t, err)
	require.Len(t, tl.History, 10)
	for i, entry := range tl.History {
		require.NotNil(t, entry.Note)
		require.Equal(t, strconv.Itoa(i+1), entry.Note.Body.Text)
	}
}

func TestTimelineAnchorEqualTimeMeetingOrder(t *testing.T) {
	f, src, _, _, msg2, evtRef := seedTimelineArchive(t)
	// The fixture's meeting starts at 16:00; move its reply to that instant.
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at = ? WHERE id = ?`),
		time.Date(2026, 10, 22, 16, 0, 0, 0, time.UTC), msg2)
	require.NoError(t, err)
	msgRef := "msg:" + strconv.FormatInt(msg2, 10)
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	tl, err := timeline.Build(t.Context(), src, timeline.Request{
		Around: msgRef, Scope: timeline.Scope{Owner: true, AllowCalendar: true},
	})
	require.NoError(t, err)
	var refs []string
	for _, entry := range tl.History {
		if entry.Ref == evtRef || entry.Ref == msgRef {
			refs = append(refs, entry.Ref)
		}
	}
	assert.Equal(t, []string{evtRef, msgRef}, refs)
}

func TestTimelineDayRelationshipAnchorAndCalendarPermission(t *testing.T) {
	f, src, alicePersonID, msg1, msg2, evtRef := seedTimelineArchive(t)

	t.Run("owner day view includes bursts, meetings, and upcoming", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			Date:  "2026-10-22",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.ModeDay, tl.Mode)
		require.Len(tl.Days, 1)
		require.Len(tl.Days[0].Bursts, 1)
		assert.Equal(msg2, tl.Days[0].Bursts[0].Burst.AnchorMessageID)
		assert.Equal("Looks great", tl.Days[0].Bursts[0].Burst.Snippet.Text)
		assert.Equal(1, tl.Days[0].Bursts[0].Burst.Inbound)
		assert.Equal(1, tl.Days[0].Bursts[0].Burst.Outbound)
		require.Len(tl.Days[0].Meetings, 1)
		assert.Equal("Budget Sync", tl.Days[0].Meetings[0].Meeting.Title.Text)
		require.Len(tl.Upcoming, 1)

		raw, err := json.Marshal(tl)
		require.NoError(err)
		assert.Contains(string(raw), "Budget Sync")

		md := timeline.Markdown(tl)
		assert.Contains(md, "2026-10-22 16:00-16:30 [meeting] Budget Sync") // Upcoming includes date
		assert.Contains(md, "- 16:00-16:30 [meeting] Budget Sync")          // Dated day section stays clock-only
		assert.Contains(md, "Looks great")
	})

	t.Run("delegated message.read without calendar.event.read omits meetings and forbids evt anchor", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		scopedCtx := sourcescope.WithSourceIDs(t.Context(), []int64{f.Source.ID})
		scope := timeline.Scope{
			Owner:         false,
			AllowCalendar: false,
			OpenTools:     []string{"get_message"},
		}
		tl, err := timeline.Build(scopedCtx, src, timeline.Request{
			Date:  "2026-10-22",
			Scope: scope,
		})
		require.NoError(err)
		require.Len(tl.Days, 1)
		assert.Empty(tl.Days[0].Meetings)
		assert.Empty(tl.Upcoming)
		assert.Contains(tl.OmittedSections, "meetings")
		assert.Contains(tl.OmittedSections, "upcoming")
		for _, open := range tl.Days[0].Bursts[0].Open {
			assert.Equal("get_message", open.Tool)
		}

		_, err = timeline.Build(scopedCtx, src, timeline.Request{
			Around: evtRef,
			Scope:  scope,
		})
		require.ErrorIs(err, timeline.ErrForbidden)
	})

	t.Run("relationship view includes current brief, person meetings, daily notes, and ambiguity", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		_, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "Alice",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		var ambig *timeline.ErrAmbiguousReference
		require.ErrorAs(err, &ambig)
		assert.Len(ambig.Candidates, 2)

		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.ModeRelationship, tl.Mode)
		require.NotNil(tl.Person)
		assert.Equal(alicePersonID, tl.Person.PersonID)
		assert.Equal(int64(2), tl.Person.InteractionCount)
		require.NotNil(tl.Person.Brief, "version 0 must load current version-1 brief")
		assert.Equal("Current Alice brief", tl.Person.Brief.Text)

		var kinds []string
		for _, e := range tl.History {
			kinds = append(kinds, e.Kind)
		}
		assert.Contains(kinds, "burst")
		assert.Contains(kinds, "meeting")
		assert.Contains(kinds, "note")

		md := timeline.Markdown(tl)
		assert.Contains(md, "2026-10-22 16:00-16:30 [meeting] Budget Sync")
		assert.Contains(md, "2026-10-22 [note] Met Alice about Q4 targets")
	})

	t.Run("anchor view centers on exact message and before=0 after=0 skips surrounding meetings", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		msgRef := "msg:" + strconv.FormatInt(msg1, 10)
		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			Around:    msgRef,
			Before:    0,
			BeforeSet: true,
			After:     0,
			AfterSet:  true,
			Scope:     timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.ModeAnchor, tl.Mode)
		require.NotNil(tl.Anchor)
		assert.Equal(msgRef, tl.Anchor.Ref)
		require.Len(tl.History, 2, "before=0 after=0 must include only the daily note and anchor, without surrounding meetings")
		require.NotNil(tl.History[0].Note)
		assert.Equal("Met Alice about Q4 targets", tl.History[0].Note.Body.Text)
		assert.True(tl.History[1].Anchor)
		assert.Equal(msgRef, tl.History[1].Ref)
		require.NotNil(tl.History[1].Message)
		assert.Equal("Draft attached", tl.History[1].Message.Snippet.Text)
		_, err = json.Marshal(tl)
		require.NoError(err)
	})

	t.Run("invalid UTF-8 snippets are sanitized to valid UTF-8 on SQLite", func(t *testing.T) {
		if f.Store.IsPostgreSQL() {
			t.Skip("PostgreSQL rejects non-UTF-8 text on insert")
		}
		require, assert := require.New(t), assert.New(t)
		convInvalid, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "conv-bad-utf8", "Bad UTF8")
		require.NoError(err)
		at := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
		m := f.NewMessage().WithSourceMessageID("bad-utf8-1").WithSubject("Bad UTF8").WithSentAt(at).Build()
		m.ConversationID = convInvalid
		m.Snippet = sql.NullString{String: "Draft \xff invalid", Valid: true}
		badID, err := f.Store.UpsertMessage(m)
		require.NoError(err)
		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		dayTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Date:  "2026-10-21",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.Len(dayTL.Days, 1)
		require.Len(dayTL.Days[0].Bursts, 1)
		assert.Equal("Draft \uFFFD invalid", dayTL.Days[0].Bursts[0].Burst.Snippet.Text)
		_, err = json.Marshal(dayTL)
		require.NoError(err)

		anchorTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Around:    "msg:" + strconv.FormatInt(badID, 10),
			Before:    0,
			BeforeSet: true,
			After:     0,
			AfterSet:  true,
			Scope:     timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.Len(anchorTL.History, 1)
		assert.Equal("Draft \uFFFD invalid", anchorTL.History[0].Message.Snippet.Text)
	})

	t.Run("markdown preserves all-day start date across negative UTC offsets", func(t *testing.T) {
		assert := assert.New(t)
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		tl := &timeline.Timeline{
			Mode:     timeline.ModeDay,
			Timezone: ny.String(),
			Window:   timeline.Window{From: "2026-10-21", To: "2026-10-22"},
			Upcoming: []timeline.Entry{
				{
					Kind:      "meeting",
					Ref:       "evt:42",
					AnchorRef: "evt:42",
					Time:      time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC),
					Meeting: &timeline.MeetingEntry{
						Title:     timeline.UntrustedText{Text: "Offsite"},
						Start:     time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC),
						AllDay:    true,
						StartDate: "2026-10-22",
					},
				},
			},
		}
		md := timeline.Markdown(tl)
		assert.Contains(md, "2026-10-22 all-day [meeting] Offsite")
		assert.NotContains(md, "2026-10-21 all-day")
	})

	t.Run("standalone transcripts appear in day and anchor views", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		trSrc, err := f.Store.GetOrCreateSource("granola", "owner@example.test")
		require.NoError(err)
		trAt := time.Date(2026, 10, 22, 15, 0, 0, 0, time.UTC)
		trID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        trSrc.ID,
				SourceMessageID: "granola-standalone-1",
				MessageType:     "meeting_transcript",
				SentAt:          sql.NullTime{Time: trAt, Valid: true},
				Subject:         sql.NullString{String: "Ad-hoc Design Review", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "granola-standalone-1",
				ConversationType:     "meeting",
				Title:                "Ad-hoc Design Review",
			},
			RawMIME:   []byte(`{"summary_text":"Discussed API"}`),
			RawFormat: "granola_json",
		})
		require.NoError(err)
		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		dayTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Date:  "2026-10-22",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.Len(dayTL.Days, 1)
		wantRef := "msg:" + strconv.FormatInt(trID, 10)
		foundDay := false
		for _, m := range dayTL.Days[0].Meetings {
			if m.Ref == wantRef {
				foundDay = true
				assert.Equal("Ad-hoc Design Review", m.Meeting.Title.Text)
			}
		}
		assert.True(foundDay, "standalone transcript must appear in day meetings")

		anchorTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Around:    "msg:" + strconv.FormatInt(msg1, 10),
			Before:    5,
			BeforeSet: true,
			After:     5,
			AfterSet:  true,
			Scope:     timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		foundAnchor := false
		for _, e := range anchorTL.History {
			if e.Kind == "meeting" && e.Ref == wantRef {
				foundAnchor = true
			}
		}
		assert.True(foundAnchor, "standalone transcript must appear in anchor view")

		// Delegated message.read on the transcript source WITHOUT calendar.event.read
		// must still return the standalone transcript (without calendar events or get_meeting_record).
		trScopedCtx := sourcescope.WithSourceIDs(t.Context(), []int64{trSrc.ID})
		trScope := timeline.Scope{Owner: false, AllowCalendar: false, OpenTools: []string{"get_message"}}
		delDayTL, err := timeline.Build(trScopedCtx, src, timeline.Request{
			Date:  "2026-10-22",
			Scope: trScope,
		})
		require.NoError(err)
		require.Len(delDayTL.Days, 1)
		require.Len(delDayTL.Days[0].Meetings, 1)
		assert.Equal(wantRef, delDayTL.Days[0].Meetings[0].Ref)
		for _, open := range delDayTL.Days[0].Meetings[0].Open {
			assert.Equal("get_message", open.Tool)
		}

		delAnchorTL, err := timeline.Build(trScopedCtx, src, timeline.Request{
			Around: "2026-10-22T15:00:00Z",
			Before: 5, BeforeSet: true,
			After: 5, AfterSet: true,
			Scope: trScope,
		})
		require.NoError(err)
		assert.Contains(delAnchorTL.OmittedSections, "notes")
		foundDelAnchor := false
		for _, e := range delAnchorTL.History {
			assert.Nil(e.Note)
			if e.Kind == "meeting" && e.Ref == wantRef {
				foundDelAnchor = true
			}
		}
		assert.True(foundDelAnchor, "delegated message.read anchor must include standalone transcript from granted source")

		// Linking a transcript to evtRef and anchoring on evtRef must not duplicate that transcript.
		linkedTrID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        trSrc.ID,
				SourceMessageID: "granola-linked-budget",
				MessageType:     "meeting_transcript",
				SentAt:          sql.NullTime{Time: time.Date(2026, 10, 22, 16, 0, 0, 0, time.UTC), Valid: true},
				Subject:         sql.NullString{String: "Budget Sync Notes", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "granola-linked-budget",
				ConversationType:     "meeting",
				Title:                "Budget Sync Notes",
			},
			RawMIME:   []byte(`{"summary_text":"Budget notes"}`),
			RawFormat: "granola_json",
		})
		require.NoError(err)
		parsedEv, err := meetinglink.Parse(evtRef)
		require.NoError(err)
		parsedTr, err := meetinglink.Parse("msg:" + strconv.FormatInt(linkedTrID, 10))
		require.NoError(err)
		_, err = f.Store.DecideMeetingLinkContext(t.Context(), parsedEv, parsedTr, "link")
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		evtAnchorTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Around: evtRef,
			Before: 5, BeforeSet: true,
			After: 5, AfterSet: true,
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		linkedTrRef := "msg:" + strconv.FormatInt(linkedTrID, 10)
		for _, e := range evtAnchorTL.History {
			assert.NotEqual(linkedTrRef, e.Ref, "anchor calendar event's linked transcript must not appear twice")
		}
	})

	t.Run("backdated notes order by local_date and windowed person notes avoid pre-filter truncation", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		// Add a backdated note for 2026-10-01 (created today).
		_, err := f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
			LocalDate: "2026-10-01",
			Body:      "Backdated kickoff note",
			Author:    "owner",
			PersonIDs: []int64{alicePersonID},
		})
		require.NoError(err)
		// Add 26 newer notes on 2026-10-21 so they sort ahead of 2026-10-01 in
		// newest-first order and exceed maxNotesPerDay.
		for i := range 26 {
			_, err := f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
				LocalDate: "2026-10-21",
				Body:      fmt.Sprintf("Newer note %d", i),
				Author:    "owner",
				PersonIDs: []int64{alicePersonID},
			})
			require.NoError(err)
		}

		// Windowed query for 2026-10-01..2026-10-02 must find the backdated note
		// without being dropped behind the 26 newer notes, and its Entry.Time
		// must reflect 2026-10-01 (not CreatedAt).
		winTL, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			From:  "2026-10-01",
			To:    "2026-10-02",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		var backdated *timeline.Entry
		for i := range winTL.History {
			if winTL.History[i].Kind == "note" && winTL.History[i].AnchorRef == "2026-10-01" {
				backdated = &winTL.History[i]
			}
		}
		require.NotNil(backdated, "windowed relationship view must return matching note despite 26 newer notes")
		assert.Equal("2026-10-01", backdated.Time.UTC().Format(time.DateOnly))

		// Relationship view with only --to (valid or malformed) must reject.
		_, err = timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			To:    "2026-10-22",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(err, timeline.ErrInvalidRequest)
		_, err = timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			To:    "not-a-date",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(err, timeline.ErrInvalidRequest)

		// Unbounded query must return newest notes first and report Truncated.
		allTL, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.True(allTL.Truncated)
		assert.Equal("2026-10-22", allTL.Window.To, "backdated note CreatedAt must not extend Window.To past 2026-10-22")
	})

	t.Run("multi-day all-day and timed meetings appear on overlapped days and render end date in Markdown", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		// All-day Monday 2026-10-19 .. Friday 2026-10-23 (exclusive end 2026-10-24) with Alice.
		rawAllDay := `{"id":"evt-week-offsite","status":"confirmed","start":{"date":"2026-10-19"},"end":{"date":"2026-10-24"},"attendees":[{"email":"alice@example.test","displayName":"Alice"}]}`
		offsiteID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        calSrc.ID,
				SourceMessageID: "cal-week-offsite",
				MessageType:     "calendar_event",
				SentAt:          sql.NullTime{Time: time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC), Valid: true},
				Subject:         sql.NullString{String: "Team Offsite", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "cal-week-offsite",
				ConversationType:     "calendar",
				Title:                "Team Offsite",
			},
			RawMIME:   []byte(rawAllDay),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		alicePart := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
		require.NoError(f.Store.ReplaceMessageRecipients(offsiteID, "to", []int64{alicePart}, []string{"Alice"}))

		// Overnight timed meeting 2026-10-20 23:00 .. 2026-10-21 01:00 UTC with Alice.
		rawOvernight := `{"id":"evt-overnight","status":"confirmed","start":{"dateTime":"2026-10-20T23:00:00Z"},"end":{"dateTime":"2026-10-21T01:00:00Z"},"attendees":[{"email":"alice@example.test","displayName":"Alice"}]}`
		overnightID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        calSrc.ID,
				SourceMessageID: "cal-overnight",
				MessageType:     "calendar_event",
				SentAt:          sql.NullTime{Time: time.Date(2026, 10, 20, 23, 0, 0, 0, time.UTC), Valid: true},
				Subject:         sql.NullString{String: "Release Cutover", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "cal-overnight",
				ConversationType:     "calendar",
				Title:                "Release Cutover",
			},
			RawMIME:   []byte(rawOvernight),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(overnightID, "to", []int64{alicePart}, []string{"Alice"}))

		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		wedTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Date:  "2026-10-21",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.Len(wedTL.Days, 1)
		foundOffsite, foundOvernight := false, false
		for _, m := range wedTL.Days[0].Meetings {
			if m.Meeting == nil {
				continue
			}
			if m.Meeting.Title.Text == "Team Offsite" {
				foundOffsite = true
				assert.True(m.Meeting.AllDay)
				assert.Equal("2026-10-19", m.Meeting.StartDate)
			}
			if m.Meeting.Title.Text == "Release Cutover" {
				foundOvernight = true
			}
		}
		assert.True(foundOffsite, "Wednesday day view must include overlapping Mon-Fri all-day meeting")
		assert.True(foundOvernight, "Wednesday day view must include overlapping overnight timed meeting")
		// Overnight timed meeting in dated day section must show BOTH start and end dates,
		// and multi-day all-day meeting must show its occupied inclusive date range.
		wedMD := timeline.Markdown(wedTL)
		assert.Contains(wedMD, "- 2026-10-20 23:00-2026-10-21 01:00 [meeting] Release Cutover")
		assert.Contains(wedMD, "- 2026-10-19..2026-10-23 all-day [meeting] Team Offsite")

		// Relationship view on Wednesday must also include both overlapping meetings.
		relWedTL, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			Date:  "2026-10-21",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		relFoundOffsite, relFoundOvernight := false, false
		for _, e := range relWedTL.History {
			if e.Meeting == nil {
				continue
			}
			if e.Meeting.Title.Text == "Team Offsite" {
				relFoundOffsite = true
			}
			if e.Meeting.Title.Text == "Release Cutover" {
				relFoundOvernight = true
			}
		}
		assert.True(relFoundOffsite, "relationship view on Wednesday must include overlapping all-day meeting")
		assert.True(relFoundOvernight, "relationship view on Wednesday must include overlapping overnight timed meeting")

		// Multi-day timed event in Markdown Upcoming must show both start and end dates.
		multiMD := timeline.Markdown(&timeline.Timeline{
			Mode:     timeline.ModeDay,
			Timezone: "UTC",
			Window:   timeline.Window{From: "2026-10-22", To: "2026-10-22"},
			Upcoming: []timeline.Entry{
				{
					Kind:      "meeting",
					Ref:       "evt:77",
					AnchorRef: "evt:77",
					Time:      time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC),
					Meeting: &timeline.MeetingEntry{
						Title: timeline.UntrustedText{Text: "Annual Summit"},
						Start: time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC),
						End:   time.Date(2026, 10, 24, 17, 0, 0, 0, time.UTC),
					},
				},
			},
		})
		assert.Contains(multiMD, "2026-10-22 09:00-2026-10-24 17:00 [meeting] Annual Summit")
	})

	t.Run("configured timezone mismatch with activity index requires rebuild", func(t *testing.T) {
		ny, err := time.LoadLocation("America/New_York")
		require.NoError(t, err)
		mismatched := src
		mismatched.Location = ny
		_, err = timeline.Build(t.Context(), mismatched, timeline.Request{
			Date:  "2026-10-22",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(t, err, timeline.ErrActivityRebuildRequired)
	})

	t.Run("markdown renders loop responsibility and incomplete coverage warning", func(t *testing.T) {
		assert := assert.New(t)
		ts := time.Date(2026, 10, 22, 10, 0, 0, 0, time.UTC)
		tl := &timeline.Timeline{
			Mode:                    timeline.ModeDay,
			Timezone:                "UTC",
			Window:                  timeline.Window{From: "2026-10-22", To: "2026-10-22"},
			LoopsIncomplete:         true,
			LoopsSkippedUnparseable: 2,
			CalendarWarnings: []timeline.CalendarWarning{
				{Ref: "evt:99", Reason: "unsupported recurrence"},
			},
			Days: []timeline.Day{{Date: "2026-10-22"}},
			OpenLoops: []timeline.Entry{
				{
					Kind:      "loop",
					AnchorRef: "msg:1",
					Time:      ts,
					Loop: &timeline.LoopEntry{
						Kind:      loops.ReplyOwed,
						Channel:   "email",
						Person:    timeline.Person{Name: "Alice"},
						OwedSince: ts,
						Summary:   timeline.UntrustedText{Text: "Need signoff"},
					},
				},
				{
					Kind:      "loop",
					AnchorRef: "msg:2",
					Time:      ts,
					Loop: &timeline.LoopEntry{
						Kind:      loops.AwaitingReply,
						Channel:   "chat",
						Person:    timeline.Person{Name: "Bob"},
						OwedSince: ts,
						Summary:   timeline.UntrustedText{Text: "Sent proposal"},
					},
				},
			},
		}
		md := timeline.Markdown(tl)
		assert.Contains(md, "[waiting on you · email]")
		assert.Contains(md, "[waiting on them · chat]")
		assert.Contains(md, "Open loops coverage is incomplete")
		assert.Contains(md, "2 stored messages could not be read, so a reply in one may have settled a loop.")
		assert.Contains(md, "## Calendar warnings")
		assert.Contains(md, "- evt:99: unsupported recurrence")
		assert.Contains(md, "some calendar series could not be expanded")
	})

	t.Run("anchor equal-timestamp messages are included for datetime and sibling message anchors", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		ts := time.Date(2026, 10, 19, 10, 0, 0, 0, time.UTC)
		convA, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "eq-conv-a", "Eq A")
		require.NoError(err)
		convB, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "eq-conv-b", "Eq B")
		require.NoError(err)
		mA := f.NewMessage().WithSourceMessageID("eq-a").WithSubject("Eq A").WithSentAt(ts).Build()
		mA.ConversationID = convA
		mA.Snippet = sql.NullString{String: "Same timestamp A", Valid: true}
		idA, err := f.Store.UpsertMessage(mA)
		require.NoError(err)
		mB := f.NewMessage().WithSourceMessageID("eq-b").WithSubject("Eq B").WithSentAt(ts).Build()
		mB.ConversationID = convB
		mB.Snippet = sql.NullString{String: "Same timestamp B", Valid: true}
		idB, err := f.Store.UpsertMessage(mB)
		require.NoError(err)
		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		// Datetime anchor matching exact timestamp must include both messages.
		dtTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Around: ts.Format(time.RFC3339),
			Scope:  timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		foundA, foundB := false, false
		for _, e := range dtTL.History {
			if e.Burst != nil && e.Burst.AnchorMessageID == idA {
				foundA = true
			}
			if e.Burst != nil && e.Burst.AnchorMessageID == idB {
				foundB = true
			}
		}
		assert.True(foundA && foundB, "datetime anchor must include messages at the exact anchor timestamp")

		// Message anchor at idA must include sibling message idB at the same timestamp.
		msgTL, err := timeline.Build(t.Context(), src, timeline.Request{
			Around: "msg:" + strconv.FormatInt(idA, 10),
			Scope:  timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		foundSibling := false
		for _, e := range msgTL.History {
			if e.Burst != nil && e.Burst.AnchorMessageID == idB {
				foundSibling = true
			}
		}
		assert.True(foundSibling, "message anchor must include sibling messages sharing its exact timestamp")
	})

	t.Run("multi-day view keeps earlier day bursts when today exceeds per-day cap", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		yday := time.Date(2026, 10, 17, 12, 0, 0, 0, time.UTC)
		today := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
		convY, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, "yday-conv", "Yesterday")
		require.NoError(err)
		mY := f.NewMessage().WithSourceMessageID("yday-msg").WithSubject("Yesterday").WithSentAt(yday).Build()
		mY.ConversationID = convY
		mY.Snippet = sql.NullString{String: "Yesterday burst", Valid: true}
		_, err = f.Store.UpsertMessage(mY)
		require.NoError(err)
		for i := range 65 {
			cID, err := f.Store.EnsureConversation(t.Context(), f.Source.ID, fmt.Sprintf("busy-conv-%d", i), fmt.Sprintf("Busy %d", i))
			require.NoError(err)
			m := f.NewMessage().WithSourceMessageID(fmt.Sprintf("busy-msg-%d", i)).WithSubject(fmt.Sprintf("Busy %d", i)).WithSentAt(today.Add(time.Duration(i) * time.Minute)).Build()
			m.ConversationID = cID
			m.Snippet = sql.NullString{String: fmt.Sprintf("Busy snippet %d", i), Valid: true}
			_, err = f.Store.UpsertMessage(m)
			require.NoError(err)
		}
		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			From:  "2026-10-17",
			To:    "2026-10-18",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.True(tl.Truncated)
		require.Len(tl.Days, 2)
		assert.Equal("2026-10-18", tl.Days[0].Date)
		assert.Len(tl.Days[0].Bursts, 30)
		assert.Equal("2026-10-17", tl.Days[1].Date)
		require.Len(tl.Days[1].Bursts, 1)
		assert.Equal("Yesterday burst", tl.Days[1].Bursts[0].Burst.Snippet.Text)
	})

	t.Run("anchor caps surrounding meetings before resolving links and sets Truncated", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		base := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC)
		for i := range 22 {
			st := base.Add(time.Duration(i) * 15 * time.Minute)
			en := st.Add(10 * time.Minute)
			key := fmt.Sprintf("cap-cal-%d", i)
			raw := fmt.Sprintf(`{"id":%q,"status":"confirmed","start":{"dateTime":%q},"end":{"dateTime":%q}}`, key, st.Format(time.RFC3339), en.Format(time.RFC3339))
			_, err := f.Store.PersistMessage(&store.MessagePersistData{
				Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: key, MessageType: "calendar_event", Subject: sql.NullString{String: key, Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "calendar", Title: key},
				RawMIME:      []byte(raw), RawFormat: "gcal_json",
				Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
			})
			require.NoError(err)
		}
		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			Around:    "msg:" + strconv.FormatInt(msg1, 10),
			Before:    5,
			BeforeSet: true,
			After:     5,
			AfterSet:  true,
			Scope:     timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.True(tl.Truncated)
		meetingCount := 0
		for _, e := range tl.History {
			if e.Kind == "meeting" {
				meetingCount++
			}
		}
		assert.Equal(20, meetingCount)
	})

	t.Run("relationship view for meetings-only unbound participant returns meetings and transcripts", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		trSrc, err := f.Store.GetOrCreateSource("granola", "owner@example.test")
		require.NoError(err)
		grace := f.EnsureParticipant("grace@example.test", "Grace", "example.test")

		evStart := time.Date(2026, 10, 21, 14, 0, 0, 0, time.UTC)
		evRaw := fmt.Sprintf(`{"id":"evt-grace","status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"},"attendees":[{"email":"grace@example.test","displayName":"Grace"}]}`,
			evStart.Format(time.RFC3339), evStart.Add(30*time.Minute).Format(time.RFC3339))
		evID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        calSrc.ID,
				SourceMessageID: "evt-grace",
				MessageType:     "calendar_event",
				SentAt:          sql.NullTime{Time: evStart, Valid: true},
				Subject:         sql.NullString{String: "Grace Sync", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "evt-grace",
				ConversationType:     "calendar",
				Title:                "Grace Sync",
			},
			RawMIME:   []byte(evRaw),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(evID, "to", []int64{grace}, []string{"Grace"}))

		trStart := time.Date(2026, 10, 22, 11, 0, 0, 0, time.UTC)
		trID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        trSrc.ID,
				SourceMessageID: "tr-grace",
				MessageType:     "meeting_transcript",
				SentAt:          sql.NullTime{Time: trStart, Valid: true},
				Subject:         sql.NullString{String: "Grace Debrief", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "tr-grace",
				ConversationType:     "meeting",
				Title:                "Grace Debrief",
			},
			RawMIME:   []byte(`{"summary_text":"Debrief notes"}`),
			RawFormat: "granola_json",
		})
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(trID, "to", []int64{grace}, []string{"Grace"}))

		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "grace@example.test",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.NotNil(tl.Person)
		assert.Equal(int64(0), tl.Person.PersonID)
		assert.Equal(grace, tl.Person.ParticipantID)
		assert.Nil(tl.Person.Brief)
		assert.Empty(tl.OpenLoops)
		require.Len(tl.History, 2)
		assert.Equal("meeting", tl.History[0].Kind)
		assert.Equal("Grace Debrief", tl.History[0].Meeting.Title.Text)
		assert.Equal("meeting", tl.History[1].Kind)
		assert.Equal("Grace Sync", tl.History[1].Meeting.Title.Text)
		assert.Equal("2026-10-21", tl.Window.From)
		assert.Equal("2026-10-22", tl.Window.To)
	})

	t.Run("anchor mode rejects incompatible date options", func(t *testing.T) {
		require := require.New(t)
		for _, req := range []timeline.Request{
			{Around: "msg:" + strconv.FormatInt(msg1, 10), Date: "2026-10-01", Scope: timeline.Scope{Owner: true, AllowCalendar: true}},
			{Around: "msg:" + strconv.FormatInt(msg1, 10), Date: "not-a-date", Scope: timeline.Scope{Owner: true, AllowCalendar: true}},
			{Around: "msg:" + strconv.FormatInt(msg1, 10), From: "2026-10-01", To: "2026-10-02", Scope: timeline.Scope{Owner: true, AllowCalendar: true}},
			{Around: "msg:" + strconv.FormatInt(msg1, 10), Days: 3, Scope: timeline.Scope{Owner: true, AllowCalendar: true}},
		} {
			_, err := timeline.Build(t.Context(), src, req)
			require.ErrorIs(err, timeline.ErrInvalidRequest)
		}
	})

	t.Run("anchor mode explains the accepted formats for unsupported input", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		for _, around := range []string{"Dec 15", "Dec 15, 10:30", "   ", "msg:abc", "conv:0", "evt:bad"} {
			_, err := timeline.Build(t.Context(), src, timeline.Request{Around: around, Scope: timeline.Scope{Owner: true, AllowCalendar: true}})
			require.ErrorIs(err, timeline.ErrInvalidRequest, around)
			for _, format := range []string{"YYYY-MM-DD", "RFC3339", "msg:", "conv:", "evt:"} {
				assert.Contains(err.Error(), format, around)
			}
			assert.NotContains(err.Error(), "--around", around)
		}
	})

	t.Run("uninitialized activity index surfaces build guidance in Markdown even with notes", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		fresh := storetest.New(t)
		msg := fresh.NewMessage().WithSourceMessageID("unproj-1").WithSubject("Unprojected").WithSentAt(time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)).Build()
		_, err := fresh.Store.UpsertMessage(msg)
		require.NoError(err)
		_, err = fresh.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
			LocalDate: "2026-10-22",
			Author:    "owner",
			Body:      "Manual note before activity build",
		})
		require.NoError(err)

		freshSrc := timeline.Sources{
			Store:    fresh.Store,
			Location: time.UTC,
			Clock:    func() time.Time { return time.Date(2026, 10, 22, 18, 0, 0, 0, time.UTC) },
		}
		tl, err := timeline.Build(t.Context(), freshSrc, timeline.Request{
			Date:  "2026-10-22",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.True(tl.ActivityUninitialized)
		require.Len(tl.Days, 1)
		require.Len(tl.Days[0].Notes, 1)
		md := timeline.Markdown(tl)
		assert.Contains(md, "Manual note before activity build")
		assert.Contains(md, "Activity, history, and contact details may be incomplete until indexing finishes.")
		tl.Days[0].Notes = nil
		tl.ActivityUninitialized = false
		md = timeline.Markdown(tl)
		assert.Contains(md, "- (no projected activity)")
		assert.NotContains(md, "Activity, history, and contact details may be incomplete until indexing finishes.")
	})

	t.Run("over ten upcoming meetings tomorrow caps at ten and sets Truncated", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		fresh := storetest.New(t)
		calSrc, err := fresh.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		tomorrow := time.Date(2026, 10, 23, 8, 0, 0, 0, time.UTC)
		for i := range 12 {
			st := tomorrow.Add(time.Duration(i) * 30 * time.Minute)
			en := st.Add(20 * time.Minute)
			key := fmt.Sprintf("up-tomorrow-%d", i)
			raw := fmt.Sprintf(`{"id":%q,"status":"confirmed","start":{"dateTime":%q},"end":{"dateTime":%q}}`, key, st.Format(time.RFC3339), en.Format(time.RFC3339))
			_, err := fresh.Store.PersistMessage(&store.MessagePersistData{
				Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: key, MessageType: "calendar_event", Subject: sql.NullString{String: key, Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "calendar", Title: key},
				RawMIME:      []byte(raw), RawFormat: "gcal_json",
				Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
			})
			require.NoError(err)
		}
		proj, err := activity.NewProjector(activityrepo.New(fresh.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = proj.RunOnce(t.Context())
		require.NoError(err)

		freshSrc := timeline.Sources{
			Store:    fresh.Store,
			Location: time.UTC,
			Clock:    func() time.Time { return time.Date(2026, 10, 22, 18, 0, 0, 0, time.UTC) },
		}
		tl, err := timeline.Build(t.Context(), freshSrc, timeline.Request{
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Len(tl.Upcoming, 10)
		assert.True(tl.Truncated, "exceeding 10 upcoming meetings outside displayed dates must set Truncated")
	})

	t.Run("cancelled meeting anchor preserves status and renders cancelled label", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		cancelStart := time.Date(2026, 10, 22, 16, 0, 0, 0, time.UTC)
		rawCancel := fmt.Sprintf(`{"id":"evt-cancelled-anchor","status":"cancelled","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"}}`,
			cancelStart.Format(time.RFC3339), cancelStart.Add(30*time.Minute).Format(time.RFC3339))
		cancelID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        calSrc.ID,
				SourceMessageID: "cal-cancelled-anchor",
				MessageType:     "calendar_event",
				SentAt:          sql.NullTime{Time: cancelStart, Valid: true},
				Subject:         sql.NullString{String: "Cancelled Sync", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "cal-cancelled-anchor",
				ConversationType:     "calendar",
				Title:                "Cancelled Sync",
			},
			RawMIME:   []byte(rawCancel),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)

		tl, err := timeline.Build(t.Context(), src, timeline.Request{
			Around:    "evt:" + strconv.FormatInt(cancelID, 10),
			Before:    0,
			BeforeSet: true,
			After:     0,
			AfterSet:  true,
			Scope:     timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.Len(tl.History, 2)
		require.NotNil(tl.History[0].Note)
		require.NotNil(tl.History[1].Meeting)
		assert.Equal("cancelled", tl.History[1].Meeting.Status)
		md := timeline.Markdown(tl)
		assert.Contains(md, "[meeting cancelled] Cancelled Sync")
	})

	t.Run("uninitialized activity index returns setup guidance for message and conversation anchors", func(t *testing.T) {
		require := require.New(t)
		fresh := storetest.New(t)
		convID, err := fresh.Store.EnsureConversation(t.Context(), fresh.Source.ID, "unproj-conv", "Unprojected Thread")
		require.NoError(err)
		msg := fresh.NewMessage().WithSourceMessageID("unproj-anchor-1").WithSubject("Unprojected Thread").WithSentAt(time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)).Build()
		msg.ConversationID = convID
		msgID, err := fresh.Store.UpsertMessage(msg)
		require.NoError(err)

		freshSrc := timeline.Sources{
			Store:    fresh.Store,
			Location: time.UTC,
			Clock:    func() time.Time { return time.Date(2026, 10, 22, 18, 0, 0, 0, time.UTC) },
		}

		_, err = timeline.Build(t.Context(), freshSrc, timeline.Request{
			Around: "msg:" + strconv.FormatInt(msgID, 10),
			Scope:  timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(err, timeline.ErrActivityRebuildRequired)

		_, err = timeline.Build(t.Context(), freshSrc, timeline.Request{
			Around: "conv:" + strconv.FormatInt(convID, 10),
			Scope:  timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(err, timeline.ErrActivityRebuildRequired)

		// After initialization, genuinely missing references still return ErrUnknownReference.
		proj, err := activity.NewProjector(activityrepo.New(fresh.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = proj.RunOnce(t.Context())
		require.NoError(err)

		_, err = timeline.Build(t.Context(), freshSrc, timeline.Request{
			Around: "msg:999999",
			Scope:  timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(err, timeline.ErrUnknownReference)

		_, err = timeline.Build(t.Context(), freshSrc, timeline.Request{
			Around: "conv:999999",
			Scope:  timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.ErrorIs(err, timeline.ErrUnknownReference)
	})

	t.Run("skipped-midnight DST date and crossing range preserve civil dates and calendar boundaries", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		spLoc, err := time.LoadLocation("America/Sao_Paulo")
		require.NoError(err)

		fresh := storetest.New(t)
		calSrc, err := fresh.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)

		// America/Sao_Paulo skipped midnight 2018-11-04 00:00 (-03 -> -02 at 01:00).
		// 2018-11-04T02:30:00Z is 2018-11-03 23:30 -03 (Nov 3 local).
		// 2018-11-04T12:00:00Z is 2018-11-04 10:00 -02 (Nov 4 local).
		// 2018-11-05T12:00:00Z is 2018-11-05 10:00 -02 (Nov 5 local).
		for _, item := range []struct {
			key     string
			subject string
			sentAt  time.Time
		}{
			{"dst-nov3", "Nov 3 late message", time.Date(2018, 11, 4, 2, 30, 0, 0, time.UTC)},
			{"dst-nov4", "Nov 4 morning message", time.Date(2018, 11, 4, 12, 0, 0, 0, time.UTC)},
			{"dst-nov5", "Nov 5 morning message", time.Date(2018, 11, 5, 12, 0, 0, 0, time.UTC)},
		} {
			cID, err := fresh.Store.EnsureConversation(t.Context(), fresh.Source.ID, item.key, item.subject)
			require.NoError(err)
			m := fresh.NewMessage().WithSourceMessageID(item.key).WithSubject(item.subject).WithSentAt(item.sentAt).Build()
			m.ConversationID = cID
			m.Snippet = sql.NullString{String: item.subject, Valid: true}
			_, err = fresh.Store.UpsertMessage(m)
			require.NoError(err)
		}

		for _, note := range []struct {
			date string
			body string
		}{
			{"2018-11-03", "Nov 3 note"},
			{"2018-11-04", "Nov 4 note"},
			{"2018-11-05", "Nov 5 note"},
		} {
			_, err := fresh.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
				LocalDate: note.date,
				Author:    "owner",
				Body:      note.body,
			})
			require.NoError(err)
		}

		for _, ev := range []struct {
			key   string
			title string
			start time.Time
			end   time.Time
		}{
			// Nov 3 23:15 -03 .. 23:45 -03 (must NOT appear on Nov 4).
			{"evt-dst-nov3", "Nov 3 Late Call", time.Date(2018, 11, 4, 2, 15, 0, 0, time.UTC), time.Date(2018, 11, 4, 2, 45, 0, 0, time.UTC)},
			// Nov 4 09:00 -02 .. 10:00 -02.
			{"evt-dst-nov4", "Nov 4 Morning Sync", time.Date(2018, 11, 4, 11, 0, 0, 0, time.UTC), time.Date(2018, 11, 4, 12, 0, 0, 0, time.UTC)},
		} {
			raw := fmt.Sprintf(`{"id":%q,"status":"confirmed","start":{"dateTime":%q},"end":{"dateTime":%q}}`,
				ev.key, ev.start.Format(time.RFC3339), ev.end.Format(time.RFC3339))
			_, err := fresh.Store.PersistMessage(&store.MessagePersistData{
				Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: ev.key, MessageType: "calendar_event", SentAt: sql.NullTime{Time: ev.start, Valid: true}, Subject: sql.NullString{String: ev.title, Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: ev.key, ConversationType: "calendar", Title: ev.title},
				RawMIME:      []byte(raw), RawFormat: "gcal_json",
				Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
			})
			require.NoError(err)
		}

		proj, err := activity.NewProjector(activityrepo.New(fresh.Store), activity.Options{Timezone: "America/Sao_Paulo"})
		require.NoError(err)
		_, err = proj.RunOnce(t.Context())
		require.NoError(err)

		spSrc := timeline.Sources{
			Store:    fresh.Store,
			Location: spLoc,
			Clock:    func() time.Time { return time.Date(2018, 11, 4, 15, 0, 0, 0, time.UTC) },
		}

		// 1. Single skipped-midnight date.
		dayTL, err := timeline.Build(t.Context(), spSrc, timeline.Request{
			Date:  "2018-11-04",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.Window{From: "2018-11-04", To: "2018-11-04"}, dayTL.Window)
		require.Len(dayTL.Days, 1)
		assert.Equal("2018-11-04", dayTL.Days[0].Date)
		require.Len(dayTL.Days[0].Bursts, 1)
		assert.Equal("Nov 4 morning message", dayTL.Days[0].Bursts[0].Burst.Snippet.Text)
		require.Len(dayTL.Days[0].Notes, 1)
		assert.Equal("Nov 4 note", dayTL.Days[0].Notes[0].Note.Body.Text)
		assert.Equal("2018-11-04", dayTL.Days[0].Notes[0].Time.In(spLoc).Format(time.DateOnly))
		require.Len(dayTL.Days[0].Meetings, 1)
		assert.Equal("Nov 4 Morning Sync", dayTL.Days[0].Meetings[0].Meeting.Title.Text)

		// 2. Range crossing the skipped-midnight date.
		rangeTL, err := timeline.Build(t.Context(), spSrc, timeline.Request{
			From:  "2018-11-03",
			To:    "2018-11-05",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.Window{From: "2018-11-03", To: "2018-11-05"}, rangeTL.Window)
		require.Len(rangeTL.Days, 3)
		assert.Equal("2018-11-05", rangeTL.Days[0].Date)
		assert.Equal("2018-11-04", rangeTL.Days[1].Date)
		assert.Equal("2018-11-03", rangeTL.Days[2].Date)
		require.Len(rangeTL.Days[0].Bursts, 1)
		assert.Equal("Nov 5 morning message", rangeTL.Days[0].Bursts[0].Burst.Snippet.Text)
		require.Len(rangeTL.Days[1].Bursts, 1)
		assert.Equal("Nov 4 morning message", rangeTL.Days[1].Bursts[0].Burst.Snippet.Text)
		require.Len(rangeTL.Days[2].Bursts, 1)
		assert.Equal("Nov 3 late message", rangeTL.Days[2].Bursts[0].Burst.Snippet.Text)
		require.Len(rangeTL.Days[1].Notes, 1)
		assert.Equal("Nov 4 note", rangeTL.Days[1].Notes[0].Note.Body.Text)

		// 3. Default --days window ending on the skipped-midnight date.
		defaultTL, err := timeline.Build(t.Context(), spSrc, timeline.Request{
			Days:  2,
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.Window{From: "2018-11-03", To: "2018-11-04"}, defaultTL.Window)
		require.Len(defaultTL.Days, 2)
		assert.Equal("2018-11-04", defaultTL.Days[0].Date)
		assert.Equal("2018-11-03", defaultTL.Days[1].Date)
	})

	t.Run("all-day events across differing calendar and view timezones use civil dates for upcoming, anchoring, ordering, and windows", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		nyLoc, err := time.LoadLocation("America/New_York")
		require.NoError(err)

		fresh := storetest.New(t)
		alicePart := fresh.EnsureParticipant("alice-tz@example.test", "Alice TZ", "example.test")
		alicePerson, _, err := fresh.Store.CreatePersonFromParticipant(alicePart)
		require.NoError(err)
		_ = alicePerson

		calSrc, err := fresh.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		require.NoError(fresh.Store.UpdateSourceSyncConfig(t.Context(), calSrc.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))

		// Timed message with Alice on 2026-10-22 21:00 EDT (2026-10-23T01:00:00Z).
		msgAt := time.Date(2026, 10, 23, 1, 0, 0, 0, time.UTC)
		cID, err := fresh.Store.EnsureConversation(t.Context(), fresh.Source.ID, "tz-msg-conv", "Evening Check-in")
		require.NoError(err)
		m := fresh.NewMessage().WithSourceMessageID("tz-msg-1").WithSubject("Evening Check-in").WithSentAt(msgAt).Build()
		m.ConversationID = cID
		m.SenderID = sql.NullInt64{Int64: alicePart, Valid: true}
		m.Snippet = sql.NullString{String: "See you tomorrow", Valid: true}
		msgID, err := fresh.Store.UpsertMessage(m)
		require.NoError(err)
		require.NoError(fresh.Store.ReplaceMessageRecipients(msgID, "from", []int64{alicePart}, []string{"Alice TZ"}))

		// Timed meeting tonight at 2026-10-22 22:00 EDT (2026-10-23T02:00:00Z).
		lateStart := time.Date(2026, 10, 23, 2, 0, 0, 0, time.UTC)
		lateRaw := fmt.Sprintf(`{"id":"evt-tz-late","status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"}}`,
			lateStart.Format(time.RFC3339), lateStart.Add(30*time.Minute).Format(time.RFC3339))
		_, err = fresh.Store.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: "cal-tz-late", MessageType: "calendar_event", SentAt: sql.NullTime{Time: lateStart, Valid: true}, Subject: sql.NullString{String: "Late Night Call", Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: "cal-tz-late", ConversationType: "calendar", Title: "Late Night Call"},
			RawMIME:      []byte(lateRaw), RawFormat: "gcal_json",
			Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)

		// All-day event on UTC calendar for 2026-10-23 (Start = 2026-10-23T00:00:00Z).
		allDayRaw := `{"id":"evt-tz-allday","status":"confirmed","start":{"date":"2026-10-23"},"end":{"date":"2026-10-24"},"attendees":[{"email":"alice-tz@example.test","displayName":"Alice TZ"}]}`
		allDayID, err := fresh.Store.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: "cal-tz-allday", MessageType: "calendar_event", SentAt: sql.NullTime{Time: time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC), Valid: true}, Subject: sql.NullString{String: "Summit Day", Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: "cal-tz-allday", ConversationType: "calendar", Title: "Summit Day"},
			RawMIME:      []byte(allDayRaw), RawFormat: "gcal_json",
			Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		require.NoError(fresh.Store.ReplaceMessageRecipients(allDayID, "to", []int64{alicePart}, []string{"Alice TZ"}))

		proj, err := activity.NewProjector(activityrepo.New(fresh.Store), activity.Options{Timezone: "America/New_York"})
		require.NoError(err)
		_, err = proj.RunOnce(t.Context())
		require.NoError(err)

		// Clock is 2026-10-22 21:00 EDT (2026-10-23T01:00:00Z): past UTC midnight of Oct 23,
		// but still Oct 22 in America/New_York.
		nySrc := timeline.Sources{
			Store:    fresh.Store,
			Location: nyLoc,
			Clock:    func() time.Time { return time.Date(2026, 10, 23, 1, 0, 0, 0, time.UTC) },
		}

		// 1. Day view for today (Oct 22 EDT): tomorrow's all-day event must still be in Upcoming,
		// ordered after tonight's 22:00 EDT timed call, while preserving original UTC Start timestamp.
		dayTL, err := timeline.Build(t.Context(), nySrc, timeline.Request{
			Date:  "2026-10-22",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		require.Len(dayTL.Upcoming, 2)
		assert.Equal("Late Night Call", dayTL.Upcoming[0].Meeting.Title.Text)
		assert.Equal("Summit Day", dayTL.Upcoming[1].Meeting.Title.Text)
		assert.Equal(time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC), dayTL.Upcoming[1].Meeting.Start)

		// 2. Anchor view with before=0, after=0 on the all-day event must report window 2026-10-23..2026-10-23.
		anchorTL, err := timeline.Build(t.Context(), nySrc, timeline.Request{
			Around:    "evt:" + strconv.FormatInt(allDayID, 10),
			Before:    0,
			BeforeSet: true,
			After:     0,
			AfterSet:  true,
			Scope:     timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.Window{From: "2026-10-23", To: "2026-10-23"}, anchorTL.Window)
		require.NotNil(anchorTL.Anchor)
		assert.Equal("2026-10-23", anchorTL.Anchor.Time.In(nyLoc).Format(time.DateOnly))
		require.Len(anchorTL.History, 1)
		assert.Equal(time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC), anchorTL.History[0].Meeting.Start)

		// 3. Unbounded relationship view with Alice: Oct 23 all-day meeting must sort newer
		// than Oct 22 21:00 EDT message and span Window 2026-10-22..2026-10-23.
		relTL, err := timeline.Build(t.Context(), nySrc, timeline.Request{
			With:  "alice-tz@example.test",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.Equal(timeline.Window{From: "2026-10-22", To: "2026-10-23"}, relTL.Window)
		require.Len(relTL.History, 2)
		assert.Equal("meeting", relTL.History[0].Kind)
		assert.Equal("Summit Day", relTL.History[0].Meeting.Title.Text)
		assert.Equal(time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC), relTL.History[0].Meeting.Start)
		assert.Equal("burst", relTL.History[1].Kind)
	})

	const cancelled = `"status":"cancelled"`
	testSeries := func(t *testing.T, rule string, dated bool, editsByYear map[int]string) *timeline.Timeline {
		t.Helper()
		require := require.New(t)
		fresh := storetest.New(t)
		colleaguePart := fresh.EnsureParticipant("former-colleague@example.test", "Former Colleague", "example.test")
		_, _, err := fresh.Store.CreatePersonFromParticipant(colleaguePart)
		require.NoError(err)

		calSrc, err := fresh.Store.GetOrCreateSource("gcal", "owner@example.test")
		require.NoError(err)
		require.NoError(fresh.Store.UpdateSourceSyncConfig(t.Context(), calSrc.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))

		const key = "Lunch"
		seriesStart := time.Date(2023, 3, 1, 15, 0, 0, 0, time.UTC)
		if rule == "FREQ=MONTHLY" && !dated {
			seriesStart = time.Date(2026, 10, 1, 15, 0, 0, 0, time.UTC)
		}
		recurrence, err := json.Marshal(strings.Split("RRULE:"+rule, "\n"))
		require.NoError(err)
		seriesEnd := seriesStart.Add(30 * time.Minute)
		rawSeries := fmt.Sprintf(`{"id":%q,"status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"},"recurrence":%s,"attendees":[{"email":"former-colleague@example.test","displayName":"Former Colleague"}]}`,
			key, seriesStart.Format(time.RFC3339), seriesEnd.Format(time.RFC3339), recurrence)
		seriesID, err := fresh.Store.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: key, MessageType: "calendar_event", SentAt: sql.NullTime{Time: seriesStart, Valid: true}, Subject: sql.NullString{String: key, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "calendar", Title: key},
			RawMIME:      []byte(rawSeries), RawFormat: "gcal_json",
			Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		require.NoError(fresh.Store.ReplaceMessageRecipients(seriesID, "to", []int64{colleaguePart}, []string{"Former Colleague"}))
		for year, fields := range editsByYear {
			at := seriesStart.AddDate(year-seriesStart.Year(), 0, 0)
			id := fmt.Sprintf("%s_%s", key, at.Format("20060102T150405Z"))
			raw := fmt.Sprintf(`{"id":%q,%s,"recurringEventId":%q,"originalStartTime":{"dateTime":%q,"timeZone":"UTC"}}`, id, fields, key, at.Format(time.RFC3339))
			editID, err := fresh.Store.PersistMessage(&store.MessagePersistData{
				Message:      &store.Message{SourceID: calSrc.ID, SourceMessageID: id, MessageType: "calendar_event", SentAt: sql.NullTime{Time: at, Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: key, ConversationType: "calendar", Title: key},
				RawMIME:      []byte(raw), RawFormat: "gcal_json",
				Metadata: &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
			})
			require.NoError(err)
			if fields != cancelled {
				require.NoError(fresh.Store.ReplaceMessageRecipients(editID, "to", []int64{colleaguePart}, []string{"Former Colleague"}))
			}
		}
		proj, err := activity.NewProjector(activityrepo.New(fresh.Store), activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = proj.RunOnce(t.Context())
		require.NoError(err)

		freshSrc := timeline.Sources{
			Store:    fresh.Store,
			Location: time.UTC,
			Clock:    func() time.Time { return time.Date(2026, 10, 22, 18, 0, 0, 0, time.UTC) },
		}
		req := timeline.Request{
			With:  "former-colleague@example.test",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		}
		if dated {
			req.From, req.To = "2023-03-01", "2023-03-31"
		}
		tl, err := timeline.Build(t.Context(), freshSrc, req)
		require.NoError(err)
		return tl
	}
	t.Run("undated relationship view warns about partial series", func(t *testing.T) {
		assert.True(t, testSeries(t, "FREQ=MONTHLY", false, nil).Truncated)
		assert.True(t, testSeries(t, "FREQ=MONTHLY;COUNT=24", false, nil).Truncated)
		assert.False(t, testSeries(t, "FREQ=MONTHLY", true, nil).Truncated)
	})
	t.Run("excluded dates do not count as omitted history", func(t *testing.T) {
		tl := testSeries(t, "FREQ=YEARLY;COUNT=4\nEXDATE:20230301T150000Z,20240301T150000Z,20250301T150000Z", false, nil)
		require.Len(t, tl.History, 1)
		assert.False(t, tl.Truncated)
	})
	t.Run("a meeting underway when history begins is not omitted", func(t *testing.T) {
		tl := testSeries(t, "FREQ=YEARLY;COUNT=4\nEXDATE:20230301T150000Z,20240301T150000Z,20250301T150000Z\nRDATE:20251022T174500Z", false, nil)
		require.Len(t, tl.History, 2)
		assert.False(t, tl.Truncated)
	})
	t.Run("a meeting moved into the window is not omitted", func(t *testing.T) {
		tl := testSeries(t, "FREQ=YEARLY;COUNT=5", false, map[int]string{
			2023: cancelled, 2024: cancelled, 2025: cancelled,
			2027: `"status":"confirmed","start":{"dateTime":"2026-11-01T15:00:00Z","timeZone":"UTC"},"end":{"dateTime":"2026-11-01T15:30:00Z","timeZone":"UTC"}`,
		})
		require.Len(t, tl.History, 2)
		assert.Equal(t, "2026-11-01", tl.History[0].Time.UTC().Format(time.DateOnly))
		assert.False(t, tl.Truncated)
	})
	t.Run("cancelled dates outside the window do not count as omitted meetings", func(t *testing.T) {
		tl := testSeries(t, "FREQ=YEARLY;COUNT=5", false, map[int]string{2023: cancelled, 2024: cancelled, 2025: cancelled, 2027: cancelled})
		require.Len(t, tl.History, 1)
		assert.False(t, tl.Truncated)
	})
	t.Run("a remaining future date counts as omitted", func(t *testing.T) {
		assert.True(t, testSeries(t, "FREQ=YEARLY;COUNT=5", false, map[int]string{2023: cancelled, 2024: cancelled, 2025: cancelled}).Truncated)
	})
	t.Run("extra date before the history window", func(t *testing.T) {
		assert.True(t, testSeries(t, "FREQ=WEEKLY;COUNT=3\nRDATE:20210101T150000Z", false, nil).Truncated)
	})
	t.Run("undated relationship view includes older completed recurring series", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		tl := testSeries(t, "FREQ=WEEKLY;COUNT=3", false, nil)
		assert.False(tl.Truncated)
		require.Len(tl.History, 3, "undated relationship view must include completed recurring series older than 1 year")
		assert.Equal("2023-03-15", tl.History[0].Time.UTC().Format(time.DateOnly))
		assert.Equal("2023-03-08", tl.History[1].Time.UTC().Format(time.DateOnly))
		assert.Equal("2023-03-01", tl.History[2].Time.UTC().Format(time.DateOnly))
		assert.Equal(timeline.Window{From: "2023-03-01", To: "2023-03-15"}, tl.Window)
	})
}

func TestTimelineDefaultDayIncludesOlderMailWithRecentNote(t *testing.T) {
	f := storetest.New(t)
	day := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)
	f.NewMessage().WithSourceMessageID("older-mail").WithSentAt(day).Create(t, f.Store)
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	src := timeline.Sources{Store: f.Store, Location: time.UTC}
	_, err = f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{LocalDate: "2026-12-22", Body: "Recent note", Author: "owner"})
	require.NoError(t, err)
	src.Clock = func() time.Time { return time.Date(2026, 12, 22, 18, 0, 0, 0, time.UTC) }
	tl, err := timeline.Build(t.Context(), src, timeline.Request{Scope: timeline.Scope{Owner: true}})
	require.NoError(t, err)
	assert.Equal(t, timeline.Window{From: "2026-12-21", To: "2026-12-22"}, tl.Window)
	require.Len(t, tl.Days, 1)
	assert.Len(t, tl.Days[0].Notes, 1)
	require.NotEmpty(t, tl.History)
	assert.Equal(t, "2026-10-22", tl.History[0].Time.Format(time.DateOnly))
	previous, err := timeline.Build(t.Context(), src, timeline.Request{Date: "2026-12-21", Scope: timeline.Scope{Owner: true}})
	require.NoError(t, err)
	assert.Empty(t, previous.History)
}

func TestTimelineDateAnchorUsesLocalNoonAcrossDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	f := storetest.New(t)
	src := timeline.Sources{
		Store:    f.Store,
		Location: ny,
		Clock:    func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) },
	}

	tests := []struct {
		name string
		date string
		want time.Time
	}{
		{name: "standard time", date: "2026-03-07", want: time.Date(2026, 3, 7, 17, 0, 0, 0, time.UTC)},
		{name: "spring forward", date: "2026-03-08", want: time.Date(2026, 3, 8, 16, 0, 0, 0, time.UTC)},
		{name: "fall back", date: "2026-11-01", want: time.Date(2026, 11, 1, 17, 0, 0, 0, time.UTC)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tl, err := timeline.Build(t.Context(), src, timeline.Request{
				Around:    tc.date,
				Before:    0,
				BeforeSet: true,
				After:     0,
				AfterSet:  true,
				Scope:     timeline.Scope{Owner: true},
			})
			require.NoError(t, err)
			require.NotNil(t, tl.Anchor)
			assert.Equal(t, tc.want, tl.Anchor.Time.UTC())
			assert.Equal(t, "12:00", tl.Anchor.Time.In(ny).Format("15:04"))
		})
	}
}

// A long event brings in notes for the day it is listed on, not every day it covers.
func TestTimelineAnchorLongEventNotes(t *testing.T) {
	f := storetest.New(t)
	calSrc, err := f.Store.GetOrCreateSource("gcal", "owner@example.test")
	require.NoError(t, err)
	require.NoError(t, f.Store.UpdateSourceSyncConfig(t.Context(), calSrc.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))
	_, err = f.Store.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "sabbatical",
			MessageType:     "calendar_event",
			SentAt:          sql.NullTime{Time: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC), Valid: true},
			Subject:         sql.NullString{String: "Sabbatical", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "sabbatical", ConversationType: "calendar", Title: "Sabbatical",
		},
		RawMIME:   []byte(`{"id":"sabbatical","status":"confirmed","start":{"date":"2026-10-20"},"end":{"date":"2027-04-20"}}`),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(t, err)
	for _, date := range []string{"2026-10-20", "2026-10-21", "2026-11-02", "2026-11-03"} {
		_, err = f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
			LocalDate: date, Body: date, Author: "owner",
		})
		require.NoError(t, err)
	}

	tl, err := timeline.Build(t.Context(), timeline.Sources{Store: f.Store, Location: time.UTC}, timeline.Request{
		Around: "2026-11-02", Scope: timeline.Scope{Owner: true, AllowCalendar: true},
	})
	require.NoError(t, err)
	var got []string
	for _, entry := range tl.History {
		if entry.Meeting != nil {
			got = append(got, entry.Meeting.Title.Text)
		}
		if entry.Note != nil {
			got = append(got, entry.Note.Body.Text)
		}
	}
	assert.Equal(t, []string{"Sabbatical", "2026-10-20", "2026-11-02"}, got)
}

type stubAgendaSource struct {
	result personagenda.Result
}

func (s stubAgendaSource) List(_ context.Context, _ int64) (personagenda.Result, error) {
	return s.result, nil
}

func TestTimelineRelationshipAgendaTruncation(t *testing.T) {
	f := storetest.New(t)
	alex := f.EnsureParticipant("alex@example.org", "Alex Example", "example.org")
	_, _, err := f.Store.CreatePersonFromParticipant(alex)
	require.NoError(t, err)

	makeItems := func(count int) []personagenda.Item {
		items := make([]personagenda.Item, 0, count)
		for i := 1; i <= count; i++ {
			items = append(items, personagenda.Item{Title: fmt.Sprintf("Proposal %02d", i)})
		}
		return items
	}

	t.Run("ten non-empty items plus blank items are not truncated", func(t *testing.T) {
		items := append(makeItems(10), personagenda.Item{Title: "   "}, personagenda.Item{Title: ""})
		tl, err := timeline.Build(t.Context(), timeline.Sources{
			Store:    f.Store,
			Location: time.UTC,
			Agenda:   stubAgendaSource{result: personagenda.Result{Items: items}},
		}, timeline.Request{
			With:  "alex@example.org",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(t, err)
		require.NotNil(t, tl.Person)
		assert.Len(t, tl.Person.Agenda, 10)
		assert.Equal(t, "Proposal 10", tl.Person.Agenda[9])
		assert.False(t, tl.Person.AgendaTruncated)
		assert.False(t, tl.Truncated)
		md := timeline.Markdown(tl)
		assert.Contains(t, md, "- Proposal 10\n")
		assert.NotContains(t, md, "more agenda items exist")
		assert.NotContains(t, md, "Results capped to per-section limits")
	})

	t.Run("eleven open items caps at ten and signals truncation in JSON and Markdown", func(t *testing.T) {
		tl, err := timeline.Build(t.Context(), timeline.Sources{
			Store:    f.Store,
			Location: time.UTC,
			Agenda:   stubAgendaSource{result: personagenda.Result{Items: makeItems(11)}},
		}, timeline.Request{
			With:  "alex@example.org",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(t, err)
		require.NotNil(t, tl.Person)
		assert.Len(t, tl.Person.Agenda, 10)
		assert.Equal(t, "Proposal 01", tl.Person.Agenda[0])
		assert.Equal(t, "Proposal 10", tl.Person.Agenda[9])
		assert.True(t, tl.Person.AgendaTruncated)
		assert.True(t, tl.Truncated)

		raw, err := json.Marshal(tl)
		require.NoError(t, err)
		assert.Contains(t, string(raw), `"agenda_truncated":true`)
		assert.Contains(t, string(raw), `"truncated":true`)

		md := timeline.Markdown(tl)
		assert.Contains(t, md, "### Agenda\n")
		assert.Contains(t, md, "- Proposal 10\n")
		assert.NotContains(t, md, "Proposal 11")
		assert.Contains(t, md, "more agenda items exist")
		assert.Contains(t, md, "Results capped to per-section limits")
	})

	t.Run("upstream truncated agenda with fewer than ten items still signals truncation", func(t *testing.T) {
		tl, err := timeline.Build(t.Context(), timeline.Sources{
			Store:    f.Store,
			Location: time.UTC,
			Agenda:   stubAgendaSource{result: personagenda.Result{Items: makeItems(3), Truncated: true}},
		}, timeline.Request{
			With:  "alex@example.org",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(t, err)
		require.NotNil(t, tl.Person)
		assert.Len(t, tl.Person.Agenda, 3)
		assert.True(t, tl.Person.AgendaTruncated)
		assert.True(t, tl.Truncated)
		assert.Contains(t, timeline.Markdown(tl), "more agenda items exist")
	})
}
