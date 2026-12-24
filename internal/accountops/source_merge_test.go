package accountops

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// failingMerge returns an error, with or without a merge before it.
type failingMerge struct {
	*store.Store

	commits   bool
	checkFail error
	mergeFail error
}

var _ sourceops.Store = (*failingMerge)(nil)

func (s *failingMerge) MergeSourcesContext(ctx context.Context, req store.MergeSourcesRequest) (store.SourceMergeResult, error) {
	if req.DryRun {
		if s.checkFail != nil {
			return store.SourceMergeResult{}, s.checkFail
		}
		return s.Store.MergeSourcesContext(ctx, req)
	}
	if s.commits {
		if _, err := s.Store.MergeSourcesContext(ctx, req); err != nil {
			return store.SourceMergeResult{}, err
		}
	}
	return store.SourceMergeResult{}, s.mergeFail
}

func TestFailedMergeKeepsTokensOnlyWhenNothingMoved(t *testing.T) {
	connection := errors.New("connection lost")
	for _, tc := range []struct {
		name      string
		commits   bool
		check     error
		fail      error
		wantEnded bool
	}{
		{"nothing moved", false, nil, connection, false},
		{"failed after the merge", true, nil, connection, true},
		{"unknown", false, connection, connection, true},
		{"merge still being saved", false, store.ErrSyncAlreadyActive, connection, true},
		{"merge saved during the check", true, store.ErrSourceRetired, connection, true},
		{"refused", false, connection, store.ErrSyncAlreadyActive, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			from, err := st.GetOrCreateSource("beeper", "history-example")
			require.NoError(t, err)
			into, err := st.GetOrCreateSource("beeper", "live-example")
			require.NoError(t, err)
			var ended []bool
			result, err := MergeAccounts(t.Context(), &failingMerge{Store: st, commits: tc.commits, checkFail: tc.check, mergeFail: tc.fail},
				MergeRequest{FromSourceID: from.ID, FromSourceIDSet: true, IntoSourceID: into.ID, IntoSourceIDSet: true, DryRunSet: true},
				func(context.Context, *store.Source, *store.Source, bool) (func(bool) []string, error) {
					return func(merged bool) []string {
						ended = append(ended, merged)
						return []string{"reader"}
					}, nil
				})
			require.ErrorIs(t, err, tc.fail)
			assert.Equal(t, []bool{tc.wantEnded}, ended)
			assert.Equal(t, tc.wantEnded, slices.Contains(result.AgentTokensEnded, "reader"), "the owner learns which tokens ended")
		})
	}
}

func TestRepeatedMergeLeavesTokensAlone(t *testing.T) {
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("beeper", "history-example")
	require.NoError(t, err)
	into, err := st.GetOrCreateSource("beeper", "live-example")
	require.NoError(t, err)
	calls := 0
	merge := func() (AccountMergeResult, error) {
		return MergeAccounts(t.Context(), st,
			MergeRequest{FromSourceID: from.ID, FromSourceIDSet: true, IntoSourceID: into.ID, IntoSourceIDSet: true, DryRunSet: true},
			func(context.Context, *store.Source, *store.Source, bool) (func(bool) []string, error) {
				calls++
				if calls > 1 {
					return nil, errors.New("a request with this token is still running")
				}
				return func(bool) []string { return nil }, nil
			})
	}
	_, err = merge()
	require.NoError(t, err)
	again, err := merge()
	require.NoError(t, err, "a busy token cannot block a merge that already happened")
	assert.True(t, again.AlreadyMerged)
	assert.Equal(t, 1, calls, "tokens are stopped only while messages move")
}
