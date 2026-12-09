package githubsync

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncPreemptionStopsCleanly(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = fmt.Fprint(w, `{"id":1,"login":"author"}`)
			return
		}
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	})
	st := testutil.NewTestStore(t)
	ctx, request := jobctx.WithPreemption(t.Context())
	request()
	summary, err := NewSyncer(st, client).Sync(ctx)
	require.NoError(t, err)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCompleted, run.Status)
}
