package cliauth

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func exportConfig(cfg *config.Config, remoteName string) func(*cobra.Command) (*config.Config, string) {
	return func(*cobra.Command) (*config.Config, string) { return cfg, remoteName }
}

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

	cmd := NewExportTokenCommand(exportConfig(cfg, ""))
	cmd.SetContext(t.Context())

	var instructions bytes.Buffer
	oauth.PrintHeadlessCommand(&instructions, "msgvault", "export-token", "user@example.com", "--upload-only")
	args := clitest.HeadlessNativeArgLists(t, "cmd", testutil.SecretCommand(t, "argv")[0], strings.TrimSpace(instructions.String()))[0]
	require.NoError(cmd.ParseFlags(args[1:]))
	require.NoError(validateExportEmail(cmd.Flags().Args()[0]))
	require.NoError(cmd.RunE(cmd, cmd.Flags().Args()))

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
	cmd := NewExportTokenCommand(exportConfig(cfg, ""))
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("to", srv.URL))
	require.ErrorContains(t, cmd.RunE(cmd, []string{"user@example.com"}), "--to names a different server")

	// allow_insecure was accepted for the configured server only.
	require.NoError(t, cmd.Flags().Set("api-key", "other-key"))
	require.ErrorContains(t, cmd.RunE(cmd, []string{"user@example.com"}), "HTTPS required")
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
			cmd := NewExportTokenCommand(exportConfig(cfg, tc.remote))
			cmd.SetContext(t.Context())
			require.NoError(t, cmd.Flags().Set("to", srv.URL))
			require.NoError(t, cmd.Flags().Set("allow-insecure", "true"))
			err = cmd.RunE(cmd, []string{"user@example.com"})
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

func TestExportTokenKeepsMountedKeyOutOfSavedConfig(t *testing.T) { //nolint:paralleltest // process environment
	for _, tt := range []struct {
		name              string
		explicitURL       bool
		explicitInsecure  *bool
		persistedInsecure bool
		tls               bool
		wantInsecure      bool
	}{
		{name: "explicit URL matches environment", explicitURL: true},
		{name: "explicit allow-insecure matches environment", explicitInsecure: new(true), wantInsecure: true},
		{name: "explicit false overrides environment and config", explicitInsecure: new(false), persistedInsecure: true, tls: true},
		{name: "environment only"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			home := t.TempDir()
			keyFile := filepath.Join(home, "key")
			require.NoError(fileutil.SecureWriteFile(keyFile, []byte("mounted-export-key"), 0o600))
			path := filepath.Join(home, "config.toml")
			require.NoError(fileutil.SecureWriteFile(path, fmt.Appendf(nil, "[remote]\nurl = \"http://old.example.test\"\napi_key_file = \"key\"\nallow_insecure = %t\n", tt.persistedInsecure), 0o600))
			daemon := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("mounted-export-key", r.Header.Get("X-Api-Key"))
				w.WriteHeader(http.StatusCreated)
			}))
			t.Cleanup(daemon.Close)
			if tt.tls {
				daemon.StartTLS()
			} else {
				daemon.Start()
			}
			t.Setenv("MSGVAULT_REMOTE_URL", daemon.URL)
			t.Setenv("MSGVAULT_REMOTE_ALLOW_INSECURE", "true")
			cfg, err := config.Load(path, home)
			require.NoError(err)
			require.NoError(os.MkdirAll(cfg.TokensDir(), 0o700))
			require.NoError(fileutil.SecureWriteFile(filepath.Join(cfg.TokensDir(), "account@example.test.json"), []byte(`{"access_token":"synthetic-access-token"}`), 0o600))
			command := newExportTokenCommand(exportConfig(cfg, ""), daemon.Client())
			wantURL := "http://old.example.test"
			if tt.explicitURL {
				require.NoError(command.Flags().Set("to", daemon.URL))
				wantURL = daemon.URL
			}
			if tt.explicitInsecure != nil {
				require.NoError(command.Flags().Set("allow-insecure", strconv.FormatBool(*tt.explicitInsecure)))
			}
			command.SetContext(t.Context())
			require.NoError(command.RunE(command, []string{"account@example.test"}))
			snapshot, err := config.ReadConfigFile(path)
			require.NoError(err)
			saved, err := config.LoadConfigFile(snapshot, home)
			require.NoError(err)
			assert.Equal(wantURL, saved.Remote.URL)
			assert.Equal(tt.wantInsecure, saved.Remote.AllowInsecure)
			assert.Equal(keyFile, saved.Remote.APIKeyFile)
			assert.Empty(saved.Remote.APIKey)
		})
	}
}

func TestExportTokenExplicitFalseRequiresHTTPS(t *testing.T) { //nolint:paralleltest // process environment
	for _, source := range []string{"environment", "config"} {
		t.Run(source, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var requests atomic.Int32
			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusCreated)
			}))
			t.Cleanup(daemon.Close)
			t.Setenv("MSGVAULT_REMOTE_ALLOW_INSECURE", "true")
			if source == "config" {
				require.NoError(os.Unsetenv("MSGVAULT_REMOTE_ALLOW_INSECURE"))
			}
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			require.NoError(fileutil.SecureWriteFile(path, fmt.Appendf(nil,
				"[remote]\nurl = %q\napi_key = 'synthetic-remote-key'\nallow_insecure = %t\n", daemon.URL, source == "config"), 0o600))
			cfg, err := config.Load(path, home)
			require.NoError(err)
			require.NoError(fileutil.SecureMkdirAll(cfg.TokensDir(), 0o700))
			require.NoError(fileutil.SecureWriteFile(filepath.Join(cfg.TokensDir(), "account@example.test.json"), []byte(`{"access_token":"synthetic-token"}`), 0o600))
			command := NewExportTokenCommand(exportConfig(cfg, ""))
			require.NoError(command.Flags().Set("allow-insecure", "false"))
			command.SetContext(t.Context())
			err = command.RunE(command, []string{"account@example.test"})
			require.ErrorContains(err, "HTTPS required")
			assert.Zero(requests.Load(), "explicit false must prevent the token upload over HTTP")
		})
	}
}
