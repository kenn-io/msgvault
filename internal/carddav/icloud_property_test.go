//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package carddav

import (
	"fmt"
	"math"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestICloudPartitionCanonicalizationIsIdempotentProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		raw := hegel.Draw(ht, hegel.Text())
		origin, ok := ICloudPartitionOrigin(raw)
		if !ok {
			assert.Empty(ht, origin)
			return
		}
		parsed, err := url.Parse(raw)
		require.NoError(ht, err)
		assert.Equal(ht, "https://"+strings.ToLower(parsed.Hostname()), origin)
		canonical, accepted := ICloudPartitionOrigin(origin)
		require.True(ht, accepted)
		assert.Equal(ht, origin, canonical)
	})
}

func TestICloudBootstrapSharesByteBudgetAcrossOriginsProperty(t *testing.T) {
	_, check := newICloudByteBudgetCheck(t)
	hegel.Test(t, func(ht *hegel.T) {
		check(ht, hegel.Draw(ht, hegel.Integers[int64](1, math.MaxInt64)))
	})
}

func TestICloudPartitionOriginNormalizationProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		n := hegel.Draw(ht, hegel.Integers[uint64](0, math.MaxUint64))
		host := fmt.Sprintf("p%02d-contacts.icloud.com", n)
		authority := host
		if hegel.Draw(ht, hegel.Booleans()) {
			authority = strings.ToUpper(authority) + ":443"
		}
		origin, ok := ICloudPartitionOrigin("https://" + authority + "/synthetic/home/")
		require.True(ht, ok)
		assert.Equal(ht, "https://"+host, origin)
	})
}

func TestICloudRejectsArbitraryForeignAuthorityProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		host := hegel.Draw(ht, hegel.Text())
		_, ok := ICloudPartitionOrigin("https://" + url.PathEscape(host) + ".example.net/home/")
		assert.False(ht, ok)
	})
}

func TestDiscoveryDiagnosticDiscardsArbitraryPrivateComponentsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		private := hegel.Draw(ht, hegel.Text())
		target := &url.URL{Scheme: "https", Host: "other.example:443", Path: "/" + private, RawQuery: private, Fragment: private, User: url.UserPassword(private, private)}
		assert.Equal(ht, "Blocked server address: https://other.example:443", discoveryOriginError(target).Error())
	})
}
