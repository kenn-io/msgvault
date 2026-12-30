package ledger

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

var ErrResultEnvelopeChanged = errors.New("person enrichment result envelope changed")

type StoredPolicy struct {
	Kind                            string                             `json:"kind"`
	ProviderNamespace               string                             `json:"provider_namespace"`
	CatalogFingerprint              string                             `json:"catalog_fingerprint"`
	Endpoint                        string                             `json:"endpoint"`
	PollEndpoint                    string                             `json:"poll_endpoint"`
	APIKeyEnv                       string                             `json:"api_key_env"`
	Mode                            string                             `json:"mode"`
	Tier                            string                             `json:"tier"`
	NumResults                      int                                `json:"num_results"`
	AllowedIdentifiers              []personenrichment.IdentifierClass `json:"allowed_identifiers"`
	Targets                         []personfacts.TargetDescriptor     `json:"targets"`
	AllowSensitiveTargets           bool                               `json:"allow_sensitive_targets"`
	RetentionPosture                string                             `json:"retention_posture"`
	TrainingPosture                 string                             `json:"training_posture"`
	RefreshInterval                 int64                              `json:"refresh_interval"`
	MaxRequestsPerRun               int64                              `json:"max_requests_per_run"`
	MaxRequestsPerDay               int64                              `json:"max_requests_per_day"`
	MaxCostUSDMicrosPerPersonPerDay int64                              `json:"max_cost_usd_micros_per_person_per_day"`
	MaxCostUSDMicrosPerRun          int64                              `json:"max_cost_usd_micros_per_run"`
	MaxCostUSDMicrosPerDay          int64                              `json:"max_cost_usd_micros_per_day"`
}

func LoadProfile(
	ctx context.Context, queryer dbcore.Querier, fingerprint, lock string,
) (personenrichment.ProviderProfile, error) {
	var storedFingerprint, name, kind, namespace, endpoint, apiKeyEnv, policyJSON string
	query := `SELECT fingerprint, provider_name, provider_kind, provider_namespace,
		endpoint, api_key_env, CAST(policy_json AS TEXT)
		FROM person_enrichment_profiles WHERE fingerprint = ?`
	query += lock
	if err := queryer.QueryRowContext(ctx, query, fingerprint).Scan(
		&storedFingerprint, &name, &kind, &namespace, &endpoint, &apiKeyEnv, &policyJSON); err != nil {
		return personenrichment.ProviderProfile{}, fmt.Errorf("load person enrichment profile: %w", err)
	}
	var policy StoredPolicy
	if err := json.Unmarshal([]byte(policyJSON), &policy); err != nil {
		return personenrichment.ProviderProfile{}, fmt.Errorf("decode person enrichment profile: %w", err)
	}
	targetKeys := make([]string, len(policy.Targets))
	for i := range policy.Targets {
		targetKeys[i] = policy.Targets[i].Key
	}
	profile, err := (personenrichment.ProviderConfig{
		Name: name, Kind: policy.Kind, Enabled: true,
		Endpoint: policy.Endpoint, PollEndpoint: policy.PollEndpoint, APIKeyEnv: policy.APIKeyEnv,
		Mode: policy.Mode, Tier: policy.Tier, NumResults: policy.NumResults,
		AllowedIdentifiers: slices.Clone(policy.AllowedIdentifiers), TargetKeys: targetKeys,
		AllowSensitiveTargets: policy.AllowSensitiveTargets,
		RetentionPosture:      policy.RetentionPosture, TrainingPosture: policy.TrainingPosture,
		RefreshInterval: time.Duration(policy.RefreshInterval), RequestTimeout: time.Second,
		PollInterval: time.Second, MaxJobAge: time.Second,
		MaxRequestsPerRun: policy.MaxRequestsPerRun, MaxRequestsPerDay: policy.MaxRequestsPerDay,
		MaxCostUSDMicrosPerPersonPerDay: policy.MaxCostUSDMicrosPerPersonPerDay,
		MaxCostUSDMicrosPerRun:          policy.MaxCostUSDMicrosPerRun,
		MaxCostUSDMicrosPerDay:          policy.MaxCostUSDMicrosPerDay,
	}).Profile(personfacts.Catalog{Targets: policy.Targets})
	if err != nil {
		return personenrichment.ProviderProfile{}, fmt.Errorf("reconstruct person enrichment profile: %w", err)
	}
	if storedFingerprint != profile.Fingerprint || kind != profile.Kind ||
		namespace != profile.ProviderNamespace || endpoint != profile.Endpoint ||
		apiKeyEnv != profile.APIKeyEnv || !dbcore.EqualJSON([]byte(policyJSON), profile.PolicyJSON) {
		return personenrichment.ProviderProfile{}, fmt.Errorf(
			"%w: stored profile policy", ErrResultEnvelopeChanged)
	}
	return profile, nil
}
