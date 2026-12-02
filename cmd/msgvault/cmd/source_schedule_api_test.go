package cmd

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMailScheduleDispatchWithSharedSource(t *testing.T) {
	for _, sourceType := range []string{"teams", "discord"} {
		t.Run(sourceType, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			mail, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "shared@example.test")
			require.NoError(t, err)
			_, err = st.GetOrCreateSourceContext(t.Context(), sourceType, mail.Identifier)
			require.NoError(t, err)
			require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), mail.ID, "Personal mail"))
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, os.WriteFile(path, nil, 0o600))
			cfg, err := config.Load(path, "")
			require.NoError(t, err)
			srv := api.NewServer(cfg, &storeAPIAdapter{store: st}, nil, slog.New(slog.DiscardHandler))
			route := fmt.Sprintf("/api/v1/sources/%d/sync-settings", mail.ID)
			get := httptest.NewRequestWithContext(t.Context(), http.MethodGet, route, nil)
			get.RemoteAddr = "127.0.0.1:12345"
			response := httptest.NewRecorder()
			srv.Router().ServeHTTP(response, get)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			put := httptest.NewRequestWithContext(t.Context(), http.MethodPut, route, bytes.NewBufferString(`{"enabled":true,"schedule":"0 3 * * *"}`))
			put.RemoteAddr = "127.0.0.1:12345"
			put.Header.Set("Content-Type", "application/json")
			put.Header.Set("If-Match", response.Header().Get("ETag"))
			response = httptest.NewRecorder()
			srv.Router().ServeHTTP(response, put)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			saved, err := config.Load(path, "")
			require.NoError(t, err)
			require.Len(t, saved.Accounts, 1)
			assert.Equal(t, "gmail", saved.Accounts[0].SourceType)
			assert.Equal(t, mail.Identifier, saved.Accounts[0].Source)
			match, err := scheduledSource(t.Context(), st, saved.Accounts[0].SourceType, saved.Accounts[0].Source)
			require.NoError(t, err)
			require.NotNil(t, match)
			assert.Equal(t, mail.ID, match.ID)
		})
	}
}
