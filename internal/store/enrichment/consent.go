package enrichment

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
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/providerconsent"
)

// EnsurePersonEnrichmentProfile inserts one immutable canonical policy or
// verifies that the row already stored under its fingerprint has the same
// immutable policy, updating provider_name when a configured provider is
// renamed.
func (s *Store) EnsurePersonEnrichmentProfile(
	ctx context.Context,
	profile personenrichment.ProviderProfile,
) (bool, error) {
	if err := profile.Validate(); err != nil {
		return false, err
	}
	var created bool
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		var err error
		created, err = s.ensurePersonEnrichmentProfileTx(ctx, tx, profile, true)
		return err
	})
	return created, err
}

// EnsurePersonEnrichmentProfiles inserts or verifies all configured profiles in
// one transaction. Existing profiles are updated before new ones are inserted
// so renaming a provider while reusing its old name for a new provider keeps
// their cost history separate.
func (s *Store) EnsurePersonEnrichmentProfiles(
	ctx context.Context,
	profiles []personenrichment.ProviderProfile,
) error {
	for _, profile := range profiles {
		if err := profile.Validate(); err != nil {
			return err
		}
	}
	if len(profiles) == 0 {
		return nil
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		existing := make(map[string]string, len(profiles))
		existingNames := make(map[string]struct{}, len(profiles))
		keptNames := make(map[string]struct{}, len(profiles))
		for _, profile := range profiles {
			storedName, err := verifyPersonEnrichmentProfileQuery(ctx, tx, profile, tx.SelectForUpdate())
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			existing[profile.Fingerprint] = storedName
			existingNames[storedName] = struct{}{}
			if storedName == profile.Name {
				keptNames[storedName] = struct{}{}
			}
		}
		for _, profile := range profiles {
			storedName, ok := existing[profile.Fingerprint]
			if !ok || storedName == profile.Name {
				continue
			}
			_, oldNameKept := keptNames[storedName]
			_, targetWasExisting := existingNames[profile.Name]
			if err := renamePersonEnrichmentProfileTx(ctx, tx, profile, storedName, !oldNameKept && !targetWasExisting); err != nil {
				return err
			}
		}
		for _, profile := range profiles {
			if _, ok := existing[profile.Fingerprint]; ok {
				continue
			}
			if _, err := s.ensurePersonEnrichmentProfileTx(ctx, tx, profile, false); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) ensurePersonEnrichmentProfileTx(
	ctx context.Context,
	tx dbcore.BoundTx,
	profile personenrichment.ProviderProfile,
	carryHistory bool,
) (bool, error) {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO person_enrichment_profiles
			(fingerprint, provider_name, provider_kind, provider_namespace,
			 endpoint, api_key_env, policy_json)
		VALUES (?, ?, ?, ?, ?, ?, `+s.db.JSONBindExpr()+`)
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
	storedName, err := verifyPersonEnrichmentProfileQuery(ctx, tx, profile, tx.SelectForUpdate())
	if err != nil {
		return false, err
	}
	if rows == 0 && storedName != profile.Name {
		if err := renamePersonEnrichmentProfileTx(ctx, tx, profile, storedName, carryHistory); err != nil {
			return false, err
		}
	}
	return rows == 1, nil
}

func renamePersonEnrichmentProfileTx(
	ctx context.Context,
	tx dbcore.BoundTx,
	profile personenrichment.ProviderProfile,
	storedName string,
	carryHistory bool,
) error {
	if carryHistory {
		var targetNameUsed bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM person_enrichment_profiles
				WHERE provider_name = ? AND fingerprint <> ?
			)`, profile.Name, profile.Fingerprint).Scan(&targetNameUsed); err != nil {
			return fmt.Errorf("check person enrichment profile target name: %w", err)
		}
		if !targetNameUsed {
			if _, err := tx.ExecContext(ctx, `
				UPDATE person_enrichment_profiles
				SET provider_name = ? WHERE provider_name = ?`,
				profile.Name, storedName,
			); err != nil {
				return fmt.Errorf("rename person enrichment profile history: %w", err)
			}
			return nil
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE person_enrichment_profiles
		SET provider_name = ? WHERE fingerprint = ?`,
		profile.Name, profile.Fingerprint,
	); err != nil {
		return fmt.Errorf("rename person enrichment profile: %w", err)
	}
	return nil
}

func verifyPersonEnrichmentProfileQuery(
	ctx context.Context,
	queryer dbcore.Querier,
	profile personenrichment.ProviderProfile,
	lock string,
) (string, error) {
	var fingerprint, name, kind, namespace, endpoint, apiKeyEnv, policyJSON string
	err := queryer.QueryRowContext(ctx, `
		SELECT fingerprint, provider_name, provider_kind, provider_namespace,
		       endpoint, api_key_env, CAST(policy_json AS TEXT)
		FROM person_enrichment_profiles WHERE fingerprint = ?`+lock, profile.Fingerprint).Scan(
		&fingerprint, &name, &kind, &namespace, &endpoint, &apiKeyEnv, &policyJSON,
	)
	if err != nil {
		return "", fmt.Errorf("read person enrichment profile: %w", err)
	}
	if fingerprint != profile.Fingerprint || kind != profile.Kind ||
		namespace != profile.ProviderNamespace || endpoint != profile.Endpoint ||
		apiKeyEnv != profile.APIKeyEnv || !dbcore.EqualJSON([]byte(policyJSON), profile.PolicyJSON) {
		return "", errors.New("person enrichment profile fingerprint already has different immutable policy")
	}
	return name, nil
}

// ResolveSavedPersonEnrichmentProfile resolves a configured provider's profile
// and, without writing, rejects one that conflicts with its saved row.
func (s *Store) ResolveSavedPersonEnrichmentProfile(ctx context.Context, provider personenrichment.ProviderConfig, catalog personfacts.Catalog) (personenrichment.ProviderProfile, error) {
	profile, err := s.ResolvePersonEnrichmentProfile(ctx, provider, catalog)
	if err != nil {
		return profile, err
	}
	if _, err := verifyPersonEnrichmentProfileQuery(ctx, s.db, profile, ""); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return profile, err
	}
	return profile, nil
}

// ResolveEnabledEnrichmentProfiles checks the enabled providers against their
// saved rows. See personenrichment.ResolveEnabledProfiles.
func (s *Store) ResolveEnabledEnrichmentProfiles(ctx context.Context, providers []personenrichment.ProviderConfig, catalog personfacts.Catalog, updated *personenrichment.ProviderConfig) (map[string]personenrichment.ProviderProfile, error) {
	return personenrichment.ResolveEnabledProfiles(providers, updated, func(provider personenrichment.ProviderConfig) (personenrichment.ProviderProfile, error) {
		return s.ResolveSavedPersonEnrichmentProfile(ctx, provider, catalog)
	})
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
		profile, err := ledger.LoadProfile(ctx, s.db, fingerprint, "")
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
) (*providerconsent.Record, bool, error) {
	actor, err := providerconsent.ValidateInput(providerconsent.PersonEnrichment, fingerprint, actor)
	if err != nil {
		return nil, false, err
	}
	const maxAttempts = 5
	for range maxAttempts {
		consent, created, grantErr := s.grantPersonEnrichmentConsentOnce(ctx, fingerprint, actor)
		if grantErr == nil {
			return consent, created, nil
		}
		if !errors.Is(grantErr, providerconsent.ErrChangedConcurrent) &&
			!s.owner.IsBusyError(grantErr) {
			return nil, false, grantErr
		}
	}
	return nil, false, fmt.Errorf(
		"grant person enrichment consent: gave up after %d contention retries", maxAttempts)
}

func (s *Store) grantPersonEnrichmentConsentOnce(
	ctx context.Context, fingerprint, actor string,
) (*providerconsent.Record, bool, error) {
	var consent *providerconsent.Record
	created := false
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		profileExists, err := providerconsent.ProfileExists(ctx, tx, providerconsent.PersonEnrichment, fingerprint)
		if err != nil {
			return fmt.Errorf("check person enrichment profile: %w", err)
		}
		if !profileExists {
			return errors.New("person enrichment consent profile does not exist")
		}
		consent, created, err = providerconsent.GrantOnce(ctx, tx, providerconsent.PersonEnrichment, fingerprint, actor)
		if err == nil && created {
			generation := "consent:" + strconv.FormatInt(consent.ID, 10)
			dueAt := s.runtime.Now()
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO person_enrichment_work
					(person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at)
				SELECT pt.person_id, ?, 1, ?, ? FROM person_tracking pt WHERE 1 = 1`+
				ledger.WorkConflictClause,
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
	actor, err := providerconsent.ValidateInput(providerconsent.PersonEnrichment, fingerprint, actor)
	if err != nil {
		return false, err
	}
	var changed bool
	err = s.owner.RetryContended(ctx, "revoke person enrichment consent", func() error {
		var err error
		changed, err = s.revokePersonEnrichmentConsentOnce(ctx, fingerprint, actor)
		return err
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

func (s *Store) revokePersonEnrichmentConsentOnce(
	ctx context.Context, fingerprint, actor string,
) (bool, error) {
	changed := false
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		var err error
		changed, err = s.revokePersonEnrichmentConsentTx(ctx, tx, fingerprint, actor)
		return err
	})
	return changed, err
}

func (s *Store) revokePersonEnrichmentConsentTx(
	ctx context.Context, tx dbcore.BoundTx, fingerprint, actor string,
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
	if s.runtime.Hooks.Tx != nil {
		s.runtime.Hooks.Tx("revoke_affected_people_snapshotted")
	}
	for _, personID := range personIDs {
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("revoke_before_person_lock")
		}
		if _, err := ledger.LockPerson(ctx, tx, personID); err != nil {
			return false, err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("revoke_person_locked")
		}
	}
	revoked, err := providerconsent.Revoke(ctx, tx, providerconsent.PersonEnrichment, fingerprint, actor)
	if err != nil || !revoked {
		return false, err
	}
	if s.runtime.Hooks.Tx != nil {
		s.runtime.Hooks.Tx("revoke_authority_removed")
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
	var revoked int64
	err := s.owner.RetryContended(ctx, "revoke all person enrichment consents", func() error {
		var err error
		revoked, err = s.revokeAllPersonEnrichmentConsentsOnce(ctx, actor)
		return err
	})
	if err != nil {
		return 0, err
	}
	return revoked, nil
}

func (s *Store) revokeAllPersonEnrichmentConsentsOnce(
	ctx context.Context, actor string,
) (int64, error) {
	var revoked int64
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		fingerprints, err := providerconsent.ActiveFingerprints(ctx, tx, providerconsent.PersonEnrichment)
		if err != nil {
			return err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("revoke_all_consents_snapshotted")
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
func (s *Store) PersonEnrichmentConsentStatus(ctx context.Context, fingerprint string) (*providerconsent.Status, error) {
	return providerconsent.ReadStatus(ctx, s.db, providerconsent.PersonEnrichment, fingerprint)
}

// HasActivePersonEnrichmentConsent is the narrow exact-purpose egress gate.
func (s *Store) HasActivePersonEnrichmentConsent(ctx context.Context, fingerprint string) (bool, error) {
	return providerconsent.HasActive(ctx, s.db, providerconsent.PersonEnrichment, fingerprint)
}

func (s *Store) ResolvePersonEnrichmentProfile(ctx context.Context, provider personenrichment.ProviderConfig, catalog personfacts.Catalog) (personenrichment.ProviderProfile, error) {
	profile, err := provider.Profile(catalog)
	if err != nil || profile.Kind != personenrichment.ProviderExa || profile.Mode != "people" {
		return profile, err
	}
	active, err := s.activeEnrichmentProfilesForKind(ctx, profile.Kind, provider.Name)
	if err != nil {
		return profile, err
	}
	return provider.ConsentedProfile(profile, active), nil
}

func (s *Store) activeEnrichmentProfiles(ctx context.Context, name string) ([]personenrichment.ProviderProfile, error) {
	return s.loadActiveEnrichmentProfiles(
		ctx,
		`SELECT p.fingerprint FROM person_enrichment_profiles p JOIN `+
			providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+
			` c ON c.fingerprint=p.fingerprint WHERE p.provider_name=? ORDER BY c.id DESC`,
		name,
	)
}

func (s *Store) activeEnrichmentProfilesForKind(ctx context.Context, kind, preferredName string) ([]personenrichment.ProviderProfile, error) {
	return s.loadActiveEnrichmentProfiles(
		ctx,
		`SELECT p.fingerprint FROM person_enrichment_profiles p JOIN `+
			providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+
			` c ON c.fingerprint=p.fingerprint WHERE p.provider_kind=?
			ORDER BY CASE WHEN p.provider_name=? THEN 0 ELSE 1 END, c.id DESC`,
		kind, preferredName,
	)
}

func (s *Store) loadActiveEnrichmentProfiles(ctx context.Context, query string, args ...any) ([]personenrichment.ProviderProfile, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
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
	CostEstimated     bool  `json:"cost_estimated,omitzero"`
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
			state.Notice += "Needs consent. Restart msgvault after running: msgvault person enrichment consent " + profile.Fingerprint
		}
	}
	return state, nil
}

func (s *Store) enrichmentUsage(ctx context.Context, state *PersonEnrichmentProviderState) error {
	now := s.runtime.Now().UTC()
	usageName := state.Name
	var storedName string
	if err := s.db.QueryRowContext(ctx,
		`SELECT provider_name FROM person_enrichment_profiles WHERE fingerprint = ?`,
		state.Fingerprint,
	).Scan(&storedName); err == nil && storedName != "" {
		usageName = storedName
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN utc_day=? THEN requests_started ELSE 0 END),0),
 (SELECT COALESCE(SUM(d.cost_charged_usd_micros),0)
 FROM person_enrichment_day_counters d JOIN person_enrichment_profiles p ON p.fingerprint=d.profile_fingerprint
 WHERE p.provider_name=?),
 EXISTS (SELECT 1 FROM person_enrichment_day_counters d JOIN person_enrichment_profiles p ON p.fingerprint=d.profile_fingerprint
 WHERE p.provider_name=? AND p.provider_kind=? AND d.cost_charged_usd_micros>0)
 OR EXISTS (SELECT 1 FROM person_enrichment_attempts a JOIN person_enrichment_profiles p ON p.fingerprint=a.profile_fingerprint
 WHERE p.provider_name=? AND p.provider_kind=? AND a.actual_cost_usd_micros IS NOT NULL AND a.adapter_version IS NOT NULL),
 (SELECT COUNT(*) FROM person_enrichment_work w WHERE w.profile_fingerprint=? AND
 (w.trigger_mask<>8 OR w.active_attempt_id IS NOT NULL OR w.due_at<=? OR (w.due_at=? AND EXISTS (SELECT 1 FROM person_enrichment_day_counters c WHERE c.profile_fingerprint=w.profile_fingerprint AND c.utc_day=? AND c.requests_started>=?))))
 FROM person_enrichment_day_counters WHERE profile_fingerprint=?`, now.Format(time.DateOnly), usageName, usageName, personenrichment.ProviderExa, usageName, personenrichment.ProviderExa, state.Fingerprint, now, now.Truncate(24*time.Hour).Add(24*time.Hour), now.Format(time.DateOnly), state.MaxRequestsPerDay, state.Fingerprint).Scan(&state.RequestsToday, &state.CostUSDMicros, &state.CostEstimated, &state.Waiting)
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
