package carddavtest

import (
	"testing"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVBookRolesRefuseChangedExpectation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()
	st, _, current := storetest.NewCardDAVStore(t)
	input := carddavfixture.ConcurrentInput("work@example.com", "work")
	input.ConnectionName = "work"
	_, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, input)
	require.NoError(err)
	next, other := books[0], books[1]
	roles := func(id int64) carddavrecord.AddressBook {
		all, err := carddavrepo.New(st.Core()).ListAddressBooks(ctx, carddavrecord.AllAccounts)
		require.NoError(err)
		for _, b := range all {
			if b.ID == id {
				return b
			}
		}
		require.FailNow("book not found")
		return carddavrecord.AddressBook{}
	}
	target := store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true}
	approved := &store.CardDAVBookRoleExpectation{IsLookupSource: true, WriteTargetBookID: current.ID}
	require.NoError(st.SetCardDAVBookRolesContext(ctx, other.ID, target, nil))

	require.ErrorIs(st.SetCardDAVBookRolesContext(ctx, next.ID, target, approved), store.ErrCardDAVRolesChanged)
	assert.False(roles(next.ID).IsWriteTarget)
	assert.True(roles(other.ID).IsWriteTarget)

	approved.WriteTargetBookID = other.ID
	require.NoError(st.SetCardDAVBookRolesContext(ctx, next.ID, store.CardDAVBookRoles{IsLookupSource: true, IsSubscribed: true}, approved))
	assert.True(roles(next.ID).IsSubscribed)
	assert.True(roles(other.ID).IsWriteTarget)

	require.ErrorIs(st.SetCardDAVBookRolesContext(ctx, next.ID, store.CardDAVBookRoles{IsLookupSource: true}, approved), store.ErrCardDAVRolesChanged)
	assert.True(roles(next.ID).IsSubscribed)

	// A change that keeps the book off the target still refuses when an
	// unrelated book took the target after it was read.
	approved.IsSubscribed = true
	require.NoError(st.SetCardDAVBookRolesContext(ctx, current.ID, target, nil))
	require.ErrorIs(st.SetCardDAVBookRolesContext(ctx, next.ID, store.CardDAVBookRoles{IsLookupSource: true}, approved), store.ErrCardDAVRolesChanged)
	assert.True(roles(next.ID).IsSubscribed)
	assert.True(roles(current.ID).IsWriteTarget)
	approved.WriteTargetBookID = current.ID
	require.NoError(st.SetCardDAVBookRolesContext(ctx, next.ID, store.CardDAVBookRoles{IsLookupSource: true}, approved))
	assert.False(roles(next.ID).IsSubscribed)
}
