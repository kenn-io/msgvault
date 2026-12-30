package enrichmentjob

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

// DeletionDigests snapshots current identifiers for every persisted provider namespace.
func DeletionDigests(
	ctx context.Context, st *store.Store,
	personID int64,
	hasher *personenrichment.SuppressionHasher,
) ([]ledger.SuppressionInput, int64, error) {
	person, err := st.GetPersonContext(ctx, personID)
	if err != nil {
		return nil, 0, err
	}
	input, err := st.LoadRequestInput(ctx, personenrichment.WorkLease{PersonID: person.ID})
	if err != nil {
		return nil, 0, fmt.Errorf("load current person enrichment identifiers for deletion: %w", err)
	}
	defer func() {
		clearPersonEnrichmentCandidates(input.Names)
		clearPersonEnrichmentCandidates(input.CurrentCompanies)
		clearPersonEnrichmentCandidates(input.Emails)
		clearPersonEnrichmentCandidates(input.Phones)
		clearPersonEnrichmentCandidates(input.PublicProfileURLs)
	}()
	rows, err := st.DB().QueryContext(ctx, `
		SELECT provider_namespace FROM person_enrichment_profiles
		GROUP BY provider_namespace ORDER BY provider_namespace`)
	if err != nil {
		return nil, 0, fmt.Errorf("list persisted person enrichment namespaces for deletion: %w", err)
	}
	defer func() { _ = rows.Close() }()
	namespaces := make([]string, 0)
	for rows.Next() {
		var namespace string
		if err := rows.Scan(&namespace); err != nil {
			_ = rows.Close()
			return nil, 0, fmt.Errorf("read persisted person enrichment namespace for deletion: %w", err)
		}
		namespaces = append(namespaces, namespace)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("close persisted person enrichment namespaces for deletion: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate persisted person enrichment namespaces for deletion: %w", err)
	}

	digests := make([]ledger.SuppressionInput, 0)
	seen := make(map[string]struct{})
	appendDigest := func(namespace string, class personenrichment.SuppressionIdentifierClass, values ...string) error {
		normalized, normalizeErr := personenrichment.NormalizeSuppressionIdentifier(class, values)
		for i := range values {
			values[i] = ""
		}
		if normalizeErr != nil {
			return normalizeErr
		}
		digest := hasher.Digest(namespace, normalized.Class, normalized.NormalizationVersion, normalized.Value)
		normalized.Value = ""
		key := digest.ProviderNamespace + "\x00" + string(digest.IdentifierClass) + "\x00" +
			digest.NormalizationVersion + "\x00" + digest.KeyID + "\x00" + string(digest.Digest)
		if _, exists := seen[key]; exists {
			return nil
		}
		seen[key] = struct{}{}
		digests = append(digests, ledger.SuppressionInput{
			ProviderNamespace: digest.ProviderNamespace, IdentifierClass: digest.IdentifierClass,
			NormalizationVersion: digest.NormalizationVersion, KeyID: digest.KeyID,
			Digest: digest.Digest,
		})
		return nil
	}
	for _, namespace := range namespaces {
		for i := range input.Emails {
			if err := appendDigest(namespace, personenrichment.SuppressionEmail, input.Emails[i].Value); err != nil {
				return nil, 0, fmt.Errorf("normalize current email for deletion: %w", err)
			}
		}
		for i := range input.Phones {
			if err := appendDigest(namespace, personenrichment.SuppressionPhone, input.Phones[i].Value); err != nil {
				return nil, 0, fmt.Errorf("normalize current phone for deletion: %w", err)
			}
		}
		for i := range input.PublicProfileURLs {
			if err := appendDigest(namespace, personenrichment.SuppressionPublicProfileURL,
				input.PublicProfileURLs[i].Value); err != nil {
				return nil, 0, fmt.Errorf("normalize current public profile URL for deletion: %w", err)
			}
		}
		for i := range input.Names {
			for j := range input.CurrentCompanies {
				if err := appendDigest(namespace, personenrichment.SuppressionNameCompany,
					input.Names[i].Value, input.CurrentCompanies[j].Value); err != nil {
					return nil, 0, fmt.Errorf("normalize current name-company identity for deletion: %w", err)
				}
			}
		}
		for _, uid := range input.PersonUIDs {
			if err := appendDigest(namespace, personenrichment.SuppressionProviderPersonID,
				personenrichment.LocalPersonIdentifier(uid)); err != nil {
				return nil, 0, fmt.Errorf("normalize person ID for deletion: %w", err)
			}
		}
		providerIDs, loadErr := enrichment.New(st).LoadProviderPersonIDs(ctx, personID, namespace)
		if loadErr != nil {
			return nil, 0, loadErr
		}
		for i := range providerIDs {
			if err := appendDigest(namespace, personenrichment.SuppressionProviderPersonID, providerIDs[i]); err != nil {
				clear(providerIDs)
				return nil, 0, fmt.Errorf("normalize stored provider identity for deletion: %w", err)
			}
		}
		clear(providerIDs)
	}
	return digests, person.Revision, nil
}

func clearPersonEnrichmentCandidates(values []personenrichment.IdentityCandidate) {
	for i := range values {
		values[i].Value = ""
	}
}
