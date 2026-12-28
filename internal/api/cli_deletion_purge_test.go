package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

type fakeCLIDeletionPurgeStore struct {
	*mockStore

	plan         store.PurgePlan
	planErr      error
	executeRes   CLIDeletionPurgeResult
	executeErr   error
	lastFilter   store.PurgeFilter
	executeCalls int
	lastNoBackup bool
}

func (f *fakeCLIDeletionPurgeStore) PlanCLIDeletionPurge(_ context.Context, filter store.PurgeFilter) (store.PurgePlan, error) {
	f.lastFilter = filter
	if f.planErr != nil {
		return store.PurgePlan{}, f.planErr
	}
	return f.plan, nil
}

func (f *fakeCLIDeletionPurgeStore) ExecuteCLIDeletionPurge(
	_ context.Context,
	filter store.PurgeFilter,
	_ int64,
	_ string,
	noBackup bool,
) (CLIDeletionPurgeResult, error) {
	f.lastFilter = filter
	f.lastNoBackup = noBackup
	f.executeCalls++
	if f.executeErr != nil {
		return CLIDeletionPurgeResult{}, f.executeErr
	}
	return f.executeRes, nil
}

func TestCLIDeletionPurgePlanAnnotatesSyncedSources(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fake := &fakeCLIDeletionPurgeStore{
		mockStore: &mockStore{},
		plan: store.PurgePlan{
			Labels:         []string{"IPCamera"},
			Total:          15,
			EstimatedBytes: 15000,
			Sources: []store.PurgeSourceSummary{
				{SourceID: 1, SourceType: "mbox", Identifier: "old@example.com", ActiveCount: 10, EstimatedBytes: 10000},
				{SourceID: 2, SourceType: "gmail", Identifier: "live@example.com", ActiveCount: 2, SourceDeletedCount: 1, EstimatedBytes: 3000},
				{SourceID: 3, SourceType: "gmail", Identifier: "retired@example.com", HistoryOnly: true, ActiveCount: 2, EstimatedBytes: 2000},
			},
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{},
		Store:  fake,
		Logger: slog.New(slog.DiscardHandler),
	})

	resp, err := srv.planCLIDeletionPurge(t.Context(), cliDeletionPurgePlanRequest{
		Labels: []string{"IPCamera"},
	})
	require.NoError(err)
	assert.Equal(int64(15), resp.Total)
	assert.Equal(int64(2), resp.SyncedActiveCount, "only active messages in non-retired syncable sources count")
	require.Len(resp.Sources, 3)
	assert.False(resp.Sources[0].Synced, "mbox is offline")
	assert.True(resp.Sources[1].Synced, "live gmail is synced")
	assert.False(resp.Sources[2].Synced, "history_only gmail is not synced")
}

func TestCLIDeletionPurgeExecuteEnforcesDriftAndSyncedOptIn(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	newServer := func(plan store.PurgePlan) (*Server, *fakeCLIDeletionPurgeStore) {
		fake := &fakeCLIDeletionPurgeStore{
			mockStore:  &mockStore{},
			plan:       plan,
			executeRes: CLIDeletionPurgeResult{Deleted: plan.Total, RemovedLooseBlobs: 2},
		}
		return NewServerWithOptions(ServerOptions{
			Config: &config.Config{},
			Store:  fake,
			Logger: slog.New(slog.DiscardHandler),
		}), fake
	}

	t.Run("rejects active messages on synced source without include_synced", func(t *testing.T) {
		srv, fake := newServer(store.PurgePlan{
			Total:  2,
			Digest: "digest-2",
			Sources: []store.PurgeSourceSummary{
				{SourceID: 2, SourceType: "gmail", Identifier: "live@example.com", ActiveCount: 2},
			},
		})
		expected := int64(2)
		_, err := srv.executeCLIDeletionPurge(t.Context(), cliDeletionPurgeExecuteRequest{
			Labels:         []string{"SPAM"},
			ExpectedTotal:  &expected,
			ExpectedDigest: "digest-2",
		})
		var httpErr *apiwire.HTTPError
		require.ErrorAs(err, &httpErr)
		assert.Equal(http.StatusConflict, httpErr.GetStatus())
		assert.Equal("synced_source_requires_opt_in", httpErr.ErrorResponse.Error)
		assert.Zero(fake.executeCalls)
	})

	t.Run("allows source-deleted messages on synced source without include_synced", func(t *testing.T) {
		srv, fake := newServer(store.PurgePlan{
			Total:  3,
			Digest: "digest-3",
			Sources: []store.PurgeSourceSummary{
				{SourceID: 2, SourceType: "gmail", Identifier: "live@example.com", SourceDeletedCount: 3},
			},
		})
		expected := int64(3)
		res, err := srv.executeCLIDeletionPurge(t.Context(), cliDeletionPurgeExecuteRequest{
			Labels:         []string{"SPAM"},
			ExpectedTotal:  &expected,
			ExpectedDigest: "digest-3",
		})
		require.NoError(err)
		assert.Equal(int64(3), res.Deleted)
		assert.Equal(1, fake.executeCalls)
	})

	t.Run("allows active messages on synced source when include_synced is true", func(t *testing.T) {
		srv, fake := newServer(store.PurgePlan{
			Total:  2,
			Digest: "digest-2",
			Sources: []store.PurgeSourceSummary{
				{SourceID: 2, SourceType: "gmail", Identifier: "live@example.com", ActiveCount: 2},
			},
		})
		expected := int64(2)
		res, err := srv.executeCLIDeletionPurge(t.Context(), cliDeletionPurgeExecuteRequest{
			Labels:         []string{"SPAM"},
			IncludeSynced:  true,
			NoBackup:       true,
			ExpectedTotal:  &expected,
			ExpectedDigest: "digest-2",
		})
		require.NoError(err)
		assert.Equal(int64(2), res.Deleted)
		assert.True(fake.lastNoBackup)
		assert.Equal(1, fake.executeCalls)
	})

	t.Run("rejects same-count identity drift before executing", func(t *testing.T) {
		srv, fake := newServer(store.PurgePlan{
			Total:  4,
			Digest: "new-digest",
			Sources: []store.PurgeSourceSummary{
				{SourceID: 1, SourceType: "mbox", Identifier: "old@example.com", ActiveCount: 4},
			},
		})
		expected := int64(4)
		_, err := srv.executeCLIDeletionPurge(t.Context(), cliDeletionPurgeExecuteRequest{
			Labels:         []string{"IPCamera"},
			ExpectedTotal:  &expected,
			ExpectedDigest: "old-digest",
		})
		var httpErr *apiwire.HTTPError
		require.ErrorAs(err, &httpErr)
		assert.Equal(http.StatusConflict, httpErr.GetStatus())
		assert.Equal("purge_plan_changed", httpErr.ErrorResponse.Error)
		assert.Zero(fake.executeCalls)
	})

	t.Run("rejects missing expected_digest", func(t *testing.T) {
		srv, fake := newServer(store.PurgePlan{Total: 1, Digest: "digest-1"})
		expected := int64(1)
		_, err := srv.executeCLIDeletionPurge(t.Context(), cliDeletionPurgeExecuteRequest{
			Labels:        []string{"IPCamera"},
			ExpectedTotal: &expected,
		})
		var httpErr *apiwire.HTTPError
		require.ErrorAs(err, &httpErr)
		assert.Equal(http.StatusBadRequest, httpErr.GetStatus())
		assert.Equal("invalid_purge_request", httpErr.ErrorResponse.Error)
		assert.Zero(fake.executeCalls)
	})

	t.Run("maps postgres unsupported error to 400", func(t *testing.T) {
		srv, fake := newServer(store.PurgePlan{})
		fake.planErr = store.ErrPurgeUnsupported
		_, err := srv.planCLIDeletionPurge(t.Context(), cliDeletionPurgePlanRequest{
			Labels: []string{"IPCamera"},
		})
		var httpErr *apiwire.HTTPError
		require.ErrorAs(err, &httpErr)
		assert.Equal(http.StatusBadRequest, httpErr.GetStatus())
		assert.Equal("purge_unsupported", httpErr.ErrorResponse.Error)
	})
}

func TestCLIDeletionPurgeOperationGateClassification(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	planBody, err := json.Marshal(map[string]any{"labels": []string{"IPCamera"}})
	require.NoError(err)
	planReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/deletion-purge/plan", bytes.NewReader(planBody))
	kind, _, err := classifyRequestGate(planReq, requestAuthentication{Mode: AuthModeAPIKey})
	require.NoError(err)
	assert.Equal(requestGateAPIRead, kind, "purge plan endpoint is read-only and must bypass the mutation gate")

	execReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/deletion-purge", bytes.NewReader(planBody))
	kind, _, err = classifyRequestGate(execReq, requestAuthentication{Mode: AuthModeAPIKey})
	require.NoError(err)
	assert.Equal(requestGateMutation, kind, "purge execute endpoint must serialize behind the mutation gate")
}
