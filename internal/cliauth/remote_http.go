package cliauth

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/netguard"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/credentialprovider"
)

// RemoteHTTPClient is shared by generated calls, streams, and auxiliary
// requests. A delegated helper still supplies its own scoped request editor.
func RemoteHTTPClient(cfg *config.Config, base *http.Client) (*http.Client, error) {
	origin, err := cfg.RemoteEndpoint()
	if err != nil {
		return nil, err
	}
	client := *base
	client.CheckRedirect = apiclient.RefuseRedirect
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if cfg.Remote.Certificate != "" {
		roots, err := cfg.Remote.CertificatePool()
		if err != nil {
			return nil, err
		}
		standard, ok := transport.(*http.Transport)
		if !ok {
			return nil, errors.New("remote certificate requires an HTTP transport with TLS support")
		}
		pinned := standard.Clone()
		pinned.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
		transport = pinned
	}
	var source *credentialprovider.RemoteSource
	if cfg.Remote.CredentialProvider != nil && cfg.Remote.Delegation == nil {
		source, err = credentialprovider.NewRemoteSource(cfg.Remote.CredentialProvider, cfg.Remote.URL)
		if err != nil {
			return nil, fmt.Errorf("remote credential_provider: %w", err)
		}
	}
	if cfg.Remote.Certificate != "" || source != nil {
		client.Transport = remoteTransport{origin: origin, base: transport, source: source}
	}
	return &client, nil
}

type remoteTransport struct {
	origin *url.URL
	base   http.RoundTripper
	source *credentialprovider.RemoteSource
}

func (t remoteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !netguard.SameOrigin(t.origin, req.URL) || req.URL.User != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("refusing a request outside the configured remote origin")
	}
	if t.source == nil {
		return t.base.RoundTrip(req)
	}
	token, err := t.source.Token(req.Context())
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	out := req.Clone(req.Context())
	out.Header.Del("X-Api-Key")
	out.Header.Set("Authorization", "Bearer "+token.Bearer)
	resp, err := t.base.RoundTrip(out)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		// The request may have side effects. Refresh on the next call only.
		t.source.Invalidate(token)
	}
	return resp, err
}
