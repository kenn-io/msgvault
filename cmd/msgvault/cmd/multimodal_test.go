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
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/config"
)

func TestMultimodalBuildAsksForYesOnlyForHostedProviders(t *testing.T) {
	for _, tc := range []struct {
		name    string
		remote  bool
		builtin bool
		yes     bool
		missing bool
	}{
		{name: "local builtin", builtin: true},
		{name: "local builtin downloading", builtin: true, missing: true},
		{name: "remote hosted", remote: true},
		{name: "remote hosted confirmed", remote: true, yes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldYes := multimodalBuildYes
			t.Cleanup(func() { multimodalBuildYes = oldYes })
			multimodalBuildYes = tc.yes
			var builds []string
			mux := http.NewServeMux()
			mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}))
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"status":"ok"}`)
			})
			mux.HandleFunc("/api/v1/multimodal/build", func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				builds = append(builds, string(body))
				if tc.missing {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":"visual_models_downloading","message":"Downloading photo models (about 650 MB). Photos are indexed once the download finishes."}`)
					return
				}
				if !tc.builtin && !tc.yes {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, `{"error":"visual_consent_required","message":"Pass --yes"}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"local":`+strconv.FormatBool(tc.builtin)+
					`,"reconciliation_complete":true,"generation":{"state":"active"}}`)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			cmd := cloneCommandDefinition(multimodalBuildCmd, "build")
			if tc.remote {
				cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
			} else {
				dataDir := t.TempDir()
				cfg := lifecycleTestConfig(dataDir)
				cfg.Vector.Multimodal.Provider = "builtin"
				cfg.Server.DaemonAutoStart = new(false)
				cmd.SetContext(withStoreResolverConfig(t, cfg))
				rt := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(""))
				_, err := daemonRuntimeStore(dataDir).Write(rt.Record)
				require.NoError(t, err)
			}
			cmd.SetErr(io.Discard)

			err := multimodalBuildCmd.RunE(cmd, nil)

			if tc.missing {
				require.ErrorContains(t, err, "Downloading photo models (about 650 MB). Photos are indexed once the download finishes.")
			} else if tc.builtin || tc.yes {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "--yes")
			}
			require.Len(t, builds, 1)
			assert.JSONEq(t, `{"consent":`+strconv.FormatBool(tc.yes)+`}`, builds[0])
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
