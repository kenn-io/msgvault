package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type beeperBatchStore struct {
	*stubIdentityCacheStore
	options []store.BeeperGhostLinkOptions
}

func (s *beeperBatchStore) LinkBeeperGhostParticipantsContext(_ context.Context, opts store.BeeperGhostLinkOptions) (*store.BeeperGhostLinkResult, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	s.options = append(s.options, opts)
	if opts.ReviewToken == "empty" {
		return &store.BeeperGhostLinkResult{}, nil
	}
	if opts.ReviewToken == "stale" {
		return nil, store.ErrIdentityMatchReviewStale
	}
	if opts.BatchID == 99 {
		return nil, store.ErrBeeperBatchNotFound
	}
	if opts.Undo {
		return &store.BeeperGhostLinkResult{Kept: 1, IdentityRevision: 42}, nil
	}
	return &store.BeeperGhostLinkResult{Links: 1, IdentityRevision: 41}, nil
}

func TestBeeperGhostLinksHTTP(t *testing.T) {
	st := &beeperBatchStore{stubIdentityCacheStore: newStubIdentityCacheStore(testutil.NewTestStore(t))}
	home := t.TempDir()
	srv := NewServer(&config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}, st, nil, testLogger())
	policy, found := operationPolicies["linkBeeperGhostParticipants"]
	require.True(t, found)
	assert.Equal(t, OperationPolicy{}, policy)
	call := func(body string, status int) string {
		t.Helper()
		response := personRequest(t, srv, http.MethodPost, "/api/v1/identity/beeper-links", []byte(body), "")
		require.Equal(t, status, response.Code, response.Body.String())
		if status == http.StatusOK {
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
		}
		return response.Body.String()
	}
	for _, body := range []string{`{}`, `{"undo":true}`, `{"batch_id":3}`, `{"dry_run":true,"review_token":"token"}`, `{"undo":true,"batch_id":-1}`, `{"dry_run":true,"unknown":true}`, `{"dry_run":true}{}`} {
		call(body, http.StatusBadRequest)
	}
	assert.Empty(t, st.options)
	call(`{"dry_run":true}`, http.StatusOK)
	call(`{"review_token":"empty"}`, http.StatusOK)
	call(`{"review_token":"stale"}`, http.StatusConflict)
	call(`{"undo":true,"batch_id":99}`, http.StatusNotFound)
	assert.Zero(t, st.refreshCalls)
	applied := call(`{"review_token":"token"}`, http.StatusOK)
	assert.Contains(t, applied, `"cache_state":"ready"`)
	assert.Contains(t, applied, `"identity_revision":41`)
	assert.Equal(t, 1, st.refreshCalls)
	call(`{"undo":true,"batch_id":7,"dry_run":true}`, http.StatusOK)
	assert.Equal(t, 1, st.refreshCalls)
	st.refreshErr = errors.New("cache unavailable")
	undone := call(`{"undo":true,"batch_id":7}`, http.StatusOK)
	assert.Contains(t, undone, `"cache_state":"stale"`)
	assert.Contains(t, undone, `"identity_revision":42`)
	assert.Equal(t, 2, st.refreshCalls)
	assert.Equal(t, store.BeeperGhostLinkOptions{Undo: true, BatchID: 7}, st.options[len(st.options)-1])
}
