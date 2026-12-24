package cmd

import (
	"net/http/httptest"
	"testing"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func startStoreAPIDaemon(
	t *testing.T,
	dataDir string,
	st *store.Store,
	engine query.Engine,
) {
	t.Helper()

	apiCfg := &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	writeStatsHTTPDaemonRuntime(t, dataDir, newStoreAPIDaemon(t, apiCfg, st, engine))
}

func newStoreAPIDaemon(t *testing.T, cfg *config.Config, st *store.Store, engine query.Engine) *httptest.Server {
	t.Helper()
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:        cfg,
		Store:         st,
		Engine:        engine,
		Logger:        testDiscardLogger(),
		DaemonVersion: Version,
	})
	httpSrv := httptest.NewServer(srv.Router())
	t.Cleanup(httpSrv.Close)
	return httpSrv
}

func startStoreQueryAPIDaemon(t *testing.T, dataDir string, st *store.Store) {
	t.Helper()

	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	t.Cleanup(func() { _ = engine.Close() })
	startStoreAPIDaemon(t, dataDir, st, engine)
}
