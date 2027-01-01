package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

var (
	ErrPersonNotFound            = errors.New("person not found")
	ErrPersonParticipantNotBound = errors.New("participant is not bound to this person")
	ErrPersonRevisionConflict    = errors.New("person revision conflict")
	ErrPersonBindingConflict     = errors.New("participant clusters belong to different persons")
	ErrIdentifierAddressConflict = errors.New("identifier address belongs to another participant")
	ErrPersonReferenced          = errors.New("person is referenced by another profile")
	ErrPersonCardDAVPublished    = errors.New("person has CardDAV publication state")
	ErrPersonMergeActive         = errors.New("person has active merge lineage")
	ErrPersonUIDAmbiguous        = errors.New("person UID resolves to multiple people")
	ErrInvalidDirectoryQuery     = errors.New("invalid directory query")
	ErrInvalidDirectoryCursor    = errors.New("invalid directory cursor")
	ErrDirectoryProjectionStale  = errors.New("directory projection is stale")
)

// PersonReference describes one concrete record blocking person deletion.
type PersonReference struct {
	Kind        string
	OwnerID     int64
	OwnerName   string
	FieldSlug   string
	Ordinal     *int
	CandidateID int64
	MergeID     int64
}

// PersonReferencedError wraps ErrPersonReferenced with up to five concrete
// referencing profiles, organizations, or pending merge review candidates.
// Error stays generic so internal transaction logs do not record private names
// or field slugs; callers returning user-facing messages use DetailMessage.
type PersonReferencedError struct {
	PersonID   int64
	Total      int
	References []PersonReference
}

func (e *PersonReferencedError) Unwrap() error {
	return ErrPersonReferenced
}

func (e *PersonReferencedError) Error() string {
	if e.Total <= 0 {
		return ErrPersonReferenced.Error()
	}
	return fmt.Sprintf("delete person %d: %s (%d referencing)", e.PersonID, ErrPersonReferenced, e.Total)
}

// DetailMessage formats a human-readable conflict message naming up to five
// referencing records and any remaining count.
func (e *PersonReferencedError) DetailMessage() string {
	if len(e.References) == 0 {
		return ErrPersonReferenced.Error()
	}
	parts := make([]string, 0, len(e.References))
	for _, ref := range e.References {
		ownerLabel := ""
		if strings.TrimSpace(ref.OwnerName) != "" {
			ownerLabel = fmt.Sprintf(" (%q)", strings.TrimSpace(ref.OwnerName))
		}
		fieldLabel := fmt.Sprintf("field %q", ref.FieldSlug)
		if ref.Ordinal != nil {
			fieldLabel = fmt.Sprintf("field %q[%d]", ref.FieldSlug, *ref.Ordinal)
		}
		switch ref.Kind {
		case "organization":
			parts = append(parts, fmt.Sprintf("organization %d%s %s", ref.OwnerID, ownerLabel, fieldLabel))
		case "merge_review_candidate":
			parts = append(parts, fmt.Sprintf(
				"pending merge review candidate %d (merge %d) on person %d%s %s",
				ref.CandidateID, ref.MergeID, ref.OwnerID, ownerLabel, fieldLabel,
			))
		default:
			parts = append(parts, fmt.Sprintf("person %d%s %s", ref.OwnerID, ownerLabel, fieldLabel))
		}
	}
	suffix := ""
	if remaining := e.Total - len(e.References); remaining > 0 {
		suffix = fmt.Sprintf(", and %d more", remaining)
	}
	return fmt.Sprintf("Cannot delete person %d: still referenced by %s%s",
		e.PersonID, strings.Join(parts, ", "), suffix)
}

// PersonBindingConflictError reports the curated people that would be
// combined by a participant link, merge, or promotion. Callers can use
// errors.Is(err, ErrPersonBindingConflict) or errors.As for the person IDs.
type PersonBindingConflictError struct {
	PersonIDs []int64
}

func (e *PersonBindingConflictError) Error() string {
	return fmt.Sprintf("%s: person ids %v", ErrPersonBindingConflict, e.PersonIDs)
}

func (e *PersonBindingConflictError) Unwrap() error {
	return ErrPersonBindingConflict
}

// Person is a durable profile over observed participant identity clusters.
// Bindings remain attached to individual participants: unlinking an identity
// edge never deletes or moves them, so one person may intentionally span
// multiple clusters until the user re-links or unbinds those participants.
type Person struct {
	SenderCeilingReadout

	Ensure          *PersonEnsureInfo `json:"ensure,omitempty"`
	ID              int64             `json:"id"`
	VCardUID        string            `json:"vcard_uid"`
	CardDAVBindings []CardDAVBinding  `json:"carddav_bindings,omitempty"`
	DisplayName     *string           `json:"display_name,omitzero" nullable:"false"`
	Revision        int64             `json:"revision"`
	ParticipantIDs  []int64           `json:"participant_ids"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

func (s *Store) CreatePersonFromParticipant(participantID int64) (*Person, bool, error) {
	return s.CreatePersonFromParticipantContext(context.Background(), participantID)
}

// CreatePersonFromParticipantContext promotes the participant's current
// identity cluster. Promotion is idempotent when the cluster is already
// represented by one person, and fills any unbound members into that person.
// The returned bool reports whether a new person row was created, so callers
// can distinguish creation from an idempotent re-promotion.
func (s *Store) CreatePersonFromParticipantContext(
	ctx context.Context, participantID int64,
) (*Person, bool, error) {
	return s.CreatePersonFromParticipantWithDisplayNameContext(ctx, participantID, nil)
}

// CreatePersonFromParticipantWithDisplayNameContext promotes a cluster with
// an optional initial name. A nil name seeds the first observed cluster name;
// an explicit blank stores no name. Existing profiles retain their saved name.
func (s *Store) CreatePersonFromParticipantWithDisplayNameContext(
	ctx context.Context, participantID int64, displayName *string,
) (*Person, bool, error) {
	if participantID <= 0 {
		return nil, false, fmt.Errorf("promote participant %d: %w", participantID, ErrInvalidParticipantID)
	}
	if displayName != nil {
		if err := validatePersonNameText("display_name", *displayName); err != nil {
			return nil, false, err
		}
	}

	var person *Person
	var created bool
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var exists int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM participants WHERE id = ?`, participantID,
		).Scan(&exists); err != nil {
			return fmt.Errorf("verify participant %d: %w", participantID, err)
		}
		if exists == 0 {
			return fmt.Errorf("participant %d: %w", participantID, ErrParticipantNotFound)
		}

		edges, err := s.loadLinkEdgesTxContext(ctx, tx)
		if err != nil {
			return err
		}
		members := sortedComponentMembers(participantID, edges)
		personIDs, err := personIDsForParticipantsTx(ctx, tx, members)
		if err != nil {
			return err
		}
		if len(personIDs) == 0 {
			owner, err := s.savedContactOwner(ctx, tx, members, &serviceFormattedContactOwners{})
			if err != nil {
				return err
			}
			if owner != 0 {
				personIDs = []int64{owner}
			}
		}
		person, created, err = s.createPersonFromComponentTx(ctx, tx, members, personIDs, displayName)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return person, created, nil
}

// createPersonFromComponentTx promotes a resolved participant cluster inside
// the caller's identity-locked transaction: a cluster with no person gets one
// named displayName (nil seeds the first observed cluster name), then every
// member is bound. A cluster split across people is a binding conflict.
func (s *Store) createPersonFromComponentTx(
	ctx context.Context, tx *loggedTx, members, personIDs []int64, displayName *string,
) (*Person, bool, error) {
	var personID int64
	var created bool
	var err error
	if len(personIDs) > 1 {
		return nil, false, newPersonBindingConflict(personIDs)
	}
	created = len(personIDs) == 0
	if created {
		if displayName == nil {
			displayName, err = observedPersonDisplayNameTx(ctx, tx, members)
			if err != nil {
				return nil, false, err
			}
		}
		displayName = normalizePersonDisplayName(displayName)
		uid, err := newVCardUID()
		if err != nil {
			return nil, false, err
		}
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO persons (vcard_uid, display_name) VALUES (?, ?) RETURNING id`, uid, displayName,
		).Scan(&personID); err != nil {
			return nil, false, fmt.Errorf("create person: %w", err)
		}
	} else {
		personID = personIDs[0]
	}
	if err := confirmPersonMembersTx(ctx, tx, personID, members); err != nil {
		return nil, false, err
	}
	bindingsChanged, err := s.bindPersonParticipantsTx(ctx, tx, personID, members)
	if err != nil {
		return nil, false, err
	}
	if !created && bindingsChanged {
		if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
			return nil, false, err
		}
		if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(
			ctx, tx, personID); err != nil {
			return nil, false, err
		}
	}
	if created || bindingsChanged {
		if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
			return nil, false, err
		}
	}
	if bindingsChanged {
		if err := s.coalescePersonSweepPeopleTx(ctx, tx, []int64{personID}); err != nil {
			return nil, false, err
		}
	}
	person, err := s.getPersonTx(ctx, tx, personID)
	if err != nil {
		return nil, false, err
	}
	return person, created, nil
}

// observedPersonDisplayNameTx follows the observed cluster label's name tier:
// the first named participant by ID wins. Normalize before selection so a
// whitespace-only member cannot hide a named alias.
func observedPersonDisplayNameTx(ctx context.Context, tx *loggedTx, members []int64) (*string, error) {
	placeholders, args := sortedIDPlaceholders(members)
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT display_name FROM participants WHERE id IN (%s) ORDER BY id
	`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("look up observed person display name: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name sql.NullString
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan observed person display name: %w", err)
		}
		if name.Valid {
			if normalized := normalizePersonDisplayName(&name.String); normalized != nil {
				return normalized, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate observed person display names: %w", err)
	}
	return nil, nil //nolint:nilnil // A cluster without an observed name has no default.
}

// bindPersonParticipantsTx binds every member to the person and keeps
// membership ownership uniform: an all-automatic component stays automatic,
// while any manual member makes the combined component manual. It reports
// whether any binding was added. Callers must have verified that no member is
// bound to a different person.
func (s *Store) bindPersonParticipantsTx(
	ctx context.Context, tx *loggedTx, personID int64, members []int64,
) (bool, error) {
	owned, err := cardDAVBindingOwnershipTx(ctx, tx, personID, members)
	if err != nil {
		return false, err
	}
	changed, err := s.bindPersonParticipantsOwnedTx(ctx, tx, personID, members, personMemberOwner{cardDAV: owned})
	if err != nil {
		return false, err
	}
	if !owned {
		if err := confirmCardDAVParticipantBindingsTx(ctx, tx, personID, members); err != nil {
			return false, err
		}
	}
	return changed, nil
}

// personMemberOwner names what added a member automatically. The zero value is a
// confirmed member.
type personMemberOwner struct{ cardDAV, match bool }

// bindPersonParticipantsOwnedTx preserves existing ownership; only newly inserted
// membership receives the supplied policy.
func (s *Store) bindPersonParticipantsOwnedTx(ctx context.Context, tx *loggedTx, personID int64, members []int64, owner personMemberOwner) (bool, error) {
	insert := s.dialect.InsertOrIgnore(
		`INSERT OR IGNORE INTO person_participants (person_id, participant_id, carddav_owned, match_owned) VALUES (?, ?, ?, ?)`,
	)
	bindingsChanged := false
	for _, memberID := range members {
		result, err := tx.ExecContext(ctx, insert, personID, memberID, owner.cardDAV, owner.match)
		if err != nil {
			return false, fmt.Errorf("bind person %d to participant %d: %w", personID, memberID, err)
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return false, fmt.Errorf("check person %d binding for participant %d: %w", personID, memberID, err)
		}
		bindingsChanged = bindingsChanged || changed > 0
	}
	if bindingsChanged {
		if err := activityrecord.MarkContactsDirty(ctx, s.coreTx(tx), personID); err != nil {
			return false, err
		}
	}
	return bindingsChanged, nil
}

func (s *Store) DeletePerson(id, expectedRevision int64) error {
	return s.DeletePersonContext(context.Background(), id, expectedRevision)
}

// DeletePersonEnrichmentInput is the digest-only privacy boundary for person
// deletion. CurrentIdentifiers must already have been normalized and hashed by
// the service boundary; Store never accepts their raw values.
type DeletePersonEnrichmentInput struct {
	PersonID           int64
	ExpectedRevision   int64
	Actor              string
	Reason             ledger.SuppressionReason
	ConfiguredKeyID    string
	CurrentIdentifiers []ledger.SuppressionInput
}

// DeletePersonContext permanently deletes a person and its participant
// bindings under revision compare-and-swap. Deletion retires the person's
// vCard UID forever: UIDs are random and never reused, so re-promoting the
// same cluster afterwards creates a new person with a new UID. Returns
// ErrPersonNotFound if no such person exists and ErrPersonRevisionConflict
// if expectedRevision is stale. ErrPersonCardDAVPublished requires callers to
// recover and explicitly unpublish remote-owned state before deletion.
func (s *Store) DeletePersonContext(ctx context.Context, id, expectedRevision int64) error {
	return s.DeletePersonWithEnrichmentSuppressionsContext(ctx, DeletePersonEnrichmentInput{
		PersonID: id, ExpectedRevision: expectedRevision, Actor: "system",
		Reason: ledger.SuppressionDeletion,
	})
}

// DeletePersonWithEnrichmentSuppressionsContext copies every digest recorded
// by person-owned attempts, inserts freshly hashed current identifiers, and
// deletes the person in one transaction. Any validation, suppression, CAS, or
// cascade failure rolls the whole operation back; suppression rows themselves
// deliberately have no person foreign key and survive the delete.
func (s *Store) DeletePersonWithEnrichmentSuppressionsContext(
	ctx context.Context,
	input DeletePersonEnrichmentInput,
) error {
	if input.PersonID <= 0 || input.ExpectedRevision < 0 {
		return errors.New("person enrichment deletion requires a positive person ID and non-negative revision")
	}
	input.Actor = strings.TrimSpace(input.Actor)
	if input.Actor == "" {
		return errors.New("person enrichment deletion actor is required")
	}
	switch input.Reason {
	case ledger.SuppressionDeletion, ledger.SuppressionOptOut,
		ledger.SuppressionDataSubjectRequest:
	default:
		return fmt.Errorf("invalid person enrichment deletion reason %q", input.Reason)
	}
	if input.ConfiguredKeyID != "" && !dbcore.ValidLowerSHA256(input.ConfiguredKeyID) {
		return personenrichment.ErrSuppressionKeyMismatch
	}
	validated := make([]ledger.SuppressionInput, len(input.CurrentIdentifiers))
	for i := range input.CurrentIdentifiers {
		candidate := input.CurrentIdentifiers[i]
		candidate.Reason = input.Reason
		candidate.Actor = input.Actor
		var err error
		validated[i], err = ledger.ValidateSuppressionInput(candidate)
		if err != nil {
			return fmt.Errorf("validate current person enrichment identifier %d: %w", i, err)
		}
		if input.ConfiguredKeyID != "" && validated[i].KeyID != input.ConfiguredKeyID {
			return personenrichment.ErrSuppressionKeyMismatch
		}
	}
	input.CurrentIdentifiers = validated
	// The deletion locks this person and then, through the counterpart bump,
	// everyone they share an edge with; relationship writes bump the same
	// rows in a different order. On PostgreSQL the two can deadlock, so a
	// deadlock victim starts over from a clean transaction.
	return retryContendedWriteErr(ctx, s, "delete person", func() error {
		return s.deletePersonOnce(ctx, input)
	})
}

func (s *Store) deletePersonOnce(ctx context.Context, input DeletePersonEnrichmentInput) error {
	id, expectedRevision := input.PersonID, input.ExpectedRevision
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := ledger.LockAuthority(ctx, s.coreTx(tx)); err != nil {
			return err
		}
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var revision int64
		err := tx.QueryRowContext(ctx,
			`SELECT revision FROM persons WHERE id = ?`+s.dialect.SelectForUpdate(),
			id).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("verify person %d before delete: %w", id, err)
		}
		if revision != expectedRevision {
			return ErrPersonRevisionConflict
		}
		if err := ledger.ForceInvalidate(ctx, s.coreTx(tx), s.personEnrichmentTime, id); err != nil {
			return err
		}
		var hasCardDAVPublication bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM carddav_publications WHERE person_id = ? UNION ALL SELECT 1 FROM carddav_conflicts c JOIN carddav_resources r ON r.address_book_id=c.address_book_id AND r.href=c.href WHERE c.status='unresolved' AND c.local_mutation_intent IS NOT NULL AND r.person_id=?)`, id, id,
		).Scan(&hasCardDAVPublication); err != nil {
			return fmt.Errorf("check CardDAV publication for person %d: %w", id, err)
		}
		if hasCardDAVPublication {
			return fmt.Errorf("delete person %d: %w", id, ErrPersonCardDAVPublished)
		}
		if input.ConfiguredKeyID != "" {
			if err := ledger.ValidateSuppressionKeyState(ctx, s.coreTx(tx), input.ConfiguredKeyID); err != nil {
				return err
			}
		}
		suppressions := append([]ledger.SuppressionInput(nil), input.CurrentIdentifiers...)
		rows, err := tx.QueryContext(ctx, `
		SELECT i.provider_namespace, i.identifier_class,
		       i.normalization_version, i.key_id, i.digest
		FROM person_enrichment_attempt_identifiers i
		WHERE i.attempt_id IN (
			SELECT id FROM person_enrichment_attempts WHERE person_id = ?
		)
		GROUP BY i.provider_namespace, i.identifier_class,
		         i.normalization_version, i.key_id, i.digest`, id)
		if err != nil {
			return fmt.Errorf("list recorded person enrichment identifiers before delete: %w", err)
		}
		for rows.Next() {
			item := ledger.SuppressionInput{Reason: input.Reason, Actor: input.Actor}
			if err := rows.Scan(&item.ProviderNamespace, &item.IdentifierClass,
				&item.NormalizationVersion, &item.KeyID, &item.Digest); err != nil {
				_ = rows.Close()
				return fmt.Errorf("read recorded person enrichment identifier before delete: %w", err)
			}
			validated, err := ledger.ValidateSuppressionInput(item)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("validate recorded person enrichment identifier before delete: %w", err)
			}
			if input.ConfiguredKeyID != "" && validated.KeyID != input.ConfiguredKeyID {
				_ = rows.Close()
				return personenrichment.ErrSuppressionKeyMismatch
			}
			suppressions = append(suppressions, validated)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close recorded person enrichment identifiers before delete: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate recorded person enrichment identifiers before delete: %w", err)
		}
		if err := ledger.InsertSuppressions(ctx, s.coreTx(tx), suppressions); err != nil {
			return err
		}
		if err := s.checkPersonDeleteReferencesTx(ctx, tx, id); err != nil {
			return err
		}
		var references int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM person_merges
			WHERE current_person_id = ?`, id).Scan(&references); err != nil {
			return fmt.Errorf("check active merge lineage for person %d: %w", id, err)
		}
		if references > 0 {
			return fmt.Errorf("delete person %d: %w", id, ErrPersonMergeActive)
		}
		// A completed split releases the active lineage. Its review candidates
		// are no longer actionable and must leave with the profile before the
		// profile-value cascade reaches their RESTRICT references.
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_merge_review_candidates
			WHERE survivor_person_id = ?
			   OR (merge_id IN (SELECT merge_record.id FROM person_merges merge_record
					WHERE merge_record.current_person_id IS NULL)
				AND EXISTS (SELECT 1 FROM person_attribute_values value
					WHERE value.person_id = ? AND value.id IN (
						person_merge_review_candidates.survivor_value_id,
						person_merge_review_candidates.absorbed_value_id,
						person_merge_review_candidates.resolution_value_id
					)))`, id, id); err != nil {
			return fmt.Errorf("delete completed merge candidates for person %d: %w", id, err)
		}
		if err := s.deleteIdentityMatchCandidatesForPersonTx(ctx, tx, id); err != nil {
			return err
		}
		// Before the cascade: the edges this person stands at either end of
		// and the reviews that matched them are projected onto the surviving
		// counterpart's card, which the deletion otherwise never touches.
		if err := s.bumpPersonDeletionCounterpartVCardProjectionsTx(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET owns_display_name = FALSE WHERE person_id = ?`, id); err != nil {
			return fmt.Errorf("clear deleted person's display-name ownership: %w", err)
		}

		var uid string
		if err := tx.QueryRowContext(ctx, `SELECT vcard_uid FROM persons WHERE id = ?`, id).Scan(&uid); err == nil {
			// Record audit rows before the foreign-key cascade removes delivery policies.
			if err := s.endDeliveryPoliciesTx(ctx, tx, &Person{ID: id, VCardUID: uid}, expectedRevision+1, input.Actor, "person_deleted", false); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read person %d UID before delete: %w", id, err)
		}

		var deletedUID string
		err = tx.QueryRowContext(ctx,
			`DELETE FROM persons WHERE id = ? AND revision = ? RETURNING vcard_uid`,
			id, expectedRevision).Scan(&deletedUID)
		if errors.Is(err, sql.ErrNoRows) {
			return s.personCASMissTx(ctx, tx, id)
		}
		if err != nil {
			return fmt.Errorf("delete person %d: %w", id, err)
		}
		if err := retireDeletedPersonUIDTx(ctx, tx, deletedUID); err != nil {
			return err
		}
		_, err = s.bumpIdentityRevisionContext(ctx, tx)
		return err
	})
}

const maxPersonDeleteReferences = 5

func (s *Store) checkPersonDeleteReferencesTx(
	ctx context.Context, tx *loggedTx, id int64,
) error {
	var personCount, orgCount, candCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM person_attribute_values
		WHERE value_record_type = 'person' AND value_record_id = ?
		  AND person_id <> ?
		  AND active_until IS NULL AND superseded_at IS NULL`, id, id).Scan(&personCount); err != nil {
		return fmt.Errorf("check references to person %d: %w", id, err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM organization_attribute_values
		WHERE definition_id IN (
			SELECT id FROM attribute_definitions
			WHERE object_type = 'organization' AND value_type = 'record_reference'
		)
		  AND active_until IS NULL AND superseded_at IS NULL
		  AND value_record_type = 'person' AND value_record_id = ?`, id).Scan(&orgCount); err != nil {
		return fmt.Errorf("check organization references to person %d: %w", id, err)
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM person_merge_review_candidates candidate
		WHERE candidate.state = 'pending' AND EXISTS (
			SELECT 1 FROM person_attribute_values value
			WHERE value.id IN (
				candidate.survivor_value_id,
				candidate.absorbed_value_id,
				candidate.resolution_value_id
			)
			  AND value.value_record_type = 'person'
			  AND value.value_record_id = ?
		)`, id).Scan(&candCount); err != nil {
		return fmt.Errorf("check merge-review references to person %d: %w", id, err)
	}
	total := personCount + orgCount + candCount
	if total == 0 {
		return nil
	}

	refs := make([]PersonReference, 0, min(total, maxPersonDeleteReferences))

	if personCount > 0 && len(refs) < maxPersonDeleteReferences {
		limit := maxPersonDeleteReferences - len(refs)
		personRows, err := tx.QueryContext(ctx, `
			SELECT pav.person_id, p.display_name, ad.slug, ad.cardinality, pav.ordinal
			FROM person_attribute_values pav
			JOIN persons p ON p.id = pav.person_id
			JOIN attribute_definitions ad ON ad.id = pav.definition_id
			WHERE pav.value_record_type = 'person' AND pav.value_record_id = ?
			  AND pav.person_id <> ?
			  AND pav.active_until IS NULL AND pav.superseded_at IS NULL
			ORDER BY pav.person_id, ad.slug, pav.ordinal, pav.id
			LIMIT ?`, id, id, limit)
		if err != nil {
			return fmt.Errorf("load person references to person %d: %w", id, err)
		}
		for personRows.Next() {
			var ownerID int64
			var ownerName sql.NullString
			var slug, cardinality string
			var ordinal int
			if err := personRows.Scan(&ownerID, &ownerName, &slug, &cardinality, &ordinal); err != nil {
				_ = personRows.Close()
				return fmt.Errorf("scan person reference to person %d: %w", id, err)
			}
			ref := PersonReference{
				Kind: "person", OwnerID: ownerID, OwnerName: ownerName.String, FieldSlug: slug,
			}
			if cardinality == string(AttributeCardinalityMulti) {
				ref.Ordinal = new(ordinal)
			}
			refs = append(refs, ref)
		}
		if err := personRows.Err(); err != nil {
			_ = personRows.Close()
			return fmt.Errorf("iterate person references to person %d: %w", id, err)
		}
		if err := personRows.Close(); err != nil {
			return fmt.Errorf("close person references to person %d: %w", id, err)
		}
	}

	if orgCount > 0 && len(refs) < maxPersonDeleteReferences {
		limit := maxPersonDeleteReferences - len(refs)
		orgRows, err := tx.QueryContext(ctx, `
			SELECT oav.organization_id, o.name, ad.slug, ad.cardinality, oav.ordinal
			FROM organization_attribute_values oav
			JOIN organizations o ON o.id = oav.organization_id
			JOIN attribute_definitions ad ON ad.id = oav.definition_id
			WHERE oav.definition_id IN (
				SELECT id FROM attribute_definitions
				WHERE object_type = 'organization' AND value_type = 'record_reference'
			)
			  AND oav.active_until IS NULL AND oav.superseded_at IS NULL
			  AND oav.value_record_type = 'person' AND oav.value_record_id = ?
			ORDER BY oav.organization_id, ad.slug, oav.ordinal, oav.id
			LIMIT ?`, id, limit)
		if err != nil {
			return fmt.Errorf("load organization references to person %d: %w", id, err)
		}
		for orgRows.Next() {
			var ownerID int64
			var ownerName sql.NullString
			var slug, cardinality string
			var ordinal int
			if err := orgRows.Scan(&ownerID, &ownerName, &slug, &cardinality, &ordinal); err != nil {
				_ = orgRows.Close()
				return fmt.Errorf("scan organization reference to person %d: %w", id, err)
			}
			ref := PersonReference{
				Kind: "organization", OwnerID: ownerID, OwnerName: ownerName.String, FieldSlug: slug,
			}
			if cardinality == string(AttributeCardinalityMulti) {
				ref.Ordinal = new(ordinal)
			}
			refs = append(refs, ref)
		}
		if err := orgRows.Err(); err != nil {
			_ = orgRows.Close()
			return fmt.Errorf("iterate organization references to person %d: %w", id, err)
		}
		if err := orgRows.Close(); err != nil {
			return fmt.Errorf("close organization references to person %d: %w", id, err)
		}
	}

	if candCount > 0 && len(refs) < maxPersonDeleteReferences {
		limit := maxPersonDeleteReferences - len(refs)
		candRows, err := tx.QueryContext(ctx, `
			SELECT candidate.id, candidate.merge_id, candidate.survivor_person_id,
			       p.display_name, ad.slug
			FROM person_merge_review_candidates candidate
			JOIN persons p ON p.id = candidate.survivor_person_id
			JOIN attribute_definitions ad ON ad.id = candidate.definition_id
			WHERE candidate.state = 'pending' AND EXISTS (
				SELECT 1 FROM person_attribute_values value
				WHERE value.id IN (
					candidate.survivor_value_id,
					candidate.absorbed_value_id,
					candidate.resolution_value_id
				)
				  AND value.value_record_type = 'person'
				  AND value.value_record_id = ?
			)
			ORDER BY candidate.id
			LIMIT ?`, id, limit)
		if err != nil {
			return fmt.Errorf("load merge-review references to person %d: %w", id, err)
		}
		for candRows.Next() {
			var candidateID, mergeID, ownerID int64
			var ownerName sql.NullString
			var slug string
			if err := candRows.Scan(&candidateID, &mergeID, &ownerID, &ownerName, &slug); err != nil {
				_ = candRows.Close()
				return fmt.Errorf("scan merge-review reference to person %d: %w", id, err)
			}
			refs = append(refs, PersonReference{
				Kind: "merge_review_candidate", OwnerID: ownerID, OwnerName: ownerName.String,
				FieldSlug: slug, CandidateID: candidateID, MergeID: mergeID,
			})
		}
		if err := candRows.Err(); err != nil {
			_ = candRows.Close()
			return fmt.Errorf("iterate merge-review references to person %d: %w", id, err)
		}
		if err := candRows.Close(); err != nil {
			return fmt.Errorf("close merge-review references to person %d: %w", id, err)
		}
	}

	return &PersonReferencedError{PersonID: id, Total: total, References: refs}
}

// UnbindPersonParticipantContext detaches a single archived participant from a
// durable person profile, cuts its identity links to remaining members (keeping
// remaining members connected), rejects accepted match candidates across the
// cut so identity sweep will not re-link it automatically, and recomputes
// derived activity and revision state. Returns ErrPersonMergeActive when the
// participant belongs to an active unsplit merge lineage.
func (s *Store) UnbindPersonParticipantContext(
	ctx context.Context, personID, participantID, expectedRevision int64,
) (*Person, error) {
	if personID <= 0 {
		return nil, ErrPersonNotFound
	}
	if participantID <= 0 {
		return nil, fmt.Errorf("unbind participant %d: %w", participantID, ErrInvalidParticipantID)
	}
	if expectedRevision < 0 {
		return nil, ErrPersonRevisionConflict
	}
	return retryContendedWrite(ctx, s, "unbind person participant", func() (*Person, error) {
		return s.unbindPersonParticipantOnce(ctx, personID, participantID, expectedRevision)
	})
}

func (s *Store) unbindPersonParticipantOnce(
	ctx context.Context, personID, participantID, expectedRevision int64,
) (*Person, error) {
	var updated *Person
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var revision int64
		err := tx.QueryRowContext(ctx,
			`SELECT revision FROM persons WHERE id = ?`+s.dialect.SelectForUpdate(),
			personID).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPersonNotFound
		}
		if err != nil {
			return fmt.Errorf("lock person %d for participant unbind: %w", personID, err)
		}
		if revision != expectedRevision {
			return ErrPersonRevisionConflict
		}
		var bound bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_participants WHERE person_id = ? AND participant_id = ?
		)`, personID, participantID).Scan(&bound); err != nil {
			return fmt.Errorf("check participant %d binding on person %d: %w", participantID, personID, err)
		}
		if !bound {
			return fmt.Errorf("participant %d on person %d: %w", participantID, personID, ErrPersonParticipantNotBound)
		}
		var inActiveMerge bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1
			FROM person_merge_participants lineage
			JOIN person_merges merge_record ON merge_record.id = lineage.merge_id
			WHERE merge_record.current_person_id = ?
			  AND lineage.participant_id = ?
			  AND lineage.split_id IS NULL
		)`, personID, participantID).Scan(&inActiveMerge); err != nil {
			return fmt.Errorf("check active merge lineage for participant %d on person %d: %w",
				participantID, personID, err)
		}
		if inActiveMerge {
			return fmt.Errorf("unbind participant %d from person %d: %w",
				participantID, personID, ErrPersonMergeActive)
		}

		cleanCards, err := s.cleanCardDAVResourcesTx(ctx, tx, 0, personID)
		if err != nil {
			return err
		}
		inferenceBefore, err := s.captureInferenceExportPeopleTx(ctx, tx, personID)
		if err != nil {
			return err
		}

		if err := s.cutPersonSplitLinksTx(ctx, tx, personID, []int64{participantID}, nil); err != nil {
			return err
		}
		if err := s.suppressPersonParticipantMatchTx(ctx, tx, personID, participantID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM person_participants WHERE person_id = ? AND participant_id = ?`,
			personID, participantID); err != nil {
			return fmt.Errorf("unbind participant %d from person %d: %w", participantID, personID, err)
		}
		if err := activityrecord.MarkContactsDirty(ctx, s.coreTx(tx), personID); err != nil {
			return err
		}
		identityRevision, err := s.bumpIdentityRevisionContext(ctx, tx)
		if err != nil {
			return err
		}
		accountRevision, err := dbcore.AccountIdentityRevision(ctx, tx)
		if err != nil {
			return err
		}
		revisions := activityrecord.Revisions{
			IdentityRevision:        identityRevision,
			AccountIdentityRevision: accountRevision,
		}
		contactIDs, err := s.reclassifyPersonActivityTx(ctx, tx, []int64{personID}, revisions)
		if err != nil {
			return err
		}
		for _, contactPersonID := range contactIDs {
			if err := activityrecord.RecomputeContact(ctx, s.coreTx(tx), s.ActivityRules(), contactPersonID, revisions, true); err != nil {
				return err
			}
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
			return err
		}
		if err := s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID); err != nil {
			return err
		}
		if err := s.invalidateInferenceExportChangesTx(ctx, tx, inferenceBefore); err != nil {
			return err
		}
		if err := s.refreshCardDAVLocalHashesTx(ctx, tx, cleanCards); err != nil {
			return err
		}
		updated, err = s.getPersonTx(ctx, tx, personID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// retireDeletedPersonUIDTx reserves a deleted person's UID so no later
// person, including one imported from a CardDAV card, can adopt it.
func retireDeletedPersonUIDTx(ctx context.Context, tx *loggedTx, uid string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_uid_aliases
		(retired_uid, surviving_person_id, reason) VALUES (?, NULL, 'deletion')
		ON CONFLICT (retired_uid) DO NOTHING`, uid); err != nil {
		return fmt.Errorf("retire deleted person UID: %w", err)
	}
	return nil
}

func (s *Store) deleteIdentityMatchCandidatesForPersonTx(
	ctx context.Context, tx *loggedTx, personID int64,
) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM identity_match_candidates
		WHERE (left_kind = ? AND left_id = ?)
		   OR (right_kind = ? AND right_id = ?)
		   OR (left_kind = ? AND left_id IN (
			SELECT id FROM person_contact_points WHERE person_id = ?
		   ))
		   OR (right_kind = ? AND right_id IN (
			SELECT id FROM person_contact_points WHERE person_id = ?
		   ))`,
		IdentityMatchPerson, personID, IdentityMatchPerson, personID,
		IdentityMatchContactPoint, personID,
		IdentityMatchContactPoint, personID,
	); err != nil {
		return fmt.Errorf("delete identity match candidates for person %d: %w", personID, err)
	}
	return nil
}

func (s *Store) GetPerson(id int64) (*Person, error) {
	return s.GetPersonContext(context.Background(), id)
}

func (s *Store) GetPersonContext(ctx context.Context, id int64) (*Person, error) {
	var person *Person
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		person, err = s.getPersonTx(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return person, nil
}

// GetPersonByUIDContext resolves a current person UID, a retired UID that
// still aliases a surviving person, or a UID on a CardDAV resource bound to
// one person. It rejects a remote UID that identifies different people in
// different address books.
func (s *Store) GetPersonByUIDContext(ctx context.Context, uid string) (*Person, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return nil, ErrPersonNotFound
	}
	var person *Person
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT person_id FROM (
			SELECT id AS person_id FROM persons WHERE vcard_uid = ?
			UNION
			SELECT surviving_person_id AS person_id FROM person_uid_aliases
				WHERE retired_uid = ? AND surviving_person_id IS NOT NULL
			UNION
			SELECT person_id FROM carddav_resources
				WHERE remote_uid = ? AND person_id IS NOT NULL
		) resolved ORDER BY person_id`, uid, uid, uid)
		if err != nil {
			return fmt.Errorf("resolve person UID: %w", err)
		}
		defer func() { _ = rows.Close() }()
		var personID int64
		count := 0
		for rows.Next() {
			if err := rows.Scan(&personID); err != nil {
				return fmt.Errorf("scan person UID resolution: %w", err)
			}
			count++
			if count > 1 {
				return ErrPersonUIDAmbiguous
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate person UID resolution: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close person UID resolution: %w", err)
		}
		if count == 0 {
			return ErrPersonNotFound
		}
		person, err = s.getPersonTx(ctx, tx, personID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return person, nil
}

// ListPersonUIDsContext returns the person's canonical vCard UID followed by
// every retired UID that currently resolves to that person. Cross-system
// links can keep using an old UID across a merge and split reversal.
func (s *Store) ListPersonUIDsContext(ctx context.Context, id int64) ([]string, error) {
	var result []string
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		person, err := s.getPersonTx(ctx, tx, id)
		if err != nil {
			return err
		}
		result = append(result, person.VCardUID)
		rows, err := tx.QueryContext(ctx, `SELECT retired_uid
			FROM person_uid_aliases
			WHERE surviving_person_id = ?
			ORDER BY retired_uid`, id)
		if err != nil {
			return fmt.Errorf("list retired UIDs for person %d: %w", id, err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var uid string
			if err := rows.Scan(&uid); err != nil {
				return fmt.Errorf("scan retired UID for person %d: %w", id, err)
			}
			result = append(result, uid)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate retired UIDs for person %d: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) ListPersons() ([]Person, error) {
	return s.ListPersonsContext(context.Background())
}

func (s *Store) ListPersonsContext(ctx context.Context) ([]Person, error) {
	var persons []Person
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		var err error
		persons, err = s.listPersonsTx(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return persons, nil
}

func (s *Store) UpdatePersonDisplayName(
	id, expectedRevision int64, displayName *string,
) (*Person, error) {
	return s.UpdatePersonDisplayNameContext(context.Background(), id, expectedRevision, displayName)
}

func (s *Store) UpdatePersonDisplayNameContext(
	ctx context.Context, id, expectedRevision int64, displayName *string,
) (*Person, error) {
	if displayName != nil {
		if err := validatePersonNameText("display_name", *displayName); err != nil {
			return nil, err
		}
	}
	displayName = normalizePersonDisplayName(displayName)
	// The rename locks the identity row, this person, and then every
	// relationship counterpart; relationship writes lock the same person
	// rows in their own order. On PostgreSQL the two can deadlock, so a
	// deadlock victim starts over from a clean transaction.
	return retryContendedWrite(ctx, s, "update person display name",
		func() (*Person, error) {
			return s.updatePersonDisplayNameOnce(ctx, id, expectedRevision, displayName)
		})
}

func (s *Store) updatePersonDisplayNameOnce(
	ctx context.Context, id, expectedRevision int64, displayName *string,
) (*Person, error) {
	var person *Person
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var previousName sql.NullString
		var ownerID sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT display_name, display_name_source_name_id FROM persons WHERE id = ? AND revision = ?`,
			id, expectedRevision,
		).Scan(&previousName, &ownerID)
		if errors.Is(err, sql.ErrNoRows) {
			return s.personCASMissTx(ctx, tx, id)
		}
		if err != nil {
			return fmt.Errorf("read person %d display name: %w", id, err)
		}
		nameChanged := previousName.Valid
		if displayName != nil {
			nameChanged = !previousName.Valid || previousName.String != *displayName
		}

		// An unchanged name keeps its owning inferred row, so the link stays.
		releaseOwner := ""
		if nameChanged {
			releaseOwner = "display_name_source_name_id = NULL,"
		}
		var updatedID int64
		if err := s.reviewInferenceExportChangesTx(ctx, tx, id, func() error {
			err := tx.QueryRowContext(ctx, fmt.Sprintf(`
				UPDATE persons
				SET display_name = ?, %s
				    revision = revision + 1,
				    vcard_projection_revision = vcard_projection_revision + 1,
				    updated_at = %s
				WHERE id = ? AND revision = ?
				RETURNING id
			`, releaseOwner, s.dialect.Now()), displayName, id, expectedRevision).Scan(&updatedID)
			if errors.Is(err, sql.ErrNoRows) {
				return s.personCASMissTx(ctx, tx, id)
			}
			if err != nil {
				return fmt.Errorf("update person %d: %w", id, err)
			}
			if nameChanged && ownerID.Valid {
				if err := s.supersedePersonNameTx(ctx, tx, id, ownerID.Int64, nil); err != nil {
					return fmt.Errorf("supersede formatted name for person %d: %w", id, err)
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE carddav_resources SET owns_display_name = FALSE WHERE person_id = ?`, updatedID); err != nil {
				return fmt.Errorf("retain local display-name ownership: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}

		// Preserve the person revision contract, but invalidate analytics only
		// when the normalized display name actually changed.
		if nameChanged {
			if err := s.bumpPersonDisplayNameRevisionContext(ctx, tx); err != nil {
				return err
			}
		}
		if err := s.bumpDisplayNameCounterpartVCardProjectionsTx(
			ctx, tx, updatedID,
		); err != nil {
			return err
		}
		person, err = s.getPersonTx(ctx, tx, updatedID)
		if err != nil {
			return err
		}
		return s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, updatedID)
	})
	if err != nil {
		return nil, err
	}
	return person, nil
}

func (s *Store) personCASMissTx(ctx context.Context, tx *loggedTx, id int64) error {
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`, id).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPersonNotFound
	}
	if err != nil {
		return fmt.Errorf("check person %d after revision miss: %w", id, err)
	}
	return ErrPersonRevisionConflict
}

func (s *Store) getPersonTx(ctx context.Context, tx *loggedTx, id int64) (*Person, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id, p.vcard_uid, p.display_name, p.revision, p.created_at, p.updated_at,
		       pp.participant_id
		FROM persons p
		LEFT JOIN person_participants pp ON pp.person_id = p.id
		WHERE p.id = ?
		ORDER BY pp.participant_id
	`, id)
	if err != nil {
		return nil, fmt.Errorf("get person %d: %w", id, err)
	}
	defer func() { _ = rows.Close() }()

	var person *Person
	for rows.Next() {
		rowPerson, participantID, err := scanPersonBinding(rows)
		if err != nil {
			return nil, fmt.Errorf("scan person %d: %w", id, err)
		}
		if person == nil {
			person = rowPerson
			person.ParticipantIDs = []int64{}
		}
		if participantID.Valid {
			person.ParticipantIDs = append(person.ParticipantIDs, participantID.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person %d: %w", id, err)
	}
	if person == nil {
		return nil, ErrPersonNotFound
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close person %d rows: %w", id, err)
	}
	bindings, err := s.listCardDAVBindingsTx(ctx, tx, []int64{id})
	if err != nil {
		return nil, err
	}
	if len(bindings[id]) > 0 {
		person.CardDAVBindings = bindings[id]
	}
	return person, nil
}

func (s *Store) listPersonsTx(ctx context.Context, tx *loggedTx) ([]Person, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id, p.vcard_uid, p.display_name, p.revision, p.created_at, p.updated_at,
		       pp.participant_id
		FROM persons p
		LEFT JOIN person_participants pp ON pp.person_id = p.id
		ORDER BY CASE WHEN p.display_name IS NULL THEN 1 ELSE 0 END,
		         LOWER(p.display_name), p.id, pp.participant_id
	`)
	if err != nil {
		return nil, fmt.Errorf("list persons: %w", err)
	}
	defer func() { _ = rows.Close() }()

	persons := make([]Person, 0)
	for rows.Next() {
		person, participantID, err := scanPersonBinding(rows)
		if err != nil {
			return nil, fmt.Errorf("scan person: %w", err)
		}
		if len(persons) == 0 || persons[len(persons)-1].ID != person.ID {
			person.ParticipantIDs = []int64{}
			persons = append(persons, *person)
		}
		if participantID.Valid {
			last := len(persons) - 1
			persons[last].ParticipantIDs = append(persons[last].ParticipantIDs, participantID.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate persons: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close person list rows: %w", err)
	}
	bindings, err := s.listAllCardDAVBindingsTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	for index := range persons {
		if len(bindings[persons[index].ID]) > 0 {
			persons[index].CardDAVBindings = bindings[persons[index].ID]
		}
	}
	return persons, nil
}

func personIDsForParticipantsTx(ctx context.Context, tx *loggedTx, participantIDs []int64) ([]int64, error) {
	if len(participantIDs) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(participantIDs)), ",")
	args := make([]any, len(participantIDs))
	for i, id := range participantIDs {
		args[i] = id
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT person_id FROM person_participants
		WHERE participant_id IN (%s)
		GROUP BY person_id
		ORDER BY person_id
	`, placeholders), args...)
	if err != nil {
		return nil, fmt.Errorf("look up participant person bindings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	personIDs := make([]int64, 0, 2)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan participant person binding: %w", err)
		}
		personIDs = append(personIDs, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate participant person bindings: %w", err)
	}
	return personIDs, nil
}

// personForClusterUnionTx resolves the single person covering the union of
// a's and b's clusters: (0, members, nil) when no member is bound, the
// person's ID when exactly one person covers the union, and a
// PersonBindingConflictError when the union spans two curated people.
// Link and merge use it both to refuse combining different persons and to
// fill the covering person's bindings across the just-combined cluster.
func (s *Store) personForClusterUnionTx(
	ctx context.Context, tx *loggedTx, a, b int64, edges []linkEdge,
) (int64, []int64, error) {
	members := componentOf(a, edges)
	for id := range componentOf(b, edges) {
		members[id] = struct{}{}
	}
	ids := make([]int64, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	personIDs, err := personIDsForParticipantsTx(ctx, tx, ids)
	if err != nil {
		return 0, nil, err
	}
	if len(personIDs) > 1 {
		return 0, nil, newPersonBindingConflict(personIDs)
	}
	if len(personIDs) == 0 {
		return 0, ids, nil
	}
	return personIDs[0], ids, nil
}

func (s *Store) PersonForParticipants(participantIDs []int64) (*Person, error) {
	return s.PersonForParticipantsContext(context.Background(), participantIDs)
}

// PersonForParticipantsContext returns the single person bound to any of the
// given participants, or nil when none is. Participants of one identity
// cluster are bound all-or-none to at most one person (link, merge, and
// promotion all enforce this), so callers pass a cluster's member IDs to
// resolve the cluster's curated person. Returns a PersonBindingConflictError
// if the IDs unexpectedly span two persons.
func (s *Store) PersonForParticipantsContext(
	ctx context.Context, participantIDs []int64,
) (*Person, error) {
	var person *Person
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		personIDs, err := personIDsForParticipantsTx(ctx, tx, participantIDs)
		if err != nil {
			return err
		}
		if len(personIDs) > 1 {
			return newPersonBindingConflict(personIDs)
		}
		if len(personIDs) == 0 {
			return nil
		}
		person, err = s.getPersonTx(ctx, tx, personIDs[0])
		return err
	})
	if err != nil {
		return nil, err
	}
	return person, nil
}

// mergePersonBindingsTx carries the covering person's bindings through a
// participant merge: the absorbed participant's binding is dropped and every
// surviving member of the combined cluster is bound, so the person exactly
// covers the merged cluster. Reports whether any binding changed. Callers
// must have resolved personID via personForClusterUnionTx, which rejects
// merges that would combine two different persons.
func (s *Store) mergePersonBindingsTx(
	ctx context.Context, tx *loggedTx, personID, absorbed, survivor int64, members []int64,
) (bool, error) {
	owned, err := cardDAVBindingOwnershipTx(ctx, tx, personID, members)
	if err != nil {
		return false, err
	}
	// The survivor takes the place of the absorbed member. Other members keep
	// what they have.
	var matched bool
	err = tx.QueryRowContext(ctx, `SELECT match_owned FROM person_participants WHERE participant_id = ?`, absorbed).Scan(&matched)
	bound := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("check absorbed person member %d: %w", absorbed, err)
	}
	added := matched
	if !bound {
		// Contacts linked to the absorbed one join because of the survivor.
		err = tx.QueryRowContext(ctx, `SELECT match_owned FROM person_participants WHERE participant_id = ?`, survivor).Scan(&added)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("check surviving person member %d: %w", survivor, err)
		}
	}
	result, err := tx.ExecContext(ctx,
		`DELETE FROM person_participants WHERE participant_id = ?`, absorbed)
	if err != nil {
		return false, fmt.Errorf("drop absorbed person binding for participant %d: %w", absorbed, err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check absorbed person binding for participant %d: %w", absorbed, err)
	}
	survivors := make([]int64, 0, len(members))
	for _, memberID := range members {
		if memberID != absorbed {
			survivors = append(survivors, memberID)
		}
	}
	filled, err := s.bindPersonParticipantsOwnedTx(ctx, tx, personID, survivors, personMemberOwner{cardDAV: owned, match: added})
	if err == nil && !owned {
		err = confirmCardDAVParticipantBindingsTx(ctx, tx, personID, survivors)
	}
	if err == nil && bound && !matched {
		err = confirmMatchedMembersTx(ctx, tx, []int64{survivor})
	}
	if err != nil {
		return false, err
	}
	if removed > 0 {
		if err := activityrecord.MarkContactsDirty(ctx, s.coreTx(tx), personID); err != nil {
			return false, err
		}
	}
	return removed > 0 || filled, nil
}

// bumpPersonRevisionsTx advances the person record's compare-and-swap token
// after a component or binding write. Every such write also changes the
// person's native vCard projection, so the projection revision moves in the
// same statement — keeping the two together means a new profile-component
// writer cannot pick up the CAS bump and silently miss the projection one.
func (s *Store) bumpPersonRevisionsTx(ctx context.Context, tx *loggedTx, personIDs ...int64) error {
	placeholders, args := sortedIDPlaceholders(personIDs)
	if placeholders == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE persons
		SET revision = revision + 1,
		    vcard_projection_revision = vcard_projection_revision + 1,
		    updated_at = %s
		WHERE id IN (%s)
	`, s.dialect.Now(), placeholders), args...); err != nil {
		return fmt.Errorf("bump person revisions: %w", err)
	}
	return nil
}

// bumpPersonRecordRevisionsTx advances only the person's enrichment/CAS
// generation. Callers whose mutation already owns the vCard projection bump
// use this instead of bumpPersonRevisionsTx to avoid moving that projection
// token twice.
func (s *Store) bumpPersonRecordRevisionsTx(
	ctx context.Context, tx *loggedTx, personIDs ...int64,
) error {
	placeholders, args := sortedIDPlaceholders(personIDs)
	if placeholders == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		UPDATE persons SET revision = revision + 1, updated_at = %s
		WHERE id IN (%s)
	`, s.dialect.Now(), placeholders), args...); err != nil {
		return fmt.Errorf("bump person record revisions: %w", err)
	}
	return nil
}

func sortedComponentMembers(id int64, edges []linkEdge) []int64 {
	component := componentOf(id, edges)
	members := make([]int64, 0, len(component))
	for memberID := range component {
		members = append(members, memberID)
	}
	slices.Sort(members)
	return members
}

func newPersonBindingConflict(ids []int64) error {
	ids = append([]int64(nil), ids...)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	return &PersonBindingConflictError{PersonIDs: ids}
}

func normalizePersonDisplayName(value *string) *string {
	if value == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func newVCardUID() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", fmt.Errorf("generate person vCard UID: %w", err)
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

func scanPersonBinding(row scanner) (*Person, sql.NullInt64, error) {
	var person Person
	var displayName sql.NullString
	var participantID sql.NullInt64
	if err := row.Scan(
		&person.ID, &person.VCardUID, &displayName, &person.Revision,
		&person.CreatedAt, &person.UpdatedAt, &participantID,
	); err != nil {
		return nil, sql.NullInt64{}, err
	}
	if displayName.Valid {
		person.DisplayName = &displayName.String
	}
	return &person, participantID, nil
}

// PersonInSources reports whether any participant appears in a granted source.
func (s *Store) PersonInSources(ctx context.Context, participantIDs, sourceIDs []int64) (bool, error) {
	if len(participantIDs) == 0 || len(sourceIDs) == 0 {
		return false, nil
	}
	ps, ss := placeholders(len(participantIDs)), placeholders(len(sourceIDs))
	query := fmt.Sprintf(`SELECT EXISTS (SELECT 1 FROM messages m WHERE m.sender_id IN (%s) AND m.source_id IN (%s)) OR
 EXISTS (SELECT 1 FROM message_recipients r JOIN messages m ON m.id = r.message_id WHERE r.participant_id IN (%s) AND m.source_id IN (%s)) OR
 EXISTS (SELECT 1 FROM conversation_participants cp JOIN conversations c ON c.id = cp.conversation_id WHERE cp.participant_id IN (%s) AND c.source_id IN (%s))`, ps, ss, ps, ss, ps, ss)
	args := make([]any, 0, 3*(len(participantIDs)+len(sourceIDs)))
	for range 3 {
		for _, id := range participantIDs {
			args = append(args, id)
		}
		for _, id := range sourceIDs {
			args = append(args, id)
		}
	}
	var found bool
	if err := s.db.QueryRowContext(ctx, s.Rebind(query), args...).Scan(&found); err != nil {
		return false, fmt.Errorf("check person in sources: %w", err)
	}
	return found, nil
}
