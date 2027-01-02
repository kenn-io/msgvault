package ledger

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const minGlobalSuppressionSchemaVersion = 93

type SuppressionReason string

const (
	SuppressionDeletion           SuppressionReason = "deletion"
	SuppressionOptOut             SuppressionReason = "opt_out"
	SuppressionDataSubjectRequest SuppressionReason = "data_subject_request"
)

// SuppressionInput contains only a provider-scoped keyed
// digest and audit metadata. Raw and normalized identifiers are never stored.
type SuppressionInput struct {
	ProviderNamespace    string
	IdentifierClass      personenrichment.SuppressionIdentifierClass
	NormalizationVersion string
	KeyID                string
	Digest               []byte
	Reason               SuppressionReason
	Actor                string
}

func lockPersonEnrichmentSuppressionKeyStateTx(
	ctx context.Context, tx dbcore.BoundTx,
) error {
	return tx.LockProfileIdentityKey(ctx, "person-enrichment-suppression-key-state", "global")
}

func ValidateSuppressionKeyState(
	ctx context.Context, tx dbcore.BoundTx, configuredKeyID string,
) error {
	if !dbcore.ValidLowerSHA256(configuredKeyID) {
		return personenrichment.ErrSuppressionKeyMismatch
	}
	if err := lockPersonEnrichmentSuppressionKeyStateTx(ctx, tx); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key_id FROM (
			SELECT key_id FROM person_enrichment_suppressions
			UNION
			SELECT key_id FROM person_enrichment_attempt_identifiers
		) durable_keys ORDER BY key_id`)
	if err != nil {
		return fmt.Errorf("load durable person enrichment suppression key state: %w", err)
	}
	for rows.Next() {
		var durableKeyID string
		if err := rows.Scan(&durableKeyID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read durable person enrichment suppression key state: %w", err)
		}
		if durableKeyID != configuredKeyID {
			_ = rows.Close()
			return personenrichment.ErrSuppressionKeyMismatch
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate durable person enrichment suppression key state: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close durable person enrichment suppression key state: %w", err)
	}
	return nil
}

// ValidateAttemptIdentifierKeyState serializes every
// attempt-identifier writer with suppression and deletion key-state changes.
// All identifiers written by one operation must come from the same exact key,
// and that key must match every durable identifier and suppression row.
func ValidateAttemptIdentifierKeyState(
	ctx context.Context, tx dbcore.BoundTx, digests []personenrichment.SuppressionDigest,
) error {
	if len(digests) == 0 {
		return nil
	}
	keyID := digests[0].KeyID
	for i := 1; i < len(digests); i++ {
		if digests[i].KeyID != keyID {
			return personenrichment.ErrSuppressionKeyMismatch
		}
	}
	return ValidateSuppressionKeyState(ctx, tx, keyID)
}

func LoadAttemptIdentifiers(
	ctx context.Context, tx dbcore.BoundTx, attemptID int64,
) ([]personenrichment.SuppressionDigest, error) {
	rows, err := tx.QueryContext(ctx, `SELECT provider_namespace, identifier_class,
		normalization_version, key_id, digest
		FROM person_enrichment_attempt_identifiers
		WHERE attempt_id = ?
		ORDER BY provider_namespace, identifier_class, normalization_version, key_id, digest`,
		attemptID)
	if err != nil {
		return nil, fmt.Errorf("load checked person enrichment identifiers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	digests := make([]personenrichment.SuppressionDigest, 0)
	for rows.Next() {
		var digest personenrichment.SuppressionDigest
		if err := rows.Scan(&digest.ProviderNamespace, &digest.IdentifierClass,
			&digest.NormalizationVersion, &digest.KeyID, &digest.Digest); err != nil {
			return nil, fmt.Errorf("scan checked person enrichment identifier: %w", err)
		}
		digests = append(digests, digest)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate checked person enrichment identifiers: %w", err)
	}
	return digests, nil
}

func RecheckSuppressions(
	ctx context.Context, tx dbcore.BoundTx, input []personenrichment.SuppressionDigest,
) error {
	return recheckSuppressions(ctx, tx, input, false)
}

func RecheckDeletionSuppressions(
	ctx context.Context, tx dbcore.BoundTx, input []personenrichment.SuppressionDigest,
) error {
	return recheckSuppressions(ctx, tx, input, true)
}

func recheckSuppressions(
	ctx context.Context, tx dbcore.BoundTx, input []personenrichment.SuppressionDigest, deletionOnly bool,
) error {
	if len(input) == 0 {
		return nil
	}
	digests := append([]personenrichment.SuppressionDigest(nil), input...)
	for i := range digests {
		if err := ValidateSuppressionLookup(digests[i]); err != nil {
			return fmt.Errorf("validate checked person enrichment identifier %d: %w", i, err)
		}
	}
	if err := ValidateAttemptIdentifierKeyState(ctx, tx, digests); err != nil {
		return err
	}
	sort.Slice(digests, func(i, j int) bool {
		return personEnrichmentSuppressionLockKey(
			digests[i].ProviderNamespace, digests[i].IdentifierClass,
			digests[i].NormalizationVersion, digests[i].KeyID, digests[i].Digest,
		) < personEnrichmentSuppressionLockKey(
			digests[j].ProviderNamespace, digests[j].IdentifierClass,
			digests[j].NormalizationVersion, digests[j].KeyID, digests[j].Digest,
		)
	})
	previousKey := ""
	for _, digest := range digests {
		lockKey := personEnrichmentSuppressionLockKey(
			digest.ProviderNamespace, digest.IdentifierClass,
			digest.NormalizationVersion, digest.KeyID, digest.Digest)
		if lockKey == previousKey {
			continue
		}
		previousKey = lockKey
		if err := tx.LockProfileIdentityKey(ctx, "person-enrichment-suppression", lockKey); err != nil {
			return err
		}
		var suppressed bool
		var err error
		if deletionOnly {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM person_enrichment_suppressions
				WHERE provider_namespace = ? AND identifier_class = ?
				  AND normalization_version = ? AND key_id = ? AND digest = ?
				  AND reason = ?)`,
				digest.ProviderNamespace, digest.IdentifierClass, digest.NormalizationVersion,
				digest.KeyID, digest.Digest, SuppressionDeletion).Scan(&suppressed)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM person_enrichment_suppressions
				WHERE provider_namespace = ? AND identifier_class = ?
				  AND normalization_version = ? AND key_id = ? AND digest = ?)`,
				digest.ProviderNamespace, digest.IdentifierClass, digest.NormalizationVersion,
				digest.KeyID, digest.Digest).Scan(&suppressed)
		}
		if err != nil {
			return fmt.Errorf("recheck checked person enrichment suppression: %w", err)
		}
		if suppressed {
			return personenrichment.ErrSuppressed
		}
	}
	return nil
}

// InsertSuppressions inserts already validated digest-only suppressions in
// deterministic lock order. An existing tuple is preserved without rewriting
// its original audit metadata, except that a later deletion upgrades an
// earlier non-deletion reason so cross-provider deletion checks see it.
func InsertSuppressions(
	ctx context.Context,
	tx dbcore.BoundTx,
	inputs []SuppressionInput,
) error {
	for i := range inputs {
		if inputs[i].ProviderNamespace == personenrichment.GlobalSuppressionNamespace {
			if err := requireGlobalSuppressionSchemaVersion(ctx, tx); err != nil {
				return err
			}
			break
		}
	}
	sort.Slice(inputs, func(i, j int) bool {
		return personEnrichmentSuppressionLockKey(
			inputs[i].ProviderNamespace, inputs[i].IdentifierClass,
			inputs[i].NormalizationVersion, inputs[i].KeyID, inputs[i].Digest,
		) < personEnrichmentSuppressionLockKey(
			inputs[j].ProviderNamespace, inputs[j].IdentifierClass,
			inputs[j].NormalizationVersion, inputs[j].KeyID, inputs[j].Digest,
		)
	})
	for i := range inputs {
		input := inputs[i]
		if err := tx.LockProfileIdentityKey(ctx, "person-enrichment-suppression",
			personEnrichmentSuppressionLockKey(
				input.ProviderNamespace, input.IdentifierClass,
				input.NormalizationVersion, input.KeyID, input.Digest,
			)); err != nil {
			return fmt.Errorf("lock person enrichment suppression %d: %w", i, err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO person_enrichment_suppressions
				(provider_namespace, identifier_class, normalization_version,
				 key_id, digest, reason, actor)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (provider_namespace, identifier_class, normalization_version,
			             key_id, digest) DO UPDATE SET
				reason = excluded.reason
			WHERE excluded.reason = ?
			  AND person_enrichment_suppressions.reason <> ?`,
			input.ProviderNamespace, input.IdentifierClass, input.NormalizationVersion,
			input.KeyID, input.Digest, input.Reason, input.Actor,
			SuppressionDeletion, SuppressionDeletion,
		); err != nil {
			return fmt.Errorf("insert person enrichment suppression %d: %w", i, err)
		}
	}
	return nil
}

func requireGlobalSuppressionSchemaVersion(
	ctx context.Context, tx dbcore.BoundTx,
) error {
	var raw string
	err := tx.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = 'schema_version'`,
	).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf(
			"global person enrichment suppressions require archive schema version %d; finish the archive upgrade first",
			minGlobalSuppressionSchemaVersion)
	}
	if err != nil {
		return fmt.Errorf("check archive schema version before global person enrichment suppression: %w", err)
	}
	version, err := strconv.Atoi(raw)
	if err != nil || version < minGlobalSuppressionSchemaVersion {
		return fmt.Errorf(
			"global person enrichment suppressions require archive schema version %d (found %q); finish the archive upgrade first",
			minGlobalSuppressionSchemaVersion, raw)
	}
	return nil
}

func ValidateSuppressionInput(
	input SuppressionInput,
) (SuppressionInput, error) {
	lookup := personenrichment.SuppressionLookup{
		ProviderNamespace: input.ProviderNamespace, IdentifierClass: input.IdentifierClass,
		NormalizationVersion: input.NormalizationVersion, KeyID: input.KeyID,
		Digest: input.Digest,
	}
	if err := ValidateSuppressionLookup(lookup); err != nil {
		return SuppressionInput{}, err
	}
	switch input.Reason {
	case SuppressionDeletion, SuppressionOptOut,
		SuppressionDataSubjectRequest:
	default:
		return SuppressionInput{}, fmt.Errorf(
			"invalid person enrichment suppression reason %q", input.Reason)
	}
	input.Actor = strings.TrimSpace(input.Actor)
	if input.Actor == "" {
		return SuppressionInput{}, errors.New(
			"person enrichment suppression actor is required")
	}
	input.Digest = append([]byte(nil), input.Digest...)
	return input, nil
}

func ValidateSuppressionLookup(
	lookup personenrichment.SuppressionLookup,
) error {
	if lookup.ProviderNamespace != personenrichment.GlobalSuppressionNamespace {
		kind, _, ok := strings.Cut(lookup.ProviderNamespace, ":")
		if !ok || !ValidProviderNamespace(lookup.ProviderNamespace, kind) ||
			(kind != personenrichment.ProviderExa && kind != personenrichment.ProviderSixtyfour) {
			return errors.New("person enrichment suppression has invalid provider namespace")
		}
	}
	if !ValidSuppressionClass(lookup.IdentifierClass) {
		return fmt.Errorf("invalid person enrichment suppression class %q", lookup.IdentifierClass)
	}
	if lookup.NormalizationVersion == "" ||
		lookup.NormalizationVersion != strings.TrimSpace(lookup.NormalizationVersion) {
		return errors.New("person enrichment suppression normalization version is required")
	}
	if !dbcore.ValidLowerSHA256(lookup.KeyID) {
		return errors.New("person enrichment suppression requires a lowercase SHA-256 key ID")
	}
	if len(lookup.Digest) != sha256.Size {
		return errors.New("person enrichment suppression digest must be SHA-256 sized")
	}
	return nil
}

func ValidSuppressionClass(
	class personenrichment.SuppressionIdentifierClass,
) bool {
	switch class {
	case personenrichment.SuppressionEmail, personenrichment.SuppressionPhone,
		personenrichment.SuppressionPublicProfileURL,
		personenrichment.SuppressionProviderPersonID,
		personenrichment.SuppressionNameCompany:
		return true
	default:
		return false
	}
}
func personEnrichmentSuppressionLockKey(
	namespace string, class personenrichment.SuppressionIdentifierClass,
	normalizationVersion, keyID string, digest []byte,
) string {
	data := []byte("msgvault/person-enrichment/suppression/v1\x00" + namespace + "\x00" +
		string(class) + "\x00" + normalizationVersion + "\x00" + keyID + "\x00")
	data = append(data, digest...)
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

func ValidProviderNamespace(namespace, kind string) bool {
	prefix, fingerprint, ok := strings.Cut(namespace, ":")
	return ok && prefix == kind && dbcore.ValidLowerSHA256(fingerprint)
}
