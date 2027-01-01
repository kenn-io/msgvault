package carddav

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vcard"
	"go.kenn.io/msgvault/internal/vcardmap"
)

type Mutation struct {
	// autoPublishBookID pins new automatic publications to the book just pulled.
	autoPublishBookID int64
	explicitPublish   bool
	PersonID          int64
	Desired           bool
	// A nonzero ExpectedAddressBookID must match the write target and any
	// existing publication. For an unpublished person, record an exclusion
	// from automatic publication.
	ExpectedAddressBookID int64
}

func (s *Service) PublishPerson(ctx context.Context, personID int64) error {
	return s.mutate(ctx, Mutation{PersonID: personID, Desired: true, explicitPublish: true})
}

func (s *Service) UnpublishPerson(ctx context.Context, personID int64) error {
	return s.UnpublishPersonFromBook(ctx, personID, 0)
}

// UnpublishPersonFromBook unpublishes only from expectedBookID when it is
// nonzero; zero keeps UnpublishPerson's behavior.
func (s *Service) UnpublishPersonFromBook(ctx context.Context, personID, expectedBookID int64) error {
	return s.mutate(ctx, Mutation{PersonID: personID, Desired: false, ExpectedAddressBookID: expectedBookID})
}

// ReconcilePublications runs in person-ID order. A person's failure does not
// prevent later people from being considered; an account-wide retry gate stops
// the sweep immediately.
func (s *Service) ReconcilePublications(ctx context.Context) error {
	if err := s.recoverPendingConflictMutations(ctx); err != nil {
		return err
	}
	return s.reconcilePublications(ctx, nil)
}

// recoverPendingPublications resolves only ambiguous in-flight mutations.
// Sync calls it before pull so a successful remote write whose response was
// lost is not mistaken for a new remote edit. Settled desired publications
// remain in the normal post-pull reconciliation phase.
func (s *Service) recoverPendingPublications(ctx context.Context) (map[int64]bool, error) {
	ids, err := s.scopedPublicationIDs(ctx)
	if err != nil {
		return nil, err
	}
	recovered := make(map[int64]bool)
	var failures []error
	if err := s.recoverPendingConflictMutations(ctx); err != nil {
		return recovered, err
	}
	for _, personID := range ids {
		attempted, err := s.reconcilePersonPublication(ctx, personID, true)
		if attempted {
			recovered[personID] = true
		}

		if isGlobalSyncFailure(ctx, err) || retryStatus(err) != nil {
			return recovered, err
		}
		if publicationNeedsReview(err) || errors.Is(err, ErrGroupCard) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("reconcile CardDAV publication for person %d: %w", personID, err))
		}
	}
	return recovered, errors.Join(failures...)
}

func (s *Service) reconcilePublications(ctx context.Context, skip map[int64]bool) error {
	ids, err := s.scopedPublicationIDs(ctx)
	if err != nil {
		return err
	}
	var failures []error
	for _, personID := range ids {
		if skip[personID] {
			continue
		}
		_, err := s.reconcilePersonPublication(ctx, personID, false)

		if isGlobalSyncFailure(ctx, err) || retryStatus(err) != nil {
			return err
		}
		if publicationNeedsReview(err) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("reconcile CardDAV publication for person %d: %w", personID, err))
		}
	}
	return errors.Join(failures...)
}

func publicationNeedsReview(err error) bool {
	return errors.Is(err, ErrCardDAVConflictPending) || errors.Is(err, store.ErrCardDAVInferenceReviewRequired)
}

func (s *Service) publishByPolicy(ctx context.Context, book carddavrecord.AddressBook) error {
	ids, err := s.repo.ListAutoPublishPersonIDs(ctx, book.AccountID)
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range ids {
		err := s.mutate(ctx, Mutation{PersonID: id, Desired: true, autoPublishBookID: book.ID})
		switch {
		case err == nil:
			continue
		case isGlobalSyncFailure(ctx, err) || retryStatus(err) != nil:
			return err
		case publicationNeedsReview(err), errors.Is(err, ErrGroupCard), errors.Is(err, carddavrecord.ErrResourceAmbiguous),
			errors.Is(err, carddavrecord.ErrNoWriteTarget), errors.Is(err, store.ErrPersonNotFound),
			errors.Is(err, carddavrecord.ErrPublicationChanged), errors.Is(err, carddavrecord.ErrPublicationPending),
			errors.Is(err, errWithdrawnCreate):
			continue
		default:
			slog.WarnContext(ctx, "CardDAV automatic publication failed", "person_id", id, "error", err)
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// A withdrawn create still needs a fresh publication. Report that to a direct
// caller, but let automatic recovery proceed with the rest of the sync.
var errWithdrawnCreate = fmt.Errorf("%w: discarded withdrawn chat handles", store.ErrCardDAVReviewStale)

func (s *Service) reconcilePersonPublication(ctx context.Context, personID int64, pendingOnly bool) (bool, error) {
	release, err := s.store.AcquireCardDAVPersonOperation(ctx, personID)
	if err != nil {
		return false, err
	}
	defer release()
	publication, err := s.repo.GetPublication(ctx, personID)
	if errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pendingOnly && publication.PendingOperation == "" {
		return false, nil
	}
	err = s.mutateUnlocked(ctx, Mutation{PersonID: personID, Desired: publication.Desired})
	if errors.Is(err, errWithdrawnCreate) {
		return true, nil
	}
	return true, err
}

func (s *Service) mutate(ctx context.Context, mutation Mutation) error {
	if s == nil || s.store == nil {
		return errors.New("CardDAV service is not configured")
	}
	release, err := s.store.AcquireCardDAVPersonOperation(ctx, mutation.PersonID)
	if err != nil {
		return err
	}
	defer release()
	return s.mutateUnlocked(ctx, mutation)
}

func (s *Service) mutateUnlocked(ctx context.Context, mutation Mutation) error {
	if s == nil || s.store == nil || s.remote == nil || mutation.PersonID <= 0 {
		return errors.New("CardDAV service is not configured")
	}
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout())
	defer cancel()
	if mutation.autoPublishBookID != 0 {
		if err := s.checkRetry(operationCtx); err != nil {
			return err
		}
		return s.publishCurrentUnlocked(operationCtx, mutation, "")
	}
	existing, publicationErr := s.repo.GetPublication(operationCtx, mutation.PersonID)
	if publicationErr == nil && existing.AddressBookID > 0 {
		if err := s.requireOwnBook(operationCtx, existing.AddressBookID); err != nil {
			return err
		}
	}
	if err := s.checkRetry(operationCtx); err != nil {
		return err
	}
	if expected := mutation.ExpectedAddressBookID; expected != 0 &&
		(mutation.Desired || !errors.Is(publicationErr, carddavrecord.ErrPublicationNotFound)) &&
		(publicationErr != nil || existing.AddressBookID != expected) {
		if publicationErr != nil && !errors.Is(publicationErr, carddavrecord.ErrPublicationNotFound) {
			return publicationErr
		}
		return carddavrecord.ErrPublicationChanged
	}
	if publicationErr == nil && existing.PendingOperation != "" {
		if conflict, conflictErr := s.repo.GetUnresolvedConflictForMapping(
			operationCtx, existing.AddressBookID, existing.Href,
		); conflictErr == nil {
			return &ConflictError{ID: conflict.ID}
		} else if !errors.Is(conflictErr, carddavrecord.ErrConflictNotFound) {
			return conflictErr
		}
		if existing.Desired != mutation.Desired {
			if !mutation.Desired && existing.PendingOperation == carddavrecord.MutationCreate {
				return s.cancelPendingCreateUnlocked(operationCtx, existing, mutation.ExpectedAddressBookID)
			}
			return carddavrecord.ErrPublicationPending
		}
		existing.RecoveryOnly, existing.ExpectedAddressBookID = true, mutation.ExpectedAddressBookID
		return s.executeMutation(operationCtx, existing)
	} else if publicationErr != nil && !errors.Is(publicationErr, carddavrecord.ErrPublicationNotFound) {
		return publicationErr
	}
	if !mutation.Desired && errors.Is(publicationErr, carddavrecord.ErrPublicationNotFound) {
		// A person queued for automatic publication may have no intent yet.
		// Leave any imported source card intact.
		books, err := s.scopedBooks(operationCtx)
		if err != nil {
			return err
		}
		if book, ok := writeTarget(books); ok {
			if mutation.ExpectedAddressBookID != 0 && book.ID != mutation.ExpectedAddressBookID {
				return carddavrecord.ErrPublicationChanged
			}
			return s.store.OptOutUnpublishedCardDAVPersonContext(operationCtx, book.ID, mutation.PersonID)
		}
		if mutation.ExpectedAddressBookID != 0 {
			return carddavrecord.ErrPublicationChanged
		}
		_, err = s.store.GetPersonContext(operationCtx, mutation.PersonID)
		return err
	}

	if mutation.Desired {
		return s.publishCurrentUnlocked(operationCtx, mutation, "")
	}

	account, err := s.scopedAccount(operationCtx)
	if err != nil {
		return err
	}
	if account == nil {
		return carddavrecord.ErrNoWriteTarget
	}
	books, err := s.scopedBooks(operationCtx)
	if err != nil {
		return err
	}
	book, ok := writeTarget(books)
	if !ok {
		return carddavrecord.ErrNoWriteTarget
	}
	person, err := s.store.GetPersonContext(operationCtx, mutation.PersonID)
	if err != nil {
		return err
	}
	resource, err := s.repo.GetResourceForPerson(operationCtx, book.ID, mutation.PersonID)
	if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
		return err
	}
	if errors.Is(err, carddavrecord.ErrResourceNotFound) {
		resource = nil
	}
	if resource != nil {
		if conflict, conflictErr := s.repo.GetUnresolvedConflictForMapping(
			operationCtx, resource.AddressBookID, resource.Href,
		); conflictErr == nil {
			return &ConflictError{ID: conflict.ID}
		} else if !errors.Is(conflictErr, carddavrecord.ErrConflictNotFound) {
			return conflictErr
		}
	}
	href, err := s.publicationHref(book.CanonicalURL, person.VCardUID)
	if err != nil {
		return err
	}
	if resource != nil {
		href = resource.Href
	}
	plan := store.CardDAVPublicationPlan{
		PersonID: mutation.PersonID, Desired: mutation.Desired,
		AddressBookID: book.ID, Href: href, ExpectedAddressBookID: mutation.ExpectedAddressBookID,
	}

	prepared, err := s.store.PrepareCardDAVPublicationContext(operationCtx, plan)
	if err != nil {
		return err
	}
	if prepared.Noop {
		return nil
	}
	prepared.ExpectedAddressBookID = mutation.ExpectedAddressBookID
	return s.executeMutation(operationCtx, prepared)
}

func writeTarget(books []carddavrecord.AddressBook) (carddavrecord.AddressBook, bool) {
	for _, book := range books {
		if book.IsWriteTarget && book.IsSubscribed {
			return book, true
		}
	}
	return carddavrecord.AddressBook{}, false
}

// Render the same snapshot used for the mapping's conflict decision.
func (s *Service) renderMappingEnvelope(
	ctx context.Context, snapshot *store.PersonVCardSnapshot, book carddavrecord.AddressBook,
	resource *carddavrecord.Resource,
) (vcard.ResourceEnvelope, error) {
	person := snapshot.Profile.Person
	source := &store.CardDAVPublicationReviewSource{Person: person, Snapshot: snapshot, Book: book, Resource: resource}
	var err error
	source.Envelope, err = s.store.GetVCardResourceEnvelopeContext(ctx, fmt.Sprintf("carddav:%d", book.ID), resource.Href)
	if err != nil {
		return vcard.ResourceEnvelope{}, err
	}
	source.Publication, err = s.repo.GetPublication(ctx, person.ID)
	if err != nil && !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return vcard.ResourceEnvelope{}, err
	}
	source.HasImportedNameHistory, err = s.repo.HasImportedNameHistory(ctx, book.ID, person.ID, resource.Href)
	if err != nil {
		return vcard.ResourceEnvelope{}, err
	}
	source.PreservedEnvelopes, source.InitialContacts, err = s.store.LoadCardDAVMappingPreservedStateContext(
		ctx, person.ID, book.ID, snapshot.Profile.ContactPoints,
	)
	if err != nil {
		return vcard.ResourceEnvelope{}, err
	}
	return s.preparePublicationEnvelope(source)
}

func (s *Service) preparePublicationEnvelope(source *store.CardDAVPublicationReviewSource) (vcard.ResourceEnvelope, error) {
	person, book, resource, snapshot := source.Person, source.Book, source.Resource, source.Snapshot
	var err error
	var envelope vcard.ResourceEnvelope
	var stored vcard.Version
	if resource != nil {
		if source.Envelope == nil {
			return vcard.ResourceEnvelope{}, store.ErrVCardResourceNotFound
		}
		envelope = source.Envelope.ResourceEnvelope
		stored = envelope.RenderMetadata.StoredVersion
		envelope, err = adoptLegacyPublicationFullName(source, envelope)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	} else {
		href, err := s.publicationHref(book.CanonicalURL, person.VCardUID)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
		// The projector must own FN so scalar renames update it and a typed
		// formatted name can replace it. Rendering supplies a nameless fallback.
		raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + vcard.EscapeText(person.VCardUID) +
			"\r\nEND:VCARD\r\n")
		envelope, err = vcard.ParseResourceEnvelope(raw)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
		envelope.SourceRef = fmt.Sprintf("carddav:%d", book.ID)
		envelope.SourceResourceUID = href
		envelope.Href = envelope.SourceResourceUID
		envelope.CanonicalPersonUID = person.VCardUID
	}
	if stored != vcard.Version40 && book.PublicationVersion(vcard.Version40) == vcard.Version40 {
		for _, preserved := range source.PreservedEnvelopes {
			if preserved.RenderMetadata.StoredVersion == vcard.Version40 {
				stored = vcard.Version40
				break
			}
		}
	}
	version := book.PublicationVersion(stored)
	prepared, err := vcardmap.ProjectPersonEnvelope(*snapshot, envelope, version)
	if err != nil {
		return vcard.ResourceEnvelope{}, fmt.Errorf("project person for CardDAV publication: %w", err)
	}

	edits := redundantParticipantContacts(prepared, snapshot.Profile.ContactPoints)
	for _, occurrence := range prepared.PropertyTree {
		if vcard.IsCardDAVServerOwned(occurrence.Property.Name) {
			edits = append(edits, vcard.PropertyEdit{Identity: occurrence.Identity, Delete: true})
		}
	}
	if len(edits) > 0 {
		prepared, err = prepared.MergeProperties(edits)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	}
	if len(source.InitialContacts) > 0 {
		prepared, err = appendParticipantContacts(prepared, source.InitialContacts)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	}
	if len(source.PreservedEnvelopes) > 0 {
		prepared, err = appendPreservedUnpublishedProperties(prepared, source.PreservedEnvelopes)
		if err != nil {
			return vcard.ResourceEnvelope{}, err
		}
	}
	return prepared.PrepareWireRender(version)
}

// appendPreservedUnpublishedProperties restores non-native card residue (such
// as birthdays, postal addresses, photos, notes, and custom properties added in
// an address book) from envelopes archived when this person—or a person later
// merged into them—was unpublished. Native-mapped occurrences are skipped so
// the person's current local profile remains authoritative and removed profile
// values do not reappear.
func appendPreservedUnpublishedProperties(
	target vcard.ResourceEnvelope, preserved []store.VCardResourceEnvelopeRecord,
) (vcard.ResourceEnvelope, error) {
	seen := make(map[string]struct{}, len(target.PropertyTree))
	usedGroups := make(map[string]struct{})
	presentSingletons := make(map[string]bool)
	usedPropIDs := make(map[string]map[string]struct{})

	targetMapped := make(map[int]bool, len(target.NativeMappings))
	for _, m := range target.NativeMappings {
		targetMapped[m.Identity.Ordinal] = true
	}
	targetOccByOrdinal := make(map[int]vcard.PropertyOccurrence, len(target.PropertyTree))
	targetNonNativeGroups := make(map[string]bool)
	for _, occ := range target.PropertyTree {
		targetOccByOrdinal[occ.Identity.Ordinal] = occ
		if key, err := semanticPropertyKey(vcard.Version40, occ.Property); err == nil {
			seen[key] = struct{}{}
		}
		if g := strings.ToLower(strings.TrimSpace(occ.Property.Group)); g != "" {
			usedGroups[g] = struct{}{}
			if !targetMapped[occ.Identity.Ordinal] {
				targetNonNativeGroups[g] = true
			}
		}
		upperName := strings.ToUpper(occ.Property.Name)
		if isSingletonV4Property(upperName) {
			presentSingletons[upperName] = true
		}
		if propID := propertyParamValue(occ.Property, "PROP-ID"); propID != "" {
			if usedPropIDs[upperName] == nil {
				usedPropIDs[upperName] = make(map[string]struct{})
			}
			usedPropIDs[upperName][strings.ToLower(propID)] = struct{}{}
		}
	}

	nativeOwnerKey := func(m vcard.NativeMapping) string {
		return m.Table + "\x00" + strconv.FormatInt(m.RowID, 10) + "\x00" + m.Field
	}
	targetNativeOccByOwner := make(map[string]vcard.PropertyOccurrence, len(target.NativeMappings))
	targetGroupOwnerCount := make(map[string]int)
	for _, m := range target.NativeMappings {
		if occ, ok := targetOccByOrdinal[m.Identity.Ordinal]; ok {
			owner := nativeOwnerKey(m)
			targetNativeOccByOwner[owner] = occ
			if g := strings.ToLower(strings.TrimSpace(occ.Property.Group)); g != "" {
				targetGroupOwnerCount[g]++
			}
		}
	}
	claimedTargetGroup := make(map[string]string)

	nextGroupIndex := 1
	allocateGroup := func(incomingGroups map[string]struct{}) string {
		for {
			candidate := "item" + strconv.Itoa(nextGroupIndex)
			nextGroupIndex++
			if _, exists := usedGroups[candidate]; exists {
				continue
			}
			if _, inCard := incomingGroups[candidate]; inCard {
				continue
			}
			usedGroups[candidate] = struct{}{}
			return candidate
		}
	}

	var edits []vcard.PropertyEdit
	regroupTargetOrdinal := make(map[int]string)
	for _, record := range preserved {
		canonical := record.ResourceEnvelope
		if canonical.RenderMetadata.StoredVersion != vcard.Version40 {
			var err error
			canonical, err = canonical.PrepareCanonicalRender()
			if err != nil {
				return vcard.ResourceEnvelope{}, fmt.Errorf("canonicalize preserved CardDAV envelope: %w", err)
			}
		}
		canonicalOccByOrdinal := make(map[int]vcard.PropertyOccurrence, len(canonical.PropertyTree))
		incomingGroups := make(map[string]struct{})
		for _, occ := range canonical.PropertyTree {
			canonicalOccByOrdinal[occ.Identity.Ordinal] = occ
			if g := strings.ToLower(strings.TrimSpace(occ.Property.Group)); g != "" {
				incomingGroups[g] = struct{}{}
			}
		}
		mapped := make(map[int]bool, len(canonical.NativeMappings))
		for _, m := range canonical.NativeMappings {
			mapped[m.Identity.Ordinal] = true
		}
		// Only link a native group when the preserved card actually carries a
		// non-native companion (such as X-ABLabel) in that group.
		incomingCompanionGroups := make(map[string]bool)
		for _, occ := range canonical.PropertyTree {
			if mapped[occ.Identity.Ordinal] || isExcludedPreservedProperty(occ.Property.Name) {
				continue
			}
			if g := strings.ToLower(strings.TrimSpace(occ.Property.Group)); g != "" {
				incomingCompanionGroups[g] = true
			}
		}

		groupRemap := make(map[string]string)
		// Preserve group associations between retained native properties and
		// their non-native companions (such as item1.EMAIL + item1.X-ABLabel),
		// splitting shared target groups so two native properties never share
		// each other's labels.
		for _, m := range canonical.NativeMappings {
			occ, ok := canonicalOccByOrdinal[m.Identity.Ordinal]
			if !ok {
				continue
			}
			cg := strings.ToLower(strings.TrimSpace(occ.Property.Group))
			if cg == "" || !incomingCompanionGroups[cg] {
				continue
			}
			if _, already := groupRemap[cg]; already {
				continue
			}
			owner := nativeOwnerKey(m)
			targetOcc, retained := targetNativeOccByOwner[owner]
			if !retained {
				continue
			}
			tg := strings.TrimSpace(targetOcc.Property.Group)
			lowerTG := strings.ToLower(tg)
			needsSplit := tg == "" ||
				(claimedTargetGroup[lowerTG] != "" && claimedTargetGroup[lowerTG] != owner) ||
				(targetGroupOwnerCount[lowerTG] > 1 && targetNonNativeGroups[lowerTG])
			if needsSplit {
				newGroup := allocateGroup(incomingGroups)
				regroupTargetOrdinal[targetOcc.Identity.Ordinal] = newGroup
				targetOcc.Property.Group = newGroup
				targetNativeOccByOwner[owner] = targetOcc
				claimedTargetGroup[strings.ToLower(newGroup)] = owner
				groupRemap[cg] = newGroup
			} else {
				claimedTargetGroup[lowerTG] = owner
				usedGroups[lowerTG] = struct{}{}
				groupRemap[cg] = tg
			}
		}

		cardSingletonALTID := make(map[string]string)
		for _, occ := range canonical.PropertyTree {
			if mapped[occ.Identity.Ordinal] || isExcludedPreservedProperty(occ.Property.Name) {
				continue
			}
			prop := occ.Property
			upperName := strings.ToUpper(prop.Name)
			if isSingletonV4Property(upperName) {
				if presentSingletons[upperName] {
					continue
				}
				altID := propertyParamValue(prop, "ALTID")
				if prevALTID, seenInCard := cardSingletonALTID[upperName]; seenInCard {
					if altID == "" || prevALTID == "" || !strings.EqualFold(altID, prevALTID) {
						continue
					}
				} else {
					cardSingletonALTID[upperName] = altID
				}
			}
			if g := strings.ToLower(strings.TrimSpace(prop.Group)); g != "" {
				remapped, ok := groupRemap[g]
				if !ok {
					if _, taken := usedGroups[g]; taken {
						remapped = allocateGroup(incomingGroups)
					} else {
						remapped = prop.Group
						usedGroups[g] = struct{}{}
					}
					groupRemap[g] = remapped
				}
				prop.Group = remapped
			}
			if propID := propertyParamValue(prop, "PROP-ID"); propID != "" {
				lowerID := strings.ToLower(propID)
				if usedPropIDs[upperName] == nil {
					usedPropIDs[upperName] = make(map[string]struct{})
				}
				if _, dup := usedPropIDs[upperName][lowerID]; dup {
					prop = withoutPropertyParam(prop, "PROP-ID")
				} else {
					usedPropIDs[upperName][lowerID] = struct{}{}
				}
			}
			key, err := semanticPropertyKey(vcard.Version40, prop)
			if err != nil {
				return vcard.ResourceEnvelope{}, err
			}
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			edits = append(edits, vcard.PropertyEdit{Property: prop})
		}
		for upperName := range cardSingletonALTID {
			presentSingletons[upperName] = true
		}
	}
	if len(edits) == 0 && len(regroupTargetOrdinal) == 0 {
		return target, nil
	}
	merged, err := target.MergeProperties(edits)
	if err != nil {
		return vcard.ResourceEnvelope{}, err
	}
	if len(regroupTargetOrdinal) > 0 {
		for i := range merged.PropertyTree {
			if newGroup, ok := regroupTargetOrdinal[merged.PropertyTree[i].Identity.Ordinal]; ok {
				merged.PropertyTree[i].Property.Group = newGroup
			}
		}
		merged.Residue = vcard.ResidueWithMappings(merged.PropertyTree, merged.NativeMappings)
		merged.RenderMetadata.RenderRequired = true
	}
	return merged, nil
}

func isSingletonV4Property(upperName string) bool {
	switch upperName {
	case "BDAY", "ANNIVERSARY", "GENDER":
		return true
	}
	return false
}

func propertyParamValue(prop vcard.Property, name string) string {
	for _, param := range prop.Parameters {
		if strings.EqualFold(param.Name, name) && len(param.Values) > 0 {
			return strings.TrimSpace(param.Values[0].Decoded)
		}
	}
	return ""
}

func withoutPropertyParam(prop vcard.Property, name string) vcard.Property {
	filtered := make([]vcard.Parameter, 0, len(prop.Parameters))
	for _, param := range prop.Parameters {
		if !strings.EqualFold(param.Name, name) {
			filtered = append(filtered, param)
		}
	}
	prop.Parameters = filtered
	return prop
}

func isExcludedPreservedProperty(name string) bool {
	if vcard.IsCardDAVServerOwned(name) {
		return true
	}
	switch strings.ToUpper(name) {
	case "BEGIN", "END", "VERSION", "UID", "KIND", "FN", "N":
		return true
	}
	return false
}

func semanticPropertyKey(version vcard.Version, property vcard.Property) (string, error) {
	normalized := vcard.NormalizeSemanticProperty(version, property)
	encoded, err := json.Marshal(normalized, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode semantic vCard property: %w", err)
	}
	return string(encoded), nil
}

func stripServerOwnedProperties(body []byte, version vcard.Version) ([]byte, error) {
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return nil, err
	}
	edits := make([]vcard.PropertyEdit, 0)
	for _, occurrence := range envelope.PropertyTree {
		if vcard.IsCardDAVServerOwned(occurrence.Property.Name) {
			edits = append(edits, vcard.PropertyEdit{Identity: occurrence.Identity, Delete: true})
		}
	}
	if len(edits) > 0 {
		envelope, err = envelope.MergeProperties(edits)
		if err != nil {
			return nil, err
		}
	}
	return envelope.RenderView(version)
}

func (s *Service) executeMutation(ctx context.Context, pending *carddavrecord.Publication) (err error) {
	defer func() {
		// Clear the intent when a stored or fetched card is a group.
		if errors.Is(err, ErrGroupCard) {
			if rollbackErr := s.rollbackDefinitiveMutation(ctx, pending); rollbackErr != nil {
				err = fmt.Errorf("rollback group card publication: %w", rollbackErr)
			}
		}
		if pending.PersonID > 0 && errors.Is(err, ErrMicrosoftContactTooLarge) {
			slog.WarnContext(ctx, "CardDAV contact is over Outlook's 4 MB limit", "person_id", pending.PersonID)
			err = &ContactTooLargeError{PersonID: pending.PersonID, Err: err}
		}
	}()
	if err := s.requireOwnBook(ctx, pending.AddressBookID); err != nil {
		return err
	}
	books, err := s.scopedBooks(ctx)
	if err != nil {
		return err
	}
	book, ok := findCardDAVBook(books, pending.AddressBookID)
	conflictScoped := pending.ResolutionConflictID != 0
	if !ok || !book.IsSubscribed || (!book.IsWriteTarget && !conflictScoped) {
		return carddavrecord.ErrNoWriteTarget
	}
	if pending.RecoveryOnly {
		resolutionConflictID := pending.ResolutionConflictID
		var refreshed *carddavrecord.Publication
		var err error
		if pending.ConflictOwned {
			refreshed, err = s.store.RefreshCardDAVConflictLocalIntentContext(ctx, *pending)
		} else if resolutionConflictID != 0 && pending.PersonID == 0 {
			refreshed, err = s.repo.RefreshConflictMutationFence(ctx, resolutionConflictID, pending.ExpectedConflictReviewRevision)
		} else {
			refreshed, err = s.store.RefreshCardDAVPublicationFenceContext(ctx, pending.PersonID, pending.ExpectedAddressBookID)
		}
		if err != nil {
			return err
		}
		refreshed.RecoveryOnly = true
		refreshed.ResolutionConflictID = resolutionConflictID
		pending = refreshed
		if pending.PendingOperation == carddavrecord.MutationCreate {
			return s.recoverCreate(ctx, pending)
		}
		remote, tombstone, err := s.fetchCanonical(ctx, pending.Href)
		if err != nil {
			return err
		}
		err = s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
			Publication: *pending, Remote: remote, Tombstone: tombstone,
		})
		if errors.Is(err, carddavrecord.ErrPublicationMismatch) {
			return s.captureCardDAVMutationConflict(ctx, pending, remote, tombstone, true)
		}
		return err
	}
	if pending.PendingOperation == carddavrecord.MutationUpdate || pending.PendingOperation == carddavrecord.MutationDelete {
		resource, err := s.repo.GetResource(ctx, pending.AddressBookID, pending.Href)
		if err != nil && !errors.Is(err, carddavrecord.ErrResourceNotFound) {
			return err
		}
		if err == nil && len(resource.RemoteBody) > 0 {
			_, parseErr := parseRemoteResource(resource.Href, resource.RemoteETag, resource.RemoteBody)
			if errors.Is(parseErr, ErrGroupCard) {
				return ErrGroupCard
			}
		}
	}

	var write func(context.Context) error
	switch pending.PendingOperation {
	case carddavrecord.MutationCreate, carddavrecord.MutationUpdate:
		create := pending.PendingOperation == carddavrecord.MutationCreate
		write = func(ctx context.Context) error {
			return s.remote.Put(ctx, pending.Href, pending.OutgoingBody, pending.RemoteETag, create)
		}
	case carddavrecord.MutationDelete:
		write = func(ctx context.Context) error { return s.remote.Delete(ctx, pending.Href, pending.RemoteETag) }
	default:
		return carddavrecord.ErrInvalidPlan
	}
	err = s.gate(ctx, write)
	if err != nil {
		if status := retryStatus(err); status != nil || notSent(err) {
			// The rollback runs even when the caller's context is gone, or the
			// next run would take the unsent write for an ambiguous one.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if pending.ConflictOwned {
				return errors.Join(err, s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending))
			}
			if pending.PersonID == 0 && pending.ResolutionConflictID != 0 {
				if rollbackErr := s.repo.RollbackConflictMutation(ctx, pending); rollbackErr != nil {
					return errors.Join(err, rollbackErr)
				}
				return err
			}
			// A write that was never sent keeps its intent, so reconcile sends
			// it later, without pausing the connection.
			var gate time.Time
			if status != nil {
				gate = time.Now().Add(status.RetryAfter).UTC()
			}
			if rollbackErr := s.store.RollbackCardDAVPublicationThrottleContext(ctx, pending, gate); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
			return err
		}
		canonicalTombstone := pending.PendingOperation == carddavrecord.MutationDelete &&
			isAbsentStatus(err)
		if canonicalTombstone {
			// The required canonical read below proves the same tombstone.
			return s.commitCanonical(ctx, pending)
		}
		if pending.PendingOperation == carddavrecord.MutationCreate && isStatus(err, http.StatusPreconditionFailed) {
			return s.commitCanonical(ctx, pending)
		}
		if isStatus(err, http.StatusPreconditionFailed) {
			remote, tombstone, fetchErr := s.fetchCanonical(ctx, pending.Href)
			if fetchErr != nil {
				return fetchErr
			}
			if pending.PendingOperation == carddavrecord.MutationDelete && tombstone {
				return s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
					Publication: *pending, Remote: remote, Tombstone: true,
				})
			}
			return s.captureCardDAVMutationConflict(ctx, pending, remote, tombstone, false)
		}
		if isDefinitiveMutationRejection(err) {
			if rollbackErr := s.rollbackDefinitiveMutation(ctx, pending); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
			return err
		}
		// Transport ambiguity and conditional failures retain the exact
		// intent. Mapped recovery never replays this request.
		return err
	}
	return s.commitCanonical(ctx, pending)
}

func (s *Service) recoverCreate(ctx context.Context, pending *carddavrecord.Publication) error {
	remote, tombstone, err := s.fetchCanonical(ctx, pending.Href)
	if err != nil {
		return err
	}
	if !tombstone {
		err := s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
			Publication: *pending, Remote: remote,
		})
		if errors.Is(err, carddavrecord.ErrPublicationMismatch) {
			return s.captureCardDAVCreateConflict(ctx, pending, remote)
		}
		return err
	}
	validateRetry := s.store.ValidateCardDAVPendingCreateRetryContext
	if pending.ConflictOwned {
		validateRetry = s.store.ValidateCardDAVConflictCreateRetryContext
	}
	if err := validateRetry(ctx, *pending); err != nil {
		if pending.ConflictOwned && (errors.Is(err, store.ErrCardDAVReviewStale) || errors.Is(err, carddavrecord.ErrNoWriteTarget)) {
			// Canonical absence settles the ambiguous create. Release its stale
			// or unavailable authorization so the conflict can be resolved again.
			return errors.Join(err, s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending))
		}
		if errors.Is(err, store.ErrCardDAVReviewStale) {
			// Release the withdrawn bytes after canonical absence. Keep the
			// desired publication so the next reconcile can render it afresh.
			if rollbackErr := s.store.RollbackCardDAVPublicationThrottleContext(ctx, pending, time.Time{}); rollbackErr != nil {
				return rollbackErr
			}
			return errWithdrawnCreate
		}
		return err
	}
	// A canonical 404 makes another conditional create safe. Do not gate this
	// retry durably: a transient PUT failure or process exit would otherwise
	// strand the pending publication forever. Concurrent attempts are still
	// fenced by If-None-Match: * and the publication mutation revision.
	err = s.gate(ctx, func(ctx context.Context) error {
		return s.remote.Put(ctx, pending.Href, pending.OutgoingBody, "", true)
	})
	if err != nil && !isStatus(err, http.StatusPreconditionFailed) {
		if status := retryStatus(err); status != nil {
			gate := time.Now().Add(status.RetryAfter).UTC()
			if pending.ConflictOwned {
				_ = s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending)
			} else {
				_ = s.store.RollbackCardDAVPublicationThrottleContext(ctx, pending, gate)
			}
		}
		if isDefinitiveMutationRejection(err) {
			if rollbackErr := s.rollbackDefinitiveMutation(ctx, pending); rollbackErr != nil {
				return errors.Join(err, rollbackErr)
			}
		}
		return err
	}
	return s.commitCanonical(ctx, pending)
}

func (s *Service) rollbackDefinitiveMutation(
	ctx context.Context, pending *carddavrecord.Publication,
) error {
	if pending.ConflictOwned {
		return s.store.RollbackCardDAVConflictLocalIntentContext(ctx, *pending)
	}
	if pending.PersonID == 0 && pending.ResolutionConflictID != 0 {
		return s.repo.RollbackConflictMutation(ctx, pending)
	}
	return s.store.RollbackCardDAVPublicationContext(ctx, pending)
}

func isDefinitiveMutationRejection(err error) bool {
	var status *StatusError
	return errors.As(err, &status) && status.StatusCode >= http.StatusBadRequest &&
		status.StatusCode < http.StatusInternalServerError &&
		status.StatusCode != http.StatusRequestTimeout &&
		status.StatusCode != http.StatusTooManyRequests &&
		status.StatusCode != http.StatusPreconditionFailed
}

func (s *Service) commitCanonical(ctx context.Context, pending *carddavrecord.Publication) error {
	remote, tombstone, err := s.fetchCanonical(ctx, pending.Href)
	if err != nil {
		return err
	}
	err = s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
		Publication: *pending, Remote: remote, Tombstone: tombstone,
	})
	if errors.Is(err, carddavrecord.ErrPublicationMismatch) {
		if pending.PendingOperation == carddavrecord.MutationCreate && !tombstone {
			return s.captureCardDAVCreateConflict(ctx, pending, remote)
		}
		return s.captureCardDAVMutationConflict(ctx, pending, remote, tombstone, true)
	}
	return err
}

func (s *Service) captureCardDAVCreateConflict(
	ctx context.Context, pending *carddavrecord.Publication, remote carddavrecord.RemoteResource,
) error {
	if pending.ConflictOwned {
		return s.captureCardDAVMutationConflict(ctx, pending, remote, false, true)
	}
	if pending.MappingRevision > 0 {
		return s.recordPublicationConflict(ctx, pending, remote, false, true)
	}
	fenced, err := s.store.FenceCardDAVCreateCollisionContext(ctx, *pending, remote)
	if err != nil {
		return err
	}
	return s.recordPublicationConflict(ctx, fenced, remote, false, true)
}

func (s *Service) commitCardDAVCanonicalMutation(
	ctx context.Context, input store.CardDAVCanonicalMutation,
) error {
	if input.Publication.ConflictOwned {
		return s.store.CommitCardDAVConflictLocalIntentContext(ctx, input)
	}
	if input.Publication.ResolutionConflictID != 0 && input.Publication.PersonID == 0 {
		return s.store.CommitCardDAVConflictLocalTombstoneContext(ctx, input)
	}

	return s.store.CommitCardDAVPublicationContext(ctx, input)
}

func (s *Service) captureCardDAVMutationConflict(
	ctx context.Context, pending *carddavrecord.Publication,
	remote carddavrecord.RemoteResource, tombstone, retainOversizeIntent bool,
) error {
	if pending.ConflictOwned {
		if err := s.store.ResetCardDAVConflictLocalIntentContext(ctx, *pending, remote, tombstone); err != nil {
			return err
		}
		return &ConflictError{ID: pending.ResolutionConflictID}
	}
	if pending.ResolutionConflictID == 0 || pending.PersonID != 0 {
		return s.recordPublicationConflict(ctx, pending, remote, tombstone, retainOversizeIntent)
	}
	if tombstone {
		return s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{
			Publication: *pending, Remote: remote, Tombstone: true,
		})
	}
	conflict, err := s.repo.ResetConflictTombstone(
		ctx, pending.ResolutionConflictID, remote)
	if err != nil {
		return err
	}
	return &ConflictError{ID: conflict.ID}
}

func isStatus(err error, code int) bool {
	var status *StatusError
	return errors.As(err, &status) && status.StatusCode == code
}

// notSent reports a write that failed before it was sent: the connection
// needs a new OAuth sign-in, or the Remote said so.
func notSent(err error) bool {
	return errors.Is(err, ErrGoogleAuthorizationRequired) || errors.Is(err, ErrMicrosoftAuthorizationRequired) ||
		errors.Is(err, ErrWriteNotSent)
}

func retryStatus(err error) *StatusError {
	status, ok := errors.AsType[*StatusError](err)
	if !ok || (status.StatusCode != http.StatusTooManyRequests && status.RetryAfter <= 0) {
		return nil
	}
	return status
}

func isAbsentStatus(err error) bool {
	return isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusGone)
}

func isAbsentStatusCode(code int) bool {
	return code == http.StatusNotFound || code == http.StatusGone
}

func (s *Service) recoverPendingConflictMutations(ctx context.Context) error {
	var failures []error
	conflicts, err := s.scopedConflicts(ctx)
	if err != nil {
		return err
	}
	for _, conflict := range conflicts {
		if len(conflict.LocalMutationIntent) == 0 {
			continue
		}
		err := s.ResolveConflict(ctx, conflict.ID, ResolutionKeepLocal)
		if isGlobalSyncFailure(ctx, err) || retryStatus(err) != nil {
			return err
		}
		if errors.Is(err, ErrCardDAVConflictPending) || errors.Is(err, store.ErrCardDAVInferenceReviewRequired) || errors.Is(err, ErrGroupCard) {
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("recover CardDAV conflict %d: %w", conflict.ID, err))
		}
	}
	return errors.Join(failures...)
}
