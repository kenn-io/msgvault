package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/meetinglink"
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

func TestMeetingDecisionGraphResolvesLinkedOccurrencesWithinBudget(t *testing.T) {
	r := require.New(t)
	st := newRFC822IDBackfillBackendStore(t)
	st.meetingChoiceBatch = 2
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
