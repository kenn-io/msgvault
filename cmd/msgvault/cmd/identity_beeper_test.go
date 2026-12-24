package cmd

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestIdentityMatchesLinkBeeperCLI(t *testing.T) {
	bodies := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/api/v1/identity/beeper-links", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		bodies <- string(body)
		var opts store.BeeperGhostLinkOptions
		assert.NoError(t, json.Unmarshal(body, &opts))
		var result store.BeeperGhostLinkResult
		if !opts.DryRun {
			result.BatchID, result.IdentityRevision, result.CacheState = 8, 42, "stale"
		}
		if opts.Undo {
			result.BatchID = opts.BatchID
			result.Links, result.Memberships = 2, 3
		} else {
			result.Links, result.Memberships = 1, 1
			result.ReviewToken = "snapshot"
			result.Clusters = []store.BeeperGhostCluster{
				{Network: "x", Participants: []store.BeeperGhostParticipant{
					{ParticipantID: 10, Name: "Ada\tOld\x1b[31m", SourceIDs: []int64{2}, PersonID: 5, ComponentID: 10, MessagesSent: 12},
					{ParticipantID: 11, SourceIDs: []int64{3}, ComponentID: 11, MessagesSent: 34},
				}},
				{Network: "telegram", Conflict: "two_people", Participants: []store.BeeperGhostParticipant{
					{ParticipantID: 20, SourceIDs: []int64{2}, PersonID: 6, ComponentID: 20},
					{ParticipantID: 21, SourceIDs: []int64{3}, PersonID: 7, ComponentID: 21},
				}},
			}
			result.Skipped = []store.BeeperGhostSkip{{Network: "signal", Reason: "unparsed", Count: 1}}
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, result))
	}))
	t.Cleanup(server.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	help, err := runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--help")
	require.NoError(t, err)
	assert.Contains(t, help, "record a rejection for each withdrawn match")
	assert.Contains(t, help, "reconnect the same participants through others")
	assert.Contains(t, help, "review and accept it explicitly")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--review-token", " "}, "preview with --dry-run"},
		{[]string{"--undo"}, "--undo requires a positive --batch"},
		{[]string{"--undo", "--batch", "-1"}, "--undo requires a positive --batch"},
		{[]string{"--dry-run", "--batch", "0"}, "--batch requires --undo"},
		{[]string{"--dry-run", "--review-token="}, "--review-token applies only to a new batch"},
	} {
		_, err := runIdentityMatchesCLI(ctx, t, "", append([]string{"link-beeper"}, tc.args...)...)
		require.ErrorContains(t, err, tc.want)
	}
	require.Empty(t, bodies)
	out, err := runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--dry-run")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":true,"undo":false}`, <-bodies)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.GreaterOrEqual(t, len(lines), 6)
	assert.Equal(t, "Dry run. No changes written.", lines[0])
	assert.Equal(t, "x · 2 participants", lines[1])
	assert.Equal(t, []string{"PARTICIPANT", "NAME", "MESSAGES", "SENT", "SOURCES", "PERSON", "COMPONENT"}, strings.Fields(lines[2]))
	assert.Equal(t, []string{"10", "Ada", "Old", "12", "[2]", "5", "10"}, strings.Fields(lines[3]))
	assert.Equal(t, []string{"11", "–", "34", "[3]", "–", "11"}, strings.Fields(lines[4]))
	assert.Equal(t, "telegram · 2 participants (skipped, two_people)", lines[5])
	assert.Contains(t, lines, "Skipped 1 signal unparsed")
	assert.Contains(t, out, "--review-token snapshot")
	out, err = runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--review-token", "snapshot")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":false,"undo":false,"review_token":"snapshot"}`, <-bodies)
	assert.Contains(t, out, "--undo --batch 8")
	assert.Contains(t, out, "Identity revision 42 · cache stale")
	out, err = runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--undo", "--batch", "7", "--dry-run")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":true,"undo":true,"batch_id":7}`, <-bodies)
	assert.Equal(t, "Dry run. No changes written.\nBatch 7 · would remove 2 links and 3 memberships, leave 0 links unchanged. Applying the undo would also record rejections for the withdrawn matches, so link-beeper would not re-propose them. Restoring one requires reviewing and accepting it explicitly.\n", out)
	out, err = runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--undo", "--batch", "7")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":false,"undo":true,"batch_id":7}`, <-bodies)
	assert.Equal(t, "Undid batch 7 · removed 2 links and 3 memberships, left 0 links unchanged. Recorded rejections for the withdrawn matches. link-beeper won't re-propose them. To restore one, review and accept it explicitly.\nIdentity revision 42 · cache stale\n", out)
	out, err = runIdentityMatchesCLI(ctx, t, "", "link-beeper", "--undo", "--batch", "7", "--dry-run", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"dry_run":true,"undo":true,"batch_id":7}`, <-bodies)
	var result struct {
		BatchID int64 `json:"batch_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &result))
	assert.Equal(t, int64(7), result.BatchID)
}
