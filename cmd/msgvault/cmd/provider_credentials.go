package cmd

import (
	"context"
	"errors"
	"net/http"
	"os"

	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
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

func personEnrichmentProviderCredentialLookup(
	cfg *config.Config,
) personenrichment.ProviderCredentialLookup {
	return func(profile personenrichment.ProviderProfile) (string, bool, error) {
		if cfg == nil {
			return "", false, errors.New("provider credential config is unavailable")
		}
		credentialEndpoint, err := (personenrichment.ProviderConfig{
			Kind: profile.Kind, Endpoint: profile.Endpoint, PollEndpoint: profile.PollEndpoint,
		}).CredentialEndpoint()
		if err != nil {
			return "", false, err
		}
		snapshot, err := providercredentials.Read(cfg.TokensDir())
		if err != nil {
			return "", false, err
		}
		credential, state, err := snapshot.Resolve(
			providercredentials.PersonEnrichmentID(profile.Name),
			credentialEndpoint, profile.APIKeyEnv, os.LookupEnv,
		)
		return credential, state.Configured, err
	}
}

func resolvePersonEnrichmentSuppression(cfg *config.Config) (string, error) {
	if cfg == nil {
		return "", errors.New("person enrichment suppression config is unavailable")
	}
	snapshot, err := providercredentials.Read(cfg.TokensDir())
	if err != nil {
		return "", err
	}
	value, configured, err := snapshot.ResolveSuppression()
	if err != nil {
		return "", err
	}
	if configured {
		return value, nil
	}
	if cfg.People.Enrichment.SuppressionKeyEnv != providercredentials.StoredSuppressionEnvironment {
		value, ok := os.LookupEnv(cfg.People.Enrichment.SuppressionKeyEnv)
		if ok && value != "" {
			return value, nil
		}
	}
	return "", errors.New("person enrichment suppression key is unavailable")
}

func personEnrichmentEnvironmentLookup(cfg *config.Config) personenrichment.CredentialLookup {
	return func(name string) (string, bool) {
		if name != providercredentials.StoredSuppressionEnvironment && (cfg == nil || name == "" || name != cfg.People.Enrichment.SuppressionKeyEnv) {
			return os.LookupEnv(name)
		}
		value, err := resolvePersonEnrichmentSuppression(cfg)
		return value, err == nil && value != ""
	}
}

// A migration prepares the serving runtime and runs the managed CLI build
// against one snapshot. A rotation must not change providers between them.
type nemotronMigrationKey struct{ dir string }

func vectorCredentials(ctx context.Context, dir string) (providercredentials.Snapshot, error) {
	if snapshot, ok := ctx.Value(nemotronMigrationKey{dir}).(providercredentials.Snapshot); ok {
		return snapshot, nil
	}
	return providercredentials.Read(dir)
}

func resolveTextEmbeddingCredential(snapshot providercredentials.Snapshot, cfg vector.Config) (string, error) {
	return resolveTextEmbeddingCredentialWithLookup(snapshot, cfg, os.LookupEnv)
}

func resolveTextEmbeddingCredentialWithLookup(snapshot providercredentials.Snapshot, cfg vector.Config, lookup func(string) (string, bool)) (string, error) {
	if cfg.Embeddings.LocalOnly {
		return "", nil
	}
	credential, _, err := snapshot.Resolve(providercredentials.VectorEmbeddingsID, cfg.Embeddings.Endpoint, cfg.Embeddings.APIKeyEnv, lookup)
	// A loopback cutover leaves the old origin's stored key in place until
	// activation. Never send that key to the local server.
	if errors.Is(err, providercredentials.ErrOriginMismatch) && keylessNemotronLoopback(cfg.Embeddings) {
		return "", nil
	}
	return credential, err
}

func keylessNemotronLoopback(e vector.EmbeddingsConfig) bool {
	return e.Model == embedlocal.Nemotron35Embed8BModel && e.APIKeyEnv == "" &&
		embeddingProviderName(e.Endpoint) == "local" && e == nemotronRecipe(e, e.Endpoint)
}
