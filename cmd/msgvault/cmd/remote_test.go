package cmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliauth"
	"go.kenn.io/msgvault/internal/config"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil"
)

func configureRemoteForTest(t *testing.T, home, document string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	err := executeRootForTest(t.Context(), strings.NewReader(document), &output, &output,
		"--home", home, "remote", "configure", "--json")
	return output.String(), err
}

func TestRemoteCommands(t *testing.T) {
	t.Cleanup(func() { clearInvocationFlags(rootCmd) })
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	const original = `# Keep this account
[[accounts]]
email = "reader@example.test"
[remotes.work]
url = "https://work.example.test"
`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	t.Setenv("MSGVAULT_REMOTE_API_KEY", "synthetic-runtime-key")
	t.Setenv("MSGVAULT_REMOTE_URL", "https://runtime.example.test")
	out, err := configureRemoteForTest(t, home, `{"version":1,"url":"https://mail.example.test","api_key":"synthetic-saved-key"}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"version":1,"configured":true,"url":"https://mail.example.test","api_key_set":true,"allow_insecure":false}`, out)
	show, err := runRootForTest(t, home, "remote", "show", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, out, show)
	human, err := runRootForTest(t, home, "remote", "show")
	require.NoError(t, err)
	assert.Contains(t, human, "mail.example.test")
	assert.NotContains(t, human, "synthetic-")
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(t, err)
	cfg, err := config.LoadConfigFile(snapshot, home)
	require.NoError(t, err)
	assert.Equal(t, "synthetic-saved-key", cfg.Remote.AuthenticationKey())
	out, err = configureRemoteForTest(t, home, `{"version":1,"url":"https://mail.example.test","api_key_file":"remote.key"}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"version":1,"configured":true,"url":"https://mail.example.test","api_key_set":false,"api_key_file":"remote.key","allow_insecure":false}`, out)
	show, err = runRootForTest(t, home, "remote", "show", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, out, show)
	_, err = runRootForTest(t, home, "remote", "remove")
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
	show, err = runRootForTest(t, home, "remote", "show", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, `{"version":1,"configured":false}`, show)
}

func TestRemoteConfigureRejectsInvalidInputWithoutWriting(t *testing.T) {
	t.Cleanup(func() { clearInvocationFlags(rootCmd) })
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	const original = "[remote]\nurl = 'https://old.example.test'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	const prefix = `{"version":1,"url":"https://mail.example.test",`
	for _, input := range []string{
		`{"url":"https://mail.example.test"}`, `{"version":2,"url":"https://mail.example.test"}`,
		`{"version":1,"url":"https:///missing-host"}`, `{"version":1,"url":"file:///archive"}`,
		`{"version":1,"url":"http://mail.example.test"}`, `{"version":1,"url":"https://mail.example.test:65536"}`,
		`{"version":1,"url":"https://user:synthetic@mail.example.test"}`,
		`{"version":1,"url":"https://mail.example.test?key=synthetic"}`,
		`{"version":1,"url":"http://mail.example.test","allow_insecure":true,"certificate":"synthetic"}`,
		prefix + `"api_key":"synthetic","api_key_file":"key"}`, prefix + `"credential_provider":["example"],"api_key":"synthetic"}`,
		prefix + `"credential_provider":[]}`, prefix + `"credential_provider":[" "]}`, prefix + `"credential_provider":["example",null]}`,
		prefix + `"credential_provider":["example","\u0000"]}`, prefix + `"allow_insecure":"yes"}`,
		prefix + `"api_key":"synthetic","extra":true}`, prefix + `"api_key_file":""}`, prefix + `"api_key":"synthetic\nvalue"}`,
		prefix + `"url":"https://work.example.test"}`, prefix + `"api_key":null}`, prefix + `"api_key":"synthetic"} {}`,
		prefix + `"certificate":"-----BEGIN PRIVATE KEY-----\nAA==\n-----END PRIVATE KEY-----"}`,
		prefix + `"certificate":"-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----"}`,
		prefix + `"certificate":""}`, prefix + `"api_key":"synthetic"}` + strings.Repeat(" ", 16<<10),
	} {
		output, err := configureRemoteForTest(t, home, input)
		require.Equal(t, 2, ExitCode(err), "unexpected response %s", output)
		assert.NotContains(t, output+err.Error(), "synthetic")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, original, string(data))
	}
}

func remotePEM(server *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
}

func TestRemotePinnedTrustAndRedirects(t *testing.T) {
	var redirected atomic.Int32
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redirected.Add(1) }))
	t.Cleanup(target.Close)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	// httptest normally shares a certificate between servers. Issue a distinct
	// one without an IP SAN to exercise both trust and hostname checks.
	public, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"mail.example.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, public, private)
	require.NoError(t, err)
	other := httptest.NewUnstartedServer(http.NotFoundHandler())
	other.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: private}}}
	other.StartTLS()
	t.Cleanup(other.Close)

	request := func(s *httptest.Server, base *http.Client, pin, path string) error {
		client, err := cliauth.RemoteHTTPClient(&config.Config{Remote: config.RemoteConfig{URL: s.URL, Certificate: pin}}, base)
		require.NoError(t, err)
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.URL+path, nil)
		require.NoError(t, err)
		req.Header.Set("X-Api-Key", "synthetic-key")
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusNoContent, resp.StatusCode)
		}
		return err
	}
	require.NoError(t, request(server, http.DefaultClient, remotePEM(other)+remotePEM(server), ""))
	require.NoError(t, request(server, server.Client(), "", ""))
	var unknown x509.UnknownAuthorityError
	require.ErrorAs(t, request(server, server.Client(), remotePEM(other), ""), &unknown)
	var mismatch x509.HostnameError
	require.ErrorAs(t, request(other, http.DefaultClient, remotePEM(other), ""), &mismatch)
	require.ErrorContains(t, request(server, http.DefaultClient, remotePEM(server), "/redirect"), "redirected")
	assert.Zero(t, redirected.Load())
}

func remoteHelper(t *testing.T, log string) []string {
	t.Helper()
	executable, err := os.Executable()
	require.NoError(t, err)
	return []string{executable, "-test.run=^TestRemoteTokenProcess$", "--", log}
}

func TestRemoteTokenProcess(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	var req struct {
		Version  int    `json:"version"`
		Endpoint string `json:"endpoint"`
	}
	if json.UnmarshalRead(os.Stdin, &req, json.RejectUnknownMembers(true)) != nil || req.Version != 1 {
		os.Exit(2)
	}
	log, err := os.OpenFile(os.Args[len(os.Args)-1], os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(1)
	}
	if _, err = fmt.Fprintln(log, req.Endpoint); err != nil || log.Close() != nil {
		os.Exit(1)
	}
	_, _ = io.WriteString(os.Stdout, `{"version":1,"token":"synthetic-remote-token"}`)
	os.Exit(0)
}

func TestRemoteProviderUnauthorizedDoesNotReplay(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic-remote-token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Api-Key"))
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	log := filepath.Join(t.TempDir(), "requests")
	client, err := cliauth.RemoteHTTPClient(&config.Config{Remote: config.RemoteConfig{URL: server.URL, Certificate: remotePEM(server), CredentialProvider: remoteHelper(t, log)}}, http.DefaultClient)
	require.NoError(t, err)
	for _, status := range []int{http.StatusUnauthorized, http.StatusNoContent, http.StatusNoContent} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL, strings.NewReader("write"))
		require.NoError(t, err)
		resp, err := client.Do(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, status, resp.StatusCode)
	}
	assert.Equal(t, int32(3), requests.Load())
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat(server.URL+"\n", 2), string(calls))
}

func TestRemoteProviderCLIAndMCP(t *testing.T) {
	t.Cleanup(func() { clearInvocationFlags(rootCmd) })
	previous := remoteAPISchemaCheckEnabled
	remoteAPISchemaCheckEnabled = true
	t.Cleanup(func() { remoteAPISchemaCheckEnabled = previous })
	st := testutil.NewTestStore(t)
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "message-1", "glacier", "synthetic body")
	require.NoError(t, err)
	cfg := &config.Config{Server: config.ServerConfig{APIKey: "synthetic-remote-token"}}
	apiServer := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: &storeAPIAdapter{store: st}, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { require.NoError(t, apiServer.Shutdown(context.WithoutCancel(t.Context()))) })
	router := apiServer.Router()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic-remote-token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Api-Key"))
		router.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	log := filepath.Join(home, "requests")
	doc, err := json.Marshal(map[string]any{"version": 1, "url": server.URL, "certificate": remotePEM(server), "credential_provider": remoteHelper(t, log)})
	require.NoError(t, err)
	out, err := configureRemoteForTest(t, home, string(doc))
	require.NoError(t, err)
	show, err := runRootForTest(t, home, "remote", "show", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, out, show)
	_, err = os.Stat(log)
	require.ErrorIs(t, err, os.ErrNotExist)
	t.Setenv("MSGVAULT_REMOTE_API_KEY", "unused-runtime-key")
	out, err = runRootForTest(t, home, "stats", "--json")
	require.NoError(t, err)
	var stats statsJSONOutput
	require.NoError(t, json.Unmarshal([]byte(out), &stats))
	assert.EqualValues(t, 1, stats.TotalMessages)

	previousServe := serveMCPStdioWithOptions
	t.Cleanup(func() { serveMCPStdioWithOptions = previousServe })
	var result string
	serveMCPStdioWithOptions = func(ctx context.Context, opts mcpserver.ServeOptions) error {
		session, closeSession := archiveMCPSession(t, opts)
		defer closeSession()
		response, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "get_stats"})
		require.NoError(t, err)
		require.False(t, response.IsError)
		result = mcpDraftResultText(t, response)
		return nil
	}
	_, err = runRootForTest(t, home, "mcp")
	require.NoError(t, err)
	assert.Contains(t, result, "reader@example.test")
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Equal(t, strings.Repeat(server.URL+"\n", 2), string(calls), "one exchange per command, including discovery and tool calls")
	saved, err := os.ReadFile(filepath.Join(home, "config.toml"))
	require.NoError(t, err)
	assert.NotContains(t, string(saved), "synthetic-remote-token")
}

func TestRemoteProviderExportToken(t *testing.T) {
	t.Cleanup(func() { clearInvocationFlags(rootCmd) })
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic-remote-token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Api-Key"))
		assert.Equal(t, "/api/v1/auth/token/user@example.com", r.URL.Path)
		calls.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(server.Close)
	home := t.TempDir()
	tokens := oauth.NewTokenStore(filepath.Join(home, "tokens"), config.OAuthTokenCommands{})
	require.NoError(t, tokens.Write(t.Context(), "user@example.com", []byte(`{"access_token":"synthetic-access-token"}`)))
	doc, err := json.Marshal(map[string]any{
		"version": 1, "url": server.URL, "certificate": remotePEM(server),
		"credential_provider": remoteHelper(t, filepath.Join(home, "requests")),
	})
	require.NoError(t, err)
	_, err = configureRemoteForTest(t, home, string(doc))
	require.NoError(t, err)
	_, err = runRootForTest(t, home, "export-token", "user@example.com", "--upload-only")
	require.NoError(t, err)
	assert.Equal(t, int32(1), calls.Load())
}
