//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package api

import (
	"log/slog"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/msgvault/internal/carddav"
)

func TestICloudStartupRequiresExactStoredGenerationProperty(t *testing.T) {
	f := savedICloudAccountFixture(t)
	credential, err := carddav.LoadCredential(f.controller.cfg.TokensDir())
	require.NoError(t, err)
	hegel.Test(t, func(ht *hegel.T) {
		generation := hegel.Draw(ht, hegel.Integers[int64](1, math.MaxInt64))
		changed := credential
		changed.ConnectionGeneration = generation
		require.NoError(ht, carddav.SaveCredential(f.controller.cfg.TokensDir(), changed))
		controller, loadErr := NewCardDAVController(f.controller.cfg, f.controller.store, slog.New(slog.DiscardHandler))
		require.NoError(ht, loadErr)
		assert.Equal(ht, generation == credential.ConnectionGeneration, controller.Current() != nil)
	})
}
