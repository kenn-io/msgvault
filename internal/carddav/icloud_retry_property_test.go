//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package carddav

import (
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestDiscoveryFallbackNeverDiscardsPositiveRetryAfterProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		status := hegel.Draw(ht, hegel.SampledFrom([]int{http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusGone, http.StatusNotImplemented}))
		delay := hegel.Draw(ht, hegel.Integers[int64](1, math.MaxInt64))
		assert.False(ht, discoveryFallbackAllowed(&StatusError{StatusCode: status, RetryAfter: time.Duration(delay)}))
	})
}
