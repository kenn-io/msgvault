package cmd

import (
	"context"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
)

var _ api.ContactRouteStore = (*storeAPIAdapter)(nil)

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

var _ api.TriageFeedbackStore = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) RecordTriageFeedbackContext(ctx context.Context, in store.TriageFeedbackInput) (*store.TriageFeedback, error) {
	return a.store.RecordTriageFeedbackContext(ctx, in)
}
func (a *storeAPIAdapter) TriageExclusionsContext(ctx context.Context, filter store.TriageFilter) (*store.TriageExclusions, error) {
	return a.store.TriageExclusionsContext(ctx, filter)
}
func (a *storeAPIAdapter) RemoveTriageExclusionContext(ctx context.Context, id int64) error {
	return a.store.RemoveTriageExclusionContext(ctx, id)
}
