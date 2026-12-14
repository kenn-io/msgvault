package daemonclient_test

import (
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageNotFoundThroughDaemon(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	f := storetest.New(t)
	direct := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	t.Cleanup(func() { checks.NoError(direct.Close()) })
	const missingID = 999999

	stored, err := f.Store.GetMessageContext(t.Context(), missingID)
	must.ErrorIs(err, store.ErrMessageNotFound)
	checks.Nil(stored)
	detail, err := direct.GetMessage(t.Context(), missingID)
	must.NoError(err)
	checks.Nil(detail)

	for _, withEngine := range []bool{false, true} {
		t.Run(map[bool]string{false: "store", true: "engine"}[withEngine], func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			opts := api.ServerOptions{Config: &config.Config{}, Store: f.Store, Logger: slog.New(slog.DiscardHandler)}
			if withEngine {
				opts.Engine = direct
			}
			server := httptest.NewServer(api.NewServerWithOptions(opts).Router())
			t.Cleanup(server.Close)
			client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
			require.NoError(err)
			t.Cleanup(func() { assert.NoError(client.Close()) })

			stored, err := client.GetMessageContext(t.Context(), missingID)
			require.ErrorIs(err, store.ErrMessageNotFound)
			assert.Nil(stored)
			detail, err := daemonclient.NewEngineAdapter(client).GetMessage(t.Context(), missingID)
			require.NoError(err)
			assert.Nil(detail)
		})
	}
}
