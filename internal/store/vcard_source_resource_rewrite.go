package store

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/store/personmerge"
)

// vcardPersonComponentTables and vcardOrganizationComponentTables are the
// provenance-bearing profile component tables. A source resource identity
// rewrite has to visit every one of them.
var (
	vcardPersonComponentTables = []string{
		"person_names", "person_contact_points", "person_addresses",
		"person_dates", "person_categories", "person_media",
	}
	vcardOrganizationComponentTables = []string{
		"organization_names", "organization_identifiers", "organization_addresses",
		"organization_contact_points", "organization_categories", "organization_media",
	}
)

// rewriteVCardSourceResourceProvenanceTx moves every provenance row of one
// source resource to its new identity.
func (s *Store) rewriteVCardSourceResourceProvenanceTx(
	ctx context.Context, tx *loggedTx, sourceRef, oldUID, newUID string,
) error {
	tables := make([]string, 0, len(vcardPersonComponentTables)+
		len(vcardOrganizationComponentTables)+3)
	tables = append(tables, vcardPersonComponentTables...)
	tables = append(tables,
		personmerge.PersonRelationshipsTableName, "person_relationship_reviews",
		"participant_contact_observations",
	)
	tables = append(tables, vcardOrganizationComponentTables...)
	for _, table := range tables {
		set := "source_resource_uid = ?, updated_at = " + s.dialect.Now()
		// Edges carry their own compare-and-swap revision; the other rows
		// are versioned through their owner.
		if table == personmerge.PersonRelationshipsTableName {
			set += ", revision = revision + 1"
		}
		_, err := tx.ExecContext(ctx, `UPDATE `+table+` SET `+set+`
			WHERE source_ref = ? AND source_resource_uid = ?`,
			newUID, sourceRef, oldUID,
		)
		if err != nil {
			if s.dialect.IsConflictError(err) {
				return ErrVCardResourceIdentityExists
			}
			return fmt.Errorf(
				"rewrite vCard source resource provenance in %s: %w", table, err,
			)
		}
	}
	return nil
}
