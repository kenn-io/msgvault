package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLiveExploreCursorInvalidatesOnVisibilityChange(t *testing.T) {
	srv, st, _ := liveExploreTestServer(t)
	srv.store = st
	_, err := st.DB().ExecContext(t.Context(), `WITH RECURSIVE ids(n) AS (SELECT 10 UNION ALL SELECT n+1 FROM ids WHERE n<129)
	 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at) SELECT n,1,'page-' || n,1,'email','2026-07-01T00:00:00Z' FROM ids`)
	require.NoError(t, err)
	srv.archiveUpgradePendingFunc = func() bool { return true }
	gate := NewSerialOperationGate()
	srv.operationGate = gate
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	defer release()

	first := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500}`)
	require.Equal(t, http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(first.Body.Bytes(), &page))
	require.Len(t, page.Rows, 50)
	require.NotEmpty(t, page.NextCursor)

	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET hidden_text_present = TRUE WHERE id = 1`)
	require.NoError(t, err)
	next := postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusOK, next.Code, next.Body.String())

	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), 1, "thread", "cold"))
	next = postExploreJSON(t, srv, "/api/v1/explore", `{"limit":500,"cursor":"`+page.NextCursor+`"}`)
	require.Equal(t, http.StatusConflict, next.Code, next.Body.String())
}
