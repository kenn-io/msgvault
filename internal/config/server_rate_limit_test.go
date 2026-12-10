package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerRateLimitDefaultsAndOverrides(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	defaults := ServerConfig{}
	rps, burst := defaults.EffectiveRateLimit()
	assert.InDelta(DefaultServerRateLimitRPS, rps, 1e-9)
	assert.Equal(DefaultServerRateLimitBurst, burst)

	authRPS, authBurst, enabled := defaults.EffectiveAuthRateLimit()
	assert.True(enabled)
	assert.InDelta(DefaultServerAuthRateLimitRPS, authRPS, 1e-9)
	assert.Equal(DefaultServerAuthRateLimitBurst, authBurst)

	customPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(customPath, []byte(`
[server]
rate_limit_rps = 5
auth_rate_limit_rps = 250.5
`), 0o600))
	loaded, err := Load(customPath, "")
	require.NoError(err)

	rps, burst = loaded.Server.EffectiveRateLimit()
	assert.InDelta(5.0, rps, 1e-9)
	assert.Equal(10, burst)

	authRPS, authBurst, enabled = loaded.Server.EffectiveAuthRateLimit()
	assert.True(enabled)
	assert.InDelta(250.5, authRPS, 1e-9)
	assert.Equal(501, authBurst)

	disabledPath := filepath.Join(t.TempDir(), "disabled.toml")
	require.NoError(os.WriteFile(disabledPath, []byte(`
[server]
rate_limit_rps = 4
rate_limit_burst = 8
auth_rate_limit_rps = 0
`), 0o600))
	disabled, err := Load(disabledPath, "")
	require.NoError(err)
	require.NotNil(disabled.Server.AuthRateLimitRPS)
	assert.Zero(*disabled.Server.AuthRateLimitRPS)
	_, _, enabled = disabled.Server.EffectiveAuthRateLimit()
	assert.False(enabled)

	// Save and reload must keep explicit auth_rate_limit_rps = 0.
	disabled.HomeDir = t.TempDir()
	disabled.Data.DataDir = disabled.HomeDir
	require.NoError(disabled.Save())
	reloaded, err := Load(disabled.ConfigFilePath(), "")
	require.NoError(err)
	require.NotNil(reloaded.Server.AuthRateLimitRPS)
	assert.Zero(*reloaded.Server.AuthRateLimitRPS)
	_, _, enabled = reloaded.Server.EffectiveAuthRateLimit()
	assert.False(enabled)
}

func TestServerRateLimitValidation(t *testing.T) {
	t.Parallel()
	negFloat := -1.0
	nanFloat := math.NaN()
	infFloat := math.Inf(1)
	zeroFloat := 0.0
	posFloat := 50.0
	zeroInt := 0
	negInt := -5

	tests := []struct {
		name    string
		cfg     ServerConfig
		wantErr string
	}{
		{name: "valid defaults", cfg: ServerConfig{}},
		{name: "valid disabled auth", cfg: ServerConfig{AuthRateLimitRPS: &zeroFloat}},
		{name: "valid disabled auth with zero burst", cfg: ServerConfig{AuthRateLimitRPS: &zeroFloat, AuthRateLimitBurst: &zeroInt}},
		{name: "negative rate_limit_rps", cfg: ServerConfig{RateLimitRPS: -1}, wantErr: "rate_limit_rps"},
		{name: "nan rate_limit_rps", cfg: ServerConfig{RateLimitRPS: math.NaN()}, wantErr: "rate_limit_rps"},
		{name: "inf rate_limit_rps", cfg: ServerConfig{RateLimitRPS: math.Inf(1)}, wantErr: "rate_limit_rps"},
		{name: "negative rate_limit_burst", cfg: ServerConfig{RateLimitBurst: -1}, wantErr: "rate_limit_burst"},
		{name: "negative auth_rate_limit_rps", cfg: ServerConfig{AuthRateLimitRPS: &negFloat}, wantErr: "auth_rate_limit_rps"},
		{name: "nan auth_rate_limit_rps", cfg: ServerConfig{AuthRateLimitRPS: &nanFloat}, wantErr: "auth_rate_limit_rps"},
		{name: "inf auth_rate_limit_rps", cfg: ServerConfig{AuthRateLimitRPS: &infFloat}, wantErr: "auth_rate_limit_rps"},
		{name: "negative auth_rate_limit_burst", cfg: ServerConfig{AuthRateLimitBurst: &negInt}, wantErr: "auth_rate_limit_burst"},
		{name: "zero auth_rate_limit_burst with default rps", cfg: ServerConfig{AuthRateLimitBurst: &zeroInt}, wantErr: "auth_rate_limit_burst"},
		{name: "zero auth_rate_limit_burst with positive rps", cfg: ServerConfig{AuthRateLimitRPS: &posFloat, AuthRateLimitBurst: &zeroInt}, wantErr: "auth_rate_limit_burst"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.cfg.validateDaemonSettings()
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
