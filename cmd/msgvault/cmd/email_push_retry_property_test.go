//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/msgvault/internal/store"
)

func TestEmailPushBindingPreservesTransientStoreFailureProperty(t *testing.T) {
	st, binding, release := emailPushLockedStore(t)
	dialect := &store.SQLiteDialect{}
	hegel.Test(t, func(ht *hegel.T) {
		assertions := assert.New(ht)
		reads := hegel.Draw(ht, hegel.Integers(1, 8))
		for range reads {
			_, err := binding.current(t.Context(), st)
			assertions.True(dialect.IsBusyError(err), "preserve the underlying retryable error")
			assertions.NotErrorIs(err, errEmailPushBinding, "contention does not retire a source")
		}
	})
	release()
	src, err := binding.current(t.Context(), st)
	require.NoError(t, err)
	assert.Equal(t, binding.sourceID, src.ID, "unlocking restores the same incarnation")
}
