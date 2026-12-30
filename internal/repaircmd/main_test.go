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

func localDates(cfg *config.Config, now time.Time) *cobra.Command {
	c := Commands{IsSubprocess: func() bool { return true }, Local: func(*cobra.Command) (Runtime, error) { return localRuntime(cfg), nil }}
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
		OpenWritable: func(ctx context.Context) (*store.Store, func(), error) {
			st, err := store.OpenContext(ctx, cfg.DatabaseDSN())
			if err != nil {
				return nil, nil, err
			}
			if err = st.InitSchemaUnlessCurrentContext(ctx); err == nil {
				_, err = st.RunStartupMigrationsContext(ctx, cfg.Identity.Addresses)
			}
			if err != nil {
				_ = st.Close()
				return nil, nil, err
			}
			return st, func() { _ = st.Close() }, nil
		},
		Refresh: func(ctx context.Context) error {
			return cachebuild.RefreshAfterWrite(ctx, cfg.DatabaseDSN(), cfg, logger, cachebuild.BuildAuto)
		},
	}
}
