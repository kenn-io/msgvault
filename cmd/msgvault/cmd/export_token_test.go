package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestEmailValidation(t *testing.T) {
	tests := []struct {
		name    string
		email   string
		wantErr bool
	}{
		{"normal email", "user@example.com", false},
		{"dotted local", "first.last@example.com", false},
		{"dotted domain", "user@mail.example.co.uk", false},
		{"plus tag", "user+tag@example.com", false},
		{"missing @", "usergmail.com", true},
		{"missing dot", "user@localhost", true},
		{"path traversal slash", "user/@example.com", true},
		{"path traversal backslash", "user\\@example.com", true},
		{"double dot traversal", "user@../evil.com", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateExportEmail(tt.email)
			if tt.wantErr {
				assert.Error(t, err, "validateExportEmail(%q)", tt.email)
			} else {
				assert.NoError(t, err, "validateExportEmail(%q)", tt.email)
			}
		})
	}
}

// newTestExporter creates a tokenExporter backed by the given httptest server.
func newTestExporter(srv *httptest.Server, tokensDir string) *tokenExporter {
	return &tokenExporter{
		httpClient: srv.Client(),
		tokensDir:  tokensDir,
		stdout:     io.Discard,
		stderr:     io.Discard,
	}
}

// writeTestToken writes a fake token file for the test account.
func writeTestToken(t *testing.T, tokensDir, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(tokensDir, 0700), "mkdir tokens")
	path := filepath.Join(tokensDir, "user@example.com.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0600), "write token")
}

func TestExport_UploadSuccess(t *testing.T) {
	assert := assert.New(t)
	var gotPath string
	var gotBody []byte
	var gotAPIKey string

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/auth/token/"):
			gotPath = r.URL.Path
			gotAPIKey = r.Header.Get("X-Api-Key")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/api/v1/accounts":
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tokensDir := t.TempDir()
	writeTestToken(t, tokensDir, `{"token":"secret"}`)

	e := newTestExporter(srv, tokensDir)
	result, err := e.export(t.Context(), "user@example.com", srv.URL, "my-key", false)
	require.NoError(t, err, "export")

	// httptest decodes percent-encoding in r.URL.Path, so we see the
	// decoded form even though url.PathEscape encodes @ on the wire.
	assert.Equal("/api/v1/auth/token/user@example.com", gotPath, "path")

	// Verify API key header
	assert.Equal("my-key", gotAPIKey, "X-API-Key")

	// Verify token body
	assert.JSONEq(`{"token":"secret"}`, string(gotBody), "body")

	// Verify result
	assert.Equal(srv.URL, result.remoteURL, "result.remoteURL")
	assert.Equal("my-key", result.apiKey, "result.apiKey")
}

func TestExport_UploadFailure(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("server error"))
	}))
	defer srv.Close()

	tokensDir := t.TempDir()
	writeTestToken(t, tokensDir, `{"token":"secret"}`)

	e := newTestExporter(srv, tokensDir)
	_, err := e.export(t.Context(), "user@example.com", srv.URL, "key", false)
	require.Error(t, err, "export should fail on 500")
	require.ErrorContains(t, err, "500")
	assert.ErrorContains(t, err, "server error")
}

func TestExport_MissingToken(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.Fail(t, "server should not be called when token is missing")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	e := newTestExporter(srv, t.TempDir())
	_, err := e.export(t.Context(), "nobody@example.com", srv.URL, "key", false)
	require.Error(t, err, "export should fail with missing token")
	assert.ErrorContains(t, err, "no token found")
}

func TestExport_HTTPSRequired(t *testing.T) {
	e := &tokenExporter{
		httpClient: http.DefaultClient,
		tokensDir:  t.TempDir(),
		stdout:     io.Discard,
		stderr:     io.Discard,
	}

	_, err := e.export(t.Context(), "user@example.com", "http://nas:8080", "key", false)
	require.Error(t, err, "export should reject http:// without allowInsecure")
	assert.ErrorContains(t, err, "HTTPS required")
}

func TestExport_HTTPAllowedWithInsecure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/token/") {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	tokensDir := t.TempDir()
	writeTestToken(t, tokensDir, `{"token":"data"}`)

	e := &tokenExporter{
		httpClient: srv.Client(),
		tokensDir:  tokensDir,
		stdout:     io.Discard,
		stderr:     io.Discard,
	}

	result, err := e.export(t.Context(), "user@example.com", srv.URL, "key", true)
	require.NoError(t, err, "export")
	assert.True(t, result.allowInsecure, "result.allowInsecure should be true")
}

func TestExport_HTTPWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/token/") {
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	tokensDir := t.TempDir()
	writeTestToken(t, tokensDir, `{"token":"data"}`)

	var stderr bytes.Buffer
	e := &tokenExporter{
		httpClient: srv.Client(),
		tokensDir:  tokensDir,
		stdout:     io.Discard,
		stderr:     &stderr,
	}

	_, err := e.export(t.Context(), "user@example.com", srv.URL, "key", true)
	require.NoError(t, err, "export")
	assert.Contains(t, stderr.String(), "WARNING", "stderr should contain HTTP warning")
}

func TestExport_InvalidEmail(t *testing.T) {
	e := &tokenExporter{
		httpClient: http.DefaultClient,
		tokensDir:  t.TempDir(),
		stdout:     io.Discard,
		stderr:     io.Discard,
	}

	_, err := e.export(t.Context(), "not-an-email", "https://nas:8080", "key", false)
	require.Error(t, err, "export should reject invalid email")
	assert.ErrorContains(t, err, "invalid email")
}

func TestExport_AccountPostSuccess(t *testing.T) {
	var accountEmail string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/auth/token/"):
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/api/v1/accounts":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if email, ok := body["email"].(string); ok {
				accountEmail = email
			}
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	tokensDir := t.TempDir()
	writeTestToken(t, tokensDir, `{}`)

	e := newTestExporter(srv, tokensDir)
	_, err := e.export(t.Context(), "user@example.com", srv.URL, "key", false)
	require.NoError(t, err, "export")

	assert.Equal(t, "user@example.com", accountEmail, "account email")
}

func TestExportTokenUploadOnlySkipsGmailAccountRegistration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	tokenUploads := 0
	accountRegistrations := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/auth/token/"):
			tokenUploads++
			w.WriteHeader(http.StatusCreated)
		case r.URL.Path == "/api/v1/accounts":
			accountRegistrations++
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Remote.URL = srv.URL
	cfg.Remote.APIKey = "example-api-key"
	cfg.Remote.AllowInsecure = true
	writeTestToken(t, cfg.TokensDir(), `{"access_token":"example-token"}`)

	uploadOnlyFlag := exportTokenCmd.Flags().Lookup("upload-only")
	if uploadOnlyFlag != nil {
		oldValue, oldChanged := uploadOnlyFlag.Value.String(), uploadOnlyFlag.Changed
		t.Cleanup(func() {
			_ = uploadOnlyFlag.Value.Set(oldValue)
			uploadOnlyFlag.Changed = oldChanged
		})
	}
	oldContext := exportTokenCmd.Context()
	t.Cleanup(func() { exportTokenCmd.SetContext(oldContext) })
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	exportTokenCmd.SetContext(testCtx)

	var instructions bytes.Buffer
	oauth.PrintHeadlessCommand(&instructions, "msgvault", "export-token", "user@example.com", "--upload-only")
	args := headlessNativeArgs(t, "cmd", testutil.SecretCommand(t, "argv")[0], strings.TrimSpace(instructions.String()))
	require.NoError(exportTokenCmd.ParseFlags(args[1:]))
	require.NoError(validateExportEmail(exportTokenCmd.Flags().Args()[0]))
	require.NoError(runExportToken(exportTokenCmd, exportTokenCmd.Flags().Args()))

	assert.Equal(1, tokenUploads)
	assert.Zero(accountRegistrations)
}

func TestExport_AccountPostFailureIsNonFatal(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/auth/token/") {
			w.WriteHeader(http.StatusCreated)
			return
		}
		// Account POST fails
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("db error"))
	}))
	defer srv.Close()

	tokensDir := t.TempDir()
	writeTestToken(t, tokensDir, `{}`)

	var stderr bytes.Buffer
	e := &tokenExporter{
		httpClient: srv.Client(),
		tokensDir:  tokensDir,
		stdout:     io.Discard,
		stderr:     &stderr,
	}

	// Should succeed — account POST is best-effort
	result, err := e.export(t.Context(), "user@example.com", srv.URL, "key", false)
	require.NoError(t, err, "export should succeed even when account POST fails")
	require.NotNil(t, result, "result should not be nil")
	assert.Contains(t, stderr.String(), "Warning", "stderr should warn about account POST failure")
}

func TestExport_InvalidScheme(t *testing.T) {
	e := &tokenExporter{
		httpClient: http.DefaultClient,
		tokensDir:  t.TempDir(),
		stdout:     io.Discard,
		stderr:     io.Discard,
	}

	_, err := e.export(t.Context(), "user@example.com", "ftp://nas:8080", "key", false)
	require.Error(t, err, "export should reject ftp:// scheme")
	assert.ErrorContains(t, err, "http or https")
}

func TestExportTokenToAnotherServerNeedsItsOwnKey(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MSGVAULT_REMOTE_API_KEY", "")
	t.Setenv("MSGVAULT_REMOTE_API_KEY_FILE", "")
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Remote.URL = "https://archive.example.com"
	cfg.Remote.APIKey = "archive-key"
	cfg.Remote.AllowInsecure = true
	writeTestToken(t, cfg.TokensDir(), `{"access_token":"example-token"}`)
	previousTo, previousKey := exportTokenTo, exportTokenAPIKey
	exportTokenTo, exportTokenAPIKey = srv.URL, ""
	previousContext := exportTokenCmd.Context()
	t.Cleanup(func() {
		exportTokenTo, exportTokenAPIKey = previousTo, previousKey
		exportTokenCmd.SetContext(previousContext)
	})
	exportTokenCmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))

	require.ErrorContains(t, runExportToken(exportTokenCmd, []string{"user@example.com"}), "--to names a different server")

	// allow_insecure was accepted for the configured server only.
	exportTokenAPIKey = "other-key"
	require.ErrorContains(t, runExportToken(exportTokenCmd, []string{"user@example.com"}), "HTTPS required")
	assert.Zero(t, requests)
}

func TestExportTokenKeySourceForAnotherServer(t *testing.T) {
	for _, tc := range []struct {
		name, remote string
		env          map[string]string
		wantKey      string
	}{
		{"key named by an environment variable", "", map[string]string{"MSGVAULT_REMOTE_API_KEY_ENV": "OTHER_SERVER_KEY", "OTHER_SERVER_KEY": "other-key"}, "other-key"},
		{"key in the environment", "", map[string]string{"MSGVAULT_REMOTE_API_KEY": "other-key"}, "other-key"},
		// --remote ignores the environment, so its own key would be sent.
		{"selected remote", "work", map[string]string{"MSGVAULT_REMOTE_API_KEY": "other-key"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keys []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				keys = append(keys, r.Header.Get("X-Api-Key"))
				w.WriteHeader(http.StatusCreated)
			}))
			t.Cleanup(srv.Close)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			home := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(
				"[remote]\nurl = \"https://archive.example.com\"\napi_key = \"archive-key\"\n"+
					"[remotes.work]\nurl = \"https://work.example.com\"\napi_key = \"work-key\"\n"), 0o600))
			cfg, err := config.Load(filepath.Join(home, "config.toml"), home)
			require.NoError(t, err)
			if tc.remote != "" {
				require.NoError(t, cfg.SelectRemote(tc.remote))
			}
			writeTestToken(t, cfg.TokensDir(), `{"access_token":"example-token"}`)
			previousTo, previousKey, previousContext := exportTokenTo, exportTokenAPIKey, exportTokenCmd.Context()
			exportTokenTo, exportTokenAPIKey = srv.URL, ""
			require.NoError(t, exportTokenCmd.Flags().Set("allow-insecure", "true"))
			t.Cleanup(func() {
				exportTokenTo, exportTokenAPIKey = previousTo, previousKey
				_ = exportTokenCmd.Flags().Set("allow-insecure", "false")
				exportTokenCmd.Flags().Lookup("allow-insecure").Changed = false
				exportTokenCmd.SetContext(previousContext)
			})
			exportTokenCmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{remoteName: tc.remote}))

			err = runExportToken(exportTokenCmd, []string{"user@example.com"})
			if tc.wantKey == "" {
				require.ErrorContains(t, err, "--to names a different server")
				assert.Empty(t, keys)
				return
			}
			require.NoError(t, err)
			require.NotEmpty(t, keys)
			assert.Equal(t, tc.wantKey, keys[0])
		})
	}
}
