package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
)

var (
	_ directory.PersonCardStore         = (*storeAPIAdapter)(nil)
	_ directory.PersonCardMeetingsStore = (*storeAPIAdapter)(nil)
)

func (a *storeAPIAdapter) ResolveEmailMatchesContext(ctx context.Context, email string) (store.PersonEmailMatches, error) {
	return a.store.ResolveEmailMatchesContext(ctx, email)
}

func (a *storeAPIAdapter) GetParticipantIdentityContext(ctx context.Context, participantIDs []int64) (*store.ParticipantIdentityContext, error) {
	return a.store.GetParticipantIdentityContext(ctx, participantIDs)
}

func (a *storeAPIAdapter) ListParticipantObservationsContext(ctx context.Context, participantID int64, currentOnly bool) ([]store.ParticipantContactObservation, error) {
	return a.store.ListParticipantObservationsContext(ctx, participantID, currentOnly)
}

func (a *storeAPIAdapter) ListPersonContactPointsContext(ctx context.Context, personID int64, currentOnly bool) ([]store.PersonContactPoint, error) {
	return a.store.ListPersonContactPointsContext(ctx, personID, currentOnly)
}

func (a *storeAPIAdapter) ListPersonCategoriesContext(ctx context.Context, personID int64, currentOnly bool) ([]store.PersonCategory, error) {
	return a.store.ListPersonCategoriesContext(ctx, personID, currentOnly)
}

func (a *storeAPIAdapter) ListPersonRecentMeetingsContext(
	ctx context.Context,
	participantIDs []int64,
	emails []string,
	from, to time.Time,
	limit int,
) (store.PersonRecentMeetings, error) {
	return a.store.ListPersonRecentMeetingsContext(ctx, participantIDs, emails, from, to, limit)
}
