package cmd

import (
	"path/filepath"
	"slices"
	"strconv"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/remotecredential"
	"go.kenn.io/msgvault/pkg/credentialprovider"
)

// remoteCredentialSource asks the remote's credential helper for the read
// operations the CLI calls against a remote, limited to the configured
// delegation. A helper failure never falls back to an API key.
func remoteCredentialSource(cfg *config.Config) (*remotecredential.Source, error) {
	remote := cfg.Remote
	delegation := remote.Delegation
	ids := slices.Sorted(slices.Values(delegation.SourceIDs))
	sourceIDs := make([]string, len(ids))
	for i, id := range ids {
		sourceIDs[i] = strconv.FormatInt(id, 10)
	}
	return remotecredential.New(remote.CredentialProvider, credentialprovider.Scope{
		Endpoint:     remote.URL,
		ArchiveID:    delegation.ArchiveID,
		ClientID:     delegation.ClientID,
		DelegationID: delegation.DelegationID,
		SourceIDs:    sourceIDs,
		Operations:   credentialprovider.ReadOperations(),
	}, filepath.Join(cfg.HomeDir, "remote-credentials"))
}
