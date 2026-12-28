//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package config

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestKataPrivateNetworkConfigProperty(t *testing.T) {
	t.Setenv("MSGVAULT_HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.toml")
	hegel.Test(t, func(ht *hegel.T) {
		n := hegel.Draw(ht, hegel.Integers[uint64](0, math.MaxUint64))
		endpoint := fmt.Sprintf("http://service-%d.example.test:7777/api", n)
		mode := hegel.Draw(ht, hegel.Integers(0, 2))
		docbankTrust := hegel.Draw(ht, hegel.Booleans())
		trust := ""
		if mode != 0 {
			trust = fmt.Sprintf("trust_private_network = %t\n", mode == 2)
		}
		content := fmt.Sprintf("[integrations.kata]\nenabled = true\nendpoint = %q\n%s[integrations.docbank]\ntrust_private_network = %t\n", endpoint, trust, docbankTrust)
		require.NoError(ht, os.WriteFile(path, []byte(content), 0o600))
		cfg, err := Load(path, "")
		if mode != 2 {
			require.Error(ht, err)
			return
		}
		require.NoError(ht, err)
		assert.True(ht, cfg.Integrations.Kata.TrustPrivateNetwork)
		assert.Equal(ht, docbankTrust, cfg.Integrations.Docbank.TrustPrivateNetwork)
	})
}
