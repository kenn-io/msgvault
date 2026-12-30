package chatsync

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/store"
)

// MatrixPreferences are the choices add-matrix saves with a Matrix source.
type MatrixPreferences struct {
	SkipKeyBackup bool                      `json:"skip_key_backup"`
	Extra         map[string]jsontext.Value `json:",embed"`
}

// MatrixOptions selects a Matrix account and how much of it to sync.
type MatrixOptions struct {
	Account string // empty means every registered account
	Full    bool
	NoMedia bool
	// MediaMutation wraps each media write when the caller does not already
	// hold the attachment lease for the whole sync.
	MediaMutation func(context.Context, func() error) error
}

// SyncMatrix syncs the selected accounts. Accounts fail independently.
func (r Runner) SyncMatrix(ctx context.Context, options MatrixOptions) error {
	s, cfg, account := r.Store, r.Config, options.Account
	progress := func(line string) { r.printf("  %s\n", line) }
	sources, err := s.ListSourcesContext(ctx, matrix.SourceType)
	if err != nil {
		return fmt.Errorf("list Matrix sources: %w", err)
	}
	if len(sources) == 0 {
		return errors.New("no Matrix accounts registered (run 'add-matrix' first)")
	}
	if account == "" {
		sources = activeSources(sources)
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
		var summary *matrix.ImportSummary
		var bridgeSummary *matrix.WhatsAppBridgeSummary
		var needsBackupKey bool
		var homeserver string
		skippedRetired := false
		syncErr := matrix.WithCredentialLifecycleLock(ctx, cfg.TokensDir(), func() error {
			current, lookupErr := s.GetSourceByIDContext(ctx, source.ID)
			if lookupErr != nil {
				return fmt.Errorf("reload Matrix source before sync: %w", lookupErr)
			}
			if current.SourceType != matrix.SourceType || current.Identifier != source.Identifier {
				return fmt.Errorf("matrix source %d changed before sync", source.ID)
			}
			if current.MergedIntoSourceID != 0 {
				if account != "" {
					return fmt.Errorf("matrix account %q is retired: %w", current.Identifier, store.ErrSourceRetired)
				}
				skippedRetired = true
				return nil
			}
			creds, loadErr := matrix.LoadCredentials(cfg.TokensDir(), current.Identifier)
			if loadErr != nil {
				return loadErr
			}
			homeserver = creds.Homeserver
			runtime, openErr := matrix.Open(creds)
			if openErr != nil {
				return openErr
			}
			var skipRooms []string
			var bridge *matrix.WhatsAppBridge
			if cfg.Matrix.WhatsAppBridgeDB != "" {
				var bridgeErr error
				bridge, bridgeErr = matrix.OpenWhatsAppBridge(ctx, cfg.Matrix.WhatsAppBridgeDB)
				if bridgeErr == nil {
					defer func(opened *matrix.WhatsAppBridge) { _ = opened.Close() }(bridge)
					skipRooms, bridgeErr = bridge.PortalRooms(ctx, current.Identifier)
				}
				if bridgeErr != nil {
					return fmt.Errorf("WhatsApp bridge unavailable: %w", bridgeErr)
				}
			}
			imp := matrix.NewImporter(s, runtime)
			var preferences MatrixPreferences
			if current.SyncConfig.Valid {
				if err := json.Unmarshal([]byte(current.SyncConfig.String), &preferences); err != nil {
					logging.FromContext(ctx).Warn("Matrix key backup preference unreadable; treating it as unset", "error", err)
					preferences.SkipKeyBackup = false
				}
			}
			skipKeyBackup := preferences.SkipKeyBackup && creds.BackupKey == ""
			var importErr error
			summary, importErr = imp.Import(ctx, matrix.ImportOptions{
				UserID: current.Identifier, Full: options.Full, NoMedia: options.NoMedia, SkipKeyBackup: skipKeyBackup,
				Rooms: cfg.Matrix.Rooms, ExcludeRooms: cfg.Matrix.ExcludeRooms, SkipRooms: skipRooms,
				AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Matrix.MediaPolicy(current.Identifier),
				MediaMutation: options.MediaMutation, Progress: progress,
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
				bridgeSummary, bridgeErr = matrix.ImportWhatsAppBridge(ctx, s, runtime, bridge, matrix.WhatsAppBridgeOptions{
					UserID: current.Identifier, Full: options.Full, Progress: progress, Rooms: bridgeRooms, ExcludeRooms: bridgeExclude,
					NoMedia: options.NoMedia, AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Matrix.MediaPolicy(current.Identifier), MediaMutation: options.MediaMutation,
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
		_ = r.RecordAttempt(ctx, matrix.SourceType, source.Identifier, syncErr)
		if syncErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", source.Identifier, syncErr))
			continue
		}
		r.printf("Matrix %s: %d rooms, %d messages, %d media downloaded this sync, outstanding: %d media pending, %d media failed, %d encrypted placeholders, %d messages recovered, %d unsupported events skipped\n",
			source.Identifier, summary.RoomsProcessed, summary.MessagesProcessed, summary.AttachmentsDownloaded, summary.AttachmentsPending, summary.AttachmentsFailed, summary.PendingEncrypted, summary.Recovered, summary.EventsSkipped)
		if bridgeSummary != nil {
			r.printf("WhatsApp bridge %s: %d logins (%d busy), %d messages, %d added, %d updated, %d deleted, outstanding: %d media pending, %d media failed\n",
				source.Identifier, bridgeSummary.Logins, bridgeSummary.LoginsBusy, bridgeSummary.MessagesProcessed,
				bridgeSummary.MessagesAdded, bridgeSummary.MessagesUpdated, bridgeSummary.MessagesDeleted, bridgeSummary.AttachmentsPending, bridgeSummary.AttachmentsFailed)
			if bridgeSummary.ErrorsCount > 0 {
				r.printf("  %d WhatsApp bridge events could not be fetched or decrypted; run sync-matrix --full to retry edits of older messages\n", bridgeSummary.ErrorsCount)
			}
		}
		if needsBackupKey && !backupHintShown {
			backupHintShown = true
			r.printf("To recover encrypted history, run msgvault add-matrix --homeserver %q --user-id %q --recovery-file <path>. This renews the login and logs out the old Matrix device.\n", homeserver, source.Identifier)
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
