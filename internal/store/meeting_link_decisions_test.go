package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/sourcescope"
)

func TestMeetingLinkDecisionReadsOnlyRequestedOccurrence(t *testing.T) {
	r := require.New(t)
	base := newRFC822IDBackfillBackendStore(t)
	raw := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=3"]}`
	_, event := calendarFixture(t, base, "separate-series", raw)
	_, duplicate := calendarFixture(t, base, "separate-duplicate", raw, "duplicate@example.com")
	var firstNote int64
	for i := range 3 {
		_, note := projectionFixture(t, base, fmt.Sprintf("separate-note-%d", i), "meeting_json", `{}`)
		if i == 0 {
			firstNote = note
		}
		date := time.Date(2027, 3, 14+7*i, 10, 0, 0, 0, time.UTC).Format("20060102T150405Z")
		occurrence, err := meetinglink.Parse(fmt.Sprintf("evt:%d@%s", duplicate, date))
		r.NoError(err)
		saveMeetingLink(t, base, occurrence, meetinglink.Ref{Kind: "msg", MessageID: note})
	}
	_, err := base.MergeDuplicates(t.Context(), event, []int64{duplicate}, "series-dedup")
	r.NoError(err)
	occurrence, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T100000Z", event))
	r.NoError(err)
	record, err := base.MeetingRecordContext(t.Context(), occurrence)
	r.NoError(err)
	r.Equal([]int64{firstNote}, record.MessageIDs)
}

// TestMeetingChoices runs the tests below on one archive, cleared before each.
// Opening an archive and compiling its statements costs more than most of them.
func TestMeetingChoices(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *Store)
	}{
		{"ScopedReadHidesOtherSource", testMeetingDecisionScopedReadHidesOtherSource},
		{"GroupsLinkAndSplit", testMeetingLinkDecisionGroupsLinkAndSplit},
		{"TranscriptGroupsFollowChoices", testMeetingTranscriptGroupsFollowChoices},
		{"ConflictIdempotenceAndClear", testMeetingLinkDecisionConflictIdempotenceAndClear},
		{"SplitCopiesKeepsExplicitNoteLink", testMeetingLinkDecisionSplitCopiesKeepsExplicitNoteLink},
		{"UndoKeepsDuplicateChoices", testMeetingLinkDecisionUndoKeepsDuplicateChoices},
		{"FollowsStandaloneIntoSeries", testMeetingLinkDecisionFollowsStandaloneIntoSeries},
		{"UnsupportedSeries", testMeetingLinkDecisionUnsupportedSeries},
		{"FollowsOrphanExceptionToMaster", testMeetingLinkDecisionFollowsOrphanExceptionToMaster},
		{"RemappedConflictRemainsReadable", testMeetingLinkDecisionRemappedConflictRemainsReadable},
		{"JoinsEventsAndSplits", testMeetingLinkDecisionJoinsEventsAndSplits},
		{"DropsInvalidEndpoint", testMeetingLinkDecisionDropsInvalidEndpoint},
		{"ClearAfterBothCopiesDedup", testMeetingLinkDecisionClearAfterBothCopiesDedup},
		{"ClearAfterDedupPreservesOtherOccurrence", testMeetingDecisionClearAfterDedupPreservesOtherOccurrence},
		{"InterleavedCleanupUndo", testMeetingLinkDecisionInterleavedCleanupUndo},
		{"DiscoversSavedDates", testMeetingLinkDecisionDiscoversSavedDates},
		{"UntimedCopyBecomesSeries", testMeetingLinkDecisionUntimedCopyBecomesSeries},
		{"SeriesChoices", testMeetingLinkDecisionSeriesChoices},
		{"GraphResolvesLinkedOccurrencesWithinBudget", testMeetingDecisionGraphResolvesLinkedOccurrencesWithinBudget},
		{"TranscriptGroupsRejectIncompleteRecurrenceExpansion", testMeetingTranscriptGroupsRejectIncompleteRecurrenceExpansion},
		{"EditedOccurrenceReferences", testMeetingLinkDecisionEditedOccurrenceReferences},
		{"RepeatingOriginalReferencesAfterDedup", testMeetingDecisionRepeatingOriginalReferencesAfterDedup},
		{"ResetAfterSeriesUpdate", testMeetingDecisionResetAfterSeriesUpdate},
		{"WrongKindResetDoesNotClearChoice", testMeetingDecisionWrongKindResetDoesNotClearChoice},
		{"RejectsWrongOccurrence", testMeetingDecisionRejectsWrongOccurrence},
		{"RejectsSameCopyAndInvalidDecision", testMeetingDecisionRejectsSameCopyAndInvalidDecision},
		{"RescheduledReset", testMeetingDecisionRescheduledReset},
		{"DedupCollisionPriority", testMeetingDecisionDedupCollisionPriority},
		{"PurgeKeepsNewestChoice", testMeetingDecisionPurgeKeepsNewestChoice},
		{"SourceMergeReplacesPreviouslyVisibleCopy", testMeetingDecisionSourceMergeReplacesPreviouslyVisibleCopy},
		{"SourceMergeKeepsNewerSplit", testMeetingDecisionSourceMergeKeepsNewerSplit},
		{"DedupBetweenDuplicates", testMeetingDecisionDedupBetweenDuplicates},
		{"NotesOnlySavedChoices", testMeetingDecisionNotesOnlySavedChoices},
		{"FractionalException", testMeetingDecisionFractionalException},
		{"CleanupPreservesMergedChoice", testMeetingDecisionCleanupPreservesMergedChoice},
		{"NotesSplitFromEarlierEvent", testMeetingNotesSplitFromEarlierEvent},
		{"ChannelPurgePreservesChoice", testMeetingDecisionChannelPurgePreservesChoice},
		{"SurvivesRemovalOfVisibleCopy", testMeetingDecisionSurvivesRemovalOfVisibleCopy},
		{"RemovalKeepsNewestChoiceOnRestoredCopy", testMeetingDecisionRemovalKeepsNewestChoiceOnRestoredCopy},
		{"RemovalRestoresChosenCopyAmongDuplicates", testMeetingDecisionRemovalRestoresChosenCopyAmongDuplicates},
		{"GCAfterSourceMerges", testMeetingDecisionGCAfterSourceMerges},
		{"PurgeAnotherBatchKeepsSurvivingChoices", testMeetingDecisionPurgeAnotherBatchKeepsSurvivingChoices},
		{"PurgeKeepsVisibleChoiceOnCollision", testMeetingDecisionPurgeKeepsVisibleChoiceOnCollision},
		{"PurgeAndUndoCopies", testMeetingDecisionPurgeAndUndoCopies},
		{"ClearCopiesThatResolveToSameMessage", testMeetingDecisionClearCopiesThatResolveToSameMessage},
		{"SourceMergeFollowNewLiveCalendarCopy", testMeetingDecisionSourceMergeFollowNewLiveCalendarCopy},
		{"RemoveSourceWithKeptAndLinkedCopies", testMeetingDecisionRemoveSourceWithKeptAndLinkedCopies},
		{"DedupEditedOccurrenceWithoutSeries", testMeetingDecisionDedupEditedOccurrenceWithoutSeries},
		{"RemoveSeriesSourceAfterEditedCopyMerge", testMeetingDecisionRemoveSeriesSourceAfterEditedCopyMerge},
		{"EditedCopyFollowsMergedSeries", testMeetingDecisionEditedCopyFollowsMergedSeries},
		{"ScopedReadFollowsEditedCopyToSeries", testMeetingDecisionScopedReadFollowsEditedCopyToSeries},
		{"PurgeRescheduledCopyKeepsOriginalChoice", testMeetingDecisionPurgeRescheduledCopyKeepsOriginalChoice},
		{"PurgeRescheduledCopyKeepsNewestChoice", testMeetingDecisionPurgeRescheduledCopyKeepsNewestChoice},
		{"EditedCopyAfterSeriesShortened", testMeetingDecisionEditedCopyAfterSeriesShortened},
		{"EditsAfterSeriesMerge", testMeetingDecisionEditsAfterSeriesMerge},
		{"PurgeEditedCopy", testMeetingDecisionPurgeEditedCopy},
		{"UndatedEditGainsTime", testMeetingDecisionUndatedEditGainsTime},
		{"RemoveSourceKeepsEditedOccurrenceKey", testMeetingDecisionRemoveSourceKeepsEditedOccurrenceKey},
		{"EditedOriginalTimeChanges", testMeetingDecisionEditedOriginalTimeChanges},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearSources(t, st)
			tc.run(t, st)
		})
	}
}

func testMeetingDecisionScopedReadHidesOtherSource(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	visible, err := st.GetOrCreateSource("meeting_import", "visible@example.com")
	r.NoError(err)
	hidden, err := st.GetOrCreateSource("meeting_import", "hidden@example.com")
	r.NoError(err)
	var refs []meetinglink.Ref
	for i, source := range []int64{visible.ID, hidden.ID} {
		key := fmt.Sprintf("note-%d", i)
		id, err := st.PersistMessage(&MessagePersistData{Message: &Message{SourceID: source, SourceMessageID: key, MessageType: "meeting_transcript"}, Conversation: &ConversationPersistData{SourceConversationID: key, ConversationType: "meeting"}, RawMIME: []byte(`{}`), RawFormat: "meeting_json"})
		r.NoError(err)
		refs = append(refs, meetinglink.Ref{Kind: "msg", MessageID: id})
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), refs[0], refs[1], "link")
	r.NoError(err)
	ctx := sourcescope.WithSourceIDs(t.Context(), []int64{visible.ID})
	record, err := st.MeetingRecordContext(ctx, refs[0])
	r.NoError(err)
	r.Equal([]int64{refs[0].MessageID}, record.MessageIDs)
	r.Empty(record.Links)
	_, err = st.DecideMeetingLinkContext(ctx, refs[0], refs[1], "clear")
	r.ErrorIs(err, sql.ErrNoRows)
	record, err = st.MeetingRecordContext(t.Context(), refs[0])
	r.NoError(err)
	r.Equal([]int64{refs[0].MessageID, refs[1].MessageID}, record.MessageIDs)
}

func testMeetingLinkDecisionGroupsLinkAndSplit(t *testing.T, st *Store) {
	t.Helper()
	requirements := require.New(t)
	groups := [2][]int64{}
	for group := range 2 {
		raw := fmt.Sprintf(`{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"group%d_20270314T100000Z"}}`, group)
		for i := range 3 {
			_, id := projectionFixture(t, st, fmt.Sprintf("group-%d-%d", group, i), "granola_json", raw)
			groups[group] = append(groups[group], id)
		}
	}
	ref := func(id int64) meetinglink.Ref {
		return meetinglink.Ref{Kind: "msg", MessageID: id}
	}
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(groups[0][0]), ref(groups[1][0]), "link")
	requirements.NoError(err)
	all := append(append([]int64{}, groups[0]...), groups[1]...)
	for _, id := range []int64{groups[0][0], groups[0][1], groups[1][0], groups[1][2]} {
		record, err := st.MeetingRecordContext(t.Context(), ref(id))
		requirements.NoError(err)
		requirements.Equal(all, record.MessageIDs)
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(groups[0][0]), ref(groups[0][1]), "unlink")
	requirements.NoError(err)
	joined := append(append([]int64{groups[0][0]}, groups[0][2:]...), groups[1]...)
	for _, id := range []int64{groups[0][0], groups[0][2], groups[1][0]} {
		record, err := st.MeetingRecordContext(t.Context(), ref(id))
		requirements.NoError(err)
		requirements.Equal(joined, record.MessageIDs)
	}
	record, err := st.MeetingRecordContext(t.Context(), ref(groups[0][1]))
	requirements.NoError(err)
	requirements.Equal([]int64{groups[0][1]}, record.MessageIDs)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(groups[0][0]), ref(groups[0][1]), "clear")
	requirements.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), ref(groups[0][1]))
	requirements.NoError(err)
	requirements.Equal(all, record.MessageIDs)
}

func testMeetingTranscriptGroupsFollowChoices(t *testing.T, st *Store) {
	t.Helper()
	assertions := assert.New(t)
	requirements := require.New(t)
	raw := `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"group_20270314T100000Z"}}`
	_, first := projectionFixture(t, st, "group-first", "granola_json", raw)
	_, copyID := projectionFixture(t, st, "group-copy", "granola_json", raw)
	_, other := projectionFixture(t, st, "group-other", "meeting_json", `{}`)
	_, err := st.db.ExecContext(t.Context(), `UPDATE messages SET sent_at = ? WHERE id IN (?, ?, ?)`, time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), first, copyID, other)
	requirements.NoError(err)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	check := func(want map[int64]int64) {
		t.Helper()
		groups, err := st.MeetingTranscriptGroupsContext(t.Context(), other)
		requirements.NoError(err)
		assertions.Equal(want, groups)
	}
	check(map[int64]int64{first: first, copyID: first, other: other})
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(other), "link")
	requirements.NoError(err)
	check(map[int64]int64{first: first, copyID: first, other: first})
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(copyID), "unlink")
	requirements.NoError(err)
	check(map[int64]int64{first: first, copyID: copyID, other: first})
	_, event := calendarFixture(t, st, "group-event", `{"id":"group-event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), meetinglink.Ref{Kind: "evt", MessageID: event}, "link")
	requirements.NoError(err)
	_, viaEvent := projectionFixture(t, st, "group-via-event", "meeting_json", `{}`)
	_, err = st.db.ExecContext(t.Context(), `UPDATE messages SET sent_at = ? WHERE id = ?`, time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), viaEvent)
	requirements.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(viaEvent), meetinglink.Ref{Kind: "evt", MessageID: event}, "link")
	requirements.NoError(err)
	groups, err := st.MeetingTranscriptGroupsContext(t.Context(), viaEvent)
	requirements.NoError(err)
	assertions.Equal(first, groups[first])
	assertions.Equal(first, groups[other])
	assertions.Equal(first, groups[viaEvent])

	t.Run("weekly occurrences", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		start := time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC)
		calendarFixture(t, st, "weekly-series", `{"id":"series","iCalUID":"weekly@example.test","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "projection@example.com")
		_, first := projectionFixture(t, st, "weekly-granola", "granola_json", `{"owner":{"email":"projection@example.com"},"calendar_event":{"calendar_event_id":"series_20270314T100000Z"}}`)
		_, copyID := projectionFixture(t, st, "weekly-twenty-copy", "twenty_json", `{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"weekly@example.test","startsAt":"2027-03-14T10:00:00Z"}}`)
		_, next := projectionFixture(t, st, "weekly-twenty-next", "twenty_json", `{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"weekly@example.test","startsAt":"2027-03-21T10:00:00Z"}}`)
		_, err = st.db.ExecContext(t.Context(), `UPDATE messages SET sent_at = ? WHERE id IN (?, ?)`, start, first, copyID)
		r.NoError(err)
		nextStart := start.AddDate(0, 0, 7)
		_, err = st.db.ExecContext(t.Context(), `UPDATE messages SET sent_at = ? WHERE id = ?`, nextStart, next)
		r.NoError(err)
		groups, err := st.MeetingTranscriptGroupsContext(t.Context(), next)
		r.NoError(err)
		r.Equal(map[int64]int64{first: first, copyID: first, next: next}, groups)
	})
}

func testMeetingLinkDecisionConflictIdempotenceAndClear(t *testing.T, st *Store) {
	t.Helper()
	// Each case links its own notes, so the cases share an archive.
	// Each note takes each role once, so message ID order cannot decide a result.
	for _, order := range [][3]int{{0, 1, 2}, {1, 2, 0}, {2, 0, 1}} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("split_order_%v_reverse_%v", order, reverse), func(t *testing.T) {
				r := require.New(t)
				var refs [3]meetinglink.Ref
				for i := range refs {
					_, id := projectionFixture(t, st, fmt.Sprintf("%s-%d", t.Name(), i), "meeting_json", `{}`)
					refs[i] = meetinglink.Ref{Kind: "msg", MessageID: id}
				}
				a, b, c := refs[order[0]], refs[order[1]], refs[order[2]]
				_, err := st.DecideMeetingLinkContext(t.Context(), a, b, "link")
				r.NoError(err)
				_, err = st.DecideMeetingLinkContext(t.Context(), b, c, "link")
				r.NoError(err)
				left, right := a, c
				if reverse {
					left, right = right, left
				}
				_, err = st.DecideMeetingLinkContext(t.Context(), left, right, "unlink")
				r.ErrorIs(err, ErrMeetingLinkConflict)
				r.Contains(err.Error(), fmt.Sprintf("msg:%d", b.MessageID))
				for _, ref := range refs {
					record, err := st.MeetingRecordContext(t.Context(), ref)
					r.NoError(err)
					r.ElementsMatch([]int64{a.MessageID, b.MessageID, c.MessageID}, record.MessageIDs)
				}
			})
			t.Run(fmt.Sprintf("order_%v_reverse_%v", order, reverse), func(t *testing.T) {
				r := require.New(t)
				var refs [3]meetinglink.Ref
				for i := range refs {
					_, id := projectionFixture(t, st, fmt.Sprintf("%s-%d", t.Name(), i), "meeting_json", `{}`)
					refs[i] = meetinglink.Ref{Kind: "msg", MessageID: id}
				}
				a, b, c := refs[order[0]], refs[order[1]], refs[order[2]]
				_, err := st.DecideMeetingLinkContext(t.Context(), b, c, "link")
				r.NoError(err)
				_, err = st.DecideMeetingLinkContext(t.Context(), a, c, "unlink")
				r.NoError(err)
				left, right := a, b
				if reverse {
					left, right = right, left
				}
				_, err = st.DecideMeetingLinkContext(t.Context(), left, right, "link")
				r.ErrorIs(err, ErrMeetingLinkConflict)
				r.ErrorContains(err, fmt.Sprintf("msg:%d msg:%d", min(a.MessageID, c.MessageID), max(a.MessageID, c.MessageID)))
				for _, ref := range []meetinglink.Ref{a, b, c} {
					record, err := st.MeetingRecordContext(t.Context(), ref)
					r.NoError(err)
					if ref == a {
						r.Equal([]int64{a.MessageID}, record.MessageIDs)
					} else {
						r.ElementsMatch([]int64{b.MessageID, c.MessageID}, record.MessageIDs)
					}
				}
			})
		}
	}
	assertions, requirements := assert.New(t), require.New(t)
	clearSources(t, st)
	var refs []meetinglink.Ref
	var firstData *MessagePersistData
	for _, name := range []string{"conflict-a", "conflict-b", "conflict-c", "conflict-d"} {
		data, id := projectionFixture(t, st, name, "meeting_json", `{}`)
		if firstData == nil {
			firstData = data
		}
		refs = append(refs, meetinglink.Ref{Kind: "msg", MessageID: id})
	}
	result, err := st.DecideMeetingLinkContext(t.Context(), refs[0], refs[1], "unlink")
	requirements.NoError(err)
	assertions.Equal("split", result.State)
	result, err = st.DecideMeetingLinkContext(t.Context(), refs[0], refs[1], "link")
	requirements.NoError(err)
	assertions.Equal("link", result.State)
	firstData.RawMIME = []byte(`{"summary_text":"updated"}`)
	_, err = st.PersistMessage(firstData)
	requirements.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), refs[0])
	requirements.NoError(err)
	assertions.Equal([]int64{refs[0].MessageID, refs[1].MessageID}, record.MessageIDs)
	for _, pair := range [][2]int{{0, 1}, {1, 2}, {1, 2}} {
		_, err := st.DecideMeetingLinkContext(t.Context(), refs[pair[0]], refs[pair[1]], "link")
		requirements.NoError(err)
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), refs[1], refs[2], "unlink")
	requirements.NoError(err)
	for i, ref := range refs[:3] {
		record, err := st.MeetingRecordContext(t.Context(), ref)
		requirements.NoError(err)
		want := []int64{refs[0].MessageID, refs[1].MessageID}
		if i == 2 {
			want = []int64{refs[2].MessageID}
		}
		assertions.Equal(want, record.MessageIDs)
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), refs[0], refs[3], "link")
	requirements.NoError(err)
	for i, ref := range []meetinglink.Ref{refs[0], refs[2]} {
		record, err := st.MeetingRecordContext(t.Context(), ref)
		requirements.NoError(err)
		want := []int64{refs[0].MessageID, refs[1].MessageID, refs[3].MessageID}
		if i == 1 {
			want = []int64{refs[2].MessageID}
		}
		assertions.Equal(want, record.MessageIDs)
	}
	for range 2 {
		result, err := st.DecideMeetingLinkContext(t.Context(), refs[2], refs[1], "clear")
		requirements.NoError(err)
		assertions.Equal("automatic", result.State)
		record, err := st.MeetingRecordContext(t.Context(), refs[2])
		requirements.NoError(err)
		assertions.Equal([]int64{refs[2].MessageID}, record.MessageIDs)
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), refs[0], refs[2], "link")
	requirements.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), refs[2])
	requirements.NoError(err)
	assertions.Equal([]int64{refs[0].MessageID, refs[1].MessageID, refs[2].MessageID, refs[3].MessageID}, record.MessageIDs)
}

func testMeetingLinkDecisionSplitCopiesKeepsExplicitNoteLink(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	raw := `{"id":"event","iCalUID":"shared@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
	_, first := calendarFixture(t, st, "split-first", raw, "first@example.com")
	_, second := calendarFixture(t, st, "split-second", raw, "second@example.com")
	_, note := projectionFixture(t, st, "split-note", "meeting_json", `{}`)
	firstRef := meetinglink.Ref{Kind: "evt", MessageID: first}
	secondRef := meetinglink.Ref{Kind: "evt", MessageID: second}
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, firstRef, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, secondRef, "unlink")
	r.ErrorIs(err, ErrMeetingLinkConflict)
	r.ErrorContains(err, fmt.Sprintf("evt:%d@20270314T100000Z msg:%d", first, note))
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, firstRef, "clear")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), firstRef, secondRef, "unlink")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, firstRef, "link")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(fmt.Sprintf("evt:%d", first), record.Links[0].Ref)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, secondRef, "unlink")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(fmt.Sprintf("evt:%d", first), record.Links[0].Ref)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, firstRef, "clear")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, secondRef, "clear")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, firstRef, "unlink")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, secondRef, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), firstRef, secondRef, "clear")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Empty(record.Links)
	t.Run("transitive event bridge", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		_, first := calendarFixture(t, st, "bridge-first", `{"id":"first","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "first@example.com")
		_, second := calendarFixture(t, st, "bridge-second", `{"id":"second","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "second@example.com")
		_, bridge := projectionFixture(t, st, "bridge-note", "meeting_json", `{}`)
		_, note := projectionFixture(t, st, "separate-note", "meeting_json", `{}`)
		firstRef := meetinglink.Ref{Kind: "evt", MessageID: first}
		secondRef := meetinglink.Ref{Kind: "evt", MessageID: second}
		bridgeRef := meetinglink.Ref{Kind: "msg", MessageID: bridge}
		noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
		for _, event := range []meetinglink.Ref{firstRef, secondRef} {
			_, err := st.DecideMeetingLinkContext(t.Context(), bridgeRef, event, "link")
			r.NoError(err)
		}
		_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, firstRef, "unlink")
		r.NoError(err)
		_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, secondRef, "link")
		r.ErrorIs(err, ErrMeetingLinkConflict)
	})
}

func testMeetingLinkDecisionUndoKeepsDuplicateChoices(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		decision string
		joined   bool
	}{{"link", true}, {"unlink", false}} {
		t.Run(tc.decision, func(t *testing.T) {
			requirements := require.New(t)
			clearSources(t, st)
			var ids []int64
			for _, name := range []string{"survivor", "first-duplicate", "second-duplicate", "other"} {
				format, raw := "meeting_json", `{}`
				if !tc.joined {
					format, raw = "granola_json", `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"opposing_20270314T100000Z"}}`
				}
				_, id := projectionFixture(t, st, name, format, raw)
				ids = append(ids, id)
			}
			ref := func(id int64) meetinglink.Ref {
				return meetinglink.Ref{Kind: "msg", MessageID: id}
			}
			_, err := st.DecideMeetingLinkContext(t.Context(), ref(ids[1]), ref(ids[3]), "link")
			requirements.NoError(err)
			_, err = st.DecideMeetingLinkContext(t.Context(), ref(ids[2]), ref(ids[3]), tc.decision)
			requirements.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), ids[0], []int64{ids[1]}, "first")
			requirements.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), ids[0], []int64{ids[2]}, "second")
			requirements.NoError(err)
			_, err = st.UndoDedup(t.Context(), "first")
			requirements.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), ref(ids[3]))
			requirements.NoError(err)
			if tc.joined {
				requirements.Equal([]int64{ids[0], ids[1], ids[3]}, record.MessageIDs)
			} else {
				requirements.Equal([]int64{ids[1], ids[3]}, record.MessageIDs)
			}
		})
	}
}

func testMeetingLinkDecisionFollowsStandaloneIntoSeries(t *testing.T, st *Store) {
	t.Helper()
	assertions, requirements := assert.New(t), require.New(t)
	data, event := calendarFixture(t, st, "growing", `{"id":"growing","start":{"date":"2027-03-14"},"end":{"date":"2027-03-15"}}`)
	_, note := projectionFixture(t, st, "growing-note", "meeting_json", `{}`)
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	eventRef := meetinglink.Ref{Kind: "evt", MessageID: event}
	_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, eventRef, "link")
	requirements.NoError(err)
	data.RawMIME = []byte(`{"id":"growing","start":{"date":"2027-03-14"},"end":{"date":"2027-03-15"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	_, err = st.PersistMessage(data)
	requirements.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), noteRef)
	requirements.NoError(err)
	requirements.Len(record.Links, 1)
	assertions.Equal(fmt.Sprintf("evt:%d@20270314", event), record.Links[0].Ref)
	first := meetinglink.Ref{Kind: "evt", MessageID: event, Identity: occurrenceIdentity(t, "20270314")}
	_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, first, "unlink")
	requirements.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	requirements.NoError(err)
	assertions.Empty(record.Links)
}

func testMeetingLinkDecisionUnsupportedSeries(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		name, initial string
		warnings      bool
	}{
		{"link warning", "single", true},
		{"single writes", "single", false},
		{"series writes", "series", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			raw := `{"id":"event","iCalUID":"shared@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}`
			if tc.initial == "series" {
				raw += `,"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]`
			}
			data, event := calendarFixture(t, st, "unsupported-event", raw+`}`)
			format, noteRaw := "meeting_json", `{}`
			if tc.warnings {
				format = "twenty_json"
				noteRaw = `{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"linked@example.org","startsAt":"2027-03-14T10:00:00Z"}}`
			}
			_, note := projectionFixture(t, st, "unsupported-note", format, noteRaw)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			eventRef := meetinglink.Ref{Kind: "evt", MessageID: event}
			dateRef := meetinglink.Ref{Kind: "evt", MessageID: event, Identity: occurrenceIdentity(t, "20270314T100000Z")}
			original := eventRef
			if tc.initial == "series" {
				original = dateRef
			}
			_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, original, "link")
			r.NoError(err)
			data.RawMIME = []byte(`{"id":"event","iCalUID":"shared@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=YEARLY;BYWEEKNO=20"]}`)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			if tc.warnings {
				record, err := st.MeetingRecordContext(t.Context(), noteRef)
				r.NoError(err)
				assert.Equal(t, []calendarwindow.CalendarUnexpandable{{MessageID: event, Reason: "unsupported recurrence"}}, record.Unexpandable)
				return
			}
			otherDate := meetinglink.Ref{Kind: "evt", MessageID: event, Identity: occurrenceIdentity(t, "20270321T100000Z")}
			for _, action := range []string{"clear", "link", "unlink"} {
				_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, otherDate, action)
				r.ErrorIs(err, sql.ErrNoRows)
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, dateRef, "clear")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Empty(record.Links)
			r.Empty(record.Unexpandable)
		})
	}
}

func testMeetingLinkDecisionFollowsOrphanExceptionToMaster(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		name   string
		unlink bool
	}{{"clear after series arrives", false}, {"unlink then clear", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			_, exception := calendarFixture(t, st, "orphan", `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"status":"cancelled"}`)
			_, note := projectionFixture(t, st, "orphan-note", "meeting_json", `{}`)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			oldRef := meetinglink.Ref{Kind: "evt", MessageID: exception}
			_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, oldRef, "link")
			r.NoError(err)
			_, master := calendarFixture(t, st, "master", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
			current := meetinglink.Ref{Kind: "evt", MessageID: master, Identity: occurrenceIdentity(t, "20270314T100000Z")}
			record, err := st.MeetingRecordContext(t.Context(), current)
			r.NoError(err)
			r.Equal([]int64{note}, record.MessageIDs)
			if tc.unlink {
				_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, current, "unlink")
				r.NoError(err)
				record, err = st.MeetingRecordContext(t.Context(), noteRef)
				r.NoError(err)
				r.Empty(record.Links)
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, current, "clear")
			r.NoError(err)
			record, err = st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Empty(record.Links)
		})
	}
}

func testMeetingLinkDecisionRemappedConflictRemainsReadable(t *testing.T, st *Store) {
	t.Helper()
	assertions, requirements := assert.New(t), require.New(t)
	var refs []meetinglink.Ref
	for _, name := range []string{"remap-a", "remap-b", "remap-c", "remap-d"} {
		_, id := projectionFixture(t, st, name, "meeting_json", `{}`)
		refs = append(refs, meetinglink.Ref{Kind: "msg", MessageID: id})
	}
	for _, pair := range [][2]int{{0, 1}, {2, 3}} {
		_, err := st.DecideMeetingLinkContext(t.Context(), refs[pair[0]], refs[pair[1]], "link")
		requirements.NoError(err)
	}
	_, err := st.DecideMeetingLinkContext(t.Context(), refs[1], refs[3], "unlink")
	requirements.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), refs[2].MessageID, []int64{refs[0].MessageID}, "remap")
	requirements.NoError(err)
	for i, ref := range refs[1:] {
		record, err := st.MeetingRecordContext(t.Context(), ref)
		requirements.NoError(err)
		if i < 2 {
			assertions.Equal([]int64{refs[1].MessageID, refs[2].MessageID}, record.MessageIDs)
		} else {
			assertions.Equal([]int64{refs[3].MessageID}, record.MessageIDs)
		}
	}
}

func testMeetingLinkDecisionJoinsEventsAndSplits(t *testing.T, st *Store) {
	t.Helper()
	assertions, requirements := assert.New(t), require.New(t)
	_, first := calendarFixture(t, st, "event-a", `{"id":"event-a","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "a@example.com")
	_, second := calendarFixture(t, st, "event-b", `{"id":"event-b","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "b@example.com")
	left := meetinglink.Ref{Kind: "evt", MessageID: first}
	right := meetinglink.Ref{Kind: "evt", MessageID: second}
	_, err := st.DecideMeetingLinkContext(t.Context(), left, right, "link")
	requirements.NoError(err)
	for _, ref := range []meetinglink.Ref{left, right} {
		record, err := st.MeetingRecordContext(t.Context(), ref)
		requirements.NoError(err)
		requirements.Len(record.Links, 2)
		assertions.Equal([]string{fmt.Sprintf("evt:%d", first), fmt.Sprintf("evt:%d", second)}, []string{record.Links[0].Ref, record.Links[1].Ref})
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), left, right, "unlink")
	requirements.NoError(err)
	for _, ref := range []meetinglink.Ref{left, right} {
		record, err := st.MeetingRecordContext(t.Context(), ref)
		requirements.NoError(err)
		assertions.Len(record.Links, 1)
	}
}

func testMeetingLinkDecisionDropsInvalidEndpoint(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, note := projectionFixture(t, st, "still-note", "meeting_json", `{}`)
	left := meetinglink.Ref{Kind: "msg", MessageID: note}
	data, event := calendarFixture(t, st, "shrinking-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	right, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270321T100000Z", event))
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), left, right, "link")
	r.NoError(err)
	_, other := projectionFixture(t, st, "shrinking-other", "meeting_json", `{}`)
	otherRef := meetinglink.Ref{Kind: "msg", MessageID: other}
	_, err = st.DecideMeetingLinkContext(t.Context(), otherRef, right, "link")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=1"]}`)
	_, err = st.PersistMessage(data)
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), left, otherRef, "unlink")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), left)
	r.NoError(err)
	r.Equal([]int64{note}, record.MessageIDs)
	r.Empty(record.Links)
	_, err = st.MeetingRecordContext(t.Context(), right)
	r.ErrorIs(err, sql.ErrNoRows)
}

func testMeetingLinkDecisionClearAfterBothCopiesDedup(t *testing.T, st *Store) {
	t.Helper()
	requirements := require.New(t)
	_, survivor := projectionFixture(t, st, "date-survivor", "meeting_json", `{}`)
	_, duplicate := projectionFixture(t, st, "date-duplicate", "meeting_json", `{}`)
	_, event := calendarFixture(t, st, "date-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	first, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T100000Z", event))
	requirements.NoError(err)
	second, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270321T100000Z", event))
	requirements.NoError(err)
	ref := func(id int64) meetinglink.Ref {
		return meetinglink.Ref{Kind: "msg", MessageID: id}
	}
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), first, "link")
	requirements.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), second, "link")
	requirements.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "date")
	requirements.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(survivor), first, "clear")
	requirements.NoError(err)
	_, err = st.UndoDedup(t.Context(), "date")
	requirements.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(duplicate))
	requirements.NoError(err)
	requirements.Len(record.Links, 1)
	requirements.Equal(fmt.Sprintf("evt:%d@20270321T100000Z", event), record.Links[0].Ref)
}

func testMeetingDecisionClearAfterDedupPreservesOtherOccurrence(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, survivor := calendarFixture(t, st, "clear-single", `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	_, duplicate := calendarFixture(t, st, "clear-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "other@example.com")
	_, note := projectionFixture(t, st, "clear-note", "meeting_json", `{}`)
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	first := meetinglink.Ref{Kind: "evt", MessageID: duplicate, Identity: occurrenceIdentity(t, "20270314T100000Z")}
	second := meetinglink.Ref{Kind: "evt", MessageID: duplicate, Identity: occurrenceIdentity(t, "20270321T100000Z")}
	_, err := st.DecideMeetingLinkContext(t.Context(), first, noteRef, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), second, noteRef, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "clear-dates")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: survivor}, noteRef, "clear")
	r.NoError(err)
	_, err = st.UndoDedup(t.Context(), "clear-dates")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(fmt.Sprintf("evt:%d@20270321T100000Z", duplicate), record.Links[0].Ref)
}

type meetingDecisionWriterKey struct{}

func TestMeetingLinkDecisionConcurrentLinks(t *testing.T) {
	for _, first := range []int{0, 1} {
		t.Run(fmt.Sprintf("first_%d", first), func(t *testing.T) {
			r := require.New(t)
			base := newRFC822IDBackfillBackendStore(t)
			if !base.IsPostgreSQL() {
				t.Skip("PostgreSQL transaction contract")
			}
			var refs [4]meetinglink.Ref
			for i := range refs {
				_, id := projectionFixture(t, base, fmt.Sprintf("concurrent-link-%d", i), "meeting_json", `{}`)
				refs[i] = meetinglink.Ref{Kind: "msg", MessageID: id}
			}
			_, err := base.DecideMeetingLinkContext(t.Context(), refs[1], refs[2], "link")
			r.NoError(err)
			_, err = base.DecideMeetingLinkContext(t.Context(), refs[0], refs[3], "unlink")
			r.NoError(err)
			paused, release := make(chan struct{}), make(chan struct{})
			gate := &meetingProjectionGate{before: func(ctx context.Context, query string, _ []driver.NamedValue) error {
				if ctx.Value(meetingDecisionWriterKey{}) == true && strings.HasPrefix(query, "INSERT INTO meeting_link_decisions(") {
					close(paused)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			}}
			st := gatedMeetingProjectionStore(t, base, gate)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			var writers sync.WaitGroup
			defer writers.Wait()
			defer cancel()
			type result struct {
				index int
				err   error
			}
			done := make(chan result, 2)
			pairs := [][2]int{{0, 1}, {2, 3}}
			start := func(i int, pause bool) {
				writers.Go(func() {
					_, err := st.DecideMeetingLinkContext(context.WithValue(ctx, meetingDecisionWriterKey{}, pause), refs[pairs[i][0]], refs[pairs[i][1]], "link")
					done <- result{i, err}
				})
			}
			start(first, true)
			select {
			case <-paused:
			case <-ctx.Done():
				r.FailNow("first writer did not reach insert")
			}
			start(1-first, false)
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			for {
				var waiting bool
				r.NoError(base.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%archive_metadata%')`).Scan(&waiting))
				if waiting {
					break
				}
				select {
				case result := <-done:
					close(release)
					<-done
					r.FailNowf("second writer did not wait", "result: %v", result.err)
				case <-ticker.C:
				case <-ctx.Done():
					close(release)
					<-done
					<-done
					r.FailNow("second writer did not reach the lock")
				}
			}
			close(release)
			one, two := <-done, <-done
			byIndex := map[int]error{one.index: one.err, two.index: two.err}
			r.NoError(byIndex[first])
			r.ErrorIs(byIndex[1-first], ErrMeetingLinkConflict)
			for i, ref := range refs {
				record, err := base.MeetingRecordContext(t.Context(), ref)
				r.NoError(err)
				want := []int64{refs[0].MessageID, refs[1].MessageID, refs[2].MessageID}
				if first == 1 {
					want = []int64{refs[1].MessageID, refs[2].MessageID, refs[3].MessageID}
				}
				if first == 0 && i == 3 || first == 1 && i == 0 {
					want = []int64{ref.MessageID}
				}
				r.Equal(want, record.MessageIDs)
			}
		})
	}
}

func TestMeetingLinkDecisionConcurrentClearAndDedup(t *testing.T) {
	requirements := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL transaction contract")
	}
	_, survivor := projectionFixture(t, st, "concurrent-survivor", "meeting_json", `{}`)
	_, duplicate := projectionFixture(t, st, "concurrent-duplicate", "meeting_json", `{}`)
	_, other := projectionFixture(t, st, "concurrent-other", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref {
		return meetinglink.Ref{Kind: "msg", MessageID: id}
	}
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "link")
	requirements.NoError(err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	blocker, err := st.db.BeginTx(ctx, nil)
	requirements.NoError(err)
	defer func() { _ = blocker.Rollback() }()
	var blockerPID int
	requirements.NoError(blocker.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blockerPID))
	var locked int64
	requirements.NoError(blocker.QueryRowContext(ctx, `SELECT id FROM messages WHERE id=? FOR UPDATE`, duplicate).Scan(&locked))
	type outcome struct {
		clear bool
		err   error
	}
	done := make(chan outcome, 2)
	go func() {
		_, err := st.DecideMeetingLinkContext(ctx, ref(duplicate), ref(other), "clear")
		done <- outcome{clear: true, err: err}
	}()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	waitBlocked := func(count int) {
		for {
			var blocked int
			requirements.NoError(st.db.QueryRowContext(ctx, `WITH RECURSIVE waiting(pid) AS (SELECT pid FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)) UNION SELECT a.pid FROM pg_stat_activity a JOIN waiting w ON w.pid=ANY(pg_blocking_pids(a.pid))) SELECT count(*) FROM waiting`, blockerPID).Scan(&blocked))
			if blocked >= count {
				return
			}
			select {
			case <-ticker.C:
			case <-ctx.Done():
				requirements.FailNow("decision and dedup did not overlap")
			}
		}
	}
	waitBlocked(1)
	go func() {
		_, err := st.MergeDuplicates(ctx, survivor, []int64{duplicate}, "concurrent")
		done <- outcome{err: err}
	}()
	waitBlocked(2)
	_, err = blocker.ExecContext(ctx, `UPDATE messages SET subject=subject WHERE id=?`, duplicate)
	requirements.NoError(err)
	requirements.NoError(blocker.Commit())
	results := []outcome{<-done, <-done}
	for _, result := range results {
		if st.dialect.IsSerializationFailureError(result.err) || errors.Is(result.err, ErrMeetingLinkConflict) {
			if result.clear {
				_, result.err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "clear")
			} else {
				_, result.err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "concurrent")
			}
		}
		requirements.NoError(result.err)
	}
	record, err := st.MeetingRecordContext(t.Context(), ref(other))
	requirements.NoError(err)
	requirements.Equal([]int64{other}, record.MessageIDs)
	_, err = st.UndoDedup(t.Context(), "concurrent")
	requirements.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), ref(other))
	requirements.NoError(err)
	requirements.Equal([]int64{other}, record.MessageIDs)
}

func testMeetingLinkDecisionInterleavedCleanupUndo(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	var ids []int64
	for _, name := range []string{"history-a", "history-b", "history-c", "history-x", "history-y"} {
		_, id := projectionFixture(t, st, name, "meeting_json", `{}`)
		ids = append(ids, id)
	}
	ref := func(i int) meetinglink.Ref {
		return meetinglink.Ref{Kind: "msg", MessageID: ids[i]}
	}
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(0), ref(3), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), ids[1], []int64{ids[0]}, "first")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), ids[2], []int64{ids[1]}, "second")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), ids[4], []int64{ids[3]}, "opposite")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(2), ref(4), "clear")
	r.NoError(err)
	_, err = st.UndoDedup(t.Context(), "first")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(4))
	r.NoError(err)
	r.Equal([]int64{ids[4]}, record.MessageIDs)
	_, err = st.UndoDedup(t.Context(), "second")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), ref(4))
	r.NoError(err)
	r.Equal([]int64{ids[4]}, record.MessageIDs)
	_, err = st.UndoDedup(t.Context(), "opposite")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), ref(0))
	r.NoError(err)
	r.Equal([]int64{ids[0]}, record.MessageIDs)
}

func testMeetingLinkDecisionDiscoversSavedDates(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	data, event := calendarFixture(t, st, "moving", `{"id":"moving","iCalUID":"moving@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	_, a := projectionFixture(t, st, "moving-a", "meeting_json", `{}`)
	_, b := projectionFixture(t, st, "moving-b", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref {
		return meetinglink.Ref{Kind: "msg", MessageID: id}
	}
	eventRef := meetinglink.Ref{Kind: "evt", MessageID: event}
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(a), eventRef, "link")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"moving","iCalUID":"moving@example.org","start":{"dateTime":"2027-03-21T10:00:00Z"},"end":{"dateTime":"2027-03-21T11:00:00Z"}}`)
	_, err = st.PersistMessage(data)
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(b), eventRef, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(a), ref(b), "link")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"moving","iCalUID":"moving@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	_, err = st.PersistMessage(data)
	r.NoError(err)
	_, c := projectionFixture(t, st, "moving-c", "twenty_json", `{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"moving@example.org","startsAt":"2027-03-14T10:00:00Z"}}`)
	first, err := meetinglink.Parse(fmt.Sprintf("evt:%d@20270314T100000Z", event))
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(c), first, "unlink")
	r.NoError(err)
	for _, id := range []int64{a, b} {
		record, err := st.MeetingRecordContext(t.Context(), ref(id))
		r.NoError(err)
		r.Equal([]int64{a, b}, record.MessageIDs)
		r.Len(record.Links, 2)
		r.Equal(fmt.Sprintf("evt:%d@20270314T100000Z", event), record.Links[0].Ref)
		r.Equal(fmt.Sprintf("evt:%d@20270321T100000Z", event), record.Links[1].Ref)
	}
}

func testMeetingLinkDecisionUntimedCopyBecomesSeries(t *testing.T, st *Store) {
	t.Helper()
	for _, action := range []string{"clear", "link"} {
		t.Run(action, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			data, event := calendarFixture(t, st, "untimed-to-series", `{"id":"event","status":"cancelled"}`)
			_, note := projectionFixture(t, st, "untimed-note", "meeting_json", `{}`)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			bare := meetinglink.Ref{Kind: "evt", MessageID: event}
			_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, bare, "link")
			r.NoError(err)
			data.RawMIME = []byte(`{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Equal([]int64{note}, record.MessageIDs)
			r.Empty(record.Links)
			for _, decision := range []string{"link", "unlink"} {
				_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, bare, decision)
				r.ErrorIs(err, ErrMeetingOccurrenceRequired)
			}
			selected := meetinglink.Ref{Kind: "evt", MessageID: event, Identity: occurrenceIdentity(t, "20270314T100000Z")}
			if action == "clear" {
				_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, bare, "clear")
				r.NoError(err)
				var count int
				r.NoError(st.db.QueryRowContext(t.Context(), `SELECT count(*) FROM meeting_link_decisions`).Scan(&count))
				r.Zero(count)
			} else {
				_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, selected, "link")
				r.NoError(err)
				record, err = st.MeetingRecordContext(t.Context(), noteRef)
				r.NoError(err)
				r.Len(record.Links, 1)
				r.Equal(meetinglink.FromRef(selected).Reference(), record.Links[0].Ref)
			}
		})
	}
}

func testMeetingLinkDecisionSeriesChoices(t *testing.T, st *Store) {
	t.Helper()
	for _, eventPair := range []bool{false, true} {
		t.Run(fmt.Sprintf("event_pair_%v", eventPair), func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			_, first := calendarFixture(t, st, "choices-first", `{"id":"first","iCalUID":"first@example.org","start":{"dateTime":"2026-12-01T10:00:00Z"},"end":{"dateTime":"2026-12-01T11:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=6"]}`, "first@example.com")
			var second int64
			if eventPair {
				_, second = calendarFixture(t, st, "choices-second", `{"id":"second","iCalUID":"second@example.org","start":{"dateTime":"2026-12-01T10:00:00Z"},"end":{"dateTime":"2026-12-01T11:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=6"]}`, "second@example.com")
			}
			var left, right []meetinglink.Ref
			for i := range 6 {
				date := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).AddDate(0, 0, i).Format("20060102T150405Z")
				identity := occurrenceIdentity(t, date)
				a := meetinglink.Ref{Kind: "evt", MessageID: first, Identity: identity}
				var b meetinglink.Ref
				if eventPair {
					b = meetinglink.Ref{Kind: "evt", MessageID: second, Identity: identity}
				} else {
					_, note := projectionFixture(t, st, fmt.Sprintf("choices-note-%d", i), "meeting_json", `{}`)
					b = meetinglink.Ref{Kind: "msg", MessageID: note}
				}
				left, right = append(left, a), append(right, b)
				_, err := st.DecideMeetingLinkContext(t.Context(), a, b, "link")
				r.NoError(err, "save occurrence %d", i)
			}
			_, err := st.DecideMeetingLinkContext(t.Context(), right[2], left[2], "clear")
			r.NoError(err)
			selected, err := st.MeetingRecordContext(t.Context(), left[2])
			r.NoError(err)
			neighbor, err := st.MeetingRecordContext(t.Context(), left[3])
			r.NoError(err)
			if eventPair {
				r.Len(selected.Links, 1)
				r.Len(neighbor.Links, 2)
				other, err := st.MeetingRecordContext(t.Context(), right[2])
				r.NoError(err)
				r.Len(other.Links, 1)
			} else {
				r.Empty(selected.MessageIDs)
				r.Equal([]int64{right[3].MessageID}, neighbor.MessageIDs)
				note, err := st.MeetingRecordContext(t.Context(), right[2])
				r.NoError(err)
				r.Empty(note.Links)
			}
		})
	}
}

// clearSources removes every source with its messages and choices, so the cases
// of one test can share an archive instead of each opening a new one.
func clearSources(t *testing.T, st *Store) {
	t.Helper()
	// These keep a merged source from being deleted, so they go first.
	for _, table := range []string{"source_merge_messages", "source_merge_conversations", "source_merge_attachments", "source_merges", "source_settings", "sources"} {
		_, err := st.db.ExecContext(t.Context(), `DELETE FROM `+table)
		require.NoError(t, err, "clear %s", table)
	}
}

// saveMeetingLink stores a link choice as DecideMeetingLinkContext does, without
// its checks, for tests that only read choices.
func saveMeetingLink(t *testing.T, st *Store, left, right meetinglink.Ref) {
	t.Helper()
	a, b := meetinglink.FromRef(left), meetinglink.FromRef(right)
	if meetinglink.Compare(a, b) > 0 {
		a, b = b, a
	}
	_, err := st.db.ExecContext(t.Context(), `INSERT INTO meeting_link_decisions(left_message_id,left_kind,left_key,right_message_id,right_kind,right_key,decision) VALUES (?,?,?,?,?,?,'link')`, a.ID, a.Kind, a.Key, b.ID, b.Kind, b.Key)
	require.NoError(t, err)
}

func testMeetingDecisionGraphResolvesLinkedOccurrencesWithinBudget(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	st.meetingChoiceBatch = 2
	t.Cleanup(func() { st.meetingChoiceBatch = 0 }) // the next cases share st
	_, series := calendarFixture(t, st, "budget-series", `{"id":"series","iCalUID":"series@example.org","start":{"dateTime":"2026-11-01T10:00:00Z"},"end":{"dateTime":"2026-11-01T11:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=40"]}`, "owner@example.test")
	// The links need three choice batches. Each occurrence is at least 30 dates
	// into the series, so the budget covers one expansion but not one per link.
	const linkCount = 5
	seeds := make([]meetinglink.Endpoint, 0, linkCount)
	events := make([]meetinglink.Ref, 0, linkCount)
	notes := make([]meetinglink.Ref, 0, linkCount)
	for index := range linkCount {
		date := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).AddDate(0, 0, index).Format("20060102T150405Z")
		event := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, date)}
		_, noteID := projectionFixture(t, st, fmt.Sprintf("budget-note-%d", index), "meeting_json", `{}`)
		note := meetinglink.Ref{Kind: "msg", MessageID: noteID}
		saveMeetingLink(t, st, event, note)
		events = append(events, event)
		notes = append(notes, note)
		seeds = append(seeds, meetinglink.FromRef(note))
	}
	budget := 100
	graph, err := st.loadMeetingDecisionGraph(t.Context(), seeds, &budget, false)
	r.NoError(err)
	root, _ := graph.Reduce()
	roots := make(map[string]bool, linkCount)
	for index := range linkCount {
		eventRoot := root(meetinglink.FromRef(events[index]).Reference())
		noteRoot := root(meetinglink.FromRef(notes[index]).Reference())
		r.Equal(eventRoot, noteRoot)
		roots[noteRoot] = true
	}
	r.Len(roots, linkCount)
}

func testMeetingTranscriptGroupsRejectIncompleteRecurrenceExpansion(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	recurrence := `"recurrence":["RRULE:FREQ=DAILY;COUNT=60000"]`
	start := `"start":{"dateTime":"1880-01-01T10:00:00Z"},"end":{"dateTime":"1880-01-01T11:00:00Z"}`
	calendarFixture(t, st, "long-series-first", fmt.Sprintf(`{"id":"first-series","iCalUID":"shared@example.org",%s,%s}`, start, recurrence), "first@example.test")
	calendarFixture(t, st, "long-series-second", fmt.Sprintf(`{"id":"second-series","iCalUID":"shared@example.org",%s,%s}`, start, recurrence), "second@example.test")
	for index := range 4 {
		projectionFixture(t, st, fmt.Sprintf("unrelated-transcript-%d", index), "meeting_json", `{}`)
	}
	projectionFixture(t, st, "long-series-note-first", "granola_json", `{"owner":{"email":"owner@example.test"},"calendar_event":{"calendar_event_id":"first-series_20270101T100000Z"}}`)
	_, secondNote := projectionFixture(t, st, "long-series-note-second", "granola_json", `{"owner":{"email":"owner@example.test"},"calendar_event":{"calendar_event_id":"second-series_20270101T100000Z"}}`)
	_, err := st.db.ExecContext(t.Context(), `UPDATE messages SET sent_at = ? WHERE message_type = 'meeting_transcript'`, time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC))
	r.NoError(err)

	groups, err := st.MeetingTranscriptGroupsContext(t.Context(), secondNote)
	r.ErrorIs(err, calendarwindow.ErrQueryTooBroad)
	r.Nil(groups)
}

func testMeetingLinkDecisionEditedOccurrenceReferences(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct{ name, start, end, original, movedStart, movedEnd, first, second string }{
		{"timed", `{"dateTime":"2027-03-14T10:00:00Z"}`, `{"dateTime":"2027-03-14T11:00:00Z"}`, `{"dateTime":"2027-03-14T10:00:00Z"}`, `{"dateTime":"2027-03-15T10:00:00Z"}`, `{"dateTime":"2027-03-15T11:00:00Z"}`, "20270314T100000Z", "20270321T100000Z"},
		{"all-day", `{"date":"2027-03-14"}`, `{"date":"2027-03-15"}`, `{"date":"2027-03-14"}`, `{"date":"2027-03-15"}`, `{"date":"2027-03-16"}`, "20270314", "20270321"},
	} {
		for _, rule := range []string{"RRULE:FREQ=WEEKLY;COUNT=2", "RRULE:FREQ=YEARLY;BYWEEKNO=20"} {
			for _, order := range []string{"edit-first", "series-first", "choice-first"} {
				for _, side := range []string{"series", "edit"} {
					if tc.name == "all-day" && order != "choice-first" {
						continue
					}
					if order == "choice-first" && (side == "edit" || rule != "RRULE:FREQ=WEEKLY;COUNT=2") {
						continue
					}
					t.Run(tc.name+"/"+rule+"/"+order+"/"+side, func(t *testing.T) {
						r := require.New(t)
						clearSources(t, st)
						var series, edit int64
						makeSeries := func() {
							_, series = calendarFixture(t, st, "series", fmt.Sprintf(`{"id":"series","start":%s,"end":%s,"recurrence":[%q]}`, tc.start, tc.end, rule))
						}
						makeEdit := func() {
							_, edit = calendarFixture(t, st, "edit", fmt.Sprintf(`{"id":"edit","recurringEventId":"series","originalStartTime":%s,"start":%s,"end":%s}`, tc.original, tc.movedStart, tc.movedEnd))
						}
						if order == "edit-first" {
							makeEdit()
							makeSeries()
						} else {
							makeSeries()
							if order != "choice-first" {
								makeEdit()
							}
						}
						_, note := projectionFixture(t, st, "note", "meeting_json", `{}`)
						noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
						seriesRef := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, tc.first)}
						editRef := meetinglink.Ref{Kind: "evt", MessageID: edit}
						write, other := seriesRef, editRef
						if side == "edit" {
							write, other = other, write
						}
						_, err := st.DecideMeetingLinkContext(t.Context(), noteRef, write, "link")
						r.NoError(err)
						if order == "choice-first" {
							makeEdit()
							other = meetinglink.Ref{Kind: "evt", MessageID: edit}
						}
						record, err := st.MeetingRecordContext(t.Context(), noteRef)
						r.NoError(err)
						r.NotEmpty(record.Links)
						if rule == "RRULE:FREQ=WEEKLY;COUNT=2" {
							r.Len(record.Links, 1)
							r.Equal(fmt.Sprintf("evt:%d@%s", series, tc.first), record.Links[0].Ref)
						}
						for _, ref := range []meetinglink.Ref{write, other} {
							record, err := st.MeetingRecordContext(t.Context(), ref)
							r.NoError(err)
							r.Contains(record.MessageIDs, note)
							r.NotEmpty(record.Links)
						}
						if rule == "RRULE:FREQ=WEEKLY;COUNT=2" {
							second := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, tc.second)}
							record, err = st.MeetingRecordContext(t.Context(), second)
							r.NoError(err)
							r.Empty(record.MessageIDs)
						}
						_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, other, "clear")
						r.NoError(err)
						record, err = st.MeetingRecordContext(t.Context(), write)
						r.NoError(err)
						r.NotContains(record.MessageIDs, note)
						_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, other, "unlink")
						r.NoError(err)
						record, err = st.MeetingRecordContext(t.Context(), write)
						r.NoError(err)
						r.NotContains(record.MessageIDs, note)
						_, err = st.DecideMeetingLinkContext(t.Context(), noteRef, write, "clear")
						r.NoError(err)
					})
				}
			}
		}
	}
}

func testMeetingDecisionRepeatingOriginalReferencesAfterDedup(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, survivor := projectionFixture(t, st, "survivor-repeat", "meeting_json", `{}`)
	_, duplicate := projectionFixture(t, st, "duplicate-repeat", "meeting_json", `{}`)
	_, other := projectionFixture(t, st, "other-repeat", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "repeat")
	r.NoError(err)
	for range 2 {
		_, err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "link")
		r.NoError(err)
	}
	_, err = st.UndoDedup(t.Context(), "repeat")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(other))
	r.NoError(err)
	r.ElementsMatch([]int64{survivor, other}, record.MessageIDs)
	t.Run("single event", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		raw := `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
		_, survivor := calendarFixture(t, st, "repeat-survivor", raw)
		_, duplicate := calendarFixture(t, st, "repeat-duplicate", raw, "duplicate@example.com")
		_, note := projectionFixture(t, st, "repeat-note", "meeting_json", `{}`)
		event := meetinglink.Ref{Kind: "evt", MessageID: duplicate}
		other := meetinglink.Ref{Kind: "msg", MessageID: note}
		_, err := st.DecideMeetingLinkContext(t.Context(), event, other, "link")
		r.NoError(err)
		_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "event-repeat")
		r.NoError(err)
		_, err = st.DecideMeetingLinkContext(t.Context(), event, other, "link")
		r.NoError(err)
		record, err := st.MeetingRecordContext(t.Context(), other)
		r.NoError(err)
		r.Len(record.Links, 1)
		r.Equal(fmt.Sprintf("evt:%d", survivor), record.Links[0].Ref)
	})
}

func testMeetingDecisionResetAfterSeriesUpdate(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		name, initial, clearKey                string
		dateDuplicate, keepChoice, otherChoice bool
	}{
		{"different occurrence", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "20270321T100000Z", false, true, false},
		{"matching occurrence", `{"id":"event","status":"cancelled"}`, "20270314T100000Z", true, false, false},
		{"bare event", `{"id":"event","status":"cancelled"}`, "", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			data, survivor := calendarFixture(t, st, "reset-survivor", tc.initial)
			duplicateData, duplicate := calendarFixture(t, st, "reset-duplicate", tc.initial, "duplicate@example.com")
			_, note := projectionFixture(t, st, "reset-note", "meeting_json", `{}`)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			var err error
			if tc.dateDuplicate {
				duplicateData.RawMIME = []byte(`{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
				_, err = st.PersistMessage(duplicateData)
				r.NoError(err)
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: duplicate}, noteRef, "link")
			r.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "reset-series")
			r.NoError(err)
			data.RawMIME = []byte(`{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			occurrence := meetinglink.Ref{Kind: "evt", MessageID: survivor, Identity: occurrenceIdentity(t, "20270321T100000Z")}
			var otherRef meetinglink.Ref
			if tc.otherChoice {
				_, other := projectionFixture(t, st, "reset-other", "meeting_json", `{}`)
				otherRef = meetinglink.Ref{Kind: "msg", MessageID: other}
				_, err = st.DecideMeetingLinkContext(t.Context(), occurrence, otherRef, "link")
				r.NoError(err)
			}
			clearRef := meetinglink.Ref{Kind: "evt", MessageID: survivor}
			if tc.clearKey != "" {
				clearRef.Identity = occurrenceIdentity(t, tc.clearKey)
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), clearRef, noteRef, "clear")
			r.NoError(err)
			_, err = st.UndoDedup(t.Context(), "reset-series")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			if tc.keepChoice {
				r.Len(record.Links, 1)
				r.Equal(fmt.Sprintf("evt:%d", duplicate), record.Links[0].Ref)
			} else {
				r.Empty(record.Links)
			}
			if tc.otherChoice {
				record, err = st.MeetingRecordContext(t.Context(), otherRef)
				r.NoError(err)
				r.Len(record.Links, 1)
				r.Equal(meetinglink.FromRef(occurrence).Reference(), record.Links[0].Ref)
			}
		})
	}
}

func testMeetingDecisionWrongKindResetDoesNotClearChoice(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, first := projectionFixture(t, st, "wrong-kind-first", "meeting_json", `{}`)
	_, second := projectionFixture(t, st, "wrong-kind-second", "meeting_json", `{}`)
	a := meetinglink.Ref{Kind: "msg", MessageID: first}
	b := meetinglink.Ref{Kind: "msg", MessageID: second}
	_, err := st.DecideMeetingLinkContext(t.Context(), a, b, "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: first}, b, "clear")
	r.ErrorIs(err, sql.ErrNoRows)
	record, err := st.MeetingRecordContext(t.Context(), a)
	r.NoError(err)
	r.ElementsMatch([]int64{first, second}, record.MessageIDs)
}

func testMeetingDecisionRejectsWrongOccurrence(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		name, raw, valid, wrong string
		exception               bool
	}{
		{"single timed", `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "20270314T100000Z", "20270321T100000Z", false},
		{"single all-day", `{"id":"single","start":{"date":"2027-03-14"},"end":{"date":"2027-03-15"}}`, "20270314", "20270321", false},
		{"exception timed", `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"status":"cancelled"}`, "20270314T100000Z", "20270321T100000Z", true},
		{"exception all-day", `{"id":"edit","recurringEventId":"series","originalStartTime":{"date":"2027-03-14"},"status":"cancelled"}`, "20270314", "20270321", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			_, event := calendarFixture(t, st, "wrong-occurrence", tc.raw)
			_, note := projectionFixture(t, st, "wrong-occurrence-note", "meeting_json", `{}`)
			wrong := meetinglink.Ref{Kind: "evt", MessageID: event, Identity: occurrenceIdentity(t, tc.wrong)}
			_, err := st.MeetingRecordContext(t.Context(), wrong)
			r.ErrorIs(err, sql.ErrNoRows)
			_, err = st.DecideMeetingLinkContext(t.Context(), wrong, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
			r.ErrorIs(err, sql.ErrNoRows)
			valid := meetinglink.Ref{Kind: "evt", MessageID: event, Identity: occurrenceIdentity(t, tc.valid)}
			_, err = st.DecideMeetingLinkContext(t.Context(), valid, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
			r.NoError(err)
			_, err = st.DecideMeetingLinkContext(t.Context(), wrong, meetinglink.Ref{Kind: "msg", MessageID: note}, "clear")
			r.ErrorIs(err, sql.ErrNoRows)
			record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: note})
			r.NoError(err)
			r.Len(record.Links, 1)
			_, err = st.MeetingRecordContext(t.Context(), valid)
			r.NoError(err)
			if tc.exception {
				_, err = st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event})
				r.NoError(err)
			}
		})
	}
}

func testMeetingDecisionRejectsSameCopyAndInvalidDecision(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, master := calendarFixture(t, st, "decision-master", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	_, event := calendarFixture(t, st, "decision-edit", `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"status":"cancelled"}`)
	occurrence := meetinglink.Ref{Kind: "evt", MessageID: master, Identity: occurrenceIdentity(t, "20270314T100000Z")}
	edit := meetinglink.Ref{Kind: "evt", MessageID: event}
	_, err := st.DecideMeetingLinkContext(t.Context(), occurrence, edit, "link")
	r.ErrorIs(err, ErrMeetingLinkSameCopy)
	_, err = st.DecideMeetingLinkContext(t.Context(), occurrence, occurrence, "link")
	r.ErrorIs(err, ErrMeetingLinkSameCopy)
	_, err = st.DecideMeetingLinkContext(t.Context(), occurrence, edit, "invalid")
	r.ErrorIs(err, ErrInvalidMeetingLinkDecision)
}

func testMeetingDecisionRescheduledReset(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		name, kind       string
		replace, current bool
	}{
		{"single replaced", "single", true, false},
		{"single cleared", "single", false, false},
		{"current occurrence cleared", "single", false, true},
		{"hidden copy", "hidden", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			raw := `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
			data, survivor := calendarFixture(t, st, "rescheduled-survivor", raw)
			_, note := projectionFixture(t, st, "rescheduled-note", "meeting_json", `{}`)
			eventRef := meetinglink.Ref{Kind: "evt", MessageID: survivor}
			if tc.kind == "hidden" {
				_, duplicate := calendarFixture(t, st, "rescheduled-duplicate", raw, "duplicate@example.com")
				eventRef = meetinglink.Ref{Kind: "evt", MessageID: duplicate, Identity: occurrenceIdentity(t, "20270314T100000Z")}
				_, err := st.DecideMeetingLinkContext(t.Context(), eventRef, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
				r.NoError(err)
				_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "rescheduled-hidden")
				r.NoError(err)
			} else {
				_, err := st.DecideMeetingLinkContext(t.Context(), eventRef, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
				r.NoError(err)
			}
			data.RawMIME = []byte(`{"id":"single","start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`)
			_, err := st.PersistMessage(data)
			r.NoError(err)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			if tc.kind == "hidden" {
				_, err := st.MeetingRecordContext(t.Context(), eventRef)
				r.ErrorIs(err, sql.ErrNoRows)
				wrong := meetinglink.Ref{Kind: "evt", MessageID: eventRef.MessageID, Identity: occurrenceIdentity(t, "20270321T100000Z")}
				_, err = st.MeetingRecordContext(t.Context(), wrong)
				r.ErrorIs(err, sql.ErrNoRows)
			}
			if tc.replace || tc.kind == "hidden" {
				_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: survivor}, noteRef, "unlink")
				r.NoError(err)
			}
			if tc.current {
				eventRef.Identity = occurrenceIdentity(t, "20270315T100000Z")
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "clear")
			r.NoError(err)
			if tc.kind == "single" {
				data.RawMIME = []byte(raw)
				_, err = st.PersistMessage(data)
				r.NoError(err)
			}
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Empty(record.Links)
			if tc.kind == "hidden" {
				_, err = st.UndoDedup(t.Context(), "rescheduled-hidden")
				r.NoError(err)
				record, err = st.MeetingRecordContext(t.Context(), noteRef)
				r.NoError(err)
				r.Empty(record.Links)
			}
		})
	}
}

func testMeetingDecisionDedupCollisionPriority(t *testing.T, st *Store) {
	t.Helper()
	t.Run("newest hidden choice wins", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		_, survivor := projectionFixture(t, st, "priority-kept", "meeting_json", `{}`)
		_, duplicate := projectionFixture(t, st, "priority-hidden", "meeting_json", `{}`)
		_, other := projectionFixture(t, st, "priority-other", "meeting_json", `{}`)
		ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
		_, err := st.DecideMeetingLinkContext(t.Context(), ref(survivor), ref(other), "link")
		r.NoError(err)
		_, err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "unlink")
		r.NoError(err)
		_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "priority")
		r.NoError(err)
		record, err := st.MeetingRecordContext(t.Context(), ref(other))
		r.NoError(err)
		r.NotContains(record.MessageIDs, survivor)
	})
	for _, survivorFirst := range []bool{false, true} {
		name := "duplicate choice first"
		if survivorFirst {
			name = "survivor choice first"
		}
		t.Run(name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			_, survivor := calendarFixture(t, st, "survivor", `{"id":"survivor","start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`)
			_, duplicate := calendarFixture(t, st, "duplicate", `{"id":"duplicate","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
			_, note := projectionFixture(t, st, "choice-note", "meeting_json", `{}`)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			kept := meetinglink.Ref{Kind: "evt", MessageID: survivor, Identity: occurrenceIdentity(t, "20270315T100000Z")}
			removed := meetinglink.Ref{Kind: "evt", MessageID: duplicate, Identity: occurrenceIdentity(t, "20270314T100000Z")}
			writeKept := func() { _, err := st.DecideMeetingLinkContext(t.Context(), kept, noteRef, "link"); r.NoError(err) }
			writeRemoved := func() { _, err := st.DecideMeetingLinkContext(t.Context(), removed, noteRef, "unlink"); r.NoError(err) }
			if survivorFirst {
				writeKept()
				writeRemoved()
			} else {
				writeRemoved()
				writeKept()
			}
			_, err := st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "collision")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Len(record.Links, 1)
			r.Equal(fmt.Sprintf("evt:%d", survivor), record.Links[0].Ref)
		})
	}
	t.Run("notes", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		raw := `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"shared_20270314T100000Z"}}`
		_, survivor := projectionFixture(t, st, "collision-survivor", "granola_json", raw)
		_, first := projectionFixture(t, st, "collision-first", "meeting_json", `{}`)
		_, second := projectionFixture(t, st, "collision-second", "meeting_json", `{}`)
		_, other := projectionFixture(t, st, "collision-other", "granola_json", raw)
		ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
		record, err := st.MeetingRecordContext(t.Context(), ref(other))
		r.NoError(err)
		r.Contains(record.MessageIDs, survivor)
		_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(other), "link")
		r.NoError(err)
		_, err = st.DecideMeetingLinkContext(t.Context(), ref(second), ref(other), "unlink")
		r.NoError(err)
		_, err = st.MergeDuplicates(t.Context(), survivor, []int64{first, second}, "collision")
		r.NoError(err)
		record, err = st.MeetingRecordContext(t.Context(), ref(other))
		r.NoError(err)
		r.NotContains(record.MessageIDs, survivor)
	})
	t.Run("successive dedups", func(t *testing.T) {
		for _, keptChoice := range []bool{false, true} {
			name := "copied choices retain order"
			if keptChoice {
				name = "kept choice wins"
			}
			t.Run(name, func(t *testing.T) {
				r := require.New(t)
				clearSources(t, st)
				var ids []int64
				for _, name := range []string{"priority-hidden", "priority-survivor", "priority-link", "priority-split", "priority-destination"} {
					_, id := projectionFixture(t, st, name, "meeting_json", `{}`)
					ids = append(ids, id)
				}
				hidden, survivor, linked, split, destination := ids[0], ids[1], ids[2], ids[3], ids[4]
				ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
				_, err := st.DecideMeetingLinkContext(t.Context(), ref(hidden), ref(linked), "link")
				r.NoError(err)
				splitFrom := hidden
				if keptChoice {
					splitFrom = survivor
				}
				_, err = st.DecideMeetingLinkContext(t.Context(), ref(splitFrom), ref(split), "unlink")
				r.NoError(err)
				_, err = st.MergeDuplicates(t.Context(), survivor, []int64{hidden}, "priority-carry")
				r.NoError(err)
				_, err = st.MergeDuplicates(t.Context(), destination, []int64{linked, split}, "priority-collapse")
				r.NoError(err)
				record, err := st.MeetingRecordContext(t.Context(), ref(survivor))
				r.NoError(err)
				r.Equal([]int64{survivor}, record.MessageIDs)
			})
		}
	})
}

func testMeetingDecisionPurgeKeepsNewestChoice(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, survivor := projectionFixture(t, st, "purge-priority-kept", "meeting_json", `{}`)
	_, duplicate := projectionFixture(t, st, "purge-priority-hidden", "meeting_json", `{}`)
	_, other := projectionFixture(t, st, "purge-priority-other", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(survivor), ref(other), "unlink")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "purge-priority")
	r.NoError(err)
	_, err = st.DeleteDedupedBatchContext(t.Context(), "purge-priority")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(other))
	r.NoError(err)
	assert.Equal(t, []int64{survivor, other}, record.MessageIDs)
}

func testMeetingDecisionSourceMergeReplacesPreviouslyVisibleCopy(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct {
		name        string
		mergeSecond bool
	}{
		{"single merge", false},
		{"replace visible copy", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			raw := `{"id":"shared","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
			a, older := calendarFixture(t, st, "older", raw, "a@example.com")
			b, newer := calendarFixture(t, st, "newer", raw, "b@example.com")
			destinationRaw := `{"id":"other"}`
			if !tc.mergeSecond {
				destinationRaw = raw
			}
			destination, destinationID := calendarFixture(t, st, "destination", destinationRaw, "destination@example.com")
			_, note := projectionFixture(t, st, "source-note", "meeting_json", `{}`)
			eventRef := meetinglink.Ref{Kind: "evt", MessageID: newer}
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			_, err := st.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "link")
			r.NoError(err)
			_, err = st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: b.Message.SourceID, IntoSourceID: destination.Message.SourceID})
			r.NoError(err)
			if tc.mergeSecond {
				_, err = st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: a.Message.SourceID, IntoSourceID: destination.Message.SourceID})
				r.NoError(err)
			}
			ids := []int64{newer}
			if !tc.mergeSecond {
				ids = append(ids, destinationID)
			}
			if tc.mergeSecond {
				ids = append(ids, older)
			}
			for _, id := range ids {
				record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: id})
				r.NoError(err)
				r.Contains(record.MessageIDs, note)
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "clear")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Empty(record.Links)
		})
	}
	t.Run("notes", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		data, survivor := projectionFixture(t, st, "same-note", "meeting_json", `{}`)
		_, other := projectionFixture(t, st, "other-note", "meeting_json", `{}`)
		source, err := st.GetOrCreateSource("meeting_import", "copy@example.com")
		r.NoError(err)
		sender, err := st.EnsureParticipant("speaker@example.com", "Speaker Example", "")
		r.NoError(err)
		data.Message.SenderID = sql.NullInt64{Int64: sender, Valid: true}
		data.Message.SentAt = sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
		_, err = st.UpsertMessage(data.Message)
		r.NoError(err)
		data.Conversation.SourceConversationID = "!meeting:example.org"
		_, err = st.db.ExecContext(t.Context(), `UPDATE conversations SET source_conversation_id=? WHERE id=?`, data.Conversation.SourceConversationID, data.Message.ConversationID)
		r.NoError(err)
		data.Message.ID, data.Message.SourceID, data.Message.ConversationID = 0, source.ID, 0
		duplicate, err := st.PersistMessage(data)
		r.NoError(err)
		ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
		_, err = st.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "link")
		r.NoError(err)
		var destination int64
		r.NoError(st.db.QueryRowContext(t.Context(), `SELECT source_id FROM messages WHERE id=?`, survivor).Scan(&destination))
		_, err = st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: source.ID, IntoSourceID: destination})
		r.NoError(err)
		record, err := st.MeetingRecordContext(t.Context(), ref(other))
		r.NoError(err)
		r.Equal([]int64{survivor, other}, record.MessageIDs)
	})
}

func testMeetingDecisionSourceMergeKeepsNewerSplit(t *testing.T, st *Store) {
	t.Helper()
	for _, hiddenChoice := range []bool{false, true} {
		t.Run(fmt.Sprintf("hidden_choice_%t", hiddenChoice), func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			from, err := st.GetOrCreateSource("meeting_import", "history@example.test")
			r.NoError(err)
			into, err := st.GetOrCreateSource("meeting_import", "live@example.test")
			r.NoError(err)
			sender, err := st.EnsureParticipant("owner@example.test", "Example Owner", "example.test")
			r.NoError(err)
			sentAt := sql.NullTime{Time: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC), Valid: true}
			add := func(sourceID int64, providerID string) int64 {
				conversation, err := st.EnsureConversationWithType(sourceID, "!shared:example.test", "meeting", "Shared meeting")
				r.NoError(err)
				content := "Transcript " + providerID
				id, err := st.PersistMessage(&MessagePersistData{
					Message:      &Message{SourceID: sourceID, ConversationID: conversation, SourceMessageID: providerID, MessageType: "meeting_transcript", SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sentAt, Subject: sql.NullString{String: content, Valid: true}},
					Conversation: &ConversationPersistData{SourceConversationID: "!shared:example.test", ConversationType: "meeting", Title: "Shared meeting"},
					BodyText:     sql.NullString{String: content, Valid: true},
					RawMIME:      []byte(fmt.Sprintf(`{"summary_text":%q}`, content)), RawFormat: "meeting_json",
				})
				r.NoError(err)
				return id
			}
			a, b := add(from.ID, "meeting-a"), add(from.ID, "meeting-b")
			keptA, keptB := add(into.ID, "meeting-a"), add(into.ID, "meeting-b")
			ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
			if hiddenChoice {
				_, err = st.DecideMeetingLinkContext(t.Context(), ref(keptA), ref(keptB), "link")
				r.NoError(err)
				_, err = st.DecideMeetingLinkContext(t.Context(), ref(a), ref(b), "unlink")
			} else {
				_, err = st.DecideMeetingLinkContext(t.Context(), ref(a), ref(keptB), "link")
				r.NoError(err)
				_, err = st.DecideMeetingLinkContext(t.Context(), ref(keptA), ref(b), "unlink")
			}
			r.NoError(err)
			merged, err := st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
			r.NoError(err)
			r.Equal(int64(2), merged.DuplicatesHidden)
			record, err := st.MeetingRecordContext(t.Context(), ref(keptA))
			r.NoError(err)
			r.Equal([]int64{keptA}, record.MessageIDs)
		})
	}
}

func testMeetingDecisionDedupBetweenDuplicates(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, survivor := projectionFixture(t, st, "pair-survivor", "meeting_json", `{}`)
	_, first := projectionFixture(t, st, "pair-first", "meeting_json", `{}`)
	_, second := projectionFixture(t, st, "pair-second", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(first), ref(second), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), survivor, []int64{first, second}, "pair")
	r.NoError(err)
	_, err = st.UndoDedup(t.Context(), "pair")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(first))
	r.NoError(err)
	r.Contains(record.MessageIDs, second)
	r.NotContains(record.MessageIDs, survivor)
}

func testMeetingDecisionNotesOnlySavedChoices(t *testing.T, st *Store) {
	t.Helper()
	raw := `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"shared_20270314T100000Z"}}`
	_, _ = calendarFixture(t, st, "notes-only-calendar", `{"id":"shared_20270314T100000Z","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`, "owner@example.com")
	_, first := projectionFixture(t, st, "notes-only-first", "granola_json", raw)
	_, second := projectionFixture(t, st, "notes-only-second", "granola_json", raw)
	_, third := projectionFixture(t, st, "notes-only-third", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(first), ref(second), "unlink")
	require.NoError(t, err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(third), "link")
	require.NoError(t, err)
	full, err := st.MeetingRecordContext(t.Context(), ref(first))
	require.NoError(t, err)
	require.Len(t, full.Links, 1)
	record, err := st.MeetingNotesContext(t.Context(), ref(first))
	require.NoError(t, err)
	assert.Equal(t, []int64{first, third}, record.MessageIDs)
	assert.Empty(t, record.Links)
}

func testMeetingDecisionFractionalException(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, series := calendarFixture(t, st, "fraction-master", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00.500Z"},"end":{"dateTime":"2027-03-14T11:00:00.500Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	_, exception := calendarFixture(t, st, "fraction-exception", `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00.500Z"},"start":{"dateTime":"2027-03-14T12:00:00Z"},"end":{"dateTime":"2027-03-14T13:00:00Z"}}`)
	_, note := projectionFixture(t, st, "fraction-note", "meeting_json", `{}`)
	eventRef := meetinglink.Ref{Kind: "evt", MessageID: exception}
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	decision, err := st.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "link")
	r.NoError(err)
	r.Contains([]string{decision.Left, decision.Right}, fmt.Sprintf("evt:%d@20270314T100000.5Z", series))
	record, err := st.MeetingRecordContext(t.Context(), eventRef)
	r.NoError(err)
	r.Equal([]int64{note}, record.MessageIDs)
	r.Len(record.Links, 1)
	r.Equal(fmt.Sprintf("evt:%d", exception), record.Links[0].Ref)
}

func testMeetingDecisionCleanupPreservesMergedChoice(t *testing.T, st *Store) {
	t.Helper()
	for _, operation := range []string{"gc", "source", "serialized source"} {
		t.Run(operation, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			if operation == "gc" && st.IsPostgreSQL() {
				t.Skip("GC is SQLite-only")
			}
			raw := `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
			_, kept := calendarFixture(t, st, "cleanup-kept", raw, "kept@example.com")
			data, hidden := calendarFixture(t, st, "cleanup-hidden", raw, "hidden@example.com")
			_, note := projectionFixture(t, st, "cleanup-note", "meeting_json", `{}`)
			eventRef := meetinglink.Ref{Kind: "evt", MessageID: hidden}
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			_, err := st.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "link")
			r.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), kept, []int64{hidden}, "cleanup")
			r.NoError(err)
			switch operation {
			case "gc":
				r.NoError(st.MarkMessageDeleted(data.Message.SourceID, data.Message.SourceMessageID))
				plan, err := st.PlanGCContext(t.Context(), GCFilter{})
				r.NoError(err)
				_, err = st.ExecuteGCContext(t.Context(), plan)
				r.NoError(err)
			case "source":
				r.NoError(st.RemoveSource(data.Message.SourceID))
			case "serialized source":
				_, _, err = st.RemoveSourceSerialized(t.Context(), data.Message.SourceID)
				r.NoError(err)
			}
			record, err := st.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Len(record.Links, 1)
			assert.Equal(t, fmt.Sprintf("evt:%d", kept), record.Links[0].Ref)
		})
	}
}

func testMeetingNotesSplitFromEarlierEvent(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	a := assert.New(t)
	_, event := calendarFixture(t, st, "earlier-event", `{"id":"event","iCalUID":"shared@example.com","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`)
	raw := `{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"shared@example.com","startsAt":"2027-03-14T10:00:00Z"}}`
	_, first := projectionFixture(t, st, "twenty-first", "twenty_json", raw)
	_, second := projectionFixture(t, st, "twenty-second", "twenty_json", raw)
	firstRef := meetinglink.Ref{Kind: "msg", MessageID: first}
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: event}, firstRef, "unlink")
	r.NoError(err)
	record, err := st.MeetingNotesContext(t.Context(), firstRef)
	r.NoError(err)
	a.Equal([]int64{first}, record.MessageIDs)
	a.Empty(record.Links)
	record, err = st.MeetingNotesContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: second})
	r.NoError(err)
	a.Equal([]int64{second}, record.MessageIDs)
	a.Empty(record.Links)
}

func testMeetingDecisionChannelPurgePreservesChoice(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	source, err := st.GetOrCreateSource("slack", "channel@example.com")
	r.NoError(err)
	_, kept := projectionFixture(t, st, "channel-kept", "meeting_json", `{}`)
	data := &MessagePersistData{Message: &Message{SourceID: source.ID, SourceMessageID: "channel-hidden", MessageType: "meeting_transcript"}, Conversation: &ConversationPersistData{SourceConversationID: "channel", ConversationType: "channel"}, RawMIME: []byte(`{}`), RawFormat: "meeting_json"}
	hidden, err := st.PersistMessage(data)
	r.NoError(err)
	_, note := projectionFixture(t, st, "channel-note", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(hidden), ref(note), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{hidden}, "channel-dedup")
	r.NoError(err)
	r.NoError(st.PurgeChannelContext(t.Context(), source.ID, "channel"))
	record, err := st.MeetingRecordContext(t.Context(), ref(note))
	r.NoError(err)
	assert.Equal(t, []int64{kept, note}, record.MessageIDs)
}

func testMeetingDecisionSurvivesRemovalOfVisibleCopy(t *testing.T, st *Store) {
	t.Helper()
	for _, operation := range []string{"source", "gc"} {
		t.Run(operation, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			if operation == "gc" && st.IsPostgreSQL() {
				t.Skip("GC is SQLite-only")
			}
			source, err := st.GetOrCreateSource("meeting_import", "visible@example.com")
			r.NoError(err)
			data := &MessagePersistData{Message: &Message{SourceID: source.ID, SourceMessageID: "visible", MessageType: "meeting_transcript"}, Conversation: &ConversationPersistData{SourceConversationID: "visible", ConversationType: "meeting"}, RawMIME: []byte(`{}`), RawFormat: "meeting_json"}
			visible, err := st.PersistMessage(data)
			r.NoError(err)
			_, hidden := projectionFixture(t, st, "remaining-hidden", "meeting_json", `{}`)
			_, note := projectionFixture(t, st, "remaining-note", "meeting_json", `{}`)
			ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
			_, err = st.DecideMeetingLinkContext(t.Context(), ref(hidden), ref(note), "link")
			r.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), visible, []int64{hidden}, "visible-removal")
			r.NoError(err)
			if operation == "gc" {
				r.NoError(st.MarkMessageDeleted(source.ID, "visible"))
				plan, err := st.PlanGCContext(t.Context(), GCFilter{})
				r.NoError(err)
				_, err = st.ExecuteGCContext(t.Context(), plan)
				r.NoError(err)
			} else {
				r.NoError(st.RemoveSource(source.ID))
			}
			_, err = st.UndoDedup(t.Context(), "visible-removal")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), ref(note))
			r.NoError(err)
			r.Equal([]int64{hidden, note}, record.MessageIDs)
		})
	}
}

func testMeetingDecisionRemovalKeepsNewestChoiceOnRestoredCopy(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	source, err := st.GetOrCreateSource("meeting_import", "removed-visible@example.com")
	r.NoError(err)
	visible, err := st.PersistMessage(&MessagePersistData{Message: &Message{SourceID: source.ID, SourceMessageID: "visible-priority", MessageType: "meeting_transcript"}, Conversation: &ConversationPersistData{SourceConversationID: "visible-priority", ConversationType: "meeting"}, RawMIME: []byte(`{}`), RawFormat: "meeting_json"})
	r.NoError(err)
	_, hidden := projectionFixture(t, st, "hidden-priority", "meeting_json", `{}`)
	_, note := projectionFixture(t, st, "other-priority", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(hidden), ref(note), "link")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(visible), ref(note), "unlink")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), visible, []int64{hidden}, "priority-visible")
	r.NoError(err)
	r.NoError(st.RemoveSource(source.ID))
	_, err = st.UndoDedup(t.Context(), "priority-visible")
	r.NoError(err)
	var decision string
	r.NoError(st.db.QueryRowContext(t.Context(), `SELECT decision FROM meeting_link_decisions WHERE left_message_id=? AND right_message_id=?`, hidden, note).Scan(&decision))
	r.Equal("split", decision)
}

func testMeetingDecisionRemovalRestoresChosenCopyAmongDuplicates(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	source, err := st.GetOrCreateSource("meeting_import", "removed-many@example.com")
	r.NoError(err)
	visible, err := st.PersistMessage(&MessagePersistData{Message: &Message{SourceID: source.ID, SourceMessageID: "visible-many", MessageType: "meeting_transcript"}, Conversation: &ConversationPersistData{SourceConversationID: "visible-many", ConversationType: "meeting"}, RawMIME: []byte(`{}`), RawFormat: "meeting_json"})
	r.NoError(err)
	_, otherCopy := projectionFixture(t, st, "other-copy", "meeting_json", `{}`)
	_, chosen := projectionFixture(t, st, "chosen-copy", "meeting_json", `{}`)
	_, note := projectionFixture(t, st, "chosen-note", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(chosen), ref(note), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), visible, []int64{otherCopy, chosen}, "many-copies")
	r.NoError(err)
	r.NoError(st.RemoveSource(source.ID))
	_, err = st.UndoDedup(t.Context(), "many-copies")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(note))
	r.NoError(err)
	r.Equal([]int64{chosen, note}, record.MessageIDs)
}

func testMeetingDecisionGCAfterSourceMerges(t *testing.T, st *Store) {
	t.Helper()
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d merges", count), func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			if st.IsPostgreSQL() {
				t.Skip("GC is SQLite-only")
			}
			raw := `{"id":"shared","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
			var sources []int64
			var firstID, lastID int64
			for i := range count {
				item, id := calendarFixture(t, st, fmt.Sprintf("gc-merge-%d", i), raw, fmt.Sprintf("hidden-%d@example.com", i))
				sources = append(sources, item.Message.SourceID)
				if i == 0 {
					firstID = id
				}
				lastID = id
			}
			into, _ := calendarFixture(t, st, "gc-merge-visible", raw, "visible@example.com")
			_, note := projectionFixture(t, st, "gc-merge-note", "meeting_json", `{}`)
			_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: lastID}, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
			r.NoError(err)
			for _, source := range sources {
				_, err = st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: source, IntoSourceID: into.Message.SourceID})
				r.NoError(err)
			}
			r.NoError(st.MarkMessageDeleted(into.Message.SourceID, into.Message.SourceMessageID))
			plan, err := st.PlanGCContext(t.Context(), GCFilter{})
			r.NoError(err)
			_, err = st.ExecuteGCContext(t.Context(), plan)
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: note})
			r.NoError(err)
			r.Len(record.Links, 1)
			r.Equal(fmt.Sprintf("evt:%d", firstID), record.Links[0].Ref)
		})
	}
}

func testMeetingDecisionPurgeAnotherBatchKeepsSurvivingChoices(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, kept := projectionFixture(t, st, "choices-kept", "meeting_json", `{}`)
	_, purged := projectionFixture(t, st, "choices-purged", "meeting_json", `{}`)
	_, restored := projectionFixture(t, st, "choices-restored", "meeting_json", `{}`)
	_, note := projectionFixture(t, st, "choices-note", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(kept), ref(note), "unlink")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(restored), ref(note), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{purged}, "choices-purged")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{restored}, "choices-restored")
	r.NoError(err)
	_, err = st.DeleteDedupedBatchContext(t.Context(), "choices-purged")
	r.NoError(err)
	_, err = st.UndoDedup(t.Context(), "choices-restored")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(note))
	r.NoError(err)
	r.Equal([]int64{restored, note}, record.MessageIDs)
	var choice string
	r.NoError(st.db.QueryRowContext(t.Context(), `SELECT decision FROM meeting_link_decisions WHERE left_message_id=? AND right_message_id=?`, kept, note).Scan(&choice))
	r.Equal("split", choice)
}

func testMeetingDecisionPurgeKeepsVisibleChoiceOnCollision(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, kept := projectionFixture(t, st, "collision-kept", "meeting_json", `{}`)
	_, deleted := projectionFixture(t, st, "collision-deleted", "meeting_json", `{}`)
	_, restored := projectionFixture(t, st, "collision-restored", "meeting_json", `{}`)
	_, note := projectionFixture(t, st, "collision-note", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(kept), ref(note), "unlink")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(deleted), ref(note), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{deleted}, "collision-purged")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{restored}, "collision-undo")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(note))
	r.NoError(err)
	r.Equal([]int64{kept, note}, record.MessageIDs)
	_, err = st.DeleteDedupedBatchContext(t.Context(), "collision-purged")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), ref(note))
	r.NoError(err)
	r.Equal([]int64{kept, note}, record.MessageIDs)
	_, err = st.UndoDedup(t.Context(), "collision-undo")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), ref(note))
	r.NoError(err)
	r.Equal([]int64{kept, note}, record.MessageIDs)
}

func testMeetingDecisionPurgeAndUndoCopies(t *testing.T, st *Store) {
	t.Helper()
	for _, mode := range []string{"clear batch", "clear all", "no choice", "unrelated choice", "same survivor", "two survivors", "nearest survivor"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			_, first := projectionFixture(t, st, "purge-first", "meeting_json", `{}`)
			_, middle := projectionFixture(t, st, "purge-middle", "meeting_json", `{}`)
			_, kept := projectionFixture(t, st, "purge-kept", "meeting_json", `{}`)
			_, note := projectionFixture(t, st, "purge-note", "meeting_json", `{}`)
			ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
			if mode == "unrelated choice" {
				_, other := projectionFixture(t, st, "purge-other", "meeting_json", `{}`)
				_, last := projectionFixture(t, st, "purge-last", "meeting_json", `{}`)
				_, err := st.DecideMeetingLinkContext(t.Context(), ref(other), ref(last), "link")
				r.NoError(err)
			}
			if mode == "clear batch" || mode == "clear all" {
				_, err := st.DecideMeetingLinkContext(t.Context(), ref(first), ref(note), "link")
				r.NoError(err)
				_, err = st.MergeDuplicates(t.Context(), middle, []int64{first}, "first")
				r.NoError(err)
				_, err = st.MergeDuplicates(t.Context(), kept, []int64{middle}, "middle")
				r.NoError(err)
				if mode == "clear all" {
					_, _, err = st.DeleteAllDedupedContext(t.Context())
				} else {
					_, err = st.DeleteDedupedBatchContext(t.Context(), "middle")
				}
				r.NoError(err)
				record, err := st.MeetingRecordContext(t.Context(), ref(note))
				r.NoError(err)
				r.Contains(record.MessageIDs, kept)
				if mode == "clear batch" {
					_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(note), "clear")
					r.NoError(err)
					record, err = st.MeetingRecordContext(t.Context(), ref(note))
					r.NoError(err)
					r.NotContains(record.MessageIDs, kept)
				}
				return
			}
			if mode == "no choice" || mode == "unrelated choice" {
				_, err := st.MergeDuplicates(t.Context(), middle, []int64{first}, "first")
				r.NoError(err)
				_, err = st.MergeDuplicates(t.Context(), kept, []int64{middle}, "middle")
				r.NoError(err)
				_, err = st.DeleteDedupedBatchContext(t.Context(), "middle")
				r.NoError(err)
				record, err := st.MeetingRecordContext(t.Context(), ref(first))
				r.NoError(err)
				r.Equal([]int64{kept}, record.MessageIDs)
				_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(note), "link")
				r.NoError(err)
				record, err = st.MeetingRecordContext(t.Context(), ref(note))
				r.NoError(err)
				r.Equal([]int64{kept, note}, record.MessageIDs)
				return
			}
			_, err := st.DecideMeetingLinkContext(t.Context(), ref(first), ref(note), "link")
			r.NoError(err)
			target := kept
			if mode == "nearest survivor" {
				target = middle
			}
			_, err = st.MergeDuplicates(t.Context(), target, []int64{first}, "purge")
			r.NoError(err)
			if mode == "nearest survivor" {
				_, err = st.MergeDuplicates(t.Context(), kept, []int64{middle}, "middle")
				r.NoError(err)
			}
			otherTarget := kept
			if mode == "two survivors" {
				otherTarget = middle
			}
			_, err = st.MergeDuplicates(t.Context(), otherTarget, []int64{note}, "undo")
			r.NoError(err)
			_, err = st.DeleteDedupedBatchContext(t.Context(), "purge")
			r.NoError(err)
			if mode == "nearest survivor" {
				_, err = st.UndoDedup(t.Context(), "middle")
				r.NoError(err)
			}
			_, err = st.UndoDedup(t.Context(), "undo")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), ref(note))
			r.NoError(err)
			r.Equal([]int64{target, note}, record.MessageIDs)
		})
	}
}

func meetingCopyScanGate(copyScans *int) *meetingProjectionGate {
	return &meetingProjectionGate{before: func(_ context.Context, query string, _ []driver.NamedValue) error {
		if strings.HasPrefix(query, "WITH RECURSIVE") && strings.Contains(query, "meeting_copy_survivors") {
			*copyScans++
		}
		return nil
	}}
}

func TestMeetingRecordAvoidsCopyScan(t *testing.T) {
	for _, tc := range []struct {
		name            string
		choices, copies bool
	}{{"no choices", false, false}, {"choice", true, false}, {"unrelated copies", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			base := newRFC822IDBackfillBackendStore(t)
			_, first := projectionFixture(t, base, "choice-scan-first", "meeting_json", `{}`)
			_, second := projectionFixture(t, base, "choice-scan-second", "meeting_json", `{}`)
			_, unrelated := projectionFixture(t, base, "choice-scan-unrelated", "meeting_json", `{}`)
			if tc.copies {
				_, duplicate := projectionFixture(t, base, "choice-scan-copy", "meeting_json", `{}`)
				_, kept := projectionFixture(t, base, "choice-scan-kept", "meeting_json", `{}`)
				_, err := base.MergeDuplicates(t.Context(), kept, []int64{duplicate}, "choice-scan-batch")
				r.NoError(err)
			}
			ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
			if tc.choices {
				_, err := base.DecideMeetingLinkContext(t.Context(), ref(first), ref(second), "link")
				r.NoError(err)
			}
			var copyScans int
			st := gatedMeetingProjectionStore(t, base, meetingCopyScanGate(&copyScans))
			record, err := st.MeetingRecordContext(t.Context(), ref(unrelated))
			r.NoError(err)
			r.Equal([]int64{unrelated}, record.MessageIDs)
			if tc.choices {
				record, err = st.MeetingRecordContext(t.Context(), ref(first))
				r.NoError(err)
				r.Equal([]int64{first, second}, record.MessageIDs)
			} else {
				_, series := calendarFixture(t, base, "no-choice-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
				_, err = st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, "20270314T100000Z")})
				r.NoError(err)
			}
			r.Zero(copyScans)
		})
	}
}

func TestMeetingDecisionRemoveSourceAvoidsCopyScan(t *testing.T) {
	r := require.New(t)
	base := newRFC822IDBackfillBackendStore(t)
	_, first := projectionFixture(t, base, "email-unrelated-first", "meeting_json", `{}`)
	_, second := projectionFixture(t, base, "email-unrelated-second", "meeting_json", `{}`)
	_, err := base.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: first}, meetinglink.Ref{Kind: "msg", MessageID: second}, "link")
	r.NoError(err)
	source, err := base.GetOrCreateSource("gmail", "email@example.com")
	r.NoError(err)
	for i := range 5 {
		key := fmt.Sprintf("email-%d", i)
		_, err := base.PersistMessage(&MessagePersistData{Message: &Message{SourceID: source.ID, SourceMessageID: key, MessageType: "email"}, Conversation: &ConversationPersistData{SourceConversationID: key, ConversationType: "email"}})
		r.NoError(err)
	}
	var copyQueries int
	gate := &meetingProjectionGate{before: func(_ context.Context, query string, _ []driver.NamedValue) error {
		// Removal on PostgreSQL also names the table in its LOCK TABLE statement.
		if strings.Contains(query, "meeting_copy_survivors") && !strings.HasPrefix(query, "LOCK TABLE") {
			copyQueries++
		}
		return nil
	}}
	st := gatedMeetingProjectionStore(t, base, gate)
	_, err = st.meetingHasCopies(t.Context())
	r.NoError(err)
	r.Positive(copyQueries)
	copyQueries = 0
	r.NoError(st.RemoveSource(source.ID))
	r.Zero(copyQueries)
}

func TestMeetingRecordBatchesCopyScans(t *testing.T) {
	r := require.New(t)
	base := newRFC822IDBackfillBackendStore(t)
	raw := `{"owner":{"email":"owner@example.com"},"calendar_event":{"calendar_event_id":"batch_20270314T100000Z"}}`
	var first int64
	for i := range 5 {
		_, id := projectionFixture(t, base, fmt.Sprintf("batch-read-%d", i), "granola_json", raw)
		_, duplicate := projectionFixture(t, base, fmt.Sprintf("batch-copy-%d", i), "granola_json", raw)
		_, err := base.MergeDuplicates(t.Context(), id, []int64{duplicate}, fmt.Sprintf("batch-merge-%d", i))
		r.NoError(err)
		if i == 0 {
			first = id
		}
	}
	_, other := projectionFixture(t, base, "batch-read-other", "meeting_json", `{}`)
	_, err := base.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: first}, meetinglink.Ref{Kind: "msg", MessageID: other}, "link")
	r.NoError(err)
	var copyScans int
	st := gatedMeetingProjectionStore(t, base, meetingCopyScanGate(&copyScans))
	record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "msg", MessageID: first})
	r.NoError(err)
	r.Contains(record.MessageIDs, other)
	r.Positive(copyScans)
	r.LessOrEqual(copyScans, 2)
}

func testMeetingDecisionClearCopiesThatResolveToSameMessage(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, kept := projectionFixture(t, st, "clear-same-kept", "meeting_json", `{}`)
	_, first := projectionFixture(t, st, "clear-same-first", "meeting_json", `{}`)
	_, second := projectionFixture(t, st, "clear-same-second", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err := st.DecideMeetingLinkContext(t.Context(), ref(first), ref(second), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{first}, "clear-same-first")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{second}, "clear-same-second")
	r.NoError(err)
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(first), ref(second), "clear")
	r.NoError(err)
	_, err = st.UndoDedup(t.Context(), "clear-same-first")
	r.NoError(err)
	_, err = st.UndoDedup(t.Context(), "clear-same-second")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(first))
	r.NoError(err)
	r.Equal([]int64{first}, record.MessageIDs)
}

func testMeetingDecisionSourceMergeFollowNewLiveCalendarCopy(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	raw := `{"id":"live-event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
	from, archived := calendarFixture(t, st, "archived-event", raw, "from@example.com")
	into, _ := calendarFixture(t, st, "destination-other", `{"id":"other"}`, "into@example.com")
	_, note := projectionFixture(t, st, "live-event-note", "meeting_json", `{}`)
	eventRef := meetinglink.Ref{Kind: "evt", MessageID: archived}
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err := st.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "link")
	r.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: from.Message.SourceID, IntoSourceID: into.Message.SourceID})
	r.NoError(err)
	_, live := calendarFixture(t, st, "live-event", raw, "into@example.com")
	record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: live})
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	record, err = st.MeetingRecordContext(t.Context(), eventRef)
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(fmt.Sprintf("evt:%d", live), record.Links[0].Ref)
	_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: live}, noteRef, "clear")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Empty(record.Links)
}

func testMeetingDecisionRemoveSourceWithKeptAndLinkedCopies(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	source, err := st.GetOrCreateSource("meeting_import", "removed-copies@example.com")
	r.NoError(err)
	makeNote := func(key string) int64 {
		id, err := st.PersistMessage(&MessagePersistData{Message: &Message{SourceID: source.ID, SourceMessageID: key, MessageType: "meeting_transcript"}, Conversation: &ConversationPersistData{SourceConversationID: key, ConversationType: "meeting"}, RawMIME: []byte(`{}`), RawFormat: "meeting_json"})
		r.NoError(err)
		return id
	}
	kept, linked := makeNote("kept"), makeNote("linked")
	_, restored := projectionFixture(t, st, "remaining-copy", "meeting_json", `{}`)
	_, note := projectionFixture(t, st, "linked-note", "meeting_json", `{}`)
	ref := func(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
	_, err = st.DecideMeetingLinkContext(t.Context(), ref(linked), ref(note), "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{linked}, "linked-copy")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{restored}, "remaining-copy")
	r.NoError(err)
	r.NoError(st.RemoveSource(source.ID))
	_, err = st.UndoDedup(t.Context(), "remaining-copy")
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), ref(restored))
	r.NoError(err)
	r.ElementsMatch([]int64{restored, note}, record.MessageIDs)
}

func testMeetingDecisionDedupEditedOccurrenceWithoutSeries(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	a := assert.New(t)
	_, series := calendarFixture(t, st, "copy-series", `{"id":"series","iCalUID":"copy@example.org","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "original@example.com")
	raw := `{"id":"edit","iCalUID":"copy@example.org","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
	_, original := calendarFixture(t, st, "original-edit", raw, "original@example.com")
	_, kept := calendarFixture(t, st, "orphan-edit", raw, "other@example.com")
	_, note := projectionFixture(t, st, "edit-note", "meeting_json", `{}`)
	_, automaticNote := projectionFixture(t, st, "automatic-edit-note", "twenty_json", `{"schema_version":1,"recording":{},"calendar_event":{"iCalUid":"copy@example.org","startsAt":"2027-03-14T10:00:00Z"}}`)
	noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: original}, noteRef, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{original}, "edited-copy")
	r.NoError(err)
	checkAutomatic := func() {
		for _, ref := range []meetinglink.Ref{{Kind: "msg", MessageID: automaticNote}, {Kind: "evt", MessageID: kept}} {
			record, err := st.MeetingRecordContext(t.Context(), ref)
			r.NoError(err)
			r.Contains(record.MessageIDs, automaticNote)
			count := 0
			for _, id := range record.MessageIDs {
				if id == automaticNote {
					count++
				}
			}
			a.Equal(1, count)
			r.Len(record.Links, 1)
			r.NotNil(record.Links[0].Start)
			r.NotNil(record.Links[0].End)
			a.Equal(fmt.Sprintf("evt:%d", kept), record.Links[0].Ref)
			a.Equal(time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC), *record.Links[0].Start)
			a.Equal(time.Date(2027, 3, 15, 11, 0, 0, 0, time.UTC), *record.Links[0].End)
		}
	}
	checkAutomatic()
	for _, id := range []int64{original, kept} {
		record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: id})
		r.NoError(err)
		r.Contains(record.MessageIDs, note)
		r.Len(record.Links, 1)
		r.NotNil(record.Links[0].Start)
		r.NotNil(record.Links[0].End)
		a.Equal(fmt.Sprintf("evt:%d", kept), record.Links[0].Ref)
		a.Equal(kept, record.Links[0].MessageID)
		a.Equal(time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC), *record.Links[0].Start)
		a.Equal(time.Date(2027, 3, 15, 11, 0, 0, 0, time.UTC), *record.Links[0].End)
	}
	record, err := st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.NotNil(record.Links[0].Start)
	r.NotNil(record.Links[0].End)
	a.Equal(fmt.Sprintf("evt:%d", kept), record.Links[0].Ref)
	a.Equal(kept, record.Links[0].MessageID)
	a.Equal(time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC), *record.Links[0].Start)
	a.Equal(time.Date(2027, 3, 15, 11, 0, 0, 0, time.UTC), *record.Links[0].End)
	var savedID int64
	var savedKey string
	err = st.db.QueryRowContext(t.Context(), `SELECT left_message_id,left_key FROM meeting_link_decisions WHERE left_kind='evt'`).Scan(&savedID, &savedKey)
	r.NoError(err)
	a.Equal(original, savedID)
	a.Equal("20270314T100000Z", savedKey)
	second := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, "20270321T100000Z")}
	record, err = st.MeetingRecordContext(t.Context(), second)
	r.NoError(err)
	r.NotContains(record.MessageIDs, note)
	_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: original}, noteRef, "clear")
	r.NoError(err)
	checkAutomatic()
}

func testMeetingDecisionRemoveSeriesSourceAfterEditedCopyMerge(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	series, seriesID := calendarFixture(t, st, "remove-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "removed-series@example.com")
	raw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
	_, original := calendarFixture(t, st, "remove-edit", raw, "removed-series@example.com")
	_, kept := calendarFixture(t, st, "keep-edit", raw, "remaining-series@example.com")
	_, note := projectionFixture(t, st, "series-removal-note", "meeting_json", `{}`)
	_, otherNote := projectionFixture(t, st, "other-occurrence-note", "meeting_json", `{}`)
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: original}, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
	r.NoError(err)
	other := meetinglink.Ref{Kind: "evt", MessageID: seriesID, Identity: occurrenceIdentity(t, "20270321T100000Z")}
	_, err = st.DecideMeetingLinkContext(t.Context(), other, meetinglink.Ref{Kind: "msg", MessageID: otherNote}, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{original}, "series-removal")
	r.NoError(err)
	r.NoError(st.RemoveSource(series.Message.SourceID))
	record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: kept})
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	r.NotContains(record.MessageIDs, otherNote)
}

func testMeetingDecisionEditedCopyFollowsMergedSeries(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	seriesRaw := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
	editRaw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
	_, unrelated := calendarFixture(t, st, "unrelated-series", seriesRaw, "unrelated@example.com")
	_, oldSeries := calendarFixture(t, st, "old-series", seriesRaw, "old@example.com")
	_, oldEdit := calendarFixture(t, st, "old-edit", editRaw, "old@example.com")
	_, newSeries := calendarFixture(t, st, "new-series", seriesRaw, "new@example.com")
	_, newEdit := calendarFixture(t, st, "new-edit", editRaw, "orphan@example.com")
	_, note := projectionFixture(t, st, "merged-series-note", "meeting_json", `{}`)
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: oldEdit}, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), newSeries, []int64{oldSeries}, "series-copy")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), newEdit, []int64{oldEdit}, "edit-copy")
	r.NoError(err)
	for _, id := range []int64{oldEdit, newEdit} {
		record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: id})
		r.NoError(err)
		assert.Contains(t, record.MessageIDs, note)
	}
	other := meetinglink.Ref{Kind: "evt", MessageID: unrelated, Identity: occurrenceIdentity(t, "20270314T100000Z")}
	record, err := st.MeetingRecordContext(t.Context(), other)
	r.NoError(err)
	r.NotContains(record.MessageIDs, note)
}

func testMeetingDecisionScopedReadFollowsEditedCopyToSeries(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct{ name, series, edit string }{
		{"timed", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`},
		{"all-day", `{"id":"series","start":{"date":"2027-03-14"},"end":{"date":"2027-03-15"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, `{"id":"edit","recurringEventId":"series","originalStartTime":{"date":"2027-03-14"},"start":{"date":"2027-03-15"},"end":{"date":"2027-03-16"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			series, _ := calendarFixture(t, st, "scoped-series", tc.series, "original@example.com")
			_, original := calendarFixture(t, st, "scoped-original-edit", tc.edit, "original@example.com")
			copyData, copyID := calendarFixture(t, st, "scoped-edit-copy", tc.edit, "copy@example.com")
			noteData, note := projectionFixture(t, st, "scoped-edit-note", "meeting_json", `{}`)
			_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: original}, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
			r.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), copyID, []int64{original}, "scoped-edit")
			r.NoError(err)
			ctx := sourcescope.WithSourceIDs(t.Context(), []int64{series.Message.SourceID, copyData.Message.SourceID, noteData.Message.SourceID})
			record, err := st.MeetingRecordContext(ctx, meetinglink.Ref{Kind: "evt", MessageID: copyID})
			r.NoError(err)
			r.Contains(record.MessageIDs, note)
		})
	}
}

func testMeetingDecisionPurgeRescheduledCopyKeepsOriginalChoice(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	original := `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
	_, duplicate := calendarFixture(t, st, "purge-original", original, "old@example.com")
	data, survivor := calendarFixture(t, st, "purge-survivor", original, "new@example.com")
	_, note := projectionFixture(t, st, "purge-rescheduled-note", "meeting_json", `{}`)
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: duplicate}, meetinglink.Ref{Kind: "msg", MessageID: note}, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "purge-rescheduled")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"single","start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`)
	_, err = st.PersistMessage(data)
	r.NoError(err)
	_, err = st.DeleteDedupedBatchContext(t.Context(), "purge-rescheduled")
	r.NoError(err)
	data.RawMIME = []byte(original)
	_, err = st.PersistMessage(data)
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: survivor})
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
}

func testMeetingDecisionPurgeRescheduledCopyKeepsNewestChoice(t *testing.T, st *Store) {
	t.Helper()
	for _, newest := range []string{"link", "unlink"} {
		t.Run(newest, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			original := `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
			_, duplicate := calendarFixture(t, st, "priority-original", original, "old@example.com")
			data, survivor := calendarFixture(t, st, "priority-survivor", original, "new@example.com")
			_, note := projectionFixture(t, st, "priority-rescheduled-note", "meeting_json", `{}`)
			noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
			older := "link"
			if newest == "link" {
				older = "unlink"
			}
			_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: survivor}, noteRef, older)
			r.NoError(err)
			_, err = st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: duplicate}, noteRef, newest)
			r.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "priority-rescheduled")
			r.NoError(err)
			data.RawMIME = []byte(`{"id":"single","start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			_, err = st.DeleteDedupedBatchContext(t.Context(), "priority-rescheduled")
			r.NoError(err)
			data.RawMIME = []byte(original)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: survivor})
			r.NoError(err)
			if newest == "link" {
				r.Contains(record.MessageIDs, note)
			} else {
				r.NotContains(record.MessageIDs, note)
			}
		})
	}
}

func testMeetingDecisionEditedCopyAfterSeriesShortened(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	series, _ := calendarFixture(t, st, "short-series", `{"id":"series","start":{"dateTime":"2027-03-07T10:00:00Z"},"end":{"dateTime":"2027-03-07T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=3"]}`, "a@example.com")
	raw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
	_, original := calendarFixture(t, st, "short-edit", raw, "a@example.com")
	_, kept := calendarFixture(t, st, "short-kept", raw, "b@example.com")
	_, note := projectionFixture(t, st, "short-note", "meeting_json", `{}`)
	event, noteRef := meetinglink.Ref{Kind: "evt", MessageID: kept}, meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: original}, noteRef, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{original}, "short-edit")
	r.NoError(err)
	series.RawMIME = []byte(`{"id":"series","start":{"dateTime":"2027-03-07T10:00:00Z"},"end":{"dateTime":"2027-03-07T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=1"]}`)
	_, err = st.PersistMessage(series)
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), event)
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(fmt.Sprintf("evt:%d", kept), record.Links[0].Ref)
	r.NotNil(record.Links[0].Start)
	r.Equal(time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC), *record.Links[0].Start)
	_, err = st.DecideMeetingLinkContext(t.Context(), event, noteRef, "clear")
	r.NoError(err)
	record, err = st.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Empty(record.Links)
}

func testMeetingDecisionEditsAfterSeriesMerge(t *testing.T, st *Store) {
	t.Helper()
	for _, ambiguous := range []bool{false, true} {
		t.Run(fmt.Sprintf("ambiguous_%t", ambiguous), func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			series := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
			editA := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
			editB := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-16T10:00:00Z"},"end":{"dateTime":"2027-03-16T11:00:00Z"}}`
			_, sa := calendarFixture(t, st, "separate-sa", series, "a@example.com")
			_, ea := calendarFixture(t, st, "separate-ea", editA, "a@example.com")
			_, sb := calendarFixture(t, st, "separate-sb", series, "b@example.com")
			_, eb := calendarFixture(t, st, "separate-eb", editB, "b@example.com")
			_, note := projectionFixture(t, st, "separate-note", "meeting_json", `{}`)
			survivor, duplicates := sb, []int64{sa}
			if ambiguous {
				_, survivor = calendarFixture(t, st, "ambiguous-sc", series, "c@example.com")
				duplicates = append(duplicates, sb)
			}
			_, err := st.MergeDuplicates(t.Context(), survivor, duplicates, "separate-series")
			r.NoError(err)
			a, b, n := meetinglink.Ref{Kind: "evt", MessageID: ea}, meetinglink.Ref{Kind: "evt", MessageID: eb}, meetinglink.Ref{Kind: "msg", MessageID: note}
			if ambiguous {
				_, err = st.DecideMeetingLinkContext(t.Context(), a, n, "link")
				r.NoError(err)
				record, err := st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: survivor, Identity: occurrenceIdentity(t, "20270314T100000Z")})
				r.NoError(err)
				r.NotContains(record.MessageIDs, note)
				record, err = st.MeetingRecordContext(t.Context(), n)
				r.NoError(err)
				r.Len(record.Links, 1)
				r.Equal(ea, record.Links[0].MessageID)
				r.NotEqual(eb, record.Links[0].MessageID)
				return
			}
			_, err = st.DecideMeetingLinkContext(t.Context(), a, n, "link")
			r.NoError(err)
			record, err := st.MeetingRecordContext(t.Context(), n)
			r.NoError(err)
			r.Len(record.Links, 1)
			r.Equal(ea, record.Links[0].MessageID)
			r.NotNil(record.Links[0].Start)
			r.Equal(time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC), *record.Links[0].Start)
			record, err = st.MeetingRecordContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: sb, Identity: occurrenceIdentity(t, "20270314T100000Z")})
			r.NoError(err)
			r.NotContains(record.MessageIDs, note)
			r.Len(record.Links, 1)
			r.NotNil(record.Links[0].Start)
			r.Equal(time.Date(2027, 3, 16, 10, 0, 0, 0, time.UTC), *record.Links[0].Start)
			_, err = st.DecideMeetingLinkContext(t.Context(), b, n, "link")
			r.NoError(err)
			record, err = st.MeetingRecordContext(t.Context(), n)
			r.NoError(err)
			r.Len(record.Links, 2)
			_, err = st.DecideMeetingLinkContext(t.Context(), a, n, "unlink")
			r.NoError(err)
			record, err = st.MeetingRecordContext(t.Context(), n)
			r.NoError(err)
			r.Len(record.Links, 1)
			r.Equal(eb, record.Links[0].MessageID)
		})
	}
	t.Run("slot link follows merged edit", func(t *testing.T) {
		r := require.New(t)
		clearSources(t, st)
		_, series := calendarFixture(t, st, "slot-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "a@example.com")
		_, note := projectionFixture(t, st, "slot-note", "meeting_json", `{}`)
		slot := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, "20270314T100000Z")}
		noteRef := meetinglink.Ref{Kind: "msg", MessageID: note}
		_, err := st.DecideMeetingLinkContext(t.Context(), slot, noteRef, "link")
		r.NoError(err)
		raw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
		_, old := calendarFixture(t, st, "slot-edit-old", raw, "a@example.com")
		_, kept := calendarFixture(t, st, "slot-edit-kept", raw, "b@example.com")
		_, err = st.MergeDuplicates(t.Context(), kept, []int64{old}, "slot-edit")
		r.NoError(err)
		record, err := st.MeetingRecordContext(t.Context(), noteRef)
		r.NoError(err)
		r.Len(record.Links, 1)
		r.Equal(kept, record.Links[0].MessageID)
	})
}

func testMeetingDecisionPurgeEditedCopy(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, _ = calendarFixture(t, st, "purge-edit-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "a@example.com")
	raw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
	_, old := calendarFixture(t, st, "purge-edit-old", raw, "a@example.com")
	_, kept := calendarFixture(t, st, "purge-edit-kept", raw, "b@example.com")
	_, note := projectionFixture(t, st, "purge-edit-note", "meeting_json", `{}`)
	n := meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: old}, n, "link")
	r.NoError(err)
	_, err = st.MergeDuplicates(t.Context(), kept, []int64{old}, "purge-edit")
	r.NoError(err)
	_, err = st.DeleteDedupedBatchContext(t.Context(), "purge-edit")
	r.NoError(err)
	var id int64
	err = st.db.QueryRowContext(t.Context(), `SELECT left_message_id FROM meeting_link_decisions WHERE left_kind='evt'`).Scan(&id)
	r.NoError(err)
	r.Equal(kept, id)
	record, err := st.MeetingRecordContext(t.Context(), n)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(kept, record.Links[0].MessageID)
}

func testMeetingDecisionUndatedEditGainsTime(t *testing.T, st *Store) {
	t.Helper()
	r := require.New(t)
	_, series := calendarFixture(t, st, "undated-edit-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`)
	data, edit := calendarFixture(t, st, "undated-edit", `{"id":"edit","recurringEventId":"series","status":"cancelled"}`)
	_, note := projectionFixture(t, st, "undated-edit-note", "meeting_json", `{}`)
	event, n := meetinglink.Ref{Kind: "evt", MessageID: edit}, meetinglink.Ref{Kind: "msg", MessageID: note}
	_, err := st.DecideMeetingLinkContext(t.Context(), event, n, "link")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`)
	_, err = st.PersistMessage(data)
	r.NoError(err)
	record, err := st.MeetingRecordContext(t.Context(), event)
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	record, err = st.MeetingRecordContext(t.Context(), n)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(edit, record.Links[0].MessageID)
	other := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, "20270321T100000Z")}
	record, err = st.MeetingRecordContext(t.Context(), other)
	r.NoError(err)
	r.NotContains(record.MessageIDs, note)
}

func testMeetingDecisionRemoveSourceKeepsEditedOccurrenceKey(t *testing.T, st *Store) {
	t.Helper()
	for _, tc := range []struct{ name, initial, updated, wantKey string }{
		{"new original time", `{"id":"edit","recurringEventId":"series","status":"cancelled"}`, `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`, "20270314T100000Z"},
		{"inactive saved time", `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`, `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-21T10:00:00Z"},"start":{"dateTime":"2027-03-22T10:00:00Z"},"end":{"dateTime":"2027-03-22T11:00:00Z"}}`, "20270314T100000Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			seriesRaw := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
			source, oldSeries := calendarFixture(t, st, "remove-undated-series", seriesRaw, "old@example.com")
			edit, editID := calendarFixture(t, st, "remove-undated-edit", tc.initial, "old@example.com")
			_, newSeries := calendarFixture(t, st, "keep-dated-series", seriesRaw, "new@example.com")
			_, note := projectionFixture(t, st, "remove-undated-note", "meeting_json", `{}`)
			n := meetinglink.Ref{Kind: "msg", MessageID: note}
			_, err := st.DecideMeetingLinkContext(t.Context(), meetinglink.Ref{Kind: "evt", MessageID: editID}, n, "link")
			r.NoError(err)
			edit.RawMIME = []byte(tc.updated)
			_, err = st.PersistMessage(edit)
			r.NoError(err)
			_, err = st.MergeDuplicates(t.Context(), newSeries, []int64{oldSeries}, "remove-undated-series")
			r.NoError(err)
			r.NoError(st.RemoveSource(source.Message.SourceID))
			var id int64
			var key string
			r.NoError(st.db.QueryRowContext(t.Context(), `SELECT left_message_id,left_key FROM meeting_link_decisions WHERE left_kind='evt'`).Scan(&id, &key))
			r.Equal(newSeries, id)
			r.Equal(tc.wantKey, key)
			event := meetinglink.Ref{Kind: "evt", MessageID: newSeries, Identity: occurrenceIdentity(t, tc.wantKey)}
			record, err := st.MeetingRecordContext(t.Context(), event)
			r.NoError(err)
			r.Contains(record.MessageIDs, note)
			record, err = st.MeetingRecordContext(t.Context(), n)
			r.NoError(err)
			r.Len(record.Links, 1)
			r.Equal(fmt.Sprintf("evt:%d@%s", newSeries, tc.wantKey), record.Links[0].Ref)
		})
	}
}

func testMeetingDecisionEditedOriginalTimeChanges(t *testing.T, st *Store) {
	t.Helper()
	for _, mode := range []string{"restore", "clear", "clear dated"} {
		t.Run(mode, func(t *testing.T) {
			r := require.New(t)
			clearSources(t, st)
			initial := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
			data, edit := calendarFixture(t, st, "changing-original-edit", initial)
			_, note := projectionFixture(t, st, "changing-original-note", "meeting_json", `{}`)
			event, n := meetinglink.Ref{Kind: "evt", MessageID: edit}, meetinglink.Ref{Kind: "msg", MessageID: note}
			_, err := st.DecideMeetingLinkContext(t.Context(), event, n, "link")
			r.NoError(err)
			data.RawMIME = []byte(`{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-21T10:00:00Z"},"start":{"dateTime":"2027-03-22T10:00:00Z"},"end":{"dateTime":"2027-03-22T11:00:00Z"}}`)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			if mode == "restore" {
				record, err := st.MeetingRecordContext(t.Context(), event)
				r.NoError(err)
				r.NotContains(record.MessageIDs, note)
				record, err = st.MeetingRecordContext(t.Context(), n)
				r.NoError(err)
				r.Empty(record.Links)
			} else {
				_, err = st.DecideMeetingLinkContext(t.Context(), event, n, "link")
				r.NoError(err)
				if mode == "clear dated" {
					event.Identity = occurrenceIdentity(t, "20270321T100000Z")
				}
				_, err = st.DecideMeetingLinkContext(t.Context(), event, n, "clear")
				r.NoError(err)
			}
			data.RawMIME = []byte(initial)
			_, err = st.PersistMessage(data)
			r.NoError(err)
			event.Identity = calrecur.Identity{}
			record, err := st.MeetingRecordContext(t.Context(), event)
			r.NoError(err)
			if mode == "clear" {
				r.NotContains(record.MessageIDs, note)
				record, err = st.MeetingRecordContext(t.Context(), n)
				r.NoError(err)
				r.Empty(record.Links)
			} else {
				r.Contains(record.MessageIDs, note)
				if mode == "restore" {
					record, err = st.MeetingRecordContext(t.Context(), n)
					r.NoError(err)
					r.Len(record.Links, 1)
					r.Equal(edit, record.Links[0].MessageID)
				}
			}
		})
	}
}
