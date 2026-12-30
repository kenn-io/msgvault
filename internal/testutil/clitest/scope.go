package clitest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// NewScopeFixture creates a store with one source and one collection for
// resolver tests. Returns the store, source identifier, and collection name.
func NewScopeFixture(t *testing.T) (
	f *storetest.Fixture,
	accountID string,
	collectionName string,
) {
	t.Helper()
	f = storetest.New(t)
	// f.Source is "test@example.com" / gmail, created by storetest.New.
	accountID = f.Source.Identifier // "test@example.com"

	collectionName = "inbox-collection"
	_, err := f.Store.CreateCollectionContext(t.Context(), collectionName, "", []int64{f.Source.ID})
	require.NoError(t, err, "CreateCollection")

	return f, accountID, collectionName
}
