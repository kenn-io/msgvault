package cmd

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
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
	_, err := cachebuild.Build(t.Context(), fixture.dbPath, fixture.analyticsDir, true)
	require.NoError(t, err)
	fakeGitHubProfiles(t, map[string]string{"octo-cat": `{"login":"octo-cat","type":"User","name":"Octo Cat"}`})
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = filepath.Dir(fixture.dbPath)
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Data.DatabaseURL = fixture.dbPath
	oldRefresh := runDerivedCacheSubprocess
	refreshDone := make(chan error, 1)
	runDerivedCacheSubprocess = func(ctx context.Context, dir string) error {
		_, err := cachebuild.BuildDerivedOnly(ctx, fixture.dbPath, dir)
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
	require.NoError(t, <-refreshDone)
	var createdPersonID int64
	require.NoError(t, fixture.store.DB().QueryRowContext(t.Context(), `SELECT person_id FROM person_participants WHERE participant_id = ?`, fixture.personID).Scan(&createdPersonID))

	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var personID int64
	var name string
	err = db.QueryRowContext(t.Context(), `SELECT person_id, display_name FROM read_parquet(?) WHERE participant_id = ?`, filepath.Join(fixture.analyticsDir, "person_display_names", "*.parquet"), fixture.personID).Scan(&personID, &name)
	require.NoError(t, err)
	assert.Equal(t, createdPersonID, personID)
	assert.Equal(t, "Octo Cat", name)

	views := fixture.newServer(t, true)
	detail := decodeRelationshipIndexHTTP[query.PersonSummary](t, relationshipIndexHTTPJSON(t, views.Router(), http.MethodGet, "/api/v1/participants/"+strconv.FormatInt(fixture.personID, 10), nil))
	assert.Equal(t, "Octo Cat", detail.DisplayLabel)
	assert.Equal(t, int64(2), detail.ActivityCount)
	timeline := decodeRelationshipIndexHTTP[api.RelationshipTimelineHTTPResponse](t, relationshipIndexHTTPJSON(t, views.Router(), http.MethodPost, "/api/v1/relationships/"+strconv.FormatInt(fixture.personID, 10)+"/timeline", map[string]any{"limit": 10}))
	require.Len(t, timeline.Rows, 2)
	assert.Equal(t, "message:"+strconv.FormatInt(fixture.outgoingID, 10), timeline.Rows[1].Key)
}
