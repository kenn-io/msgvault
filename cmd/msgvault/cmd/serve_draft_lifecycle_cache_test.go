package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDraftReplyOutputFailureRefreshesCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "the refresh snapshot is a SQLite backup")
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	snapshots := recordDraftCacheRefreshes(t, fixture, adapter)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var created draftReplyOutput
	err := adapter.runCLIReplyDraft(ctx, api.CLIRunRequest{
		Args: []string{"draft-reply", strconv.FormatInt(fixture.parentID, 10), "--from", testutil.IMAPTestUsername, "--body", "createdcache", "--json"},
	}, func(event api.CLIRunEvent) error {
		requirements.NoError(json.Unmarshal([]byte(event.Data), &created))
		cancel()
		return errors.New("output disconnected")
	})
	requirements.ErrorContains(err, "output_failed")
	draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	requirements.NoError(err)
	engine := snapshots.open(t)
	results, err := engine.SearchFast(t.Context(), search.Parse("createdcache"), query.MessageFilter{}, 100, 0)
	requirements.NoError(err)
	requirements.Len(results, 1, "created draft must reach search despite output failure and cancellation")
	assertions.Equal(draft.CurrentMessageID, results[0].ID)
}

func TestDraftEditCancelledAfterPublicationRefreshesCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "the refresh snapshot is a SQLite backup")
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	created := createReviewDraft(t, fixture, adapter, "original body")
	snapshots := recordDraftCacheRefreshes(t, fixture, adapter)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previous := slog.Default()
	slog.SetDefault(slog.New(reviewDraftCommitHandler{
		Handler: slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}),
		onCommit: func() {
			draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
			if err == nil && draft.Revision == 2 {
				cancel()
			}
		},
	}))
	defer slog.SetDefault(previous)
	err := adapter.runCLIDraftLifecycle(ctx, api.CLIRunRequest{
		Args: []string{api.CLIRunDraftEditCommand, created.DraftID, "--revision", "1", "--body", "publishedcache", "--json"},
	}, func(api.CLIRunEvent) error { return nil })
	requirements.ErrorContains(err, "cancelled")
	requirements.ErrorIs(ctx.Err(), context.Canceled)
	slog.SetDefault(previous)
	draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	requirements.NoError(err)
	requirements.NotNil(draft.Pending)
	assertions.Equal(store.IMAPDraftCodeCleanup, draft.Pending.Code)
	assertions.Equal(int64(2), draft.Revision)
	engine := snapshots.open(t)
	results, err := engine.SearchFast(t.Context(), search.Parse("publishedcache"), query.MessageFilter{}, 100, 0)
	requirements.NoError(err)
	requirements.Len(results, 1)
	assertions.Equal(draft.CurrentMessageID, results[0].ID)
	rows, err := engine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	requirements.NoError(err)
	var draftCount int64
	for _, row := range rows {
		if row.Key == "Drafts" {
			draftCount = row.Count
		}
	}
	assertions.Equal(int64(2), draftCount, "both published and pending predecessor drafts remain visible")
}

func TestDraftDeleteOutputFailureRefreshesCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "the refresh snapshot is a SQLite backup")
	for _, resume := range []bool{false, true} {
		name := "normal deletion"
		if resume {
			name = "pending completion"
		}
		t.Run(name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			fixture := newDraftReplyFixture(t)
			adapter := fixture.grantedAdapter()
			created := createReviewDraft(t, fixture, adapter, "deletedcache")
			if resume {
				_, err := fixture.store.ClaimIMAPDraftContext(t.Context(), created.DraftID, 1, store.IMAPDraftOperationDelete, nil)
				requirements.NoError(err)
				requirements.NoError(fixture.store.RecordIMAPDraftOutcomeContext(t.Context(), created.DraftID, 1, store.IMAPDraftCodeRemoved, nil))
			}
			snapshots := recordDraftCacheRefreshes(t, fixture, adapter)
			engine := snapshots.open(t)
			results, err := engine.SearchFast(t.Context(), search.Parse("deletedcache"), query.MessageFilter{HideDeletedFromSource: true}, 100, 0)
			requirements.NoError(err)
			requirements.Len(results, 1)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err = adapter.runCLIDraftLifecycle(ctx, api.CLIRunRequest{
				Args: []string{api.CLIRunDraftDeleteCommand, created.DraftID, "--revision", "1", "--json"},
			}, func(api.CLIRunEvent) error {
				cancel()
				return errors.New("output disconnected")
			})
			requirements.ErrorContains(err, "output_failed")
			draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
			requirements.NoError(err)
			requirements.NotNil(draft.DiscardedAt)
			engine = snapshots.open(t)
			results, err = engine.SearchFast(t.Context(), search.Parse("deletedcache"), query.MessageFilter{HideDeletedFromSource: true}, 100, 0)
			requirements.NoError(err)
			assertions.Empty(results, "completed deletion must reach search despite output failure and cancellation")
		})
	}
}

func TestDraftRecoverRefreshesCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "the refresh snapshot is a SQLite backup")
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	created := createReviewDraft(t, fixture, adapter, "recovercache")
	draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	requirements.NoError(err)
	_, err = fixture.store.ClaimIMAPDraftContext(t.Context(), created.DraftID, 1, store.IMAPDraftOperationDelete, nil)
	requirements.NoError(err)
	client := imaplib.NewClient(fixture.config, testutil.IMAPTestPassword)
	removed, err := client.RemoveDraft(t.Context(), recoveryTestReceipt(draft.CurrentReceipt))
	requirements.NoError(err)
	requirements.True(removed.Complete)
	requirements.NoError(client.Close())

	snapshots := recordDraftCacheRefreshes(t, fixture, adapter)
	baselineEngine := snapshots.open(t)
	baselineResults, err := baselineEngine.SearchFast(t.Context(), search.Parse("recovercache"), query.MessageFilter{HideDeletedFromSource: true}, 100, 0)
	requirements.NoError(err)
	requirements.Len(baselineResults, 1)
	baselineRows, err := baselineEngine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	requirements.NoError(err)
	var baselineDraftCount int64
	for _, row := range baselineRows {
		if row.Key == "Drafts" {
			baselineDraftCount = row.Count
		}
	}
	assertions.Equal(int64(1), baselineDraftCount)

	events, err := runReviewLifecycle(t, adapter, "draft-recover", created.DraftID, "--revision", "1", "--json")
	requirements.NoError(err)
	requirements.Len(events, 1)
	engine := snapshots.open(t)
	results, err := engine.SearchFast(t.Context(), search.Parse("recovercache"), query.MessageFilter{HideDeletedFromSource: true}, 100, 0)
	requirements.NoError(err)
	assertions.Empty(results)
	rows, err := engine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	requirements.NoError(err)
	var draftCount int64
	for _, row := range rows {
		if row.Key == "Drafts" {
			draftCount = row.Count
		}
	}
	assertions.Equal(int64(0), draftCount)
}

func TestDraftRecoverPublishedEditCleanupRefreshesCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "the refresh snapshot is a SQLite backup")
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newDraftReplyFixture(t)
	adapter := fixture.grantedAdapter()
	created := createReviewDraft(t, fixture, adapter, "original")
	draft, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	requirements.NoError(err)
	adapter.draftCacheRefresh = func(context.Context, string) error { return nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previous := slog.Default()
	slog.SetDefault(slog.New(reviewDraftCommitHandler{
		Handler: slog.NewTextHandler(&bytes.Buffer{}, &slog.HandlerOptions{Level: slog.LevelDebug}),
		onCommit: func() {
			latest, loadErr := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
			if loadErr == nil && latest.Revision == 2 {
				cancel()
			}
		},
	}))
	var editEvents []api.CLIRunEvent
	err = adapter.runCLIDraftLifecycle(ctx, api.CLIRunRequest{
		Args: []string{api.CLIRunDraftEditCommand, created.DraftID, "--revision", "1", "--body", "recoverpublishedcache", "--json"},
	}, func(event api.CLIRunEvent) error {
		editEvents = append(editEvents, event)
		return nil
	})
	slog.SetDefault(previous)
	requirements.ErrorContains(err, "cancelled")
	requirements.NotEmpty(editEvents)
	published, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	requirements.NoError(err)
	requirements.Equal(int64(2), published.Revision)
	requirements.NotNil(published.Pending)
	client := imaplib.NewClient(fixture.config, testutil.IMAPTestPassword)
	removed, err := client.RemoveDraft(t.Context(), recoveryTestReceipt(draft.CurrentReceipt))
	requirements.NoError(err)
	requirements.True(removed.Complete)
	requirements.NoError(client.Close())

	snapshots := recordDraftCacheRefreshes(t, fixture, adapter)
	baselineEngine := snapshots.open(t)
	baselineResults, err := baselineEngine.SearchFast(t.Context(), search.Parse("recoverpublishedcache"), query.MessageFilter{HideDeletedFromSource: true}, 100, 0)
	requirements.NoError(err)
	assertions.Len(baselineResults, 1)
	baselineRows, err := baselineEngine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	requirements.NoError(err)
	var baselineDraftCount int64
	for _, row := range baselineRows {
		if row.Key == "Drafts" {
			baselineDraftCount = row.Count
		}
	}
	assertions.Equal(int64(2), baselineDraftCount)

	events, err := runReviewLifecycle(t, adapter, api.CLIRunDraftRecoverCommand, created.DraftID, "--revision", "2", "--json")
	requirements.NoError(err)
	requirements.Len(events, 1)
	engine := snapshots.open(t)
	results, err := engine.SearchFast(t.Context(), search.Parse("recoverpublishedcache"), query.MessageFilter{HideDeletedFromSource: true}, 100, 0)
	requirements.NoError(err)
	latest, err := fixture.store.GetIMAPDraftContext(t.Context(), created.DraftID)
	requirements.NoError(err)
	assertions.Len(results, 1)
	assertions.Equal(latest.CurrentMessageID, results[0].ID)
	rows, err := engine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
	requirements.NoError(err)
	var draftCount int64
	for _, row := range rows {
		if row.Key == "Drafts" {
			draftCount = row.Count
		}
	}
	assertions.Equal(int64(1), draftCount)
}

// draftRefreshSnapshots holds a copy of the archive for each draft cache
// refresh, taken when the refresh ran. A cache build in place of the copy
// would publish exactly these rows.
type draftRefreshSnapshots struct {
	paths []string
}

// open searches the newest copy.
func (s *draftRefreshSnapshots) open(t *testing.T) query.Engine {
	t.Helper()
	st, err := store.OpenReadOnlyContext(t.Context(), s.paths[len(s.paths)-1])
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	return query.NewEngine(st.DB(), false)
}

// recordDraftCacheRefreshes makes the adapter's refresh hook copy the archive
// and takes one copy as a baseline. TestDraftLifecycleSyncProjection covers
// the search through a real cache. The caller's context must still be live
// when the refresh starts, which shows the adapter detached it from client
// cancellation. The copy itself uses the test's context, because the
// caller's has a short deadline.
func recordDraftCacheRefreshes(t *testing.T, fixture draftReplyFixture, adapter *storeAPIAdapter) *draftRefreshSnapshots {
	t.Helper()
	root := t.TempDir()
	snapshots := &draftRefreshSnapshots{}
	checkSourceUnlocked := adapter.draftCacheRefresh
	adapter.draftCacheRefresh = func(ctx context.Context, label string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkSourceUnlocked(ctx, label); err != nil {
			return err
		}
		path := filepath.Join(root, strconv.Itoa(len(snapshots.paths))+".db")
		if err := fixture.store.BackupDatabaseContext(t.Context(), path); err != nil {
			return err
		}
		snapshots.paths = append(snapshots.paths, path)
		return nil
	}
	require.NoError(t, adapter.draftCacheRefresh(t.Context(), fixture.source.Identifier))
	return snapshots
}
