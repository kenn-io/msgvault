package beeper

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

// serial: changes fetchRetryBackoff.
func TestImportMessageListRetries(t *testing.T) {
	oldBackoff := fetchRetryBackoff
	fetchRetryBackoff = []time.Duration{0, 0}
	t.Cleanup(func() { fetchRetryBackoff = oldBackoff })

	for _, test := range []struct {
		name     string
		failures int
	}{
		{name: "transient failures absorbed", failures: 2},
		{name: "retries exhausted", failures: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
			f := beepertest.New(t)
			f.AddChat(budgetTestChat("!flaky:beeper.local", 5, base))
			f.FailMessageListTimes("!flaky:beeper.local", test.failures)
			imp, _, done := newTestImporter(t, f)
			defer done()

			sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
			if test.failures == 2 {
				require.NoError(err, "two transient failures are absorbed by retries")
				assert.Zero(sum.FetchErrors)
				assert.Equal(5, countBeeperMessages(t, imp))
			} else {
				var partial *PartialSyncError
				require.ErrorAs(err, &partial)
				assert.EqualValues(1, sum.FetchErrors)
			}
		})
	}
}

// serial: changes fetchRetryBackoff.
func TestTailProbeFailureRemainsDueAndCountsAsFetchError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	oldBackoff := fetchRetryBackoff
	fetchRetryBackoff = []time.Duration{0, 0}
	t.Cleanup(func() { fetchRetryBackoff = oldBackoff })

	f := beepertest.New(t)
	chatID := "!tail-retry:beeper.local"
	f.AddChat(budgetTestChat(chatID, 2, time.Now().Add(-60*24*time.Hour)))
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	src, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	previousScan := formatWatermark(time.Now().Add(-25 * time.Hour))
	state.LastTailScan = previousScan
	blob, err := state.Marshal()
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, run.ID)
	require.NoError(err)

	f.FailMessageListTimes(chatID, len(fetchRetryBackoff)+1)
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	var partial *PartialSyncError
	require.ErrorAs(err, &partial)
	assert.EqualValues(1, sum.FetchErrors)
	run, err = st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err = LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal(previousScan, state.LastTailScan, "a failed probe leaves the scan due")
	assert.NotEqual(state.TailScanStarted, state.Chats[chatID].TailProbed,
		"a failed probe is not marked complete for this scan")

	f.ResetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.True(slices.ContainsFunc(f.Requests(), func(req string) bool {
		return strings.Contains(req, "/v1/chats/"+chatID+"/messages") && strings.Contains(req, "direction=before")
	}), "the failed tail probe is retried on the next scheduled run")
}

func TestListMessagesPageDoesNotRetryPermanentErrors(t *testing.T) {
	t.Parallel()
	f := beepertest.New(t)
	chat := budgetTestChat("!bad-request:beeper.local", 2, time.Now().Add(-48*time.Hour))
	f.AddChat(chat)
	f.SetMessageListFailure(chat.ID, true)
	imp, _, done := newTestImporter(t, f)
	defer done()
	_, err := imp.listMessagesPage(t.Context(), ImportOptions{}, chat.ID, "", "")
	require.ErrorContains(t, err, "status 400")
	requests := 0
	for _, request := range f.Requests() {
		if strings.HasSuffix(request, "/messages") {
			requests++
		}
	}
	assert.Equal(t, 1, requests, "a rejected page is not retried within the same run")
}
