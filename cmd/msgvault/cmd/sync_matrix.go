package cmd

import (
	"context"
	"errors"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/store"
)

func newSyncMatrixCmd(run func(*cobra.Command, chatsync.MatrixOptions) error) *cobra.Command {
	var opts chatsync.MatrixOptions
	cmd := &cobra.Command{
		Use:     "sync-matrix",
		PreRunE: refuseBlankFlags("account"),
		Short:   "Sync joined rooms from Matrix",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if run != nil {
				return run(cmd, opts)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		},
	}
	cmd.Flags().BoolVar(&opts.Full, "full", false, "re-fetch complete room history, rescan archived messages for media, and retry media downloads immediately")
	cmd.Flags().BoolVar(&opts.NoMedia, "no-media", false, "record media as pending without downloading it")
	cmd.Flags().StringVar(&opts.Account, "account", "", "sync only this Matrix user ID")
	return addManualSyncCacheFlags(cmd)
}

func runConfiguredMatrixSync(ctx context.Context, s *store.Store, mediaMutation func(context.Context, func() error) error) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	syncErr := newChatRunner(state, s, io.Discard).SyncMatrix(ctx, chatsync.MatrixOptions{MediaMutation: mediaMutation})
	// A failed attempt can still have committed room pages, so refresh after
	// every scheduled run and do not let cancellation hide durable changes.
	cacheErr := rebuildMatrixCacheAfterScheduledSync(context.WithoutCancel(ctx), "matrix")
	return errors.Join(syncErr, cacheErr)
}

var rebuildMatrixCacheAfterScheduledSync = rebuildCacheAfterScheduledSync

func init() { rootCmd.AddCommand(newSyncMatrixCmd(nil)) }
