package cmd

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/store"
)

// BenchmarkCacheRefresh measures publication after one calendar delivery.
// new-parquet-B/op counts newly published files by identity, excluding hard
// links to the previous cache, temporary writes and filesystem overhead.
func BenchmarkCacheRefresh(b *testing.B) {
	for _, tc := range []struct {
		name       string
		edit, full bool
	}{
		{"status/auto", false, false},
		{"status/full", false, true},
		{"edit/auto", true, false},
		{"edit/full", true, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := b.Context()
			root := b.TempDir()
			path, dir := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
			st, err := store.OpenForTest(ctx, path)
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, st.Close()) })
			require.NoError(b, st.InitSchemaContext(ctx))
			seedCacheRefreshMail(b, st)

			api := gcal.NewMockAPI()
			api.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
			start := time.Date(2022, 3, 8, 11, 0, 0, 0, time.UTC)
			event := gcal.Event{
				ID: "event", Status: gcal.StatusConfirmed, Summary: "Planning",
				Organizer: gcal.Person{Email: "owner@example.com"},
				Attendees: []gcal.Attendee{{Email: "guest@example.org"}},
				Start:     gcal.EventDateTime{DateTime: start}, End: gcal.EventDateTime{DateTime: start.Add(time.Hour)},
			}
			api.FullEvents["primary"] = [][]gcal.Event{{event}}
			api.FullSyncToken["primary"] = "0"
			syncer := calsync.New(api, st, calsync.Options{AccountEmail: "owner@example.com"})
			_, err = syncer.Full(ctx)
			require.NoError(b, err)
			initial, err := buildCache(ctx, path, dir, true)
			require.NoError(b, err)
			require.Equal(b, int64(10001), initial.ExportedCount)

			before := cacheParquetFiles(b, dir)
			var published int64
			step := 0
			for b.Loop() {
				b.StopTimer()
				token := strconv.Itoa(step)
				step++
				if tc.edit {
					event.Summary = "Planning " + strconv.Itoa(step)
				} else if step%2 == 1 {
					event.Status = gcal.StatusCancelled
				} else {
					event.Status = gcal.StatusConfirmed
				}
				api.IncEvents[token] = [][]gcal.Event{{event}}
				api.IncNextToken[token] = strconv.Itoa(step)
				result, err := syncer.Incremental(ctx)
				require.NoError(b, err)
				require.Equal(b, 1, result.CalendarsSynced)
				b.StartTimer()
				built, err := buildCache(ctx, path, dir, tc.full)
				b.StopTimer()
				require.NoError(b, err)
				require.False(b, built.Skipped)
				after := cacheParquetFiles(b, dir)
				for name, file := range after {
					if old := before[name]; old == nil || !os.SameFile(old, file) {
						published += file.Size()
					}
				}
				before = after
				b.StartTimer()
			}
			b.ReportMetric(float64(published)/float64(b.N), "new-parquet-B/op")
		})
	}
}

func seedCacheRefreshMail(b *testing.B, st *store.Store) {
	b.Helper()
	// Spread the background archive across ten years, including the event year.
	_, err := st.DB().ExecContext(b.Context(), `
		INSERT INTO sources(id, source_type, identifier) VALUES (1, 'gmail', 'owner@example.com');
		INSERT INTO conversations(id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread', 'email_thread');
		INSERT INTO participants(id, email_address, domain) VALUES (1, 'sender@example.org', 'example.org');
		WITH RECURSIVE ids(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM ids WHERE i < 10000)
		INSERT INTO messages(source_id, source_message_id, conversation_id, message_type, sender_id, sent_at, subject, snippet)
		SELECT 1, 'mail-' || i, 1, 'email', 1, datetime('2015-01-01', '+' || (i % 3650) || ' days'),
			'Subject ' || i, 'Message preview ' || i FROM ids;
		INSERT INTO message_recipients(message_id, participant_id, recipient_type)
		SELECT id, sender_id, 'from' FROM messages;`)
	require.NoError(b, err)
}
