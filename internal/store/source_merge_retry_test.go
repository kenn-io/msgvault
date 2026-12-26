package store_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestConcurrentMergeRetryReturnsSavedReportAfterJournalRace(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("beeper", "history-example")
	require.NoError(err)
	into, err := st.GetOrCreateSource("beeper", "live-example")
	require.NoError(err)
	req := store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID}

	retryAtJournal := make(chan struct{})
	releaseRetry := make(chan struct{})
	var hookCalls atomic.Int32
	releaseOnce := sync.Once{}
	openRetry := func() { releaseOnce.Do(func() { close(releaseRetry) }) }
	defer openRetry()
	restoreHook := st.SetSourceMergeAfterJournalCheckHookForTest(func() {
		if hookCalls.Add(1) == 1 {
			close(retryAtJournal)
			<-releaseRetry
		}
	})
	defer restoreHook()

	type mergeOutcome struct {
		result store.SourceMergeResult
		err    error
	}
	retryDone := make(chan mergeOutcome, 1)
	go func() {
		result, err := st.MergeSourcesContext(t.Context(), req)
		retryDone <- mergeOutcome{result: result, err: err}
	}()
	select {
	case <-retryAtJournal:
	case <-time.After(10 * time.Second):
		require.FailNow("retry did not reach the initial journal check")
	}

	first, err := st.MergeSourcesContext(t.Context(), req)
	openRetry()
	var retry mergeOutcome
	select {
	case retry = <-retryDone:
	case <-time.After(10 * time.Second):
		require.FailNow("concurrent retry did not finish")
	}
	require.NoError(err)
	require.NoError(retry.err)
	assert.False(first.AlreadyMerged)
	retryExpected := first
	retryExpected.AlreadyMerged = true
	assert.Equal(retryExpected, retry.result)
}
