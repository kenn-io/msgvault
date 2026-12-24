package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
)

// EnsurePersonEnrichmentProfile inserts one immutable canonical policy or
// verifies that the row already stored under its fingerprint is identical.
func (s *Store) EnsurePersonEnrichmentProfile(
	ctx context.Context,
	profile personenrichment.ProviderProfile,
) (bool, error) {
	if err := profile.Validate(); err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, `
		INSERT INTO person_enrichment_profiles
			(fingerprint, provider_name, provider_kind, provider_namespace,
			 endpoint, api_key_env, policy_json)
		VALUES (?, ?, ?, ?, ?, ?, `+s.dialect.JSONBindExpr()+`)
		ON CONFLICT (fingerprint) DO NOTHING`,
		profile.Fingerprint, profile.Name, profile.Kind, profile.ProviderNamespace,
		profile.Endpoint, profile.APIKeyEnv, string(profile.PolicyJSON),
	)
	if err != nil {
		return false, fmt.Errorf("insert person enrichment profile: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("read person enrichment profile insert result: %w", err)
	}
	if err := s.verifyPersonEnrichmentProfile(ctx, profile); err != nil {
		return false, err
	}
	return rows == 1, nil
}

func (s *Store) verifyPersonEnrichmentProfile(
	ctx context.Context,
	profile personenrichment.ProviderProfile,
) error {
	var fingerprint, name, kind, namespace, endpoint, apiKeyEnv, policyJSON string
	err := s.db.QueryRowContext(ctx, `
		SELECT fingerprint, provider_name, provider_kind, provider_namespace,
		       endpoint, api_key_env, CAST(policy_json AS TEXT)
		FROM person_enrichment_profiles WHERE fingerprint = ?`, profile.Fingerprint).Scan(
		&fingerprint, &name, &kind, &namespace, &endpoint, &apiKeyEnv, &policyJSON,
	)
	if err != nil {
		return fmt.Errorf("read person enrichment profile: %w", err)
	}
	if fingerprint != profile.Fingerprint || name != profile.Name || kind != profile.Kind ||
		namespace != profile.ProviderNamespace || endpoint != profile.Endpoint ||
		apiKeyEnv != profile.APIKeyEnv || !equalJSON([]byte(policyJSON), profile.PolicyJSON) {
		return savedEnrichmentProfileMismatch(name, profile.Name)
	}
	return nil
}

func savedEnrichmentProfileMismatch(stored, configured string) error {
	if stored != configured {
		return fmt.Errorf("this provider was saved as %q and can't be renamed; change its name back to %q in config.toml", stored, stored)
	}
	return errors.New("person enrichment profile fingerprint already has different immutable policy")
}

// ResolveSavedPersonEnrichmentProfile resolves a configured provider's profile
// and, without writing, rejects one that conflicts with its saved row.
func (s *Store) ResolveSavedPersonEnrichmentProfile(ctx context.Context, provider personenrichment.ProviderConfig, catalog personfacts.Catalog) (personenrichment.ProviderProfile, error) {
	profile, err := s.ResolvePersonEnrichmentProfile(ctx, provider, catalog)
	if err != nil {
		return profile, err
	}
	if err := s.verifyPersonEnrichmentProfile(ctx, profile); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return profile, err
	}
	return profile, nil
}

// ResolveEnabledEnrichmentProfiles checks all providers at startup. When saving
// one provider, check it first and allow unrelated settings to be repaired later.
func (s *Store) ResolveEnabledEnrichmentProfiles(ctx context.Context, providers []personenrichment.ProviderConfig, catalog personfacts.Catalog, updated *personenrichment.ProviderConfig) (map[string]personenrichment.ProviderProfile, error) {
	profiles := make(map[string]personenrichment.ProviderProfile)
	names := make(map[string]string)
	if updated != nil {
		providers = append([]personenrichment.ProviderConfig{*updated}, providers...)
	}
	for i, provider := range providers {
		if !provider.Enabled || (updated != nil && i > 0 && provider.Name == updated.Name) {
			continue
		}
		profile, err := s.ResolveSavedPersonEnrichmentProfile(ctx, provider, catalog)
		if err != nil {
			if updated != nil && i > 0 {
				continue
			}
			return nil, fmt.Errorf("provider %q: %w", provider.Name, err)
		}
		if name, ok := names[profile.Fingerprint]; ok {
			return nil, fmt.Errorf("providers %q and %q have the same settings; enable only one", name, provider.Name)
		}
		if updated == nil || i == 0 {
			names[profile.Fingerprint] = provider.Name
		}
		profiles[provider.Name] = profile
	}
	return profiles, nil
}

// ListPersonEnrichmentProfilesContext returns immutable policies in stable
// fingerprint order. Profiles contain configuration metadata but no credential
// values.
func (s *Store) ListPersonEnrichmentProfilesContext(
	ctx context.Context,
) ([]personenrichment.ProviderProfile, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT fingerprint FROM person_enrichment_profiles ORDER BY fingerprint`)
	if err != nil {
		return nil, fmt.Errorf("list person enrichment profiles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	fingerprints := make([]string, 0)
	for rows.Next() {
		var fingerprint string
		if err := rows.Scan(&fingerprint); err != nil {
			return nil, fmt.Errorf("read person enrichment profile fingerprint: %w", err)
		}
		fingerprints = append(fingerprints, fingerprint)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person enrichment profiles: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close person enrichment profiles: %w", err)
	}
	profiles := make([]personenrichment.ProviderProfile, 0, len(fingerprints))
	for _, fingerprint := range fingerprints {
		profile, err := s.loadPersonEnrichmentProfile(ctx, s.db, fingerprint, false)
		if err != nil {
			return nil, fmt.Errorf("load person enrichment profile %q: %w", fingerprint, err)
		}
		profiles = append(profiles, profile)
	}
	return profiles, nil
}

// GrantPersonEnrichmentConsent grants one exact existing profile. An already
// active grant is returned as an idempotent success.
func (s *Store) GrantPersonEnrichmentConsent(
	ctx context.Context,
	fingerprint, actor string,
) (*ProviderConsent, bool, error) {
	actor, err := validateConsentInput(ConsentPersonEnrichment, fingerprint, actor)
	if err != nil {
		return nil, false, err
	}
	const maxAttempts = 5
	for range maxAttempts {
		consent, created, grantErr := s.grantPersonEnrichmentConsentOnce(ctx, fingerprint, actor)
		if grantErr == nil {
			return consent, created, nil
		}
		if !errors.Is(grantErr, errConsentChangedConcurrent) &&
			!s.dialect.IsBusyError(grantErr) {
			return nil, false, grantErr
		}
	}
	return nil, false, fmt.Errorf(
		"grant person enrichment consent: gave up after %d contention retries", maxAttempts)
}

func (s *Store) grantPersonEnrichmentConsentOnce(
	ctx context.Context, fingerprint, actor string,
) (*ProviderConsent, bool, error) {
	var consent *ProviderConsent
	created := false
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockPersonEnrichmentAuthorityMutationTx(ctx, tx); err != nil {
			return err
		}
		profileExists, err := consentProfileExists(ctx, tx, ConsentPersonEnrichment, fingerprint)
		if err != nil {
			return fmt.Errorf("check person enrichment profile: %w", err)
		}
		if !profileExists {
			return errors.New("person enrichment consent profile does not exist")
		}
		consent, created, err = grantConsentOnce(ctx, tx, ConsentPersonEnrichment, fingerprint, actor)
		if err == nil && created {
			generation := "consent:" + strconv.FormatInt(consent.ID, 10)
			dueAt := s.personEnrichmentTime()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO person_enrichment_work
					(person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at)
				SELECT pt.person_id, ?, 1, ?, ? FROM person_tracking pt WHERE 1 = 1`+
				personEnrichmentWorkConflictClause,
				fingerprint, generation, dueAt); err != nil {
				return fmt.Errorf("publish person enrichment consent work: %w", err)
			}
		}
		return err
	})
	return consent, created, err
}

// RevokePersonEnrichmentConsent stamps the current exact grant. Missing or
// already-revoked consent is an idempotent no-op.
func (s *Store) RevokePersonEnrichmentConsent(
	ctx context.Context,
	fingerprint, actor string,
) (bool, error) {
	actor, err := validateConsentInput(ConsentPersonEnrichment, fingerprint, actor)
	if err != nil {
		return false, err
	}
	changed, err := retryContendedWrite(ctx, s, "revoke person enrichment consent", func() (*bool, error) {
		result, revokeErr := s.revokePersonEnrichmentConsentOnce(ctx, fingerprint, actor)
		return &result, revokeErr
	})
	if err != nil {
		return false, err
	}
	return *changed, nil
}

func (s *Store) revokePersonEnrichmentConsentOnce(
	ctx context.Context, fingerprint, actor string,
) (bool, error) {
	changed := false
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockPersonEnrichmentAuthorityMutationTx(ctx, tx); err != nil {
			return err
		}
		var err error
		changed, err = s.revokePersonEnrichmentConsentTx(ctx, tx, fingerprint, actor)
		return err
	})
	return changed, err
}

func (s *Store) revokePersonEnrichmentConsentTx(
	ctx context.Context, tx *loggedTx, fingerprint, actor string,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT p.id FROM persons p
			WHERE EXISTS (SELECT 1 FROM person_tracking pt WHERE pt.person_id = p.id)
			   OR EXISTS (SELECT 1 FROM person_enrichment_work w
			              WHERE w.person_id = p.id AND w.profile_fingerprint = ?)
			ORDER BY p.id`, fingerprint)
	if err != nil {
		return false, fmt.Errorf("list people affected by person enrichment consent revocation: %w", err)
	}
	personIDs := make([]int64, 0)
	for rows.Next() {
		var personID int64
		if err := rows.Scan(&personID); err != nil {
			_ = rows.Close()
			return false, fmt.Errorf("read person affected by person enrichment consent revocation: %w", err)
		}
		personIDs = append(personIDs, personID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, fmt.Errorf("iterate people affected by person enrichment consent revocation: %w", err)
	}
	if err := rows.Close(); err != nil {
		return false, fmt.Errorf("close people affected by person enrichment consent revocation: %w", err)
	}
	if s.personEnrichmentTxBarrier != nil {
		s.personEnrichmentTxBarrier("revoke_affected_people_snapshotted")
	}
	for _, personID := range personIDs {
		if s.personEnrichmentTxBarrier != nil {
			s.personEnrichmentTxBarrier("revoke_before_person_lock")
		}
		if _, err := lockPersonEnrichmentPersonTx(ctx, tx, s.dialect, personID); err != nil {
			return false, err
		}
		if s.personEnrichmentTxBarrier != nil {
			s.personEnrichmentTxBarrier("revoke_person_locked")
		}
	}
	revoked, err := revokeConsent(ctx, tx, ConsentPersonEnrichment, fingerprint, actor)
	if err != nil || !revoked {
		return false, err
	}
	if s.personEnrichmentTxBarrier != nil {
		s.personEnrichmentTxBarrier("revoke_authority_removed")
	}
	for _, personID := range personIDs {
		if err := s.cancelPersonEnrichmentTx(ctx, tx, personID, fingerprint); err != nil {
			return false, err
		}
	}
	return true, nil
}

// RevokeAllPersonEnrichmentConsents revokes each currently active exact
// policy through the same cancellation path as an individual revocation.
func (s *Store) RevokeAllPersonEnrichmentConsents(ctx context.Context, actor string) (int64, error) {
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return 0, errors.New("person enrichment consent actor is required")
	}
	revoked, err := retryContendedWrite(ctx, s, "revoke all person enrichment consents", func() (*int64, error) {
		count, revokeErr := s.revokeAllPersonEnrichmentConsentsOnce(ctx, actor)
		return &count, revokeErr
	})
	if err != nil {
		return 0, err
	}
	return *revoked, nil
}

func (s *Store) revokeAllPersonEnrichmentConsentsOnce(
	ctx context.Context, actor string,
) (int64, error) {
	var revoked int64
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockPersonEnrichmentAuthorityMutationTx(ctx, tx); err != nil {
			return err
		}
		fingerprints, err := activeConsentFingerprints(ctx, tx, ConsentPersonEnrichment)
		if err != nil {
			return err
		}
		if s.personEnrichmentTxBarrier != nil {
			s.personEnrichmentTxBarrier("revoke_all_consents_snapshotted")
		}
		for _, fingerprint := range fingerprints {
			changed, err := s.revokePersonEnrichmentConsentTx(ctx, tx, fingerprint, actor)
			if err != nil {
				return err
			}
			if changed {
				revoked++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return revoked, nil
}

// PersonEnrichmentConsentStatus reports exact current and historical state.
func (s *Store) PersonEnrichmentConsentStatus(ctx context.Context, fingerprint string) (*ProviderConsentStatus, error) {
	return consentStatus(ctx, s.db, ConsentPersonEnrichment, fingerprint)
}

// HasActivePersonEnrichmentConsent is the narrow exact-purpose egress gate.
func (s *Store) HasActivePersonEnrichmentConsent(ctx context.Context, fingerprint string) (bool, error) {
	return s.hasActiveConsent(ctx, ConsentPersonEnrichment, fingerprint)
}

func validPersonEnrichmentProviderNamespace(namespace, kind string) bool {
	prefix, fingerprint, ok := strings.Cut(namespace, ":")
	return ok && prefix == kind && validLowerSHA256(fingerprint)
}

func (s *Store) ResolvePersonEnrichmentProfile(ctx context.Context, provider personenrichment.ProviderConfig, catalog personfacts.Catalog) (personenrichment.ProviderProfile, error) {
	profile, err := provider.Profile(catalog)
	if err != nil || profile.Kind != personenrichment.ProviderExa || profile.Mode != "people" {
		return profile, err
	}
	active, err := s.activeEnrichmentProfiles(ctx, provider.Name)
	if err != nil {
		return profile, err
	}
	for _, old := range active {
		if old.Fingerprint == profile.Fingerprint {
			return profile, nil
		}
		if len(old.Targets) != len(profile.Targets) {
			continue
		}
		match := true
		for i, target := range old.Targets {
			if !profile.MatchesTarget(target, profile.Targets[i]) {
				match = false
				break
			}
		}
		if match {
			restored, err := provider.Profile(personfacts.Catalog{Targets: old.Targets})
			if err == nil && restored.Fingerprint == old.Fingerprint {
				return old, nil
			}
		}
	}
	return profile, nil
}

func (s *Store) activeEnrichmentProfiles(ctx context.Context, name string) ([]personenrichment.ProviderProfile, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.fingerprint FROM person_enrichment_profiles p JOIN `+activeConsentsSQL(ConsentPersonEnrichment)+` c ON c.fingerprint=p.fingerprint WHERE p.provider_name=? ORDER BY c.id DESC`, name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var profiles []personenrichment.ProviderProfile
	for _, id := range ids {
		profile, err := s.LoadProviderProfile(ctx, id)
		if err != nil {
			return nil, err
		}
		profiles = append(profiles, profile)
	}
	return profiles, nil
}

type PersonEnrichmentProviderState struct {
	RequestsToday     int64 `json:"requests_today"`
	MaxRequestsPerDay int64 `json:"max_requests_per_day"`
	CostUSDMicros     int64 `json:"cost_usd_micros"`
	Waiting           int64 `json:"waiting"`
	Paused            bool  `json:"paused"`

	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	Consent     bool   `json:"consent"`
	Notice      string `json:"notice,omitempty"`
}

func (s *Store) PersonEnrichmentProviderStateContext(ctx context.Context, profile personenrichment.ProviderProfile) (PersonEnrichmentProviderState, error) {
	state := PersonEnrichmentProviderState{Name: profile.Name}
	state.Fingerprint = profile.Fingerprint
	status, err := s.PersonEnrichmentConsentStatus(ctx, profile.Fingerprint)
	if err != nil {
		return state, err
	}
	state.Consent = status.Active
	state.MaxRequestsPerDay = profile.MaxRequestsPerDay
	if err := s.enrichmentUsage(ctx, &state); err != nil {
		return state, err
	}
	if !status.Active {
		if state.Notice != "" {
			state.Notice += " "
		}
		prior, err := s.activeEnrichmentProfiles(ctx, profile.Name)
		if err != nil {
			return state, err
		}
		if len(prior) > 0 {
			for _, target := range profile.Targets {
				for _, old := range prior[0].Targets {
					if old.Key == target.Key && old.Description != target.Description {
						state.Notice += "The description of the field " + strconv.Quote(target.Slug) + " changed. "
						break
					}
				}
			}
		}
		if !status.ProfileExists {
			state.Notice += "Restart msgvault with enrichment on, then give this provider consent."
		} else {
			state.Notice += "Needs consent. Run: msgvault person enrichment consent " + profile.Fingerprint
		}
	}
	return state, nil
}

func (s *Store) enrichmentUsage(ctx context.Context, state *PersonEnrichmentProviderState) error {
	now := s.personEnrichmentTime().UTC()
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN utc_day=? THEN requests_started ELSE 0 END),0),
 (SELECT COALESCE(SUM(d.cost_charged_usd_micros),0)
 FROM person_enrichment_day_counters d JOIN person_enrichment_profiles p ON p.fingerprint=d.profile_fingerprint
 WHERE p.provider_name=?),
 (SELECT COUNT(*) FROM person_enrichment_work w WHERE w.profile_fingerprint=? AND
 (w.trigger_mask<>8 OR w.active_attempt_id IS NOT NULL OR w.due_at<=? OR (w.due_at=? AND EXISTS (SELECT 1 FROM person_enrichment_day_counters c WHERE c.profile_fingerprint=w.profile_fingerprint AND c.utc_day=? AND c.requests_started>=?))))
 FROM person_enrichment_day_counters WHERE profile_fingerprint=?`, now.Format(time.DateOnly), state.Name, state.Fingerprint, now, now.Truncate(24*time.Hour).Add(24*time.Hour), now.Format(time.DateOnly), state.MaxRequestsPerDay, state.Fingerprint).Scan(&state.RequestsToday, &state.CostUSDMicros, &state.Waiting)
	if err != nil {
		return err
	}
	class, err := s.EnrichmentPauseReason(ctx, state.Fingerprint, now.Add(-time.Hour))
	if err != nil {
		return err
	}
	switch class {
	case personenrichment.FailureCredentialRejected:
		state.Paused = true
		state.Notice = "The provider refused the API key."
	case personenrichment.FailurePaymentRequired:
		state.Paused = true
		state.Notice = "The provider account is out of credit."
	case personenrichment.FailurePolicy, personenrichment.FailureProfileUnavailable, personenrichment.FailureSuppressed,
		personenrichment.FailureRateLimited, personenrichment.FailureTransient, personenrichment.FailureInvalidOutput,
		personenrichment.FailureIdentityRejected, personenrichment.FailureTerminal, personenrichment.FailureUncertainStart:
		// These failures don't pause the provider.
	}
	if state.Paused {
		state.Notice += " Scheduled lookups retry after an hour. Run one person to retry now."
	} else if state.RequestsToday >= state.MaxRequestsPerDay {
		state.Notice = "Today's request limit is used up. Lookups resume after 00:00 UTC."
	}
	return nil
}
