//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package sourcetest

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/msgvault/internal/testutil"
)

func TestSourceRemovalRepairLedgerIsolation(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		require := require.New(ht)
		n := hegel.Draw(ht, hegel.Integers[uint64](0, math.MaxUint64))
		serialized := hegel.Draw(ht, hegel.Booleans())
		st := testutil.NewTestStore(t)
		defer func() { require.NoError(st.Close()) }()
		identifier := fmt.Sprintf("archive_%%%x#@example.net", n)
		src, err := st.GetOrCreateSource("outlook", identifier)
		require.NoError(err)
		key := "rederive:outlook:" + identifier + ":email-v2#p"
		other := "rederive:outlook:" + identifier + ":mirror:email-v2#p"
		require.NoError(st.MarkMigrationApplied(key))
		require.NoError(st.MarkMigrationApplied(other))
		require.NoError(removeRepairFixtureSource(t.Context(), st, src.ID, serialized))
		applied, err := st.IsMigrationApplied(key)
		require.NoError(err)
		require.False(applied)
		applied, err = st.IsMigrationApplied(other)
		require.NoError(err)
		require.True(applied, "an overlapping identifier must keep its repair state")
	})
}
