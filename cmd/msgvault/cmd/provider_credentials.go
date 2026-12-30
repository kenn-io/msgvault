package cmd

import (
	"net/http"
	"os"

	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/vector"
)

func providerHTTPClientWithoutRedirects(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	isolated := *client
	isolated.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &isolated
}

func resolveProviderCredentialFromSnapshot(
	snapshot providercredentials.Snapshot,
	id, endpoint, environment string,
) (string, error) {
	credential, _, err := snapshot.Resolve(id, endpoint, environment, os.LookupEnv)
	if err != nil {
		return "", err
	}
	return credential, nil
}

func resolveTextEmbeddingCredential(snapshot providercredentials.Snapshot, cfg vector.Config) (string, error) {
	return resolveTextEmbeddingCredentialWithLookup(snapshot, cfg, os.LookupEnv)
}

func resolveTextEmbeddingCredentialWithLookup(snapshot providercredentials.Snapshot, cfg vector.Config, lookup func(string) (string, bool)) (string, error) {
	if cfg.Embeddings.LocalOnly {
		return "", nil
	}
	credential, _, err := snapshot.Resolve(providercredentials.VectorEmbeddingsID, cfg.Embeddings.Endpoint, cfg.Embeddings.APIKeyEnv, lookup)
	return credential, err
}
