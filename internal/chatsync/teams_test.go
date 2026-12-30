package chatsync

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/config"
)

func TestTeamsImportOptionsApplyMediaPolicyAndRequest(t *testing.T) {
	assert := assert.New(t)
	cfg := &config.Config{
		Data: config.DataConfig{DataDir: t.TempDir()},
		Teams: config.TeamsConfig{
			MediaScope: "direct",
			AccountsConfig: map[string]config.MediaAccountConfig{
				"user@example.com": {Media: new(true), MaxMediaMB: 7},
			},
		},
	}

	opts := Runner{Config: cfg}.teamsImportOptions(TeamsOptions{Email: "user@example.com"})
	assert.Equal(cfg.Teams.MediaPolicy("user@example.com"), opts.MediaPolicy)
	assert.Equal(cfg.AttachmentsDir(), opts.AttachmentsDir)
	assert.True(opts.IncludeChannels)
	assert.False(opts.Full)

	opts = Runner{Config: cfg}.teamsImportOptions(TeamsOptions{Email: "user@example.com", NoChannels: true, Limit: 5, Full: true})
	assert.False(opts.IncludeChannels)
	assert.Equal(5, opts.Limit)
	assert.True(opts.Full)
}
