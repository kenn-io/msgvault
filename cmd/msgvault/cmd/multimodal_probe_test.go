package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMultimodalProbeOutputFlags(t *testing.T) {
	for _, flag := range []string{"--output", "--out"} {
		t.Run(flag, func(t *testing.T) {
			previous := multimodalProbeOut
			t.Cleanup(func() { multimodalProbeOut = previous })

			cmd := cloneCommandDefinition(multimodalProbeCmd, "probe")
			path := filepath.Join(t.TempDir(), "capability manifest.json")
			require.NoError(t, cmd.ParseFlags([]string{flag, path}))
			assert.Equal(t, path, multimodalProbeOut)
		})
	}
}
