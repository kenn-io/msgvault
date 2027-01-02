package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type PersonProfile struct {
	Person        Person               `json:"person"`
	Names         []PersonName         `json:"names"`
	ContactPoints []PersonContactPoint `json:"contact_points"`
	Addresses     []PersonAddress      `json:"addresses"`
	Dates         []PersonDate         `json:"dates"`
	Categories    []PersonCategory     `json:"categories"`
	Media         []PersonMedia        `json:"media"`
}

// DerivedVCardFullName returns the full name the vCard projector uses when
// the profile has no rendered formatted name. A nonzero sourceNameID means
// the value comes from a structured name; otherwise it comes from display_name.
func (profile PersonProfile) DerivedVCardFullName() (value string, sourceNameID int64, inferred bool, ok bool) {
	for _, name := range profile.Names {
		projection, renders := name.VCardProjection()
		if renders && projection.Property == "FN" {
			return "", 0, false, false
		}
	}
	for _, name := range profile.Names {
		if name.NameKind != PersonNameStructured {
			continue
		}
		parts := make([]string, 0, 7)
		for _, part := range []string{
			derefString(name.HonorificPrefixes), derefString(name.GivenName),
			derefString(name.AdditionalNames), derefString(name.FamilyName),
			derefString(name.SecondarySurname), derefString(name.Generation),
			derefString(name.HonorificSuffixes),
		} {
			if part = strings.TrimSpace(part); part != "" {
				parts = append(parts, part)
			}
		}
		if value = strings.Join(parts, " "); value != "" {
			return value, name.Envelope.ID, provenanceIsInferred(name.Envelope.Source), true
		}
	}
	if profile.Person.DisplayName == nil {
		return "", 0, false, false
	}
	value = *profile.Person.DisplayName
	return value, 0, provenanceIsInferred(profile.Person.DisplayNameSource), strings.TrimSpace(value) != ""
}

type PersonProfilePatch struct {
	Source        Provenance               `json:"source,omitzero"`
	Names         *PersonNamePatch         `json:"names,omitzero" nullable:"false"`
	ContactPoints *PersonContactPointPatch `json:"contact_points,omitzero" nullable:"false"`
	Addresses     *PersonAddressPatch      `json:"addresses,omitzero" nullable:"false"`
	Dates         *PersonDatePatch         `json:"dates,omitzero" nullable:"false"`
	Categories    *PersonCategoryPatch     `json:"categories,omitzero" nullable:"false"`
	Media         *PersonMediaPatch        `json:"media,omitzero" nullable:"false"`
}

type PersonNamePatch struct {
	Add       []PersonNameInput `json:"add,omitempty"`
	Supersede []int64           `json:"supersede,omitempty"`
}

type PersonContactPointPatch struct {
	Add       []PersonContactPointInput `json:"add,omitempty"`
	Supersede []int64                   `json:"supersede,omitempty"`
}

type PersonAddressPatch struct {
	Add       []PersonAddressInput `json:"add,omitempty"`
	Supersede []int64              `json:"supersede,omitempty"`
}

type PersonDatePatch struct {
	Add       []PersonDateInput `json:"add,omitempty"`
	Supersede []int64           `json:"supersede,omitempty"`
}

type PersonCategoryPatch struct {
	Add       []PersonCategoryInput `json:"add,omitempty"`
	Supersede []int64               `json:"supersede,omitempty"`
}

type PersonMediaPatch struct {
	Add       []PersonMediaInput `json:"add,omitempty"`
	Supersede []int64            `json:"supersede,omitempty"`
}

type PersonProfileHistory struct {
	Person        Person                          `json:"person"`
	Names         []PersonName                    `json:"names"`
	ContactPoints []PersonContactPoint            `json:"contact_points"`
	Addresses     []PersonAddress                 `json:"addresses"`
	Dates         []PersonDate                    `json:"dates"`
	Categories    []PersonCategory                `json:"categories"`
	Media         []PersonMedia                   `json:"media"`
	Observations  []ParticipantContactObservation `json:"observations"`
}

const MaxPersonProfilePatchOperations = 200

var (
	ErrPersonProfilePatchTooLarge = errors.New("person profile patch exceeds the operation limit")
	ErrPersonProfilePatchEmpty    = errors.New("person profile patch contains no operations")
)

func (s *Store) GetPersonProfileContext(
	ctx context.Context, personID int64,
) (*PersonProfile, error) {
	var profile *PersonProfile
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		profile, err = s.getPersonProfileTx(ctx, tx, personID, true)
		return err
	})
	return profile, err
}

func (s *Store) ApplyPersonProfilePatchContext(
	ctx context.Context,
	personID, expectedRevision int64,
	patch PersonProfilePatch,
) (*PersonProfile, error) {
	source, err := normalizePersonDisplayNameSource(patch.Source)
	if err != nil {
		return nil, err
	}
	patch.Source = source
	operations := countPersonProfilePatchOperations(patch)
	if operations == 0 {
		return nil, ErrPersonProfilePatchEmpty
	}
	if operations > MaxPersonProfilePatchOperations {
		return nil, ErrPersonProfilePatchTooLarge
	}
	return retryContendedWrite(ctx, s, "apply person profile patch", func() (*PersonProfile, error) {
		return s.applyPersonProfilePatchOnce(ctx, personID, expectedRevision, patch)
	})
}

func (s *Store) applyPersonProfilePatchOnce(
	ctx context.Context,
	personID, expectedRevision int64,
	patch PersonProfilePatch,
) (*PersonProfile, error) {
	var profile *PersonProfile
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var updatedID int64
		err := tx.QueryRowContext(ctx, `UPDATE persons
			SET revision = revision + 1,
			    vcard_projection_revision = vcard_projection_revision + 1,
			    updated_at = `+s.dialect.Now()+`
			WHERE id = ? AND revision = ? RETURNING id`,
			personID, expectedRevision,
		).Scan(&updatedID)
		if errors.Is(err, sql.ErrNoRows) {
			return s.personCASMissTx(ctx, tx, personID)
		}
		if err != nil {
			return fmt.Errorf("update person profile revision: %w", err)
		}
		before, err := s.captureInferenceExportPeopleTx(ctx, tx, personID)
		if err != nil {
			return err
		}
		removedExported := false
		if provenanceIsInferred(patch.Source) {
			removedExported, err = s.personProfilePatchRemovesExportedTx(ctx, tx, personID, patch)
			if err != nil {
				return err
			}
		}
		if err := s.applyPersonProfilePatchTx(ctx, tx, personID, patch); err != nil {
			return err
		}
		if removedExported {
			if err := s.advancePersonInferenceExportRevisionTx(ctx, tx, personID); err != nil {
				return err
			}
		} else if err := s.invalidateInferenceExportChangesTx(ctx, tx, before); err != nil {
			return err
		}
		if patch.ContactPoints != nil && len(patch.ContactPoints.Supersede) > 0 {
			if err := s.releaseMatchedMembersTx(ctx, tx, personID); err != nil {
				return err
			}
		}
		if personProfilePatchChangesEnrichmentIdentity(patch) {
			if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(
				ctx, tx, personID); err != nil {
				return err
			}
		}
		profile, err = s.getPersonProfileTx(ctx, tx, updatedID, true)
		return err
	})
	return profile, err
}

func personProfilePatchChangesEnrichmentIdentity(patch PersonProfilePatch) bool {
	namesChanged := patch.Names != nil &&
		(len(patch.Names.Add) > 0 || len(patch.Names.Supersede) > 0)
	contactsChanged := patch.ContactPoints != nil &&
		(len(patch.ContactPoints.Add) > 0 || len(patch.ContactPoints.Supersede) > 0)
	return namesChanged || contactsChanged
}

func (s *Store) GetPersonProfileHistoryContext(
	ctx context.Context, personID int64,
) (*PersonProfileHistory, error) {
	var history *PersonProfileHistory
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		profile, err := s.getPersonProfileTx(ctx, tx, personID, false)
		if err != nil {
			return err
		}
		observations, err := s.listObservationsForPersonTx(ctx, tx, personID)
		if err != nil {
			return err
		}
		history = &PersonProfileHistory{
			Person: profile.Person, Names: profile.Names,
			ContactPoints: profile.ContactPoints, Addresses: profile.Addresses,
			Dates: profile.Dates, Categories: profile.Categories,
			Media: profile.Media, Observations: observations,
		}
		return nil
	})
	return history, err
}

func countPersonProfilePatchOperations(patch PersonProfilePatch) int {
	count := 0
	if patch.Names != nil {
		count += len(patch.Names.Add) + len(patch.Names.Supersede)
	}
	if patch.ContactPoints != nil {
		count += len(patch.ContactPoints.Add) + len(patch.ContactPoints.Supersede)
	}
	if patch.Addresses != nil {
		count += len(patch.Addresses.Add) + len(patch.Addresses.Supersede)
	}
	if patch.Dates != nil {
		count += len(patch.Dates.Add) + len(patch.Dates.Supersede)
	}
	if patch.Categories != nil {
		count += len(patch.Categories.Add) + len(patch.Categories.Supersede)
	}
	if patch.Media != nil {
		count += len(patch.Media.Add) + len(patch.Media.Supersede)
	}
	return count
}

func (s *Store) personProfilePatchRemovesExportedTx(
	ctx context.Context, tx *loggedTx, personID int64, patch PersonProfilePatch,
) (bool, error) {
	if patch.Names != nil && len(patch.Names.Supersede) > 0 {
		names, err := s.listPersonNamesTx(ctx, tx, personID, true)
		if err != nil {
			return false, err
		}
		for _, name := range names {
			if slices.Contains(patch.Names.Supersede, name.Envelope.ID) {
				if _, ok := name.VCardProjection(); ok {
					return true, nil
				}
			}
		}
	}
	if patch.ContactPoints != nil && len(patch.ContactPoints.Supersede) > 0 {
		points, err := s.listPersonContactPointsTx(ctx, tx, personID, true)
		if err != nil {
			return false, err
		}
		for _, point := range points {
			if slices.Contains(patch.ContactPoints.Supersede, point.Envelope.ID) {
				if _, ok := point.VCardProjection(); ok {
					return true, nil
				}
			}
		}
	}
	if patch.Addresses != nil && len(patch.Addresses.Supersede) > 0 {
		addresses, err := s.listPersonAddressesTx(ctx, tx, personID, true)
		if err != nil {
			return false, err
		}
		for _, address := range addresses {
			if slices.Contains(patch.Addresses.Supersede, address.Envelope.ID) &&
				personAddressExportsToCardDAV(address) {
				return true, nil
			}
		}
	}
	if patch.Dates != nil && len(patch.Dates.Supersede) > 0 {
		dates, err := s.listPersonDatesTx(ctx, tx, personID, true)
		if err != nil {
			return false, err
		}
		for _, date := range dates {
			if slices.Contains(patch.Dates.Supersede, date.Envelope.ID) {
				if _, ok := date.VCardProjection(); ok {
					return true, nil
				}
			}
		}
	}
	if patch.Categories != nil && len(patch.Categories.Supersede) > 0 {
		categories, err := s.listPersonCategoriesTx(ctx, tx, personID, true)
		if err != nil {
			return false, err
		}
		for _, category := range categories {
			if slices.Contains(patch.Categories.Supersede, category.Envelope.ID) {
				if _, ok := category.VCardProjection(); ok {
					return true, nil
				}
			}
		}
	}
	if patch.Media != nil && len(patch.Media.Supersede) > 0 {
		items, err := s.listPersonMediaTx(ctx, tx, personID, true)
		if err != nil {
			return false, err
		}
		for _, item := range items {
			if slices.Contains(patch.Media.Supersede, item.Envelope.ID) {
				if _, ok := item.VCardProjection(); ok {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func personAddressExportsToCardDAV(address PersonAddress) bool {
	_, ok, err := address.VCardProjection()
	// Treat unparseable legacy address rows conservatively as exported so
	// removing them through an inferred patch still requires review.
	return ok || err != nil
}

func (s *Store) applyPersonProfilePatchTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	patch PersonProfilePatch,
) error {
	if patch.Names != nil {
		for _, id := range patch.Names.Supersede {
			if err := s.supersedePersonNameTx(ctx, tx, personID, id, nil); err != nil {
				return err
			}
		}
		for _, input := range patch.Names.Add {
			if _, err := s.addPersonNameTx(ctx, tx, personID, input); err != nil {
				return err
			}
		}
	}
	if patch.ContactPoints != nil {
		for _, id := range patch.ContactPoints.Supersede {
			if err := s.supersedePersonContactPointTx(ctx, tx, personID, id, nil); err != nil {
				return err
			}
		}
		for _, input := range patch.ContactPoints.Add {
			if _, err := s.addPersonContactPointTx(ctx, tx, personID, input); err != nil {
				return err
			}
		}
	}
	if patch.Addresses != nil {
		for _, id := range patch.Addresses.Supersede {
			if err := s.supersedePersonAddressTx(ctx, tx, personID, id, nil); err != nil {
				return err
			}
		}
		for _, input := range patch.Addresses.Add {
			if _, err := s.addPersonAddressTx(ctx, tx, personID, input); err != nil {
				return err
			}
		}
	}
	if patch.Dates != nil {
		for _, id := range patch.Dates.Supersede {
			if err := s.supersedePersonDateTx(ctx, tx, personID, id, nil); err != nil {
				return err
			}
		}
		for _, input := range patch.Dates.Add {
			if _, err := s.addPersonDateTx(ctx, tx, personID, input); err != nil {
				return err
			}
		}
	}
	if patch.Categories != nil {
		for _, id := range patch.Categories.Supersede {
			if err := s.supersedePersonCategoryTx(ctx, tx, personID, id, nil); err != nil {
				return err
			}
		}
		for _, input := range patch.Categories.Add {
			if _, err := s.addPersonCategoryTx(ctx, tx, personID, input); err != nil {
				return err
			}
		}
	}
	if patch.Media != nil {
		for _, id := range patch.Media.Supersede {
			if err := s.supersedePersonMediaTx(ctx, tx, personID, id, nil); err != nil {
				return err
			}
		}
		for _, input := range patch.Media.Add {
			if _, err := s.addPersonMediaTx(ctx, tx, personID, input); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) getPersonProfileTx(
	ctx context.Context, tx *loggedTx, personID int64, currentOnly bool,
) (*PersonProfile, error) {
	person, err := s.getPersonTx(ctx, tx, personID)
	if err != nil {
		return nil, err
	}
	profile := &PersonProfile{Person: *person}
	if profile.Names, err = s.listPersonNamesTx(ctx, tx, personID, currentOnly); err != nil {
		return nil, err
	}
	if profile.ContactPoints, err = s.listPersonContactPointsTx(ctx, tx, personID, currentOnly); err != nil {
		return nil, err
	}
	if profile.Addresses, err = s.listPersonAddressesTx(ctx, tx, personID, currentOnly); err != nil {
		return nil, err
	}
	if profile.Dates, err = s.listPersonDatesTx(ctx, tx, personID, currentOnly); err != nil {
		return nil, err
	}
	if profile.Categories, err = s.listPersonCategoriesTx(ctx, tx, personID, currentOnly); err != nil {
		return nil, err
	}
	if profile.Media, err = s.listPersonMediaTx(ctx, tx, personID, currentOnly); err != nil {
		return nil, err
	}
	return profile, nil
}
