package cliscope

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func TestResolveAccountFlag_EmptyInput(t *testing.T) {
	f, _, _ := clitest.NewScopeFixture(t)

	scope, err := ResolveAccountFlag(t.Context(), f.Store, "")
	require.NoError(t, err)
	assert.True(t, scope.IsEmpty(), "expected empty scope, got source=%v collection=%v",
		scope.Source, scope.Collection)
}

func TestResolveCollectionFlag_EmptyInput(t *testing.T) {
	f, _, _ := clitest.NewScopeFixture(t)

	scope, err := ResolveCollectionFlag(t.Context(), f.Store, "")
	require.NoError(t, err)
	assert.True(t, scope.IsEmpty(), "expected empty scope, got source=%v collection=%v",
		scope.Source, scope.Collection)
}

func TestResolveAccountFlag_ValidAccount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, accountID, _ := clitest.NewScopeFixture(t)

	scope, err := ResolveAccountFlag(t.Context(), f.Store, accountID)
	require.NoError(err)
	require.NotNil(scope.Source, "expected Source to be populated")
	assert.Equal(accountID, scope.Source.Identifier, "source identifier")
	assert.Nil(scope.Collection, "expected Collection to be nil")
}

func TestResolveAccountFlag_IncludesCalendarSourcesForAccountEmail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, accountID, _ := clitest.NewScopeFixture(t)

	mkCalendarSource := func(identifier, accountEmail string) *store.Source {
		t.Helper()
		src, err := f.Store.GetOrCreateSource("gcal", identifier)
		require.NoError(err, "GetOrCreateSource(%s)", identifier)
		cfg, err := json.Marshal(map[string]string{
			"account_email": accountEmail,
			"calendar_id":   identifier,
		})
		require.NoError(err, "marshal sync_config")
		require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), src.ID, string(cfg)), "UpdateSourceSyncConfig")
		return src
	}
	primaryCal := mkCalendarSource("test@example.com/primary", "Test@Example.COM")
	workCal := mkCalendarSource("test@example.com/work", "test@example.com")
	otherCal := mkCalendarSource("other@example.com/primary", "other@example.com")

	scope, err := ResolveAccountFlag(t.Context(), f.Store, accountID)
	require.NoError(err)
	require.NotNil(scope.Source, "direct Gmail source should still be available")
	assert.Equal(f.Source.ID, scope.Source.ID, "source ID")
	assert.ElementsMatch([]int64{f.Source.ID, primaryCal.ID, workCal.ID}, scope.SourceIDs())
	assert.NotContains(scope.SourceIDs(), otherCal.ID, "other account calendar source")
	assert.False(scope.IsCollection(), "calendar expansion should not masquerade as a collection")
	assert.Equal(accountID, scope.DisplayName(), "display name")
}

func TestResolveAccountFlag_IncludesCalendarSourcesForDisplayName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, accountID, _ := clitest.NewScopeFixture(t)
	require.NoError(f.Store.UpdateSourceDisplayName(f.Source.ID, "Work"), "UpdateSourceDisplayName")

	cal, err := f.Store.GetOrCreateSource("gcal", accountID+"/primary")
	require.NoError(err, "GetOrCreateSource")
	cfg, err := json.Marshal(map[string]string{
		"account_email": accountID,
		"calendar_id":   "primary",
	})
	require.NoError(err, "marshal sync_config")
	require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), cal.ID, string(cfg)), "UpdateSourceSyncConfig")

	scope, err := ResolveAccountFlag(t.Context(), f.Store, "Work")
	require.NoError(err)
	require.NotNil(scope.Source, "display-name lookup should resolve the Gmail source")
	assert.Equal(f.Source.ID, scope.Source.ID, "source ID")
	assert.ElementsMatch([]int64{f.Source.ID, cal.ID}, scope.SourceIDs())
}

func TestResolveAccountFlag_CalendarOnlyAccountEmail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	cal, err := f.Store.GetOrCreateSource("gcal", "calendar-only@example.com/primary")
	require.NoError(err, "GetOrCreateSource")
	cfg, err := json.Marshal(map[string]string{
		"account_email": "Calendar.Only@Example.COM",
		"calendar_id":   "primary",
	})
	require.NoError(err, "marshal sync_config")
	require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), cal.ID, string(cfg)), "UpdateSourceSyncConfig")

	scope, err := ResolveAccountFlag(t.Context(), f.Store, "calendar.only@example.com")
	require.NoError(err)
	assert.Nil(scope.Source, "calendar-only account has no single source")
	assert.ElementsMatch([]int64{cal.ID}, scope.SourceIDs())
	assert.False(scope.IsCollection(), "calendar-only account is still an account scope")
	assert.Equal("calendar.only@example.com", scope.DisplayName())
}

func TestResolveCollectionFlag_ValidCollection(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, _, collectionName := clitest.NewScopeFixture(t)

	scope, err := ResolveCollectionFlag(t.Context(), f.Store, collectionName)
	require.NoError(err)
	require.NotNil(scope.Collection, "expected Collection to be populated")
	assert.Equal(collectionName, scope.Collection.Name, "collection name")
	assert.Nil(scope.Source, "expected Source to be nil")
}

func TestResolveCollectionFlag_HonorsCancellation(t *testing.T) {
	f, _, collectionName := clitest.NewScopeFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := ResolveCollectionFlag(ctx, f.Store, collectionName)
	require.ErrorIs(t, err, context.Canceled)
}

func TestResolveAccountFlag_RejectsCollectionName(t *testing.T) {
	f, _, collectionName := clitest.NewScopeFixture(t)

	_, err := ResolveAccountFlag(t.Context(), f.Store, collectionName)
	require.Error(t, err, "expected error for collection name passed as --account")
	require.ErrorContains(t, err, "is a collection")
	assert.ErrorContains(t, err, "--collection")
}

func TestResolveCollectionFlag_RejectsAccountIdentifier(t *testing.T) {
	f, accountID, _ := clitest.NewScopeFixture(t)

	_, err := ResolveCollectionFlag(t.Context(), f.Store, accountID)
	require.Error(t, err, "expected error for account identifier passed as --collection")
	require.ErrorContains(t, err, "is an account")
	assert.ErrorContains(t, err, "--account")
}

// TestResolveAccountFlag_BothExist verifies the tie-break rule: when a name
// exists as both an account and a collection, --account resolves the account.
func TestResolveAccountFlag_BothExist(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	// Create a second source whose identifier matches our collection name.
	sharedName := "shared-name"
	src2, err := f.Store.GetOrCreateSource("mbox", sharedName)
	require.NoError(err, "GetOrCreateSource")

	_, err = f.Store.CreateCollectionContext(t.Context(), sharedName, "", []int64{f.Source.ID})
	require.NoError(err, "CreateCollection")

	scope, err := ResolveAccountFlag(t.Context(), f.Store, sharedName)
	require.NoError(err)
	require.NotNil(scope.Source, "expected Source to be populated")
	assert.Equal(src2.ID, scope.Source.ID, "source ID")
	assert.Nil(scope.Collection, "expected Collection to be nil when resolving as --account")
}

// TestResolveCollectionFlag_BothExist verifies that when a name exists as both
// an account and a collection, --collection resolves the collection.
func TestResolveCollectionFlag_BothExist(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	sharedName := "shared-name"
	_, err := f.Store.GetOrCreateSource("mbox", sharedName)
	require.NoError(err, "GetOrCreateSource")

	_, err = f.Store.CreateCollectionContext(t.Context(), sharedName, "", []int64{f.Source.ID})
	require.NoError(err, "CreateCollection")

	scope, err := ResolveCollectionFlag(t.Context(), f.Store, sharedName)
	require.NoError(err)
	require.NotNil(scope.Collection, "expected Collection to be populated")
	assert.Equal(sharedName, scope.Collection.Name, "collection name")
	assert.Nil(scope.Source, "expected Source to be nil when resolving as --collection")
}

func TestDeduplicateAccountResolutionExcludesCalendarSources(t *testing.T) {
	for _, tc := range []struct {
		sourceType, suffix string
		sharedDisplayName  bool
	}{
		{"gcal", "/primary", true},
		{"ics", "", false},
	} {
		t.Run(tc.sourceType, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f, accountID, _ := clitest.NewScopeFixture(t)
			calendar, err := f.Store.GetOrCreateSource(tc.sourceType, accountID+tc.suffix)
			require.NoError(err)
			selector := accountID
			if tc.sharedDisplayName {
				selector = "Shared"
				require.NoError(f.Store.UpdateSourceDisplayName(f.Source.ID, selector))
				require.NoError(f.Store.UpdateSourceDisplayName(calendar.ID, selector))
			}
			scope, err := ResolveEmailAccountFlag(t.Context(), f.Store, selector)
			require.NoError(err)
			assert.ElementsMatch([]int64{f.Source.ID}, scope.SourceIDs())
			assert.NotContains(scope.SourceIDs(), calendar.ID)
		})
	}
}

// TestDeduplicateCollectionResolution_MultiSource confirms SourceIDs expands
// to all members when a collection has more than one source.
func TestDeduplicateCollectionResolution_MultiSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	src2, err := f.Store.GetOrCreateSource("mbox", "backup@example.com")
	require.NoError(err, "GetOrCreateSource src2")

	collName := "two-account-collection"
	_, err = f.Store.CreateCollectionContext(t.Context(), collName, "", []int64{f.Source.ID, src2.ID})
	require.NoError(err, "CreateCollection")

	scope, err := ResolveCollectionFlag(t.Context(), f.Store, collName)
	require.NoError(err)
	ids := scope.SourceIDs()
	assert.Len(ids, 2, "expected 2 source IDs, got %v", ids)
	assert.Equal(collName, scope.DisplayName(), "DisplayName")
}
