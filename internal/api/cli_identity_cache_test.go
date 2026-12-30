package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// stubIdentityRebuildStore wraps a real *store.Store the way the daemon's
// store adapter does, adding controllable IdentityCacheRefresher and
// CLICacheBuilder capabilities: account-identity mutations run for real
// against the embedded store, while the identity refresh and the background
// cache build are stubs the test observes. Build calls are reported on a
// buffered channel because scheduleAccountIdentityCacheRebuild runs them on
// a background goroutine.
type stubIdentityRebuildStore struct {
	cliIdentityDiscoveryStoreBackend

	Store        *store.Store
	refreshCalls int
	buildCh      chan bool // receives each build's fullRebuild argument
	stopped      chan error
}

func newStubIdentityRebuildStore(st *store.Store, buildCh chan bool) *stubIdentityRebuildStore {
	return &stubIdentityRebuildStore{
		cliIdentityDiscoveryStoreBackend: st,
		Store:                            st,
		buildCh:                          buildCh,
	}
}

func (s *stubIdentityRebuildStore) RefreshIdentityDatasets(_ context.Context) (int64, error) {
	s.refreshCalls++
	return 1, nil
}

func (s *stubIdentityRebuildStore) BuildCLICache(
	ctx context.Context, fullRebuild bool, _ func(CLICacheBuildEvent) error,
) error {
	s.buildCh <- fullRebuild
	if s.stopped != nil {
		<-ctx.Done()
		s.stopped <- ctx.Err()
		return ctx.Err()
	}
	return nil
}

// newIdentityRebuildTestServer builds a server over the stub store with one
// gmail source for alice@example.com, returning that source's ID for seeding
// confirmed identities directly.
func newIdentityRebuildTestServer(t *testing.T) (*Server, *stubIdentityRebuildStore, int64) {
	t.Helper()
	st := testutil.NewTestStore(t)
	wrapped := newStubIdentityRebuildStore(st, make(chan bool, 4))
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, wrapped, nil, testLogger())
	alice, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err, "GetOrCreateSource alice")
	require.NotNil(t, alice, "alice source")
	return srv, wrapped, alice.ID
}

func doCLIIdentityRequest(t *testing.T, srv *Server, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, "/api/v1/cli/identities", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

// requireCacheBuild waits for the next background cache build and returns
// its fullRebuild argument, failing the test if none arrives.
func requireCacheBuild(t *testing.T, wrapped *stubIdentityRebuildStore) bool {
	t.Helper()
	select {
	case fullRebuild := <-wrapped.buildCh:
		return fullRebuild
	case <-time.After(5 * time.Second):
		t.Fatal("no background cache build was scheduled")
		return false
	}
}

// assertNoPendingCacheBuild asserts no further build was scheduled. Safe
// without waiting: the handlers decide synchronously whether to spawn the
// build goroutine, so a mutation that skipped scheduling can never produce
// a late send.
func assertNoPendingCacheBuild(t *testing.T, wrapped *stubIdentityRebuildStore) {
	t.Helper()
	select {
	case fullRebuild := <-wrapped.buildCh:
		t.Fatalf("unexpected background cache build (fullRebuild=%v)", fullRebuild)
	default:
	}
}

func TestIdentityCacheRebuildPreventsIdleShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wrapped := newStubIdentityRebuildStore(nil, make(chan bool, 1))
		wrapped.stopped = make(chan error, 1)
		srv := NewServer(&config.Config{}, wrapped, nil, testLogger())
		fired := make(chan struct{}, 1)
		srv.idleTracker = idletrack.New(time.Minute, func() { fired <- struct{}{} })

		srv.scheduleAccountIdentityCacheRebuild()
		requireCacheBuild(t, wrapped)
		go srv.idleTracker.Run(t.Context())
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		assert.Empty(t, fired, "a running rebuild must prevent idle shutdown")

		require.NoError(t, srv.Shutdown(t.Context()))
		synctest.Wait()
		assert.NotEmpty(t, fired, "a finished rebuild must let the daemon idle out")
	})
}

func TestShutdownCancelsIdentityCacheRebuild(t *testing.T) {
	t.Parallel()
	srv, wrapped, _ := newIdentityRebuildTestServer(t)
	wrapped.stopped = make(chan error, 1)

	w := doCLIIdentityRequest(t, srv, http.MethodPost, `{
		"account": "alice@example.com",
		"identifier": "extra@example.com",
		"signal": "manual"
	}`)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	requireCacheBuild(t, wrapped)

	require.NoError(t, srv.Shutdown(t.Context()))
	assert.ErrorIs(t, receive(t, wrapped.stopped, "cache rebuild cancellation"), context.Canceled)
}

func TestAddCLIIdentity_NewIdentifierSchedulesCacheRebuild(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, wrapped, _ := newIdentityRebuildTestServer(t)

	w := doCLIIdentityRequest(t, srv, http.MethodPost, `{
		"account": "alice@example.com",
		"identifier": "extra@example.com",
		"signal": "manual"
	}`)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	var out cliIdentityAddResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&out), "decode add response")
	assert.Equal(identityops.AddOutcomeAdded, out.Outcome, "outcome")
	assert.Equal(identityCacheStateStale, out.CacheState,
		"message shards stay stale until the scheduled full rebuild lands")
	assert.Zero(wrapped.refreshCalls,
		"no synchronous refresh: the revision bump would force it into a full rebuild "+
			"inside the request, duplicating the scheduled background build")
	assert.False(requireCacheBuild(t, wrapped),
		"the build's own staleness recheck upgrades to a full rebuild via account-identity drift")
}

func TestAddCLIIdentity_AlreadyConfirmedSkipsCacheRebuild(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, wrapped, aliceID := newIdentityRebuildTestServer(t)
	require.NoError(wrapped.AddAccountIdentity(aliceID, "extra@example.com", "manual"),
		"seed confirmed identity")

	w := doCLIIdentityRequest(t, srv, http.MethodPost, `{
		"account": "alice@example.com",
		"identifier": "extra@example.com",
		"signal": "manual"
	}`)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	var out cliIdentityAddResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&out), "decode add response")
	assert.Equal(identityops.AddOutcomeAlreadyConfirmed, out.Outcome, "outcome")
	assert.Equal(identityCacheStateReady, out.CacheState,
		"a no-op confirmation leaves message shards valid; only the cheap refresh runs")
	assert.Equal(1, wrapped.refreshCalls,
		"non-mutating outcomes keep the synchronous derived refresh")
	assertNoPendingCacheBuild(t, wrapped)

	// A later real mutation still schedules exactly one build, proving the
	// no-op above scheduled none rather than the observation racing it.
	remove := doCLIIdentityRequest(t, srv, http.MethodDelete, `{
		"account": "alice@example.com",
		"identifier": "extra@example.com"
	}`)
	require.Equal(http.StatusOK, remove.Code, "body: %s", remove.Body.String())
	requireCacheBuild(t, wrapped)
	assertNoPendingCacheBuild(t, wrapped)
}

func TestRemoveCLIIdentity_SchedulesCacheRebuild(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, wrapped, aliceID := newIdentityRebuildTestServer(t)
	require.NoError(wrapped.AddAccountIdentity(aliceID, "extra@example.com", "manual"),
		"seed confirmed identity")

	w := doCLIIdentityRequest(t, srv, http.MethodDelete, `{
		"account": "alice@example.com",
		"identifier": "extra@example.com"
	}`)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	var out cliIdentityRemoveResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&out), "decode remove response")
	assert.Equal(int64(1), out.Removed, "removed count")
	assert.Equal(identityCacheStateStale, out.CacheState,
		"message shards stay stale until the scheduled full rebuild lands")
	assert.Zero(wrapped.refreshCalls,
		"a deletion skips the synchronous refresh; the background build repairs everything")
	assert.False(requireCacheBuild(t, wrapped),
		"the build's own staleness recheck upgrades to a full rebuild via account-identity drift")
}

type personCreateCLICacheStore struct {
	*mockStore

	refreshCh chan struct{}
}

func (s *personCreateCLICacheStore) RefreshIdentityDatasets(context.Context) (int64, error) {
	s.refreshCh <- struct{}{}
	return 1, nil
}

func TestCLIGitHubPersonCreateRefreshesIdentityCache(t *testing.T) {
	st := &personCreateCLICacheStore{
		mockStore: &mockStore{runFunc: func(_ context.Context, _ CLIRunRequest, _ func(CLIRunEvent) error) error { return nil }},
		refreshCh: make(chan struct{}, 1),
	}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["person","create","--github=octo-cat"]}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	refreshed := false
	select {
	case <-st.refreshCh:
		refreshed = true
	default:
	}
	assert.True(t, refreshed, "person creation did not refresh identity cache")
}
