package cmd

import (
	"context"

	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
)

var _ directory.ContactRouteStore = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) FindContactCandidatesContext(ctx context.Context, q store.ContactCandidateQuery) (*store.ContactCandidatePage, error) {
	return a.store.FindContactCandidatesContext(ctx, q)
}
func (a *storeAPIAdapter) GetPersonMessagingRoutesContext(ctx context.Context, q store.PersonMessagingRouteQuery) (*store.PersonMessagingRoutesPage, error) {
	return a.store.GetPersonMessagingRoutesContext(ctx, q)
}
func (a *storeAPIAdapter) GetDeliveryPolicyContext(ctx context.Context, q store.DeliveryPolicyQuery) (*store.DeliveryPolicyState, error) {
	return a.store.GetDeliveryPolicyContext(ctx, q)
}
func (a *storeAPIAdapter) SetDeliveryPolicyContext(ctx context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	return a.store.SetDeliveryPolicyContext(ctx, w)
}
func (a *storeAPIAdapter) ClearDeliveryPolicyContext(ctx context.Context, w store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error) {
	return a.store.ClearDeliveryPolicyContext(ctx, w)
}
