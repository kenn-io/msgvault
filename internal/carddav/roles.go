package carddav

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
)

type BookRoles struct {
	WriteTarget   bool
	Subscribed    bool
	LookupSource  bool
	PublishPolicy *string
	ChatHandles   *bool
	// Expected, when set, is the state the change was approved against.
	Expected *store.CardDAVBookRoleExpectation
}

type PublicationState string

const (
	PublicationUnpublished PublicationState = "unpublished"
	PublicationPublished   PublicationState = "published"
	PublicationPending     PublicationState = "pending"
	PublicationConflict    PublicationState = "conflict"
)

type PublicationView struct {
	InferenceReviewRequired bool
	PersonID                int64
	State                   PublicationState
	Desired                 bool
	PendingOperation        carddavrecord.MutationOperation
	AddressBook             *AddressBookIdentity
	ConflictID              *int64
	UnsavedCardDetails      []string
	UnsavedCardDetailsETag  string
}

func (s *Service) ListBooks(ctx context.Context) ([]carddavrecord.AddressBook, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("CardDAV service is not configured")
	}
	return s.scopedBooks(ctx)
}

func (s *Service) SetBookRoles(ctx context.Context, bookID int64, roles BookRoles) error {
	if s == nil || s.store == nil {
		return errors.New("CardDAV service is not configured")
	}
	if err := s.requireOwnBook(ctx, bookID); err != nil {
		return err
	}
	return roles.Apply(ctx, s.store, bookID)
}

// Apply is shared by connection-scoped and directory-wide role changes.
func (roles BookRoles) Apply(ctx context.Context, st *store.Store, bookID int64) error {
	var policy string
	if roles.PublishPolicy != nil {
		policy = *roles.PublishPolicy
	}
	return st.SetCardDAVBookRolesContext(ctx, bookID, store.CardDAVBookRoles{
		PublishPolicy:  policy,
		IsWriteTarget:  roles.WriteTarget,
		IsSubscribed:   roles.Subscribed,
		IsLookupSource: roles.LookupSource,
		ChatHandles:    roles.ChatHandles,
	}, roles.Expected)
}

func (s *Service) PublicationView(ctx context.Context, personID int64) (*PublicationView, error) {
	if s == nil || s.store == nil || personID <= 0 {
		return nil, errors.New("CardDAV service is not configured")
	}
	source, err := s.store.GetCardDAVPublicationStateSourceContext(ctx, personID)
	if err != nil {
		return nil, err
	}
	return publicationViewFromSource(source), nil
}

func publicationViewFromSource(source *store.CardDAVPublicationStateSource) *PublicationView {
	personID := source.PersonID
	view := &PublicationView{PersonID: personID, State: PublicationUnpublished, InferenceReviewRequired: source.InferenceReviewRequired}
	if !source.HasPublication {
		if source.ProspectiveBookID > 0 {
			book := publicAddressBookIdentity(source.ProspectiveBookID, source.ProspectiveName)
			view.AddressBook = &book
		}
		return view
	}
	view.Desired = source.Desired
	view.PendingOperation = source.PendingOperation
	view.UnsavedCardDetails = source.UnsavedCardDetails
	view.UnsavedCardDetailsETag = source.UnsavedCardDetailsETag
	book := publicAddressBookIdentity(source.AddressBookID, source.AddressBookName)
	view.AddressBook = &book
	switch {
	case source.PendingOperation != "":
		view.State = PublicationPending
	case source.ConflictID > 0:
		view.State = PublicationConflict
		conflictID := source.ConflictID
		view.ConflictID = &conflictID
	case source.Desired:
		view.State = PublicationPublished
	default:
		view.State = PublicationUnpublished
	}
	return view
}

func (s *Service) Publication(ctx context.Context, personID int64) (*carddavrecord.Publication, error) {
	if s == nil || s.store == nil || personID <= 0 {
		return nil, errors.New("CardDAV service is not configured")
	}
	return s.repo.GetPublication(ctx, personID)
}
