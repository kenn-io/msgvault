//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package rederive

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestEmailRetryIDsRoundTrip(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		require := require.New(ht)
		assert := assert.New(ht)
		id := hegel.Draw(ht, hegel.Integers[int64](1, math.MaxInt64))
		got, ok := parseEmailRetryID(fmt.Sprintf("%016x", id))
		require.True(ok)
		assert.Equal(id, got)
	})
}

func TestEmailRetryIDsRejectNoncanonicalText(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		require := require.New(ht)
		assert := assert.New(ht)
		text := hegel.Draw(ht, hegel.Text())
		id, ok := parseEmailRetryID(text)
		raw, err := hex.DecodeString(text)
		var want int64
		if err == nil && len(raw) == 8 && strings.ToLower(text) == text {
			want = int64(binary.BigEndian.Uint64(raw))
		}
		require.Equal(want > 0, ok)
		if want > 0 {
			assert.Equal(want, id)
		}
	})
}
