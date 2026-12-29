package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/store"
)

func repairMessageRuntime(cmd *cobra.Command) repaircmd.MessageRuntime {
	state := invocationFromContext(cmd.Context())
	rt := repairRuntime(state)
	return repaircmd.MessageRuntime{
		Runtime:      rt,
		IsSubprocess: isDaemonCLISubprocess(),
		UsageError:   usageErr,
		OpenDaemon: func(ctx context.Context) (repaircmd.MessageDaemon, error) {
			client, info, err := OpenHTTPStore(ctx)
			if err != nil {
				return repaircmd.MessageDaemon{}, err
			}
			return repaircmd.MessageDaemon{
				Client: client,
				Local:  info.Kind == HTTPStoreLocalDaemon,
				Preflight: func(ctx context.Context, sourceID int64) error {
					return preflightReauth(ctx, buildSyncPreflight(client, info, state), "", sourceID)
				},
			}, nil
		},
		OpenReadOnly: func(ctx context.Context) (*store.Store, func(), error) {
			if rt.Config == nil {
				return nil, nil, errors.New("configuration is unavailable")
			}
			st, err := store.OpenReadOnlyContext(ctx, rt.Config.DatabaseDSN())
			if err != nil {
				return nil, nil, fmt.Errorf("open database read-only: %w", err)
			}
			return st, func() { _ = st.Close() }, nil
		},
		NewGmailClient: func(ctx context.Context, source *store.Source) (gmail.API, error) {
			return buildAPIClient(ctx, source, oauthManagerCache(state), nil)
		},
	}
}

func init() {
	rootCmd.AddCommand(repaircmd.Message(repairMessageRuntime))
}
