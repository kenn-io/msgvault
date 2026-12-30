package carddavrepo_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCardDAVTombstonePreparationRevalidatesAfterUnlockedConflictIdentityRead(t *testing.T) {
	for _, test := range []struct {
		name         string
		mappedPerson bool
	}{
		{name: "deleted person", mappedPerson: false},
		{name: "mapped unpublish", mappedPerson: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			st, account, book, mapping, conflict, remote := carddavfixture.SeededTombstoneConflict(t, test.mappedPerson)
			snapshotRead := make(chan struct{})
			resume := make(chan struct{})
			repo := carddavrepo.New(st.Core())
			repo.SetPrepareTombstoneHookForTest(func() {
				close(snapshotRead)
				<-resume
			})
			prepared := make(chan error, 1)
			go func() {
				_, prepareErr := repo.PrepareConflictTombstone(
					t.Context(), conflict.ID, conflict.MappingRevision, nil, remote)
				prepared <- prepareErr
			}()
			select {
			case <-snapshotRead:
			case <-time.After(5 * time.Second):
				require.FailNow("tombstone preparation did not reach the unlocked identity snapshot")
			}

			plan, latestRemote := carddavfixture.RefreshedTombstonePlan(t, st, account, book, mapping)
			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.NoError(err)
			close(resume)

			select {
			case prepareErr := <-prepared:
				require.ErrorIs(prepareErr, carddavrecord.ErrConflictStale)
			case <-time.After(5 * time.Second):
				require.FailNow("tombstone preparation did not finish after conflict refresh")
			}
			after, err := repo.GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(carddavrecord.ConflictUnresolved, after.Status)
			assert.Empty(after.PendingOperation)
			assert.Equal(latestRemote.RemoteBody, after.RemoteBody)
			afterMapping, err := repo.GetResource(t.Context(), book.ID, mapping.Href)
			require.NoError(err)
			assert.Equal(after.MappingRevision, afterMapping.MappingRevision)
		})
	}
}

func TestCardDAVKeepLocalTombstoneRefusesReplacedConflictRevision(t *testing.T) {
	require := require.New(t)

	st, account, book, mapping, approved, _ := carddavfixture.SeededTombstoneConflict(t, false)
	refreshPlan, latestRemote := carddavfixture.RefreshedTombstonePlan(t, st, account, book, mapping)
	_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), refreshPlan)
	require.NoError(err)
	current, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), approved.ID)
	require.NoError(err)
	require.NotEqual(approved.ReviewRevision, current.ReviewRevision)

	_, err = carddavrepo.New(st.Core()).PrepareConflictTombstone(
		t.Context(), current.ID, current.MappingRevision, &approved.ReviewRevision, latestRemote)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)
	_, err = st.ResolveCardDAVConflictLocalTombstoneContext(
		t.Context(), current.ID, current.MappingRevision, &approved.ReviewRevision)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)

	_, err = carddavrepo.New(st.Core()).PrepareConflictTombstone(
		t.Context(), current.ID, current.MappingRevision, &current.ReviewRevision, latestRemote)
	require.NoError(err)
	pendingConflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), current.ID)
	require.NoError(err)
	require.NotEqual(current.ReviewRevision, pendingConflict.ReviewRevision)
	_, err = carddavrepo.New(st.Core()).RefreshConflictMutationFence(t.Context(), current.ID, &current.ReviewRevision)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)
	refreshed, err := carddavrepo.New(st.Core()).RefreshConflictMutationFence(t.Context(), current.ID, &pendingConflict.ReviewRevision)
	require.NoError(err)
	assert.Equal(t, current.ID, refreshed.ResolutionConflictID)
}

func TestCardDAVTombstonePreparationAndPullUseCanonicalPostgresLockOrder(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book, mapping, conflict, remote := carddavfixture.SeededTombstoneConflict(t, true)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL row locks are required for the CardDAV tombstone preparation/pull deadlock regression")
	}
	plan, latestRemote := carddavfixture.RefreshedTombstonePlan(t, st, account, book, mapping)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	blocker, err := st.DB().BeginTx(ctx, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = blocker.Rollback() })
	var lockedBookID int64
	require.NoError(blocker.QueryRowContext(ctx,
		`SELECT id FROM carddav_address_books WHERE id = $1 FOR UPDATE`, book.ID).Scan(&lockedBookID))
	waitingBefore := storetest.PostgreSQLWaitingLockCount(t, st)

	pullDone := make(chan error, 1)
	go func() {
		_, pullErr := st.ApplyCardDAVSyncPlanContext(ctx, plan)
		pullDone <- pullErr
	}()
	require.Eventually(func() bool {
		return storetest.PostgreSQLWaitingLockCount(t, st) >= waitingBefore+1
	}, 5*time.Second, 10*time.Millisecond, "pull did not wait on the held book lock")

	prepareDone := make(chan error, 1)
	go func() {
		_, prepareErr := carddavrepo.New(st.Core()).PrepareConflictTombstone(
			ctx, conflict.ID, conflict.MappingRevision, nil, remote)
		prepareDone <- prepareErr
	}()
	require.Eventually(func() bool {
		return storetest.PostgreSQLWaitingLockCount(t, st) >= waitingBefore+2
	}, 5*time.Second, 10*time.Millisecond, "preparation did not wait behind the pull lock order")
	require.NoError(blocker.Commit())

	select {
	case pullErr := <-pullDone:
		require.NoError(pullErr, "pull must win the canonical lock order without a deadlock")
	case <-ctx.Done():
		require.FailNow("pull did not finish", ctx.Err())
	}
	select {
	case prepareErr := <-prepareDone:
		require.ErrorIs(prepareErr, carddavrecord.ErrConflictStale)
	case <-ctx.Done():
		require.FailNow("tombstone preparation did not finish", ctx.Err())
	}

	after, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(latestRemote.RemoteBody, after.RemoteBody)
	afterMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	assert.Equal(after.MappingRevision, afterMapping.MappingRevision)
}
