package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	matrixsource "go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/store"
)

var (
	syncMatrixFull    bool
	syncMatrixNoMedia bool
	syncMatrixAccount string
)

func newSyncMatrixCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-matrix",
		PreRunE: refuseBlankFlags("account"),
		Short:   "Sync joined rooms from Matrix",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving Matrix checkpoint...")
			defer stop()
			err = runMatrixSync(ctx, s, state.cfg, syncMatrixAccount, syncMatrixFull, syncMatrixNoMedia, nil,
				func(line string) { _, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+line) }, cmd.OutOrStdout())
			cacheErr := rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state)
			return errors.Join(err, cacheErr)
		},
	}
	cmd.Flags().BoolVar(&syncMatrixFull, "full", false, "re-fetch complete room history, rescan archived messages for media, and retry media downloads immediately")
	cmd.Flags().BoolVar(&syncMatrixNoMedia, "no-media", false, "record media as pending without downloading it")
	cmd.Flags().StringVar(&syncMatrixAccount, "account", "", "sync only this Matrix user ID")
	return addManualSyncCacheFlags(cmd)
}

func runMatrixSync(
	ctx context.Context,
	s *store.Store,
	cfg *config.Config,
	account string,
	full, noMedia bool,
	mediaMutation func(context.Context, func() error) error,
	progress func(string),
	out io.Writer,
) error {
	sources, err := s.ListSourcesContext(ctx, sourceTypeMatrix)
	if err != nil {
		return fmt.Errorf("list Matrix sources: %w", err)
	}
	if len(sources) == 0 {
		return errors.New("no Matrix accounts registered (run 'add-matrix' first)")
	}
	if account == "" {
		sources = activeSyncSources(sources)
	} else {
		for _, source := range sources {
			if source.Identifier == account && source.MergedIntoSourceID != 0 {
				return fmt.Errorf("matrix account %q is retired: %w", account, store.ErrSourceRetired)
			}
		}
	}
	var failures []string
	backupHintShown := false
	for _, source := range sources {
		if account != "" && source.Identifier != account {
			continue
		}
		var summary *matrixsource.ImportSummary
		var bridgeSummary *matrixsource.WhatsAppBridgeSummary
		var needsBackupKey bool
		var homeserver string
		skippedRetired := false
		syncErr := matrixsource.WithCredentialLifecycleLock(cfg.TokensDir(), func() error {
			current, lookupErr := s.GetSourceByIDContext(ctx, source.ID)
			if lookupErr != nil {
				return fmt.Errorf("reload Matrix source before sync: %w", lookupErr)
			}
			if current.SourceType != sourceTypeMatrix || current.Identifier != source.Identifier {
				return fmt.Errorf("matrix source %d changed before sync", source.ID)
			}
			if current.MergedIntoSourceID != 0 {
				if account != "" {
					return fmt.Errorf("matrix account %q is retired: %w", current.Identifier, store.ErrSourceRetired)
				}
				skippedRetired = true
				return nil
			}
			creds, loadErr := matrixsource.LoadCredentials(cfg.TokensDir(), current.Identifier)
			if loadErr != nil {
				return loadErr
			}
			homeserver = creds.Homeserver
			runtime, openErr := matrixsource.Open(creds)
			if openErr != nil {
				return openErr
			}
			var skipRooms []string
			var bridge *matrixsource.WhatsAppBridge
			if cfg.Matrix.WhatsAppBridgeDB != "" {
				var bridgeErr error
				bridge, bridgeErr = matrixsource.OpenWhatsAppBridge(ctx, cfg.Matrix.WhatsAppBridgeDB)
				if bridgeErr == nil {
					defer func(opened *matrixsource.WhatsAppBridge) { _ = opened.Close() }(bridge)
					skipRooms, bridgeErr = bridge.PortalRooms(ctx, current.Identifier)
				}
				if bridgeErr != nil {
					return fmt.Errorf("WhatsApp bridge unavailable: %w", bridgeErr)
				}
			}
			imp := matrixsource.NewImporter(s, runtime)
			var preferences matrixSyncPreferences
			if current.SyncConfig.Valid {
				if err := json.Unmarshal([]byte(current.SyncConfig.String), &preferences); err != nil {
					slog.Warn("Matrix key backup preference unreadable; treating it as unset", "error", err)
					preferences.SkipKeyBackup = false
				}
			}
			skipKeyBackup := preferences.SkipKeyBackup && creds.BackupKey == ""
			var importErr error
			summary, importErr = imp.Import(ctx, matrixsource.ImportOptions{
				UserID: current.Identifier, Full: full, NoMedia: noMedia, SkipKeyBackup: skipKeyBackup,
				Rooms: cfg.Matrix.Rooms, ExcludeRooms: cfg.Matrix.ExcludeRooms, SkipRooms: skipRooms,
				AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Matrix.MediaPolicy(current.Identifier),
				MediaMutation: mediaMutation, Progress: progress,
			})
			if importErr == nil && creds.BackupKey == "" {
				needsBackupKey = summary.PendingEncrypted > 0 && !skipKeyBackup
			}
			// Without resolved filters, the bridge could import a room that replaced
			// an excluded one.
			filtered := len(cfg.Matrix.Rooms) > 0 || len(cfg.Matrix.ExcludeRooms) > 0
			if bridge != nil && (!filtered || summary != nil && summary.RoomsResolved) {
				var bridgeRooms, bridgeExclude []string
				if filtered {
					bridgeRooms, bridgeExclude = summary.EffectiveRooms, summary.EffectiveExcludeRooms
				}
				var bridgeErr error
				bridgeSummary, bridgeErr = matrixsource.ImportWhatsAppBridge(ctx, s, runtime, bridge, matrixsource.WhatsAppBridgeOptions{
					UserID: current.Identifier, Full: full, Progress: progress, Rooms: bridgeRooms, ExcludeRooms: bridgeExclude,
					NoMedia: noMedia, AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Matrix.MediaPolicy(current.Identifier), MediaMutation: mediaMutation,
				})
				importErr = errors.Join(importErr, bridgeErr)
			}
			return importErr
		})
		if skippedRetired {
			continue
		}
		if summary != nil {
			for _, room := range summary.RefusedRooms {
				failures = append(failures, fmt.Sprintf("%s: %s", source.Identifier, room))
			}
		}
		_ = recordSyncAttempt(ctx, sourceTypeMatrix, source.Identifier, syncErr)
		if syncErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", source.Identifier, syncErr))
			continue
		}
		_, _ = fmt.Fprintf(out, "Matrix %s: %d rooms, %d messages, %d media downloaded this sync, outstanding: %d media pending, %d media failed, %d encrypted placeholders, %d messages recovered, %d unsupported events skipped\n",
			source.Identifier, summary.RoomsProcessed, summary.MessagesProcessed, summary.AttachmentsDownloaded, summary.AttachmentsPending, summary.AttachmentsFailed, summary.PendingEncrypted, summary.Recovered, summary.EventsSkipped)
		if bridgeSummary != nil {
			_, _ = fmt.Fprintf(out, "WhatsApp bridge %s: %d logins (%d busy), %d messages, %d added, %d updated, %d deleted, outstanding: %d media pending, %d media failed\n",
				source.Identifier, bridgeSummary.Logins, bridgeSummary.LoginsBusy, bridgeSummary.MessagesProcessed,
				bridgeSummary.MessagesAdded, bridgeSummary.MessagesUpdated, bridgeSummary.MessagesDeleted, bridgeSummary.AttachmentsPending, bridgeSummary.AttachmentsFailed)
			if bridgeSummary.ErrorsCount > 0 {
				_, _ = fmt.Fprintf(out, "  %d WhatsApp bridge events could not be fetched or decrypted; run sync-matrix --full to retry edits of older messages\n", bridgeSummary.ErrorsCount)
			}
		}
		if needsBackupKey && !backupHintShown {
			backupHintShown = true
			_, _ = fmt.Fprintf(out, "To recover encrypted history, run msgvault add-matrix --homeserver %q --user-id %q --recovery-file <path>. This renews the login and logs out the old Matrix device.\n", homeserver, source.Identifier)
		}
		if summary.BackupFailure != nil {
			failure := fmt.Sprintf("%s: key backup unavailable: %v", source.Identifier, summary.BackupFailure)
			failures = append(failures, failure)
		}
	}
	if account != "" {
		found := false
		for _, source := range sources {
			found = found || source.Identifier == account
		}
		if !found {
			return fmt.Errorf("matrix account %q is not registered", account)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("matrix sync failed: %s", strings.Join(failures, "; "))
	}
	return nil
}

func runConfiguredMatrixSync(ctx context.Context, s *store.Store, mediaMutation func(context.Context, func() error) error) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	syncErr := runMatrixSync(ctx, s, state.cfg, "", false, false, mediaMutation, nil, io.Discard)
	// A failed attempt can still have committed room pages, so refresh after
	// every scheduled run and do not let cancellation hide durable changes.
	cacheErr := rebuildMatrixCacheAfterScheduledSync(context.WithoutCancel(ctx), "matrix")
	return errors.Join(syncErr, cacheErr)
}

var rebuildMatrixCacheAfterScheduledSync = rebuildCacheAfterScheduledSync

func init() { rootCmd.AddCommand(newSyncMatrixCmd()) }
