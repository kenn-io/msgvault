package cmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestMultimodalBuildAsksForYesOnlyForHostedProviders(t *testing.T) {
	for _, local := range []bool{true, false} {
		t.Run("local="+strconv.FormatBool(local), func(t *testing.T) {
			builds := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/multimodal/build" {
					builds++
					body, err := io.ReadAll(r.Body)
					assert.NoError(t, err)
					assert.JSONEq(t, `{"consent":false}`, string(body))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"local":`+strconv.FormatBool(local)+
					`,"reconciliation_complete":true,"generation":{"state":"active"}}`)
			}))
			t.Cleanup(server.Close)
			cmd := cloneCommandDefinition(multimodalBuildCmd, "build")
			cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
			cmd.SetErr(io.Discard)

			err := multimodalBuildCmd.RunE(cmd, nil)

			if local {
				require.NoError(t, err)
				assert.Equal(t, 1, builds)
				return
			}
			require.ErrorContains(t, err, "pass --yes")
			assert.Zero(t, builds)
		})
	}
}

func TestMultimodalBuildRefusesLocalHostedProviderWithoutStartingDaemon(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Vector.Multimodal.Provider = "voyage"
	cmd := cloneCommandDefinition(multimodalBuildCmd, "build")
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))

	err := multimodalBuildCmd.RunE(cmd, nil)

	require.ErrorContains(t, err, "pass --yes")
	assert.NoFileExists(t, filepath.Join(cfg.HomeDir, "daemon.lock"))
}
