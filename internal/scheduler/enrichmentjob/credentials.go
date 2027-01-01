package enrichmentjob

import (
	"context"
	"errors"
	"fmt"
	"os"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store/enrichment"
)

func ProviderLookup(
	cfg *config.Config,
) personenrichment.ProviderCredentialLookup {
	return providerLookup(cfg, os.LookupEnv)
}

func providerLookup(cfg *config.Config, lookup personenrichment.CredentialLookup) personenrichment.ProviderCredentialLookup {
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
			credentialEndpoint, profile.APIKeyEnv, lookup,
		)
		return credential, state.Configured, err
	}
}

func resolvePersonEnrichmentSuppression(cfg *config.Config, lookup personenrichment.CredentialLookup) (string, error) {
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
		value, ok := lookup(cfg.People.Enrichment.SuppressionKeyEnv)
		if ok && value != "" {
			return value, nil
		}
	}
	return "", errors.New("person enrichment suppression key is unavailable")
}

func EnvironmentLookup(cfg *config.Config) personenrichment.CredentialLookup {
	return environmentLookup(cfg, os.LookupEnv)
}

func environmentLookup(cfg *config.Config, lookup personenrichment.CredentialLookup) personenrichment.CredentialLookup {
	return func(name string) (string, bool) {
		if name != providercredentials.StoredSuppressionEnvironment && (cfg == nil || name == "" || name != cfg.People.Enrichment.SuppressionKeyEnv) {
			return lookup(name)
		}
		value, err := resolvePersonEnrichmentSuppression(cfg, lookup)
		return value, err == nil && value != ""
	}
}

func LoadSuppressionHasher(
	ctx context.Context, st *enrichment.Store, config personenrichment.Config,
	lookup personenrichment.CredentialLookup,
) (*personenrichment.SuppressionHasher, error) {
	key, ok := lookup(config.SuppressionKeyEnv)
	if !ok || key == "" {
		return nil, fmt.Errorf("person enrichment suppression key environment %q is not set", config.SuppressionKeyEnv)
	}
	keyBytes := []byte(key)
	hasher, err := personenrichment.NewSuppressionHasher(keyBytes)
	clear(keyBytes)
	if err != nil {
		return nil, err
	}
	configuredKeyID, err := hasher.KeyID()
	if err != nil {
		return nil, err
	}
	keyIDs, err := st.ListPersonEnrichmentSuppressionKeyIDsContext(ctx)
	if err != nil {
		return nil, err
	}
	for _, keyID := range keyIDs {
		if keyID != configuredKeyID {
			return nil, personenrichment.ErrSuppressionKeyMismatch
		}
	}
	return hasher, nil
}

func CredentialsForConfig(cfg *config.Config) Credentials {
	return CredentialsForRequest(cfg, os.LookupEnv)
}

func CredentialsForRequest(cfg *config.Config, lookup personenrichment.CredentialLookup) Credentials {
	return Credentials{Suppression: environmentLookup(cfg, lookup), Provider: providerLookup(cfg, lookup)}
}
