package messagetest

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestStore_SetMessagesDeletedFromSourceByID(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	a, b, c := f.CreateMessage("mark-a"), f.CreateMessage("mark-b"), f.CreateMessage("mark-c")

	require.NoError(f.Store.SetMessagesDeletedFromSourceByID(t.Context(), []int64{a, b}, true))
	f.AssertMessageDeleted(a)
	f.AssertMessageDeleted(b)
	f.AssertMessageNotDeleted(c)

	// An unknown ID is refused and changes nothing.
	require.Error(f.Store.SetMessagesDeletedFromSourceByID(t.Context(), []int64{c, c + 1000}, true))
	f.AssertMessageNotDeleted(c)

	require.NoError(f.Store.SetMessagesDeletedFromSourceByID(t.Context(), []int64{a}, false))
	f.AssertMessageNotDeleted(a)
	f.AssertMessageDeleted(b)
}
