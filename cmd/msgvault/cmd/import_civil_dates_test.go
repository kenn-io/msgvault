package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// Each date names a whole day in the daemon's time zone, also when that day has
// no midnight.
func TestChatImportCivilDateFlags(t *testing.T) {
	for _, tc := range []struct{ zone, day, start string }{
		{"America/Santiago", "2026-09-06", "2026-09-06T04:00:00Z"},
		{"America/Havana", "2026-03-08", "2026-03-08T05:00:00Z"},
		{"Pacific/Apia", "2011-12-30", ""},
	} {
		for _, flag := range []string{"after", "before"} {
			t.Run(tc.zone+"/"+flag, func(t *testing.T) {
				if runInTimezoneProcess(t, tc.zone) {
					return
				}
				at := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
				if tc.start != "" {
					var err error
					at, err = time.Parse(time.RFC3339, tc.start)
					require.NoError(t, err)
				}
				times := []time.Time{at.Add(-time.Second), at, at.Add(time.Second)}
				bound := "--" + flag + "=" + tc.day
				for _, args := range [][]string{
					{"import-whatsapp", bound, "--phone=" + whatsappIdentityTestPhone, createWhatsAppIdentityFixture(t, false, false, times...)},
					{"import-imessage", bound, "--no-attachments", "--db-path=" + writeIMessageCivilDateFixture(t, times)},
					{"import-gvoice", bound, writeGvoiceCivilDateFixture(t, times)},
				} {
					f := newDaemonImportFixture(t)
					_, stderr, err := f.run(t.Context(), args...)
					if tc.start == "" {
						require.ErrorContains(t, err, "invalid --"+flag+" date", args[0])
						require.ErrorContains(t, err, "does not exist in the local time zone", args[0])
						assert.NotContains(t, err.Error(), "use YYYY-MM-DD format", args[0])
						continue
					}
					require.NoError(t, err, stderr)
					want := 2
					if flag == "before" {
						want = 1
					}
					assert.Equal(t, want, f.count(t, "messages"), args[0])
				}
			})
		}
	}
}

func writeIMessageCivilDateFixture(t *testing.T, times []time.Time) string {
	t.Helper()
	chatPath, db := testutil.NewIMessageChatDB(t)
	epoch := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, at := range times {
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (date, text) VALUES (?, 'Synthetic message')`, at.Sub(epoch).Nanoseconds())
		require.NoError(t, err)
	}
	return chatPath
}

func writeGvoiceCivilDateFixture(t *testing.T, times []time.Time) string {
	t.Helper()
	voice := writeGvoiceCLIExportBase(t)
	fixture, err := os.ReadFile("../../../internal/gvoice/testdata/voicemail/no-audio.html")
	require.NoError(t, err)
	for _, at := range times {
		body := strings.ReplaceAll(string(fixture), "2024-01-04T03:04:05.000-05:00", at.Format("2006-01-02T15:04:05.000-07:00"))
		name := "Test User - Voicemail - " + at.UTC().Format("2006-01-02T15_04_05Z") + ".html"
		require.NoError(t, os.WriteFile(filepath.Join(voice, "Calls", name), []byte(body), 0o600))
	}
	return voice
}
