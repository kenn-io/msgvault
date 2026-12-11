package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type cardDAVBindingOptionsStore struct {
	*stubIdentityCacheStore

	options []store.CardDAVParticipantBindingOptions
}

func (s *cardDAVBindingOptionsStore) ReconcileCardDAVParticipantBindingsContext(_ context.Context, options store.CardDAVParticipantBindingOptions) (*store.CardDAVParticipantBindingResult, error) {
	s.options = append(s.options, options)
	return &store.CardDAVParticipantBindingResult{}, nil
}

func TestCardDAVParticipantBindingHTTPPreviewApplyUndo(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	assert := assert.New(t)
	require := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })
	gate := NewSerialOperationGate()
	st := &cardDAVBindingOptionsStore{stubIdentityCacheStore: newStubIdentityCacheStore(testutil.NewTestStore(t))}
	home := t.TempDir()
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}, Store: st, Logger: testLogger(), OperationGate: gate})
	call := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		return personRequest(t, srv, http.MethodPost, "/api/v1/carddav/participant-bindings", []byte(body), "")
	}
	ok := func(body string) {
		t.Helper()
		response := call(body)
		require.Equal(http.StatusOK, response.Code, response.Body.String())
	}
	ok(`{"dry_run":true}`)
	assert.Zero(st.refreshCalls)
	ok(`{}`)
	assert.Equal(1, st.refreshCalls)
	ok(`{"dry_run":true,"undo":true}`)
	assert.Equal(1, st.refreshCalls)
	ok(`{"undo":true}`)
	assert.Equal(2, st.refreshCalls)
	assert.Equal([]store.CardDAVParticipantBindingOptions{{DryRun: true}, {}, {DryRun: true, Undo: true}, {Undo: true}}, st.options)

	// While a sync holds the gate, a preview still runs; apply and undo wait and fail.
	release, held := gate.BeginLabeledWorkContext(t.Context(), "sync")
	require.True(held)
	defer release()
	ok(`{"dry_run":true}`)
	for _, body := range []string{`{}`, `{"undo":true}`} {
		write := call(body)
		require.Equal(http.StatusServiceUnavailable, write.Code, write.Body.String())
		var failure ErrorResponse
		require.NoError(json.Unmarshal(write.Body.Bytes(), &failure))
		assert.Equal("operation_in_progress", failure.Error)
	}
	assert.Equal(store.CardDAVParticipantBindingOptions{DryRun: true}, st.options[len(st.options)-1])
	assert.Len(st.options, 5, "apply and undo must not reach the store while the gate is held")
	assert.Equal(2, st.refreshCalls)
}

type cardDAVMutationFixture struct {
	cardDAVListFixture

	syncErr error
}

func (f *cardDAVMutationFixture) Sync(context.Context, carddav.SyncOptions) (carddav.SyncResult, error) {
	return carddav.SyncResult{Books: 1}, f.syncErr
}

func (f *cardDAVMutationFixture) SetBookRoles(context.Context, int64, carddav.BookRoles) error {
	return nil
}

func (f *cardDAVMutationFixture) ListBooks(context.Context) ([]store.CardDAVAddressBook, error) {
	return []store.CardDAVAddressBook{{ID: 7}}, nil
}

func (f *cardDAVMutationFixture) PublishPerson(context.Context, int64) error {
	return errors.New("publication conflict")
}

func (f *cardDAVMutationFixture) ResolveConflictAtRevision(ctx context.Context, _ int64, _ carddav.ResolutionChoice, _ *int64) error {
	return f.PublishPerson(ctx, 0)
}

func TestCardDAVMutationRefreshesIdentityCache(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, body string
		wantStatus               int
		syncFailure              bool
	}{
		{"sync", http.MethodPost, "/api/v1/carddav/sync", `{}`, http.StatusOK, false},
		{"sync failure", http.MethodPost, "/api/v1/carddav/sync", `{}`, http.StatusInternalServerError, true},
		{"roles", http.MethodPatch, "/api/v1/carddav/books/7", `{"write_target":false,"subscribed":false,"lookup_source":false}`, http.StatusOK, false},
		{"publish", http.MethodPost, "/api/v1/carddav/publications/7", `{}`, http.StatusInternalServerError, false},
		{"resolve", http.MethodPost, "/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_local"}`, http.StatusInternalServerError, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newStubIdentityCacheStore(testutil.NewTestStore(t))
			service := &cardDAVMutationFixture{}
			if tc.syncFailure {
				service.syncErr = errors.New("later book failed")
			}
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Logger: testLogger(), CardDAV: &CardDAVController{service: service}})
			response := personRequest(t, srv, tc.method, tc.path, []byte(tc.body), "")
			assert.Equal(t, tc.wantStatus, response.Code)
			assert.Equal(t, 1, st.cardDAVRefreshCalls)
		})
	}
}
