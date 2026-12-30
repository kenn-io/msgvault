package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestSyncHexRejectsNegativeLimitBeforeWork(t *testing.T) {
	for _, url := range []string{"", "http://127.0.0.1:1"} {
		t.Run(map[bool]string{true: "remote", false: "local"}[url != ""], func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.Data.DataDir = t.TempDir()
			cfg.Remote.URL = url
			command := commandWithInvocation(t, newSyncHexCmd(), cfg, invocationOptions{})
			require.NoError(t, command.Flags().Set("limit", "-1"))
			require.ErrorContains(t, command.RunE(command, nil), "--limit must be nonnegative")
		})
	}
}
