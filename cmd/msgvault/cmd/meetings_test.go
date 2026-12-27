package cmd

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func newMeetingCommandClient(t *testing.T) (*daemonclient.Client, []meetingimport.Result) {
	t.Helper()
	st := testutil.NewTestStore(t)
	importer := meetingimport.NewImporter(st, meetingimport.Hooks{})
	actions := []meetingimport.MeetingActionItem{
		{SourceID: "send", Title: "Send draft", AssigneeEmail: "alice@example.com", Status: "open"},
		{SourceID: "done", Title: "Publish notes", Status: "completed"},
	}
	unrelatedActions := []meetingimport.MeetingActionItem{
		{SourceID: "outside", Title: "Send outside draft", AssigneeEmail: "alice@example.com", Status: "open"},
	}
	requests := []meetingimport.Request{
		{
			Source: meetingimport.Source{Identifier: "meeting-command-fixture", AccountEmail: "owner@example.com"},
			Meeting: meetingimport.Meeting{
				ExternalID: "one", Title: "Planning review", StartedAt: "2026-03-10T10:00:00Z",
				EndedAt: "2026-03-10T10:45:00Z", SummaryText: "Selected the launch owner.",
				Transcript: "Alice: I will send the draft.", ActionItems: &actions,
				Organizer: &meetingimport.MeetingPerson{Name: "Owner", Email: "owner@example.com"},
				Attendees: []meetingimport.MeetingPerson{{Name: "Alice", Email: "alice@example.com"}},
			},
		},
		{
			Source: meetingimport.Source{Identifier: "meeting-command-unrelated", AccountEmail: "owner@other.example"},
			Meeting: meetingimport.Meeting{
				ExternalID: "two", Title: "Status review", StartedAt: "2026-04-11T10:00:00Z",
				SummaryText: "Reviewed progress.",
				Organizer:   &meetingimport.MeetingPerson{Name: "Other Owner", Email: "owner@other.example"},
				Attendees:   []meetingimport.MeetingPerson{{Name: "Bob", Email: "bob@other.example"}},
				ActionItems: &unrelatedActions,
			},
		},
	}
	results := make([]meetingimport.Result, len(requests))
	for i, request := range requests {
		var err error
		results[i], err = importer.Import(t.Context(), request)
		require.NoError(t, err)
	}
	server := httptest.NewServer(api.NewServer(
		&config.Config{}, st, nil, slog.New(slog.DiscardHandler),
	).Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{
		URL: server.URL, AllowInsecure: true, HTTPClient: server.Client(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	return client, results
}

func meetingTestInt64(value int64) string { return strconv.FormatInt(value, 10) }

func executeMeetingsCommand(
	t *testing.T, client meetingCommandClient, args ...string,
) (string, string, error) {
	t.Helper()
	return executeMeetingsCommandContext(t.Context(), client, args...)
}

func executeMeetingsCommandContext(
	ctx context.Context, client meetingCommandClient, args ...string,
) (string, string, error) {
	command := newMeetingsCommand(meetingCommandDeps{open: func(context.Context) (meetingCommandClient, func(), error) {
		return client, func() {}, nil
	}})
	silenceUsageInRunE(command)
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(args)
	err := command.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func TestMeetingsCommandsUseDaemonResultsAndFilters(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	client, imported := newMeetingCommandClient(t)

	_, _, err := executeMeetingsCommand(t, client,
		"context", "--id", "999999", "--format", "markdown")
	requirements.Error(err)
	requirements.ErrorContains(err, "not found")

	messageIDs := []int64{imported[0].MessageID}
	format := generated.Markdown
	includeTranscript := true
	expected, err := client.GetMeetingContext(t.Context(), generated.GetMeetingContextBody{
		MessageIds: &messageIDs, Format: &format, IncludeTranscript: &includeTranscript,
	})
	requirements.NoError(err)
	stdout, stderr, err := executeMeetingsCommand(t, client,
		"context", "--id", meetingTestInt64(imported[0].MessageID), "--include-transcript", "--format", "markdown")
	requirements.NoError(err)
	assertions.Empty(stderr)
	assertions.Equal(expected.Content, stdout)
	assertions.Contains(stdout, "Planning review")
	assertions.Contains(stdout, "Alice: I will send the draft.")

	stdout, _, err = executeMeetingsCommand(t, client,
		"actions", "--assignee", "alice@example.com", "--status", "pending", "--json")
	requirements.NoError(err)
	assertions.Contains(stdout, `"title":"Send draft"`)
	assertions.Contains(stdout, `"title":"Send outside draft"`)
	assertions.NotContains(stdout, "Publish notes")

	stdout, _, err = executeMeetingsCommand(t, client,
		"actions", "--domain", "example.com", "--assignee", "alice@example.com", "--status", "pending", "--json")
	requirements.NoError(err)
	assertions.Contains(stdout, `"title":"Send draft"`)
	assertions.NotContains(stdout, "Send outside draft")
	assertions.NotContains(stdout, "Publish notes")
	assertions.NotEqual(imported[0].SourceID, imported[1].SourceID)
	stdout, _, err = executeMeetingsCommand(t, client, "metrics")
	requirements.NoError(err)
	assertions.Contains(stdout, "Meetings: 2")
	assertions.Contains(stdout, "Known duration: 1")
	assertions.Contains(stdout, "Unknown duration: 1")
	assertions.Contains(stdout, "2026-03")
	assertions.Contains(stdout, "2026-04")

	stdout, _, err = executeMeetingsCommand(t, client,
		"metrics", "--source-id", meetingTestInt64(imported[0].SourceID))
	requirements.NoError(err)
	assertions.Contains(stdout, "Meetings: 1")
	assertions.Contains(stdout, "Known duration: 1")
	assertions.Contains(stdout, "Unknown duration: 0")
	assertions.Contains(stdout, "provider")
	assertions.Contains(stdout, "2026-03")
	assertions.NotContains(stdout, "2026-04")
}

func TestMeetingActionsShowTheDayTheMeetingHappened(t *testing.T) {
	previous := time.Local
	time.Local = time.FixedZone("computer", 14*3600)
	t.Cleanup(func() { time.Local = previous })
	// The fixture's "Planning review" starts 2026-03-10 10:00 UTC.
	client, _ := newMeetingCommandClient(t)

	for _, tc := range []struct{ name, config, want string }{
		{"no configured zone uses the computer's", "", "2026-03-11"},
		{"empty zone uses the computer's", "[activity]\ntimezone = \"\"\n", "2026-03-11"},
		{"configured zone", "[activity]\ntimezone = \"Pacific/Pago_Pago\"\n", "2026-03-09"},
		{"configured zone under capitalized keys", "[Activity]\nTimezone = \"Pacific/Pago_Pago\"\n", "2026-03-09"},
		{"configured UTC", "[activity]\ntimezone = \"UTC\"\n", "2026-03-10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			cfg, err := config.Load(path, home)
			require.NoError(t, err)

			// --after takes the date the DATE column shows.
			stdout, _, err := executeMeetingsCommandContext(
				withInvocation(t.Context(), testInvocationWithConfig(cfg)), client, "actions", "--after", tc.want)
			require.NoError(t, err)
			assert.Regexp(t, `Planning review\s+`+tc.want, stdout)
		})
	}
}

func TestMeetingContextWritesExactContentAtomically(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	client, imported := newMeetingCommandClient(t)
	output := filepath.Join(t.TempDir(), "context.md")
	messageIDs := []int64{imported[0].MessageID}
	format := generated.Markdown
	expected, err := client.GetMeetingContext(t.Context(), generated.GetMeetingContextBody{
		MessageIds: &messageIDs, Format: &format,
	})
	requirements.NoError(err)

	stdout, stderr, err := executeMeetingsCommand(t, client,
		"context", "--id", meetingTestInt64(imported[0].MessageID), "--format", "markdown", "--output", output)
	requirements.NoError(err)
	assertions.Empty(stdout)
	assertions.Contains(stderr, output)
	content, err := os.ReadFile(output)
	requirements.NoError(err)
	assertions.Equal(expected.Content, string(content))
	assertions.Contains(string(content), "Planning review")
}

func TestMeetingsCommandsReportMissingDaemonRoute(t *testing.T) {
	requirements := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			_, err := w.Write([]byte(`{"status":"ok","api_schema_version":"2.27.0"}`))
			assert.NoError(t, err)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, err := w.Write([]byte(`{"error":"not_found","message":"route not found"}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{
		URL: server.URL, AllowInsecure: true, HTTPClient: server.Client(),
	})
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })

	_, _, err = executeMeetingsCommand(t, client, "metrics", "--json")
	requirements.Error(err)
	requirements.ErrorContains(err, "meeting intelligence is unavailable")
}

func TestMeetingDateFlagsOnADayWithNoMidnight(t *testing.T) {
	// Sao Paulo skipped from 00:00 to 01:00 on this day.
	saoPaulo, err := time.LoadLocation("America/Sao_Paulo")
	require.NoError(t, err)
	got, err := parseMeetingCLIDate("2018-11-04", saoPaulo)
	require.NoError(t, err)
	assert.Equal(t, "2018-11-04 01:00", got.In(saoPaulo).Format("2006-01-02 15:04"))
}

func TestMeetingActionsKeepEachActionOnOneRow(t *testing.T) {
	command := &cobra.Command{}
	var out bytes.Buffer
	command.SetOut(&out)
	require.NoError(t, writeMeetingActions(command, &meetingcontent.ActionsPage{
		Rows: []meetingcontent.ActionRow{
			{
				Meeting: meetingcontent.MeetingRef{Title: "Plan\nreview"},
				Action:  meetingcontent.Action{Title: "Send\tthe\ndraft", AssigneeName: "Alice\nExample"},
			},
			{Meeting: meetingcontent.MeetingRef{Title: "Status"}, Action: meetingcontent.Action{Title: "Publish"}},
		},
	}, time.UTC))
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Regexp(t, `^Plan review\s+-\s+Alice Example\s+Send the draft$`, strings.TrimSpace(lines[1]))
	assert.Regexp(t, `^Status\s+-\s+-\s+Publish$`, strings.TrimSpace(lines[2]))
}
