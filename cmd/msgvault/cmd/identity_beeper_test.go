package cmd

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestIdentityMatchesLinkBeeperCLI(t *testing.T) {
	bodies := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/identity/beeper-links", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		bodies <- string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"batch_id":7,"identity_revision":42,"cache_state":"stale","review_token":"snapshot","links":1,"memberships":1,"kept":0,
			"clusters":[{"network":"x","conflict":"","participants":[
				{"participant_id":10,"source_ids":[2],"person_id":5,"component_id":10,"messages_sent":12},
				{"participant_id":11,"source_ids":[3],"person_id":0,"component_id":11,"messages_sent":34}]}],
			"skipped":[{"network":"signal","reason":"unparsed","count":1}]}`)
	}))
	t.Cleanup(server.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	for _, args := range [][]string{{}, {"--undo"}, {"--batch", "7"}, {"--dry-run", "--review-token", "token"}, {"--undo", "--batch", "-1"}} {
		_, err := runIdentityMatchesCLI(ctx, t, "", append([]string{"link-beeper"}, args...)...)
		require.Error(t, err)
	}
	require.Empty(t, bodies)
	out, err := runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--dry-run")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":true,"undo":false}`, <-bodies)
	for _, part := range []string{"Dry run", "x · 2 participants", "MESSAGES SENT", "12", "34", "[2]", "[3]", "signal unparsed", "--review-token snapshot"} {
		assert.Contains(t, out, part)
	}
	out, err = runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--review-token", "snapshot")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":false,"undo":false,"review_token":"snapshot"}`, <-bodies)
	assert.Contains(t, out, "--undo --batch 7")
	assert.Contains(t, out, "Identity revision 42 · cache stale")
	out, err = runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--undo", "--batch", "7", "--dry-run", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":true,"undo":true,"batch_id":7}`, <-bodies)
	var result struct {
		BatchID int64 `json:"batch_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, int64(7), result.BatchID)
}
