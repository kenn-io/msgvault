package meetingcmd

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/testutil"
)

func executeMeetingsCommand(t *testing.T, client mcp.MeetingBackend, args ...string) (string, error) {
	t.Helper()
	command := New(Runtime{Open: func(context.Context) (mcp.MeetingBackend, func(), error) { return client, func() {}, nil }})
	command.SilenceUsage = true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(io.Discard)
	command.SetArgs(args)
	err := command.ExecuteContext(t.Context())
	return stdout.String(), err
}

func TestMeetingSubtitleTwentyCLIAndHTTP(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("twenty", "owner@example.test")
	must.NoError(err)
	raw := []byte(`{"schema_version":1,"calendar_event":{"startsAt":"2025-01-01T00:00:00Z"},"recording":{"startedAt":"2026-01-01T00:00:00Z","transcript":[{"participant":{"name":"A"},"words":[{"text":"Hello","start_timestamp":{"absolute":"2026-01-01T00:00:10Z"},"end_timestamp":{"absolute":"2026-01-01T00:00:12Z"}}]}]}}`)
	snapshot := meetingarchive.Snapshot{SourceID: source.ID, AccountEmail: "owner@example.test", SourceMessageID: "two", SourceConversationID: "two", Title: "Meeting", StartedAt: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), Raw: raw, RawFormat: "twenty_json", Organizer: &meetingarchive.Person{Name: "Owner", Email: "owner@example.test"}}
	archived, err := meetingarchive.New(st).Upsert(t.Context(), snapshot, meetingarchive.UpsertOptions{})
	must.NoError(err)
	server := httptest.NewServer(api.NewServer(&config.Config{}, st, nil, slog.New(slog.DiscardHandler)).Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
	must.NoError(err)
	t.Cleanup(func() { checks.NoError(client.Close()) })
	want := "WEBVTT\n\n1\n00:00:10.000 --> 00:00:12.000\nA: Hello\n\n"
	stdout, err := executeMeetingsCommand(t, client, "context", "--id", strconv.FormatInt(archived.MessageID, 10), "--format", "vtt")
	must.NoError(err)
	checks.Equal(want, stdout)
}

func TestMeetingSubtitleWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name, raw, format, want string
	}{
		{"pocket-vtt", `{"schema_version":1,"recorded_at":"2026-01-01T00:00:00Z","content":{"summary":{"state":"empty"},"notes":{"state":"unsupported"},"transcript":{"state":"available","segments":[{"text":"  Hello  ","offset_seconds":0}]},"action_coverage":"unsupported"},"recording":{"transcript":{"segments":[{"text":"  Hello  ","start":0,"end":2}]}}}`, "vtt", "WEBVTT\n\n1\n00:00:00.000 --> 00:00:02.000\nUnknown speaker:   Hello  \n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks := assert.New(t)
			must := require.New(t)
			st := testutil.NewTestStore(t)
			sourceName := "pocket"
			source, err := st.GetOrCreateSource(sourceName, "owner@example.test")
			must.NoError(err)
			format := sourceName + "_json"
			snapshot := meetingarchive.Snapshot{SourceID: source.ID, AccountEmail: "owner@example.test", SourceMessageID: tc.name, SourceConversationID: tc.name, Title: "Meeting", StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Raw: []byte(tc.raw), RawFormat: format, Organizer: &meetingarchive.Person{Name: "Owner", Email: "owner@example.test"}}
			archived, err := meetingarchive.New(st).Upsert(t.Context(), snapshot, meetingarchive.UpsertOptions{})
			must.NoError(err)
			server := httptest.NewServer(api.NewServer(&config.Config{}, st, nil, slog.New(slog.DiscardHandler)).Router())
			t.Cleanup(server.Close)
			client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
			must.NoError(err)
			t.Cleanup(func() { checks.NoError(client.Close()) })
			output := filepath.Join(t.TempDir(), "meeting")
			must.NoError(os.WriteFile(output, []byte("keep"), 0600))
			stdout, err := executeMeetingsCommand(t, client, "context", "--id", strconv.FormatInt(archived.MessageID, 10), "--format", tc.format, "-o", output)
			must.NoError(err)
			saved, err := os.ReadFile(output)
			must.NoError(err)
			checks.Equal(tc.want, string(saved))
			checks.Empty(stdout)
		})
	}
}

func TestMeetingSubtitleMarkupPreservesFile(t *testing.T) {
	raw := `{"started_at":"2026-01-01T00:00:00Z","transcript_segments":[{"text":"Please type <i> literally</i>","start":0,"end":2}]}`
	must := require.New(t)
	checks := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("omi", "owner@example.test")
	must.NoError(err)
	snapshot := meetingarchive.Snapshot{SourceID: source.ID, AccountEmail: "owner@example.test", SourceMessageID: "one", SourceConversationID: "one", Raw: []byte(raw), RawFormat: "omi_json"}
	archived, err := meetingarchive.New(st).Upsert(t.Context(), snapshot, meetingarchive.UpsertOptions{})
	must.NoError(err)
	server := httptest.NewServer(api.NewServer(&config.Config{}, st, nil, slog.New(slog.DiscardHandler)).Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
	must.NoError(err)
	t.Cleanup(func() { checks.NoError(client.Close()) })
	output := filepath.Join(t.TempDir(), "meeting.srt")
	must.NoError(os.WriteFile(output, []byte("keep"), 0600))
	stdout, err := executeMeetingsCommand(t, client, "context", "--id", strconv.FormatInt(archived.MessageID, 10), "--format", "srt", "-o", output)
	must.ErrorContains(err, "vtt")
	checks.Empty(stdout)
	saved, err := os.ReadFile(output)
	must.NoError(err)
	checks.Equal("keep", string(saved))
}
