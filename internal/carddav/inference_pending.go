package carddav

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
)

// observePendingCreateUnlocked always reads the canonical href before offering
// authorization or cancellation. An existing resource is settled or conflicted.
func (s *Service) observePendingCreateUnlocked(ctx context.Context, pending *carddavrecord.Publication) (bool, error) {
	if err := s.requireOwnBook(ctx, pending.AddressBookID); err != nil {
		return false, err
	}
	remote, absent, err := s.fetchCanonical(ctx, pending.Href)
	if err != nil {
		return false, err
	}
	if absent {
		return true, nil
	}
	err = s.commitCardDAVCanonicalMutation(ctx, store.CardDAVCanonicalMutation{Publication: *pending, Remote: remote})
	if errors.Is(err, carddavrecord.ErrPublicationMismatch) {
		err = s.captureCardDAVCreateConflict(ctx, pending, remote)
	}
	return false, err
}

func (s *Service) pendingPublicationSourceUnlocked(ctx context.Context, personID int64) (*store.CardDAVPublicationReviewSource, error) {
	identity, err := s.repo.GetPublication(ctx, personID)
	if err != nil {
		return nil, err
	}
	if err := s.requireOwnBook(ctx, identity.AddressBookID); err != nil {
		return nil, err
	}
	pending, err := s.store.RefreshCardDAVPublicationFenceContext(ctx, personID, 0)
	if err != nil {
		return nil, err
	}
	if pending.PendingOperation != carddavrecord.MutationCreate {
		return nil, carddavrecord.ErrPublicationPending
	}
	absent, err := s.observePendingCreateUnlocked(ctx, pending)
	if errors.Is(err, ErrGroupCard) {
		// A group cannot be our pending contact, but the href is not free
		// for a retry. Retire the failed creation without offering approval.
		return nil, errors.Join(err, s.rollbackDefinitiveMutation(ctx, pending))
	}
	if err != nil {
		return nil, err
	}
	if !absent {
		return nil, nil //nolint:nilnil // (nil, nil) means the pending create already exists remotely; callers branch on the nil source
	}
	source, err := s.store.LoadCardDAVPublicationReviewSourceContext(ctx, personID)
	if err != nil {
		return nil, err
	}
	if source.Conflict != nil {
		return nil, &ConflictError{ID: source.Conflict.ID}
	}
	if source.Publication == nil || source.Publication.MutationRevision != pending.MutationRevision {
		return nil, store.ErrCardDAVReviewStale
	}
	return source, nil
}

func pendingPublicationPreview(source *store.CardDAVPublicationReviewSource) (*PublicationPreview, error) {
	if err := checkPublicationPreviewSize(source.Publication.OutgoingBody); err != nil {
		return nil, err
	}
	fence, err := store.CardDAVPendingReviewFence(source)
	if err != nil {
		return nil, err
	}
	token, err := store.CardDAVReviewToken(fence)
	if err != nil {
		return nil, err
	}
	reviewRequired := !source.Publication.HasExactBodyApproval() ||
		source.Publication.LocalHash != source.Snapshot.Fingerprint ||
		source.Inference.ReviewRequired(source.ConnectionGeneration, source.Book.ID, source.PublicationVersion())
	return &PublicationPreview{PersonID: source.Person.ID, AddressBook: publicAddressBookIdentity(source.Book.ID, source.Book.DisplayName), Kind: PublicationReviewPending, VCard: string(source.Publication.OutgoingBody), ApprovalToken: token, ReviewRequired: reviewRequired}, nil
}

func (s *Service) publishReviewedPendingUnlocked(ctx context.Context, personID int64, token string) error {
	source, err := s.pendingPublicationSourceUnlocked(ctx, personID)
	if err != nil {
		return reviewArtifactSourceError(err)
	}
	if source == nil {
		return store.ErrCardDAVReviewStale
	}
	fence, err := store.CardDAVPendingReviewFence(source)
	if err != nil {
		return err
	}
	current, err := store.CardDAVReviewToken(fence)
	if err != nil {
		return err
	}
	if token != current {
		return store.ErrCardDAVReviewStale
	}
	pending, err := s.store.ApprovePendingCardDAVCreateContext(ctx, store.CardDAVPendingCreateApprovalPlan{Fence: fence, Body: source.Publication.OutgoingBody, ApprovalToken: token})
	if err != nil {
		return err
	}
	pending.RecoveryOnly = true
	return s.executeMutation(ctx, pending)
}

func (s *Service) cancelPendingCreateUnlocked(ctx context.Context, pending *carddavrecord.Publication, expectedBookID int64, discardUnsavedDetails bool, expectedCardETag string) error {
	if err := s.requireOwnBook(ctx, pending.AddressBookID); err != nil {
		return err
	}
	pending, err := s.store.RefreshCardDAVPublicationFenceContext(ctx, pending.PersonID, expectedBookID)
	if err != nil {
		return err
	}
	absent, err := s.observePendingCreateUnlocked(ctx, pending)
	// A group occupies the href, but the contact is absent. Cancel only
	// the exact pending create; never turn this into a remote DELETE.
	if absent || errors.Is(err, ErrGroupCard) {
		return s.store.CancelAbsentCardDAVCreateContext(ctx, *pending)
	}
	if err != nil {
		return err
	}
	return s.mutateUnlocked(ctx, Mutation{
		PersonID:              pending.PersonID,
		Desired:               false,
		ExpectedAddressBookID: expectedBookID,
		DiscardUnsavedDetails: discardUnsavedDetails,
		ExpectedCardETag:      expectedCardETag,
	})
}
