//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package config

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestEmailPushSourceIDsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		assertions := assert.New(ht)
		ids := hegel.Draw(ht, hegel.Lists(hegel.Integers[int64](math.MinInt64, math.MaxInt64)))
		valid := len(ids) <= 8
		seen := map[int64]bool{}
		for _, id := range ids {
			if id <= 0 || seen[id] {
				valid = false
			}
			seen[id] = true
		}
		err := (EmailPushConfig{IMAPSourceIDs: ids}).Validate()
		if valid {
			assertions.NoError(err)
		} else {
			assertions.Error(err)
		}
	})
}
