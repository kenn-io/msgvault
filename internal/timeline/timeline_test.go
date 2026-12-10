package timeline_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strconv"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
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

	projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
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
		require.Len(tl.History, 1, "before=0 after=0 must not include surrounding 48h meetings")
		assert.True(tl.History[0].Anchor)
		assert.Equal(msgRef, tl.History[0].Ref)
		require.NotNil(tl.History[0].Message)
		assert.Equal("Draft attached", tl.History[0].Message.Snippet.Text)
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
		projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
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
		projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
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
		// Add 26 older notes on 2026-09-01 to exceed maxNotesPerDay=25.
		for i := range 26 {
			_, err := f.Store.CreateDailyNoteEntryContext(t.Context(), store.DailyNoteEntryInput{
				LocalDate: "2026-09-01",
				Body:      fmt.Sprintf("Older note %d", i),
				Author:    "owner",
				PersonIDs: []int64{alicePersonID},
			})
			require.NoError(err)
		}

		// Windowed query for 2026-10-01..2026-10-02 must find the backdated note
		// without being dropped behind the 26 older notes, and its Entry.Time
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
		require.NotNil(backdated, "windowed relationship view must return matching note despite older notes")
		assert.Equal("2026-10-01", backdated.Time.UTC().Format(time.DateOnly))

		// Unbounded query must return newest notes first and report Truncated.
		allTL, err := timeline.Build(t.Context(), src, timeline.Request{
			With:  "alice@example.test",
			Scope: timeline.Scope{Owner: true, AllowCalendar: true},
		})
		require.NoError(err)
		assert.True(allTL.Truncated)
		assert.Equal("2026-10-22", allTL.Window.To, "backdated note CreatedAt must not extend Window.To past 2026-10-22")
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
		projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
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
		projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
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
}
