package store

import (
	"context"
	"fmt"
)

// migrateAttributeDefinitionMetadata initializes the default metadata once; subsequent seed
// reconciliation deliberately preserves the owner's metadata choices.
func (s *Store) migrateAttributeDefinitionMetadata(ctx context.Context) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		for _, group := range []struct {
			stability AttributeStability
			ids       []string
		}{
			{AttributeStabilityFixed, []string{AttributeUniversalIDBirthplace, AttributeUniversalIDHowWeMet, AttributeUniversalIDInterestsFunGrowingUp}},
			{AttributeStabilityVolatile, []string{AttributeUniversalIDInterestsFunNow, AttributeUniversalIDAskMeAbout, AttributeUniversalIDLastContacted}},
		} {
			if _, err := tx.ExecContext(ctx, `UPDATE attribute_definitions SET stability = ? WHERE universal_id IN (?, ?, ?)`, group.stability, group.ids[0], group.ids[1], group.ids[2]); err != nil {
				return fmt.Errorf("initialize %s attribute stability: %w", group.stability, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE attribute_definitions SET inference_eligible = FALSE WHERE universal_id IN (?, ?)`,
			AttributeUniversalIDPersonality, AttributeUniversalIDContactFrequency); err != nil {
			return fmt.Errorf("initialize attribute inference eligibility: %w", err)
		}
		return nil
	})
}
