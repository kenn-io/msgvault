package cmd

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
)

type githubPersonCacheRunner struct {
	*storeAPIAdapter

	t   *testing.T
	cfg *config.Config
}

func (r *githubPersonCacheRunner) RunCLICommand(_ context.Context, req api.CLIRunRequest, _ func(api.CLIRunEvent) error) error {
	_, err := githubPersonCreate(r.t, r.cfg, req.Args[2:]...)
	return err
}

func TestGitHubPersonCreateRefreshesDaemonViews(t *testing.T) {
	fixture := newRelationshipIndexHTTPFixture(t)
	require.NoError(t, fixture.store.SetParticipantIdentifier(fixture.personID, "github", "octo-cat"))
	fakeGitHubProfiles(t, map[string]string{"octo-cat": `{"login":"octo-cat","type":"User","name":"Octo Cat"}`})
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = filepath.Dir(fixture.dbPath)
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Data.DatabaseURL = fixture.dbPath
	oldRefresh := runDerivedCacheSubprocess
	refreshDone := make(chan error, 1)
	runDerivedCacheSubprocess = func(_ context.Context, dir string) error {
		assert.Equal(t, fixture.analyticsDir, dir)
		// The refresh reads the archive, so the person must be saved by now.
		var name sql.NullString
		err := fixture.store.DB().QueryRowContext(t.Context(), `SELECT p.display_name FROM persons p JOIN person_participants pp ON pp.person_id = p.id WHERE pp.participant_id = ?`, fixture.personID).Scan(&name)
		assert.Equal(t, "Octo Cat", name.String)
		refreshDone <- err
		return err
	}
	t.Cleanup(func() { runDerivedCacheSubprocess = oldRefresh })
	adapter := &storeAPIAdapter{store: fixture.store, analyticsDir: fixture.analyticsDir}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: &githubPersonCacheRunner{storeAPIAdapter: adapter, t: t, cfg: cfg}, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	response := relationshipIndexHTTPJSON(t, srv.Router(), http.MethodPost, "/api/v1/cli/run", map[string]any{"args": []string{"person", "create", "--github", "octo-cat"}})
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"type":"complete"`)
	select {
	case err := <-refreshDone:
		require.NoError(t, err)
	case <-time.After(serveLifecycleTestTimeout):
		require.Fail(t, "creating a person did not refresh the cached people")
	}
}
