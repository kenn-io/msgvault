package cmd

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestGitHubSyncEmptyTokenPrintsSummary(t *testing.T) {
	t.Setenv(config.DefaultGitHubTokenEnv, "")
	st := testutil.NewTestStore(t)
	out, stderr, err := runDaemonSource(t.Context(), t, &storeAPIAdapter{store: st, config: sourceTestConfig(t)}, "source", "github", "sync")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "Error: ")
	assert.Contains(t, out, "Archived 0 new GitHub messages. Failed: 0; Skipped: 0.")
}

func TestGitHubSyncEarlyFailureDoesNotConfirmNumericIdentity(t *testing.T) {
	for _, mode := range []string{"scheduled", "manual"} {
		t.Run(mode, func(t *testing.T) {
			failEvents := true
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					assert.Equal(t, "Bearer synthetic", r.Header.Get("Authorization"))
					_, _ = io.WriteString(w, `{"id":123,"login":"Author"}`)
				case "/users/author/events":
					if failEvents {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					_, _ = io.WriteString(w, `[]`)
				case "/graphql":
					_, _ = io.WriteString(w, `{"data":{"viewer":{}}}`)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			serverURL, err := url.Parse(server.URL)
			require.NoError(t, err)
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
				request := r.Clone(r.Context())
				request.URL.Scheme, request.URL.Host = serverURL.Scheme, serverURL.Host
				return original.RoundTrip(request)
			})
			t.Setenv(config.DefaultGitHubTokenEnv, "")
			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			cfg.GitHub.TokenFile = filepath.Join(cfg.HomeDir, "github-token")
			require.NoError(t, fileutil.SecureWriteFile(cfg.GitHub.TokenFile, []byte("synthetic\n"), 0o600))
			cfg.Analytics.AutoBuildCache = false
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			run := func() error {
				if mode == "scheduled" {
					return runConfiguredGitHubSync(ctx, st)
				}
				_, _, err := runDaemonSource(ctx, t, &storeAPIAdapter{store: st, config: cfg}, "source", "github", "sync")
				return err
			}
			require.Error(t, run())
			sources, err := st.ListSourcesContext(t.Context(), "github")
			require.NoError(t, err)
			require.Len(t, sources, 1)
			identities, err := st.ListAccountIdentitiesContext(t.Context(), sources[0].ID)
			require.NoError(t, err)
			assert.Empty(t, identities)
			failEvents = false
			require.NoError(t, run())
			identities, err = st.ListAccountIdentitiesContext(t.Context(), sources[0].ID)
			require.NoError(t, err)
			require.Len(t, identities, 1)
			assert.Equal(t, "author", identities[0].Address)
		})
	}
}
