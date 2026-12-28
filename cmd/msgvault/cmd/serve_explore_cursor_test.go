package cmd

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestStoreAPIAdapterExploreCursorDuringUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.test');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread','email_thread');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at) VALUES
 (1,1,'page-1',1,'email','2026-07-01T00:00:00Z'), (2,1,'page-2',1,'email','2026-07-01T00:00:00Z')`)
	require.NoError(t, err)
	engine := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	t.Cleanup(release)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Engine: engine, AnalyticsMode: api.AnalyticsModeSQLFallback, OperationGate: gate, ArchiveUpgradePending: func() bool { return true }, Logger: slog.New(slog.DiscardHandler)})
	post := func(cursor string) *httptest.ResponseRecorder {
		t.Helper()
		body, err := json.Marshal(map[string]any{"limit": 1, "cursor": cursor})
		require.NoError(t, err)
		response := httptest.NewRecorder()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", strings.NewReader(string(body)))
		request.Header.Set("Content-Type", "application/json")
		srv.Router().ServeHTTP(response, request)
		return response
	}
	first := post("")
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var page api.ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(t, page.NextCursor)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET hidden_text_present = TRUE WHERE id = 1`)
	require.NoError(t, err)
	second := post(page.NextCursor)
	require.Equal(t, http.StatusOK, second.Code, second.Body.String())
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), 1, "thread", "cold"))
	changed := post(page.NextCursor)
	require.Equal(t, http.StatusConflict, changed.Code, changed.Body.String())
}
