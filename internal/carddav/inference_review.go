package carddav

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vcard"
)

type PublicationReviewKind = store.CardDAVReviewArtifactKind

const (
	PublicationReviewCurrent   = store.CardDAVReviewCurrent
	PublicationReviewPending   = store.CardDAVReviewPending
	PublicationReviewConflict  = store.CardDAVReviewConflict
	MaxPublicationPreviewBytes = 32 * 1024 * 1024
)

var ErrCardDAVPreviewTooLarge = errors.New("CardDAV publication preview exceeds 32 MiB")

type PublicationPreview struct {
	PersonID       int64
	AddressBook    AddressBookIdentity
	Kind           PublicationReviewKind
	VCard          string
	ApprovalToken  string
	ReviewRequired bool
	ConflictID     *int64
}

func (s *Service) PreviewPublication(ctx context.Context, personID int64) (*PublicationPreview, error) {
	if s == nil || s.store == nil || s.remote == nil {
		return nil, errors.New("CardDAV service is not configured")
	}
	release, err := s.store.AcquireCardDAVPersonOperation(ctx, personID)
	if err != nil {
		return nil, err
	}
	defer release()
	initial, err := s.store.LoadCardDAVPublicationReviewSourceContext(ctx, personID)
	if err != nil {
		return nil, err
	}
	if err := s.requireOwnBook(ctx, initial.Book.ID); err != nil {
		return nil, err
	}
	if initial.Conflict != nil {
		return s.previewConflictPublicationUnlocked(ctx, initial.Conflict.ID)
	}
	if initial.Publication != nil && initial.Publication.PendingOperation != "" {
		pendingSource, err := s.pendingPublicationSourceUnlocked(ctx, personID)
		if err != nil {
			return nil, err
		}
		if pendingSource != nil {
			return pendingPublicationPreview(pendingSource)
		}
		initial, err = s.store.LoadCardDAVPublicationReviewSourceContext(ctx, personID)
		if err != nil {
			return nil, err
		}
	}
	source, plan, err := s.currentPublicationPlanFromSource(ctx, personID, initial)
	if err != nil {
		return nil, err
	}
	fence, err := store.CardDAVCurrentReviewFence(source, plan.OutgoingBody, plan.Href)
	if err != nil {
		return nil, err
	}
	token, err := store.CardDAVReviewToken(fence)
	if err != nil {
		return nil, err
	}
	return &PublicationPreview{
		PersonID: personID, AddressBook: publicAddressBookIdentity(source.Book.ID, source.Book.DisplayName),
		Kind: PublicationReviewCurrent, VCard: string(plan.OutgoingBody), ApprovalToken: token,
		ReviewRequired: source.Inference.ReviewRequired(source.ConnectionGeneration, source.Book.ID, fence.PublicationVersion),
	}, nil
}

func (s *Service) PublishReviewedPerson(ctx context.Context, personID int64, token string) error {
	if token == "" {
		return s.PublishPerson(ctx, personID)
	}
	if s == nil || s.store == nil || s.remote == nil {
		return errors.New("CardDAV service is not configured")
	}
	release, err := s.store.AcquireCardDAVPersonOperation(ctx, personID)
	if err != nil {
		return err
	}
	defer release()
	operationCtx, cancel := context.WithTimeout(ctx, s.operationTimeout())
	defer cancel()
	existing, err := s.repo.GetPublication(operationCtx, personID)
	if err == nil && existing.AddressBookID > 0 {
		if err := s.requireOwnBook(operationCtx, existing.AddressBookID); err != nil {
			return err
		}
	}
	if err == nil && existing.PendingOperation == carddavrecord.MutationCreate {
		return s.publishReviewedPendingUnlocked(operationCtx, personID, token)
	}
	if err != nil && !errors.Is(err, carddavrecord.ErrPublicationNotFound) {
		return err
	}
	source, err := s.store.LoadCardDAVPublicationReviewSourceContext(operationCtx, personID)
	if err != nil {
		return reviewArtifactSourceError(err)
	}
	if err := s.requireOwnBook(operationCtx, source.Book.ID); err != nil {
		return err
	}
	if source.Conflict != nil {
		return s.approveConflictPublicationUnlocked(operationCtx, source.Conflict.ID, token)
	}
	mutation := Mutation{PersonID: personID, Desired: true, explicitPublish: true}
	return s.publishCurrentFromSourceUnlocked(operationCtx, mutation, token, source)
}

func (s *Service) currentPublicationPlan(ctx context.Context, personID int64) (*store.CardDAVPublicationReviewSource, store.CardDAVPublicationPlan, error) {
	var plan store.CardDAVPublicationPlan
	source, err := s.store.LoadCardDAVPublicationReviewSourceContext(ctx, personID)
	if err != nil {
		return nil, plan, err
	}
	return s.currentPublicationPlanFromSource(ctx, personID, source)
}

func (s *Service) currentPublicationPlanFromSource(ctx context.Context, personID int64, source *store.CardDAVPublicationReviewSource) (*store.CardDAVPublicationReviewSource, store.CardDAVPublicationPlan, error) {
	var plan store.CardDAVPublicationPlan
	if err := s.requireOwnBook(ctx, source.Book.ID); err != nil {
		return nil, plan, err
	}
	if source.Conflict != nil {
		return nil, plan, &ConflictError{ID: source.Conflict.ID}
	}
	if source.Publication != nil && source.Publication.PendingOperation != "" {
		return nil, plan, carddavrecord.ErrPublicationPending
	}
	href, err := s.publicationHref(source.Book.CanonicalURL, source.Person.VCardUID)
	if err != nil {
		return nil, plan, err
	}
	if source.Resource != nil {
		href = source.Resource.Href
	}
	envelope, err := s.preparePublicationEnvelope(source)
	body, hash := envelope.StoredBody, source.Snapshot.Fingerprint
	if err != nil {
		return nil, plan, err
	}
	if err := checkPublicationPreviewSize(body); err != nil {
		return nil, plan, err
	}
	semanticHash, err := SemanticHash(body)
	if err != nil {
		return nil, plan, err
	}
	plan = store.CardDAVPublicationPlan{PersonID: personID, Desired: true, AddressBookID: source.Book.ID,
		Href: href, OutgoingBody: body, OutgoingSemanticHash: semanticHash, LocalHash: hash}
	fence, err := store.CardDAVCurrentReviewFence(source, body, href)
	if err != nil {
		return nil, plan, err
	}
	plan.SourceFence = &fence
	plan.OutgoingEnvelopeMetadata, err = vcard.MarshalResourceMetadata(envelope)
	if err != nil {
		return nil, plan, err
	}

	return source, plan, nil
}

func (s *Service) publishCurrentUnlocked(ctx context.Context, mutation Mutation, token string) error {
	source, err := s.store.LoadCardDAVPublicationReviewSourceContext(ctx, mutation.PersonID)
	if err != nil {
		if token != "" {
			return reviewArtifactSourceError(err)
		}
		return err
	}
	return s.publishCurrentFromSourceUnlocked(ctx, mutation, token, source)
}

func (s *Service) publishCurrentFromSourceUnlocked(ctx context.Context, mutation Mutation, token string, source *store.CardDAVPublicationReviewSource) error {
	source, plan, err := s.currentPublicationPlanFromSource(ctx, mutation.PersonID, source)
	if err != nil {
		if token != "" && (errors.Is(err, carddavrecord.ErrNoWriteTarget) || errors.Is(err, store.ErrCardDAVAddressBookNotFound) || errors.Is(err, ErrCardDAVConflictPending) || errors.Is(err, carddavrecord.ErrPublicationPending)) {
			return store.ErrCardDAVReviewStale
		}
		return err
	}
	plan.ExplicitPublish = mutation.explicitPublish
	if autoPublishBookID := mutation.autoPublishBookID; autoPublishBookID != 0 {
		if plan.AddressBookID != autoPublishBookID {
			return carddavrecord.ErrPublicationChanged
		}
		// An unchanged card is recorded without a write, which is where groups
		// are otherwise refused.
		if source.Publication == nil && source.Resource != nil && len(source.Resource.RemoteBody) > 0 {
			_, err := parseRemoteResource(source.Resource.Href, source.Resource.RemoteETag, source.Resource.RemoteBody)
			if errors.Is(err, ErrGroupCard) {
				return err
			}
		}
		plan.AutoPublish = true
	}
	var prepared *carddavrecord.Publication
	if token == "" {
		prepared, err = s.store.PrepareCardDAVPublicationContext(ctx, plan)
	} else {
		fence, fenceErr := store.CardDAVCurrentReviewFence(source, plan.OutgoingBody, plan.Href)
		if fenceErr != nil {
			return fenceErr
		}
		current, tokenErr := store.CardDAVReviewToken(fence)
		if tokenErr != nil {
			return tokenErr
		}
		if current != token {
			return store.ErrCardDAVReviewStale
		}
		prepared, err = s.store.PrepareReviewedCardDAVPublicationContext(ctx, store.CardDAVReviewedPublicationPlan{
			Publication: plan, Fence: fence, ApprovalToken: token,
		})
	}
	if err != nil {
		return err
	}
	if prepared.Noop {
		if plan.AutoPublish && !prepared.Desired {
			return carddavrecord.ErrPublicationChanged
		}
		return nil
	}
	return s.executeMutation(ctx, prepared)
}

func checkPublicationPreviewSize(body []byte) error {
	if len(body) > MaxPublicationPreviewBytes {
		return ErrCardDAVPreviewTooLarge
	}
	return nil
}

// Artifact selection is an early check; supplied tokens retain the same stale
// error contract when their captured target or artifact has disappeared.
func reviewArtifactSourceError(err error) error {
	if errors.Is(err, carddavrecord.ErrNoWriteTarget) || errors.Is(err, store.ErrCardDAVAddressBookNotFound) || errors.Is(err, carddavrecord.ErrConflictStale) || errors.Is(err, carddavrecord.ErrStalePlan) || errors.Is(err, carddavrecord.ErrPublicationNotFound) || errors.Is(err, carddavrecord.ErrPublicationPending) {
		return store.ErrCardDAVReviewStale
	}
	return err
}
