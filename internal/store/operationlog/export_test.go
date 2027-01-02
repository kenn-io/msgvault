package operationlog

import (
	"context"

	"go.kenn.io/msgvault/internal/operations"
)

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListSourceOperationRunsForTest(
	l *Log, ctx context.Context, query operations.Query,
) ([]operations.Run, error) {
	return l.listSourceOperationRuns(ctx, query, query.Limit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListSourceOperationRunsWithFetchLimitForTest(
	l *Log, ctx context.Context, query operations.Query, fetchLimit int,
) ([]operations.Run, error) {
	return l.listSourceOperationRuns(ctx, query, fetchLimit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func GetSourceOperationRunForTest(
	l *Log, ctx context.Context, id operations.StableID,
) (operations.Run, error) {
	return l.getSourceOperationRun(ctx, id)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func SourceOperationLaneStatusForTest(
	l *Log, ctx context.Context,
) (operations.LaneHistoryStatus, error) {
	return l.sourceOperationLaneStatus(ctx)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListPersonSweepOperationRunsForTest(
	l *Log, ctx context.Context, query operations.Query,
) ([]operations.Run, error) {
	return l.listPersonSweepOperationRuns(ctx, query, query.Limit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListPersonSweepOperationRunsWithFetchLimitForTest(
	l *Log, ctx context.Context, query operations.Query, fetchLimit int,
) ([]operations.Run, error) {
	return l.listPersonSweepOperationRuns(ctx, query, fetchLimit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func GetPersonSweepOperationRunForTest(
	l *Log, ctx context.Context, id operations.StableID,
) (operations.Run, error) {
	return l.getPersonSweepOperationRun(ctx, id)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func PersonSweepOperationLaneStatusForTest(
	l *Log, ctx context.Context,
) (operations.LaneHistoryStatus, error) {
	return l.personSweepOperationLaneStatus(ctx)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListCardDAVOperationRunsForTest(
	l *Log, ctx context.Context, query operations.Query,
) ([]operations.Run, error) {
	return l.listCardDAVOperationRuns(ctx, query, query.Limit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListCardDAVOperationRunsWithFetchLimitForTest(
	l *Log, ctx context.Context, query operations.Query, fetchLimit int,
) ([]operations.Run, error) {
	return l.listCardDAVOperationRuns(ctx, query, fetchLimit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func GetCardDAVOperationRunForTest(
	l *Log, ctx context.Context, id operations.StableID,
) (operations.Run, error) {
	return l.getCardDAVOperationRun(ctx, id)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func CardDAVOperationLaneStatusForTest(
	l *Log, ctx context.Context,
) (operations.LaneHistoryStatus, error) {
	return l.cardDAVOperationLaneStatus(ctx)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListInvocationOperationRunsWithFetchLimitForTest(
	l *Log,
	ctx context.Context,
	kind operations.Kind,
	query operations.Query,
	fetchLimit int,
) ([]operations.Run, error) {
	return l.listInvocationOperationRunsFrom(ctx, l.db, kind, query, fetchLimit)
}

//nolint:revive // Test exports mirror the Log receiver-first API they expose.
func ListPersonEnrichmentOperationRunsWithFetchLimitForTest(
	l *Log, ctx context.Context, query operations.Query, fetchLimit int,
) ([]operations.Run, error) {
	return l.listPersonEnrichmentOperationRunsFrom(ctx, l.db, query, fetchLimit)
}

func SetOperationHistoryAfterAdapterReadHookForTest(
	l *Log, hook func(operations.Kind),
) {
	if hook == nil {
		l.afterAdapterReadHook = nil
		return
	}
	l.afterAdapterReadHook = func(kind string) {
		hook(operations.Kind(kind))
	}
}

func SetOperationHistoryStatusAfterActiveHookForTest(
	l *Log, hook func(operations.Kind),
) {
	if hook == nil {
		l.afterActiveReadHook = nil
		return
	}
	l.afterActiveReadHook = func(kind string) {
		hook(operations.Kind(kind))
	}
}
