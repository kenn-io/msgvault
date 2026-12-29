package cmd

import (
	"context"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/store"
)

func (a *storeAPIAdapter) GetMeetingContextContext(
	ctx context.Context, scope store.MeetingQueryScope, options meetingcontent.PacketOptions,
) (*meetingcontent.PacketResult, error) {
	return a.store.GetMeetingContextContext(ctx, scope, options)
}

func (a *storeAPIAdapter) ListMeetingActionsContext(
	ctx context.Context, request store.MeetingActionsQuery,
) (*meetingcontent.ActionsPage, error) {
	return a.store.ListMeetingActionsContext(ctx, request)
}

func (a *storeAPIAdapter) GetMeetingMetricsContext(
	ctx context.Context, scope store.MeetingQueryScope,
) (*meetingcontent.Metrics, error) {
	return a.store.GetMeetingMetricsContext(ctx, scope)
}

var _ api.MeetingStore = (*storeAPIAdapter)(nil)
var _ api.MeetingRecordStore = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) MeetingRecordContext(ctx context.Context, ref meetinglink.Ref) (store.MeetingRecord, error) {
	return a.store.MeetingRecordContext(ctx, ref)
}

func (a *storeAPIAdapter) MeetingNotesContext(ctx context.Context, ref meetinglink.Ref) (store.MeetingRecord, error) {
	return a.store.MeetingNotesContext(ctx, ref)
}

func (a *storeAPIAdapter) DecideMeetingLinkContext(ctx context.Context, left, right meetinglink.Ref, decision string) (store.MeetingLinkDecisionResult, error) {
	return a.store.DecideMeetingLinkContext(ctx, left, right, decision)
}

func (a *storeAPIAdapter) SuggestMeetingLinksContext(ctx context.Context, ref meetinglink.Ref, limit int, withheld func(context.Context, []int64) (map[int64]bool, error)) (store.MeetingSuggestionPage, error) {
	return a.store.SuggestMeetingLinksContext(ctx, ref, limit, withheld)
}
