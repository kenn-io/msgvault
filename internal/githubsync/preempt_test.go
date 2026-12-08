package githubsync

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-github/v88/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncPreemptionStopsCleanly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = fmt.Fprint(w, `{"id":1,"login":"author"}`)
			return
		}
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	ctx, request := jobctx.WithPreemption(t.Context())
	request()
	summary, err := NewSyncer(st, &Client{api: api}).Sync(ctx)
	require.NoError(t, err)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCompleted, run.Status)
}
