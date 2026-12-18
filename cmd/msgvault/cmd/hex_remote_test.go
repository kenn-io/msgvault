package cmd

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/testutil"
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
		must.NoError(os.WriteFile(path, testWAV(), 0600))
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
