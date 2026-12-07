//go:build !windows

package cmd

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// e2eBinary returns the built CLI that the daemon runs commands with, and
// skips the test when the caller did not supply one.
func e2eBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("MSGVAULT_E2E_BINARY")
	if binary == "" {
		t.Skip("set MSGVAULT_E2E_BINARY to the make build binary")
	}
	binary, err := filepath.Abs(binary)
	require.NoError(t, err)
	return binary
}

// startFakeGmail makes handler answer for gmail.googleapis.com in this process
// and in every child it starts. The children are built binaries, so they reach
// the handler the way they reach Gmail: through a proxy, over TLS, with a
// certificate authority they trust.
func startFakeGmail(ctx context.Context, t *testing.T, root string, handler http.Handler) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	certTemplate := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gmail.googleapis.com"}, DNSNames: []string{"gmail.googleapis.com"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	certDER, err := x509.CreateCertificate(rand.Reader, certTemplate, certTemplate, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	certificate, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	caFile := filepath.Join(root, "fixture-ca.pem")
	require.NoError(t, os.WriteFile(caFile, certPEM, 0o600))

	provider := httptest.NewUnstartedServer(handler)
	provider.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	provider.StartTLS()
	t.Cleanup(provider.Close)

	var tunnels sync.WaitGroup
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "gmail.googleapis.com:443" {
			http.Error(w, "unexpected proxy request", http.StatusBadRequest)
			return
		}
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", provider.Listener.Addr().String())
		if err != nil {
			http.Error(w, "provider unavailable", http.StatusBadGateway)
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			_ = upstream.Close()
			http.Error(w, "proxy cannot hijack connection", http.StatusInternalServerError)
			return
		}
		client, buffered, err := hijacker.Hijack()
		if err != nil {
			_ = upstream.Close()
			return
		}
		tunnels.Add(1)
		defer tunnels.Done()
		defer func() { _ = client.Close() }()
		defer func() { _ = upstream.Close() }()
		_, _ = io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		copied := make(chan struct{})
		go func() {
			_, _ = io.Copy(upstream, buffered)
			_ = upstream.Close()
			close(copied)
		}()
		_, _ = io.Copy(client, upstream)
		_ = client.Close()
		select {
		case <-copied:
		case <-ctx.Done():
		}
	}))
	t.Cleanup(func() {
		proxy.Close()
		finished := make(chan struct{})
		go func() { tunnels.Wait(); close(finished) }()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			assert.Fail(t, "proxy tunnels did not close")
		}
	})
	for _, name := range []string{"HTTPS_PROXY", "https_proxy"} {
		t.Setenv(name, proxy.URL)
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		t.Setenv(name, "127.0.0.1,localhost")
	}
	t.Setenv("SSL_CERT_FILE", caFile)
}

// e2eDaemon is a daemon's archive and API handler in this process. It runs
// proxied commands as children of the built CLI.
type e2eDaemon struct {
	config *config.Config
	store  *store.Store
	router http.Handler
}

// newE2EDaemon builds a daemon under root whose archive is st and whose Gmail
// account reader@example.test is already authorized.
func newE2EDaemon(t *testing.T, binary, root string) e2eDaemon {
	t.Helper()
	daemonHome := filepath.Join(root, "daemon")
	require.NoError(t, os.MkdirAll(daemonHome, 0o700))
	secretPath := filepath.Join(daemonHome, "client.json")
	require.NoError(t, os.WriteFile(secretPath, []byte(fakeClientSecrets), 0o600))
	configFile := filepath.Join(daemonHome, "config.toml")
	require.NoError(t, os.WriteFile(configFile, []byte("[data]\ndata_dir = "+strconv.Quote(daemonHome)+"\n[oauth]\nclient_secrets = "+strconv.Quote(secretPath)+"\n"), 0o600))
	cfg, err := config.Load(configFile, daemonHome)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(cfg.TokensDir(), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cfg.TokensDir(), "reader@example.test.json"), []byte(`{"access_token":"fixture","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}`), 0o600))
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	previousResolver := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return binary, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = previousResolver })
	logger := slog.New(slog.DiscardHandler)
	adapter := &storeAPIAdapter{store: st, config: cfg, options: invocationOptions{cfgFile: configFile, homeDir: daemonHome}, logger: logger}
	server := api.NewServer(cfg, adapter, nil, logger)
	t.Cleanup(func() {
		shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer stop()
		assert.NoError(t, server.Shutdown(shutdownCtx))
	})
	return e2eDaemon{config: cfg, store: st, router: server.Router()}
}

// e2eCLIHome returns a home directory for the built CLI that points it at the
// daemon serving daemonURL, and makes that home the default for children.
func e2eCLIHome(t *testing.T, root, daemonURL string) string {
	t.Helper()
	cliHome := filepath.Join(root, "client")
	require.NoError(t, os.MkdirAll(cliHome, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cliHome, "config.toml"), []byte("[remote]\nurl = "+strconv.Quote(daemonURL)+"\nallow_insecure = true\n"), 0o600))
	t.Setenv("MSGVAULT_HOME", cliHome)
	return cliHome
}
