package enrichment

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

// PersonEnrichmentSuppressionFilter bounds and scopes audit listings.
type PersonEnrichmentSuppressionFilter struct {
	ProviderNamespace    string
	IdentifierClass      personenrichment.SuppressionIdentifierClass
	NormalizationVersion string
	KeyID                string
	Limit                int
}

// PersonEnrichmentSuppression is a redacted audit view. It never returns the
// full digest or any recoverable identifier.
type PersonEnrichmentSuppression struct {
	ProviderNamespace    string                                      `json:"provider_namespace"`
	IdentifierClass      personenrichment.SuppressionIdentifierClass `json:"identifier_class"`
	NormalizationVersion string                                      `json:"normalization_version"`
	KeyID                string                                      `json:"key_id"`
	DigestPrefix         string                                      `json:"digest_prefix"`
	Reason               ledger.SuppressionReason                    `json:"reason"`
	Actor                string                                      `json:"actor"`
	CreatedAt            time.Time                                   `json:"created_at"`
}

const personEnrichmentDigestPrefixBytes = 6

// InsertPersonEnrichmentSuppressionsForConfiguredKeyContext verifies the
// caller's exact configured key against every durable suppression key and
// inserts in the same serialized transaction. This closes the empty-ledger and
// concurrent check/insert windows at service boundaries that own the key.
func (s *Store) InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
	ctx context.Context,
	configuredKeyID string,
	inputs []ledger.SuppressionInput,
) error {
	return s.insertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		ctx, 0, 0, configuredKeyID, inputs)
}

// InsertPersonEnrichmentSuppressionsForPersonRevisionContext inserts a
// person-wide identifier snapshot only if it still describes the locked
// person revision.
func (s *Store) InsertPersonEnrichmentSuppressionsForPersonRevisionContext(
	ctx context.Context,
	personID, expectedRevision int64,
	configuredKeyID string,
	inputs []ledger.SuppressionInput,
) error {
	if personID <= 0 || expectedRevision <= 0 {
		return errors.New("person enrichment suppression snapshot is invalid")
	}
	return s.insertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		ctx, personID, expectedRevision, configuredKeyID, inputs)
}

func (s *Store) insertPersonEnrichmentSuppressionsForConfiguredKeyContext(
	ctx context.Context,
	personID, expectedRevision int64,
	configuredKeyID string,
	inputs []ledger.SuppressionInput,
) error {
	if !dbcore.ValidLowerSHA256(configuredKeyID) {
		return personenrichment.ErrSuppressionKeyMismatch
	}
	validated := make([]ledger.SuppressionInput, len(inputs))
	for i := range inputs {
		input, err := ledger.ValidateSuppressionInput(inputs[i])
		if err != nil {
			return fmt.Errorf("validate person enrichment suppression %d: %w", i, err)
		}
		if input.KeyID != configuredKeyID {
			return personenrichment.ErrSuppressionKeyMismatch
		}
		validated[i] = input
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		if personID > 0 && s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("person_suppression_before_person_lock")
		}
		personIDs, err := s.lockCurrentPersonEnrichmentSuppressionAffectedPeopleTx(
			ctx, tx, validated, personID)
		if err != nil {
			return err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("suppression_affected_people_snapshotted")
		}
		if personID > 0 {
			var revision int64
			err := tx.QueryRowContext(ctx,
				`SELECT revision FROM persons WHERE id = ?`, personID).Scan(&revision)
			if errors.Is(err, sql.ErrNoRows) {
				return s.runtime.ErrPersonNotFound
			}
			if err != nil {
				return fmt.Errorf("verify person enrichment suppression snapshot: %w", err)
			}
			if revision != expectedRevision {
				return s.runtime.ErrPersonRevisionConflict
			}
		}
		if err := ledger.ValidateSuppressionKeyState(
			ctx, tx, configuredKeyID); err != nil {
			return err
		}
		if err := ledger.InsertSuppressions(ctx, tx, validated); err != nil {
			return err
		}
		concurrentPersonIDs, err := s.lockCurrentPersonEnrichmentSuppressionAffectedPeopleTx(
			ctx, tx, validated)
		if err != nil {
			return err
		}
		personIDs = append(personIDs, concurrentPersonIDs...)
		slices.Sort(personIDs)
		personIDs = slices.Compact(personIDs)
		return s.forceInvalidatePersonEnrichmentPeopleTx(ctx, tx, personIDs)
	})
}

func (s *Store) lockCurrentPersonEnrichmentSuppressionAffectedPeopleTx(
	ctx context.Context,
	tx dbcore.BoundTx,
	inputs []ledger.SuppressionInput,
	includePersonIDs ...int64,
) ([]int64, error) {
	affected := make(map[int64]struct{}, len(includePersonIDs))
	for _, personID := range includePersonIDs {
		if personID > 0 {
			affected[personID] = struct{}{}
		}
	}
	for i := range inputs {
		input := inputs[i]
		rows, err := tx.QueryContext(ctx, `SELECT a.person_id
			FROM person_enrichment_attempts a
			JOIN person_enrichment_attempt_identifiers identifier ON identifier.attempt_id = a.id
			WHERE identifier.provider_namespace = ? AND identifier.identifier_class = ?
			  AND identifier.normalization_version = ? AND identifier.key_id = ?
			  AND identifier.digest = ?
			  AND a.state IN ('queued','starting','pending','retry_wait','uncertain_start')
			GROUP BY a.person_id ORDER BY a.person_id`, input.ProviderNamespace,
			input.IdentifierClass, input.NormalizationVersion, input.KeyID, input.Digest)
		if err != nil {
			return nil, fmt.Errorf("list people affected by person enrichment suppression %d: %w", i, err)
		}
		for rows.Next() {
			var personID int64
			if err := rows.Scan(&personID); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan person affected by person enrichment suppression %d: %w", i, err)
			}
			affected[personID] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate people affected by person enrichment suppression %d: %w", i, err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close people affected by person enrichment suppression %d: %w", i, err)
		}
	}
	personIDs := make([]int64, 0, len(affected))
	for personID := range affected {
		personIDs = append(personIDs, personID)
	}
	slices.Sort(personIDs)
	for _, personID := range personIDs {
		if _, err := ledger.LockPerson(ctx, tx, personID); err != nil {
			return nil, err
		}
	}
	return personIDs, nil
}

func (s *Store) forceInvalidatePersonEnrichmentPeopleTx(
	ctx context.Context, tx dbcore.BoundTx, personIDs []int64,
) error {
	for _, personID := range personIDs {
		if err := ledger.ForceInvalidate(ctx, tx, s.runtime.Now, personID); err != nil {
			return err
		}
	}
	return nil
}

// HasPersonEnrichmentSuppressionContext checks one exact provider-scoped
// digest tuple.
func (s *Store) HasPersonEnrichmentSuppressionContext(
	ctx context.Context,
	lookup personenrichment.SuppressionLookup,
) (bool, error) {
	if err := ledger.ValidateSuppressionLookup(lookup); err != nil {
		return false, err
	}
	var found bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM person_enrichment_suppressions
			WHERE provider_namespace = ? AND identifier_class = ?
			  AND normalization_version = ? AND key_id = ? AND digest = ?
		)`, lookup.ProviderNamespace, lookup.IdentifierClass,
		lookup.NormalizationVersion, lookup.KeyID, lookup.Digest,
	).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("check person enrichment suppression: %w", err)
	}
	return found, nil
}

// HasPersonEnrichmentDeletionSuppressionContext checks one exact digest tuple
// limited to deletion suppressions so pre-upgrade provider-specific opt-outs
// stay scoped to their original provider.
func (s *Store) HasPersonEnrichmentDeletionSuppressionContext(
	ctx context.Context,
	lookup personenrichment.SuppressionLookup,
) (bool, error) {
	if err := ledger.ValidateSuppressionLookup(lookup); err != nil {
		return false, err
	}
	var found bool
	err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM person_enrichment_suppressions
			WHERE provider_namespace = ? AND identifier_class = ?
			  AND normalization_version = ? AND key_id = ? AND digest = ?
			  AND reason = ?
		)`, lookup.ProviderNamespace, lookup.IdentifierClass,
		lookup.NormalizationVersion, lookup.KeyID, lookup.Digest,
		ledger.SuppressionDeletion,
	).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("check person enrichment deletion suppression: %w", err)
	}
	return found, nil
}

// ListPersonEnrichmentSuppressionsContext returns a bounded, redacted audit
// listing. A limit is mandatory so no caller can accidentally dump all rows.
func (s *Store) ListPersonEnrichmentSuppressionsContext(
	ctx context.Context,
	filter PersonEnrichmentSuppressionFilter,
) ([]PersonEnrichmentSuppression, error) {
	if filter.Limit < 1 || filter.Limit > 200 {
		return nil, errors.New("person enrichment suppression list limit must be in [1,200]")
	}
	clauses := make([]string, 0, 4)
	args := make([]any, 0, 5)
	if filter.ProviderNamespace != "" {
		clauses = append(clauses, "provider_namespace = ?")
		args = append(args, filter.ProviderNamespace)
	}
	if filter.IdentifierClass != "" {
		if !ledger.ValidSuppressionClass(filter.IdentifierClass) {
			return nil, fmt.Errorf("invalid person enrichment suppression class %q", filter.IdentifierClass)
		}
		clauses = append(clauses, "identifier_class = ?")
		args = append(args, filter.IdentifierClass)
	}
	if filter.NormalizationVersion != "" {
		clauses = append(clauses, "normalization_version = ?")
		args = append(args, filter.NormalizationVersion)
	}
	if filter.KeyID != "" {
		if !dbcore.ValidLowerSHA256(filter.KeyID) {
			return nil, errors.New("person enrichment suppression filter has invalid key ID")
		}
		clauses = append(clauses, "key_id = ?")
		args = append(args, filter.KeyID)
	}
	query := `
		SELECT provider_namespace, identifier_class, normalization_version,
		       key_id, digest, reason, actor, created_at
		FROM person_enrichment_suppressions`
	if len(clauses) != 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	query += " ORDER BY created_at DESC, id DESC LIMIT ?"
	args = append(args, filter.Limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list person enrichment suppressions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make([]PersonEnrichmentSuppression, 0)
	for rows.Next() {
		var suppression PersonEnrichmentSuppression
		var digest []byte
		var createdAt sqliteutil.NullableTimestamp
		if err := rows.Scan(
			&suppression.ProviderNamespace, &suppression.IdentifierClass,
			&suppression.NormalizationVersion, &suppression.KeyID, &digest,
			&suppression.Reason, &suppression.Actor, &createdAt,
		); err != nil {
			return nil, fmt.Errorf("read person enrichment suppression: %w", err)
		}
		if len(digest) != sha256.Size || !createdAt.Valid {
			return nil, errors.New("person enrichment suppression has invalid durable metadata")
		}
		suppression.DigestPrefix = hex.EncodeToString(digest[:personEnrichmentDigestPrefixBytes])
		suppression.CreatedAt = createdAt.Time
		result = append(result, suppression)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list person enrichment suppressions: %w", err)
	}
	return result, nil
}

// ListPersonEnrichmentSuppressionKeyIDsContext returns the complete distinct
// key-ID set needed to fail closed before digest lookup after key rotation.
func (s *Store) ListPersonEnrichmentSuppressionKeyIDsContext(
	ctx context.Context,
) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT key_id FROM (
			SELECT key_id FROM person_enrichment_suppressions
			UNION
			SELECT key_id FROM person_enrichment_attempt_identifiers
		) durable_keys ORDER BY key_id`)
	if err != nil {
		return nil, fmt.Errorf("list person enrichment suppression key IDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]string, 0)
	for rows.Next() {
		var keyID string
		if err := rows.Scan(&keyID); err != nil {
			return nil, fmt.Errorf("read person enrichment suppression key ID: %w", err)
		}
		if !dbcore.ValidLowerSHA256(keyID) {
			return nil, errors.New("person enrichment suppression has invalid durable key ID")
		}
		result = append(result, keyID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list person enrichment suppression key IDs: %w", err)
	}
	return result, nil
}

// ListLegacyPersonEnrichmentSuppressionNamespacesContext returns distinct
// provider-scoped namespaces carrying pre-upgrade person-level opt-outs or
// deletion suppressions so they continue to block lookups after a provider is
// added or re-addressed.
func (s *Store) ListLegacyPersonEnrichmentSuppressionNamespacesContext(
	ctx context.Context,
) (personenrichment.LegacySuppressionNamespaces, error) {
	loadNamespaces := func(query string, args ...any) ([]string, error) {
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("list legacy person enrichment suppression namespaces: %w", err)
		}
		defer func() { _ = rows.Close() }()
		var result []string
		for rows.Next() {
			var ns string
			if err := rows.Scan(&ns); err != nil {
				return nil, fmt.Errorf("scan legacy person enrichment suppression namespace: %w", err)
			}
			result = append(result, ns)
		}
		return result, rows.Err()
	}
	personIDs, err := loadNamespaces(`
		SELECT provider_namespace FROM person_enrichment_suppressions
		WHERE provider_namespace <> ? AND identifier_class = ?
		GROUP BY provider_namespace ORDER BY provider_namespace`,
		personenrichment.GlobalSuppressionNamespace, personenrichment.SuppressionProviderPersonID)
	if err != nil {
		return personenrichment.LegacySuppressionNamespaces{}, err
	}
	deletions, err := loadNamespaces(`
		SELECT provider_namespace FROM (
			SELECT provider_namespace FROM person_enrichment_suppressions
			WHERE provider_namespace <> ? AND reason = ?
			UNION
			SELECT provider_namespace FROM person_enrichment_attempt_identifiers
			WHERE provider_namespace <> ?
			UNION
			SELECT provider_namespace FROM person_enrichment_profiles
			WHERE provider_namespace <> ?
		) legacy_deletion_namespaces
		ORDER BY provider_namespace`,
		personenrichment.GlobalSuppressionNamespace, ledger.SuppressionDeletion,
		personenrichment.GlobalSuppressionNamespace,
		personenrichment.GlobalSuppressionNamespace)
	if err != nil {
		return personenrichment.LegacySuppressionNamespaces{}, err
	}
	return personenrichment.LegacySuppressionNamespaces{
		PersonIDNamespaces: personIDs,
		DeletionNamespaces: deletions,
	}, nil
}
