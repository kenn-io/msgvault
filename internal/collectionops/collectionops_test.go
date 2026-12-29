package collectionops

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestResolveAccountNumericIdentifierRemainsToken(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	numeric, err := f.Store.GetOrCreateSource("synctech-sms", "15551234567")
	require.NoError(err)

	scope, err := ResolveAccount(f.Store, "15551234567")
	require.NoError(err)
	require.NotNil(scope.Source)
	assert.Equal(numeric.ID, scope.Source.ID)
}

func TestResolveAccountPreservesPrimaryThenCalendarOrdering(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	primary, err := f.Store.GetOrCreateSource("gmail", "family@example.test")
	require.NoError(err)
	calendar, err := f.Store.GetOrCreateSource("gcal", "family@example.test/primary")
	require.NoError(err)
	config, err := json.Marshal(map[string]string{"account_email": primary.Identifier})
	require.NoError(err)
	require.NoError(f.Store.UpdateSourceSyncConfig(t.Context(), calendar.ID, string(config)))

	scope, err := ResolveAccount(f.Store, primary.Identifier)
	require.NoError(err)
	assert.Equal([]int64{primary.ID, calendar.ID}, scope.SourceIDs())
}

func TestResolveCollection(t *testing.T) {
	t.Run("valid collection", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)
		_, err := f.Store.CreateCollection("Team", "", []int64{f.Source.ID})
		require.NoError(err, "CreateCollection")

		scope, err := ResolveCollection(f.Store, "Team")

		require.NoError(err, "ResolveCollection")
		require.NotNil(scope.Collection, "collection")
		assert.Equal("Team", scope.Collection.Name, "collection name")
		assert.Equal([]int64{f.Source.ID}, scope.SourceIDs(), "source IDs")
	})

	t.Run("empty input", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		scope, err := ResolveCollection(f.Store, "")

		require.NoError(err, "ResolveCollection")
		assert.Nil(scope.Collection, "collection")
		assert.Empty(scope.SourceIDs(), "source IDs")
	})

	t.Run("account name is invalid collection scope", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		_, err := ResolveCollection(f.Store, f.Source.Identifier)

		require.Error(err, "ResolveCollection")
		assert.Equal(opserr.KindInvalid, opserr.KindOf(err), "error kind")
		require.ErrorContains(err, "is an account, not a collection")
		require.ErrorContains(err, "--account")
	})

	t.Run("missing collection is not found", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		_, err := ResolveCollection(f.Store, "missing")

		require.Error(err, "ResolveCollection")
		assert.Equal(opserr.KindNotFound, opserr.KindOf(err), "error kind")
		require.ErrorContains(err, "no collection named")
	})

	t.Run("collection wins when account also exists", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)
		sharedName := "shared-name"
		_, err := f.Store.GetOrCreateSource("mbox", sharedName)
		require.NoError(err, "GetOrCreateSource")
		_, err = f.Store.CreateCollection(sharedName, "", []int64{f.Source.ID})
		require.NoError(err, "CreateCollection")

		scope, err := ResolveCollection(f.Store, sharedName)

		require.NoError(err, "ResolveCollection")
		require.NotNil(scope.Collection, "collection")
		assert.Equal(sharedName, scope.Collection.Name, "collection name")
	})
}

func TestRenameErrors(t *testing.T) {
	f := storetest.New(t)
	_, err := f.Store.CreateCollection("Team", "", []int64{f.Source.ID})
	require.NoError(t, err)
	for _, tc := range []struct {
		name, newName string
		kind          opserr.Kind
		cause         error
	}{
		{" ", "Work", opserr.KindInvalid, ErrNameRequired},
		{"Team", " ", opserr.KindInvalid, ErrNameRequired},
		{"Team", "Team", opserr.KindInvalid, store.ErrCollectionExists},
		{"Missing", "Work", opserr.KindNotFound, store.ErrCollectionNotFound},
		{"All", "Work", opserr.KindInvalid, store.ErrCollectionImmutable},
	} {
		_, err := Rename(t.Context(), f.Store, RenameRequest{Name: tc.name, NewName: tc.newName})
		assert.Equal(t, tc.kind, opserr.KindOf(err), "%q to %q", tc.name, tc.newName)
		require.ErrorIs(t, err, tc.cause)
	}
}

func TestResolveAccountListRejectsMissingNumericID(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source")

	ids, err := ResolveAccountList(t.Context(), st, []string{strconv.FormatInt(src.ID, 10)})
	require.NoError(err, "resolveAccountList(existing id)")
	require.Equal([]int64{src.ID}, ids, "resolveAccountList(existing id)")

	// "999999" is neither an existing source ID nor an existing
	// identifier/display name, so resolveAccountList errors via the
	// final ResolveAccountFlag fall-through. Iter12 codex flagged that
	// the prior shape errored *before* the fall-through, so a numeric
	// identifier (e.g. unprefixed phone "15551234567") that wasn't a
	// source ID would never get a chance to match by identifier. The
	// test below asserts the fall-through path is reachable.
	_, err = ResolveAccountList(t.Context(), st, []string{"999999"})
	require.Error(err, "expected error for missing numeric source ID")
}

// TestResolveAccountListNumericFallthroughResolvesIdentifier verifies
// that a plain-digit token that does NOT match a source ID falls
// through to identifier resolution. Regression test for iter12 codex
// Low: previously, a numeric identifier (e.g. an unprefixed phone
// number) that happened to not match a source ID would error
// immediately instead of being looked up by identifier.
func TestResolveAccountListNumericFallthroughResolvesIdentifier(t *testing.T) {
	require := require.New(t)
	tmpDir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(tmpDir, "msgvault.db"))

	// Create a source with a numeric identifier that is unlikely to
	// collide with the auto-assigned source ID. Use a 12-digit string
	// (way past any plausible primary-key value) so the test stays
	// stable.
	phoneIdentifier := "987654321098"
	src, err := st.GetOrCreateSource("whatsapp", phoneIdentifier)
	require.NoError(err, "create source")
	require.NotEqual(phoneIdentifier, strconv.FormatInt(src.ID, 10),
		"test assumption broken: source id %d collides with identifier", src.ID)

	ids, err := ResolveAccountList(t.Context(), st, []string{phoneIdentifier})
	require.NoError(err, "resolveAccountList(numeric identifier)")
	require.Equal([]int64{src.ID}, ids, "resolveAccountList(numeric identifier)")
}
