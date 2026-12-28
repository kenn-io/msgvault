//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package desktop

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestEventEnvelopeDecodeHintProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		kind := hegel.Draw(ht, hegel.SampledFrom([]string{"chat.upserted", "chat.deleted", "message.upserted", "message.deleted"}))
		raw, err := json.Marshal(map[string]any{"type": kind})
		require.NoError(ht, err)
		env, err := decodeEventEnvelope(raw)
		require.NoError(ht, err)
		assert.True(ht, env.isHint())
	})
}

func TestEventRetryJitterBounded(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		delay := time.Duration(hegel.Draw(ht, hegel.Integers[int64](2, int64(time.Hour))))
		wait := jitterEventRetry(delay)
		assert.GreaterOrEqual(ht, wait, delay/2)
		assert.Less(ht, wait, delay)
	})
}
