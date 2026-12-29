package config

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/netguard"
)

// RemoteEndpoint validates the selected destination without reading secrets
// or running a helper. Unused remotes must not prevent local commands.
func (c *Config) RemoteEndpoint() (*url.URL, error) {
	r := &c.Remote
	u, err := url.Parse(r.URL)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" ||
		strings.ContainsAny(r.URL, "?#") || strings.ContainsFunc(r.URL, unicode.IsSpace) || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("remote url must be an HTTP or HTTPS base URL with a host and no user information, query, or fragment")
	}
	if _, err := netguard.TargetPort(u); err != nil {
		return nil, fmt.Errorf("remote url: %w", err)
	}
	if u.Scheme == "http" && (!r.AllowInsecure || r.Certificate != "") {
		return nil, errors.New("HTTPS required for remote connections (allow_insecure permits HTTP only without a certificate)")
	}
	if r.CredentialProvider != nil {
		if err := validateSecretCommand(r.CredentialProvider); err != nil {
			return nil, fmt.Errorf("remote credential_provider: %w", err)
		}
		if r.APIKey != "" || r.APIKeyFile != "" || r.APIKeyEnv != "" {
			return nil, errors.New("a remote with credential_provider cannot also set api_key, api_key_file, or api_key_env")
		}
	}
	// An environment override must not move a pin or a token helper to a
	// different server. A named remote supplies its own complete settings.
	state := &c.runtimeConfigState
	if state.selectedRemote == nil && state.remoteURL.set && state.remoteURL.original != "" &&
		(r.Certificate != "" || r.CredentialProvider != nil && r.Delegation == nil) {
		saved, err := url.Parse(state.remoteURL.original)
		if err != nil || !netguard.SameOrigin(saved, u) {
			return nil, errors.New("MSGVAULT_REMOTE_URL cannot move a remote certificate or credential provider to another origin")
		}
	}
	return u, nil
}

// CertificatePool parses a nonempty bundle without implicitly trusting
// system roots. pem.Decode alone can silently skip malformed blocks.
func (r RemoteConfig) CertificatePool() (*x509.CertPool, error) {
	pool := x509.NewCertPool()
	data := bytes.TrimSpace([]byte(r.Certificate))
	for {
		const begin = "-----BEGIN CERTIFICATE-----"
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
			!bytes.HasPrefix(data, []byte(begin)) || bytes.Count(data[:len(data)-len(rest)], []byte("-----BEGIN")) != 1 {
			return nil, errors.New("remote certificate must contain only PEM CERTIFICATE blocks")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("remote certificate contains an invalid X.509 certificate")
		}
		pool.AddCert(cert)
		data = bytes.TrimSpace(rest)
		if len(data) == 0 {
			return pool, nil
		}
	}
}
