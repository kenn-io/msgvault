package cmd

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gvoice"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/testutil"
)

// This test changes time.Local and command flag globals, so its subtests must remain serial.
func TestChatImportCivilDateFlags(t *testing.T) {
	for _, tc := range []struct{ zone, day, start string }{
		{"America/Santiago", "2026-09-06", "2026-09-06T04:00:00Z"},
		{"America/Havana", "2026-03-08", "2026-03-08T05:00:00Z"},
		{"Pacific/Apia", "2011-12-30", ""},
	} {
		for _, flag := range []string{"after", "before"} {
			t.Run(tc.zone+"/"+flag, func(t *testing.T) {
				loc, err := time.LoadLocation(tc.zone)
				require.NoError(t, err)
				oldLocal := time.Local
				t.Cleanup(func() { time.Local = oldLocal })
				time.Local = loc

				setImportDateFlag(t, importWhatsappCmd.Flags(), flag, tc.day)
				after, before, whatsAppErr := parseWhatsAppDateWindow(importWhatsAppAfter, importWhatsAppBefore)
				setImportDateFlag(t, importImessageCmd.Flags(), flag, tc.day)
				imOpts, imErr := buildImessageOpts(slog.Default(), "", "", true, config.IMessageConfig{}.MediaPolicy())
				setImportDateFlag(t, importGvoiceCmd.Flags(), flag, tc.day)
				gvOpts, gvErr := buildGvoiceOpts(slog.Default())
				if tc.start == "" {
					for _, err := range []error{whatsAppErr, imErr, gvErr} {
						require.ErrorContains(t, err, "invalid --"+flag+" date")
						require.ErrorContains(t, err, "does not exist in the local time zone")
						assert.NotContains(t, err.Error(), "use YYYY-MM-DD format")
					}
					return
				}
				require.NoError(t, whatsAppErr)
				require.NoError(t, imErr)
				require.NoError(t, gvErr)
				start, err := time.Parse(time.RFC3339, tc.start)
				require.NoError(t, err)
				bound, wantCount := after, 2
				if flag == "before" {
					bound, wantCount = before, 1
				}
				assert.Equal(t, start, bound.UTC(), "WhatsApp date bound")

				times := []time.Time{start.Add(-time.Second), start, start.Add(time.Second)}
				fixture := createWhatsAppIdentityFixture(t, false, false, times...)
				output, err := runWhatsAppIdentityCommand(t, t.TempDir(), fixture, false)
				require.NoError(t, err)
				assert.Contains(t, output, fmt.Sprintf("%d added", wantCount))
				assert.EqualValues(t, wantCount, countIMessageCivilDateFixture(t, times, imOpts))
				assert.Equal(t, wantCount, importGvoiceCivilDateFixture(t, times, gvOpts))
			})
		}
	}
}

func setImportDateFlag(t *testing.T, registered *pflag.FlagSet, name, date string) {
	t.Helper()
	flags := pflag.NewFlagSet("import dates", pflag.ContinueOnError)
	for _, key := range []string{"after", "before"} {
		// Copy the flag metadata so parsing does not mutate the command's Changed state.
		flag := *registered.Lookup(key)
		old := flag.Value.String()
		t.Cleanup(func() { assert.NoError(t, flag.Value.Set(old)) })
		require.NoError(t, flag.Value.Set(""))
		flags.AddFlag(&flag)
	}
	require.NoError(t, flags.Set(name, date))
}

func countIMessageCivilDateFixture(t *testing.T, times []time.Time, opts []imessage.ClientOption) int64 {
	t.Helper()
	chatPath, db := testutil.NewIMessageChatDB(t)
	epoch := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, at := range times {
		_, err := db.ExecContext(t.Context(), `INSERT INTO message (date, text) VALUES (?, 'Synthetic message')`, at.Sub(epoch).Nanoseconds())
		require.NoError(t, err)
	}
	client, err := imessage.NewClient(t.Context(), chatPath, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	return client.CountFilteredMessages(t.Context())
}

func importGvoiceCivilDateFixture(t *testing.T, times []time.Time, opts []gvoice.ClientOption) int {
	t.Helper()
	voice := writeGvoiceCLIExportBase(t)
	calls := filepath.Join(voice, "Calls")
	fixtureDir := "../../../internal/gvoice/testdata/voicemail"
	fixture, err := os.ReadFile(filepath.Join(fixtureDir, "no-audio.html"))
	require.NoError(t, err)
	for _, at := range times {
		body := strings.ReplaceAll(string(fixture), "2024-01-04T03:04:05.000-05:00", at.Format("2006-01-02T15:04:05.000-07:00"))
		name := "Test User - Voicemail - " + at.UTC().Format("2006-01-02T15_04_05Z") + ".html"
		require.NoError(t, os.WriteFile(filepath.Join(calls, name), []byte(body), 0o600))
	}
	client, err := gvoice.NewClient(voice, opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", client.Identifier())
	require.NoError(t, err)
	sum, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	return sum.MessagesImported
}
