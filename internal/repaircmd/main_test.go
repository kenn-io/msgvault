package repaircmd

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) {
	sqliteutil.SkipDiskSyncForTests()
	os.Exit(testutil.RunWithTempHome(m, nil))
}

func localDates(t *testing.T, cfg *config.Config, now time.Time) *cobra.Command {
	t.Helper()
	c := localCommands(t, cfg)
	c.Now = func() time.Time { return now }
	return c.Dates()
}

func localCommands(t *testing.T, cfg *config.Config) Commands {
	t.Helper()
	st, err := store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	rt := localRuntime(cfg)
	rt.Store = st
	return Commands{Local: func(*cobra.Command) (Runtime, error) { return rt, nil }}
}

func withoutCacheBuild(t *testing.T, cfg *config.Config) Commands {
	t.Helper()
	c := localCommands(t, cfg)
	rt, err := c.Local(nil)
	require.NoError(t, err)
	rt.Refresh = func(context.Context) error { return nil }
	c.Local = func(*cobra.Command) (Runtime, error) { return rt, nil }
	return c
}

func localRuntime(cfg *config.Config) Runtime {
	logger := slog.New(slog.DiscardHandler)
	return Runtime{
		Config: cfg,
		Logger: logger,
		RebuildLocked: func(ctx context.Context) error {
			_, err := cachebuild.BuildLocked(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), true, false, cachebuild.AnalyticsBuilderOverrides(cfg.Analytics))
			return err
		},
		Refresh: func(ctx context.Context) error {
			return cachebuild.RefreshAfterWrite(ctx, cfg.DatabaseDSN(), cfg, logger, cachebuild.BuildAuto)
		},
	}
}
