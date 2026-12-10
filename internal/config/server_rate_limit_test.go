package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerRateLimitConfig(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	// Defaults when unset.
	var defaults ServerConfig
	rps, burst := defaults.EffectiveRateLimit()
	assert.InDelta(DefaultServerRateLimitRPS, rps, 1e-9)
	assert.Equal(DefaultServerRateLimitBurst, burst)
	authRPS, authBurst, enabled := defaults.EffectiveAuthRateLimit()
	assert.True(enabled)
	assert.InDelta(DefaultServerAuthRateLimitRPS, authRPS, 1e-9)
	assert.Equal(DefaultServerAuthRateLimitBurst, authBurst)

	// Explicit auth_rate_limit_rps = 0 disables authenticated limiting and survives Save/Load.
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte("[server]\nrate_limit_rps = 5\nauth_rate_limit_rps = 0\n"), 0o600))
	cfg, err := Load(path, "")
	require.NoError(err)
	rps, burst = cfg.Server.EffectiveRateLimit()
	assert.InDelta(5.0, rps, 1e-9)
	assert.Equal(10, burst)
	_, _, enabled = cfg.Server.EffectiveAuthRateLimit()
	assert.False(enabled)

	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	require.NoError(cfg.Save())
	reloaded, err := Load(cfg.ConfigFilePath(), "")
	require.NoError(err)
	_, _, enabled = reloaded.Server.EffectiveAuthRateLimit()
	assert.False(enabled)

	// Invalid negative/zero-burst values fail validation.
	neg := -1.0
	zero := 0
	require.ErrorContains((&ServerConfig{RateLimitRPS: -1}).validateDaemonSettings(), "rate_limit_rps")
	require.ErrorContains((&ServerConfig{AuthRateLimitRPS: &neg}).validateDaemonSettings(), "auth_rate_limit_rps")
	require.ErrorContains((&ServerConfig{AuthRateLimitBurst: &zero}).validateDaemonSettings(), "auth_rate_limit_burst")
}
