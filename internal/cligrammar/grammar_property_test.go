//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package cligrammar

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestTranslateRoundTripProperty(t *testing.T) {
	t.Parallel()
	all := Moves()
	hegel.Test(t, func(ht *hegel.T) {
		move := hegel.Draw(ht, hegel.SampledFrom(all))
		suffix := hegel.Draw(ht, hegel.Lists(hegel.Text()).MaxSize(6))
		leg := append(strings.Fields(move.Legacy), suffix...)
		can := append(strings.Fields(move.Canonical), suffix...)
		assert.Equal(ht, can, Canonical(leg))
		assert.Equal(ht, leg, Legacy(can))
	})
}
