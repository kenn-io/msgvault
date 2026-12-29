package cmd

import (
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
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
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
)

func TestHexRecorderToHTTPArchiveAndMeetingContext(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)

	st := testutil.NewTestStore(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Analytics.AutoBuildCache = false
	cfg.Server.APIKey = "synthetic-owner-key"
	adapter := &storeAPIAdapter{store: st, config: cfg, logger: slog.New(slog.DiscardHandler)}
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: adapter, Logger: adapter.logger, OperationGate: api.NewSerialOperationGate()}).Router())
	defer server.Close()
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, APIKey: cfg.Server.APIKey, AllowInsecure: true})
	must.NoError(err)
	defer func() { _ = client.Close() }()
	source := meetingimport.Source{Identifier: "recorder", AccountEmail: "you@example.com"}
	registered, err := client.ImportHex(t.Context(), hex.RemoteRequest{Action: "register", Source: source})
	must.NoError(err)
	support := t.TempDir()
	t.Setenv("HEX_APPLICATION_SUPPORT_DIR", support)
	dir := filepath.Join(support, "meetings", "synthetic")
	must.NoError(os.MkdirAll(dir, 0700))
	must.NoError(os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(`{"schema_version":1,"id":"synthetic","title":"HTTP fixture","status":"complete","created_at_ms":1790000000123,"notes":{"title":"Notes","summary":"A synthetic summary"},"calendar":{"title":"Calendar fixture","attendees":["Guest","guest@example.com"]}}`), 0600))
	must.NoError(os.WriteFile(filepath.Join(dir, "transcript.ndjson"), []byte("{\"source\":\"system\",\"start_ms\":1200,\"end_ms\":2000,\"text\":\"HTTP fixture transcript\"}\n"), 0600))
	for _, track := range []string{"system", "microphone"} {
		path := filepath.Join(dir, track+".wav")
		must.NoError(os.WriteFile(path, mediafixture.VoiceNoteWAV(), 0600))
		old := time.Now().Add(-time.Minute)
		must.NoError(os.Chtimes(path, old, old))
	}
	recorder := config.HexSource{Identifier: source.Identifier, AccountEmail: source.AccountEmail}
	check.False(hexImportOptions(recorder).Recordings)
	must.NoError(os.WriteFile(filepath.Join(support, "settings.json"),
		[]byte(`{"migrations":["meeting-labs-settings"],"meetings":{"audio_retention":"week"}}`), 0600))
	options := hexImportOptions(recorder)
	options.LockDir, options.RemoteTarget = t.TempDir(), server.URL
	options.SendRecording = func(ctx context.Context, u hex.RecordingUpload, r *meetingarchive.Recording) error {
		u.NoBuildCache = true
		return client.ImportHexRecording(ctx, u, r)
	}
	send := func(ctx context.Context, r hex.RemoteRequest) (hex.RemoteResult, error) {
		r.NoBuildCache = true
		return client.ImportHex(ctx, r)
	}
	summary, err := hex.ScanRemote(t.Context(), options, send)
	must.NoError(err)
	check.Equal(int64(1), summary.MeetingsAdded)
	check.Equal(int64(2), summary.RecordingsStored)
	rows, err := st.MessageMetadataBatch(t.Context(), registered.SourceID, []string{"meeting:synthetic"})
	must.NoError(err)
	id := rows["meeting:synthetic"].ID
	must.Positive(id)
	msg, err := st.GetMessage(id)
	must.NoError(err)
	check.Len(msg.Attachments, 2)
	check.Equal(int64(1790000000123), msg.SentAt.UnixMilli())
	raw, err := st.GetMessageRaw(id)
	must.NoError(err)
	postEntry := func(entry string) int {
		t.Helper()
		body := `{"action":"upsert","source":{"identifier":"recorder","account_email":"you@example.com"},"meeting":{"manifest":{"schema_version":1,"id":"synthetic","title":"HTTP fixture","status":"complete","created_at_ms":1790000000123},"entries":[` + entry + `],"transcript_state":"final"}}`
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/import/hex", strings.NewReader(body))
		must.NoError(err)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Api-Key", cfg.Server.APIKey)
		response, err := server.Client().Do(request)
		must.NoError(err)
		must.NoError(response.Body.Close())
		return response.StatusCode
	}
	check.Equal(http.StatusBadRequest, postEntry(`{"source":"system","start_ms":null,"end_ms":null,"text":"Null timestamps"}`))
	after, err := st.GetMessageRaw(id)
	must.NoError(err)
	check.Equal(string(raw), string(after), "invalid transfers must preserve archived evidence")
}

func TestHexSyncFollowsFolderLinkBeforeParent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves .. before following links")
	}
	home, linked := t.TempDir(), t.TempDir()
	meeting := filepath.Join(linked, "meetings", "finished")
	require.NoError(t, os.MkdirAll(meeting, 0700))
	require.NoError(t, os.Mkdir(filepath.Join(linked, "sub"), 0700))
	require.NoError(t, os.Symlink(filepath.Join(linked, "sub"), filepath.Join(home, "link")))
	for name, data := range map[string][]byte{
		"manifest.json":     []byte(`{"schema_version":1,"id":"finished","title":"Finished","status":"complete","created_at_ms":1790000000123}`),
		"transcript.ndjson": []byte(`{"source":"system","start_ms":0,"end_ms":1000,"text":"Synthetic transcript"}` + "\n"),
		"active.lock":       nil,
		"system.wav":        mediafixture.VoiceNoteWAV(),
	} {
		require.NoError(t, os.WriteFile(filepath.Join(meeting, name), data, 0600))
	}
	old := time.Now().Add(-time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(meeting, "system.wav"), old, old))
	configPath := filepath.Join(home, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(`[[hex]]
account_email = "you@example.com"
meetings_dir = "link/../meetings"
recordings = true
`), 0600))
	cfg, err := config.Load(configPath, "")
	require.NoError(t, err)
	options := hexImportOptions(cfg.Hex[0])
	st := testutil.NewTestStore(t)
	_, err = st.GetOrCreateSource(hex.SourceType, options.Identifier)
	require.NoError(t, err)

	t.Run("local", func(t *testing.T) {
		options := options
		options.AttachmentsDir = t.TempDir()
		summary, err := hex.NewImporter(st).Import(t.Context(), options)
		require.NoError(t, err)
		assert.Equal(t, int64(1), summary.MeetingsAdded)
		assert.Equal(t, int64(1), summary.RecordingsStored)
		assert.Zero(t, summary.SkippedInProgress)
	})
	t.Run("remote", func(t *testing.T) {
		options := options
		options.LockDir, options.RemoteTarget = t.TempDir(), "https://archive.example.com"
		var meetings, recordings []string
		options.SendRecording = func(_ context.Context, u hex.RecordingUpload, _ *meetingarchive.Recording) error {
			recordings = append(recordings, u.Track)
			return nil
		}
		send := func(_ context.Context, r hex.RemoteRequest) (hex.RemoteResult, error) {
			meetings = append(meetings, r.Meeting.Manifest.ID)
			return hex.RemoteResult{Status: "created", MessageID: 1}, nil
		}
		_, err := hex.ScanRemote(t.Context(), options, send)
		require.NoError(t, err)
		// Upload receipts belong to the real folder, however it is reached.
		options.MeetingsDir = filepath.Join(linked, "meetings")
		_, err = hex.ScanRemote(t.Context(), options, send)
		require.NoError(t, err)
		assert.Equal(t, []string{"finished"}, meetings)
		assert.Equal(t, []string{"system"}, recordings)
	})
}

func TestSyncHexContinuesAfterMissingFolder(t *testing.T) {
	for _, mode := range []string{"local", "remote"} {
		t.Run(mode, func(t *testing.T) {
			cfg := lifecycleTestConfig(t.TempDir())
			t.Setenv("HEX_APPLICATION_SUPPORT_DIR", t.TempDir())
			cfg.Hex = []config.HexSource{
				{Identifier: "missing", AccountEmail: "you@example.com", MeetingsDir: filepath.Join(cfg.HomeDir, "missing")},
				{Identifier: "healthy", AccountEmail: "you@example.com", MeetingsDir: t.TempDir()},
			}
			cmd := commandWithInvocation(t, &cobra.Command{}, cfg, invocationOptions{})
			if mode == "remote" {
				t.Setenv(daemonCLISubprocessEnv, "")
				server, _ := newDaemonCLIRunnerTestServer(t, nil)
				cmd.SetContext(configureRemoteDaemonForTest(t, server.URL, cfg))
			} else {
				t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
				st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), invocationFromCommand(cmd))
				require.NoError(t, err)
				for _, source := range cfg.Hex {
					_, err = st.GetOrCreateSource(hex.SourceType, source.Identifier)
					require.NoError(t, err)
				}
				cleanup()
			}
			var out strings.Builder
			cmd.SetOut(&out)
			err := syncHexCmd.RunE(cmd, nil)
			require.ErrorContains(t, err, cfg.Hex[0].MeetingsDir)
			assert.Equal(t, 1, strings.Count(out.String(), "Hex sync complete!"))
		})
	}
}

func TestSyncHexBuildCacheSkipsMissingFolder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		healthy bool
		want    []string
	}{
		{"every folder missing", false, nil},
		{"one folder readable", true, []string{"healthy"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var refreshed []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request hex.RemoteRequest
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal(t, "refresh", request.Action)
				assert.True(t, request.BuildCache)
				refreshed = append(refreshed, request.Source.Identifier)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(server.Close)
			cfg := lifecycleTestConfig(t.TempDir())
			cfg.Hex = []config.HexSource{{Identifier: "missing", AccountEmail: "you@example.com", MeetingsDir: filepath.Join(cfg.HomeDir, "missing")}}
			if tc.healthy {
				cfg.Hex = append(cfg.Hex, config.HexSource{Identifier: "healthy", AccountEmail: "you@example.com", MeetingsDir: t.TempDir()})
			}
			t.Setenv(daemonCLISubprocessEnv, "")
			cmd := addManualSyncCacheFlags(&cobra.Command{})
			require.NoError(t, cmd.Flags().Set("build-cache", "true"))
			cmd.SetContext(configureRemoteDaemonForTest(t, server.URL, cfg))
			cmd.SetOut(io.Discard)
			require.ErrorContains(t, syncHexCmd.RunE(cmd, nil), cfg.Hex[0].MeetingsDir)
			assert.Equal(t, tc.want, refreshed)
		})
	}
}
