package synctechsms

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/syncerr"
)

// ImportDriveFolder imports a Drive folder's stable, not yet imported backup
// files under its own sync run. A file that cannot be downloaded or read does
// not hold back later ones, but the run still fails. On failure the summary
// still counts what was saved.
func (i *Importer) ImportDriveFolder(ctx context.Context, client DriveClient, sourceID int64, folderID, stableAfter, stagingDir string) (summary ImportSummary, retErr error) {
	syncID, err := i.store.StartSyncContext(context.WithoutCancel(ctx), sourceID, AdapterName)
	if err != nil {
		return summary, fmt.Errorf("start sync: %w", err)
	}
	st := i.store.ScopedToSync(sourceID, syncID)
	completed := false
	defer func() {
		if !completed && retErr != nil {
			total := int64(summary.SMSImported + summary.MMSImported + summary.CallsImported)
			if failErr := st.FailSyncWithCheckpointContext(context.WithoutCancel(ctx), syncID, retErr.Error(), &store.Checkpoint{MessagesProcessed: int64(summary.RecordsProcessed), MessagesAdded: total}); failErr != nil {
				sqltrace.FromContext(ctx).Logger.Error("failed to mark synctech-sms Drive sync failed",
					"source_id", sourceID,
					"sync_id", syncID,
					"error", failErr,
				)
			}
		}
	}()
	defer func() { syncerr.Recovered(recover(), &retErr) }()
	files, err := client.ListBackupFiles(ctx, folderID)
	if err != nil {
		return summary, fmt.Errorf("list Drive backup files: %w", err)
	}
	imported, err := st.ListImportedSourceItemChecksums(ctx, sourceID, "drive")
	if err != nil {
		return summary, fmt.Errorf("list imported Drive checksums: %w", err)
	}
	stable, err := time.ParseDuration(stableAfter)
	if err != nil {
		return summary, fmt.Errorf("parse stable_after: %w", err)
	}
	selected := SelectStableDriveFiles(files, time.Now(), stable, imported)
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return summary, fmt.Errorf("create staging directory: %w", err)
	}
	imp := NewImporter(st, i.opts)
	imp.syncID = syncID
	var fileErrs []error
	for _, file := range selected {
		fileSummary, err := imp.importDriveFile(ctx, client, sourceID, file, stagingDir)
		summary.FilesSeen += fileSummary.FilesSeen
		summary.FilesImported += fileSummary.FilesImported
		summary.RecordsProcessed += fileSummary.RecordsProcessed
		summary.SMSImported += fileSummary.SMSImported
		summary.MMSImported += fileSummary.MMSImported
		summary.CallsImported += fileSummary.CallsImported
		summary.AttachmentsImported += fileSummary.AttachmentsImported
		summary.AttachmentsTooLarge += fileSummary.AttachmentsTooLarge
		summary.MessageIDs = append(summary.MessageIDs, fileSummary.MessageIDs...)
		if err != nil {
			fileErrs = append(fileErrs, fmt.Errorf("%s: %w", file.Name, err))
			if _, ok := errors.AsType[*backupFileError](err); !ok || ctx.Err() != nil {
				break
			}
		}
	}
	importErr := errors.Join(fileErrs...)
	if summary.FilesImported > 0 || len(summary.MessageIDs) > 0 {
		// Records commit one at a time, so a cancel or failure partway
		// through a file, even the first, still leaves saved messages whose
		// conversations need current statistics. MessageIDs also holds an
		// MMS message whose attachments failed after its row committed.
		if err := st.RecomputeConversationStatsContext(context.WithoutCancel(ctx), sourceID); err != nil {
			return summary, errors.Join(importErr, fmt.Errorf("recompute conversation stats: %w", err))
		}
	}
	if importErr != nil {
		return summary, importErr
	}
	totalRecords := int64(summary.SMSImported + summary.MMSImported + summary.CallsImported)
	if err := st.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &store.Checkpoint{
		MessagesProcessed: int64(summary.RecordsProcessed),
		MessagesAdded:     totalRecords,
	}); err != nil {
		return summary, fmt.Errorf("update sync checkpoint: %w", err)
	}
	if err := st.TouchSourceLastSyncAt(ctx, sourceID); err != nil {
		return summary, fmt.Errorf("touch source last sync: %w", err)
	}
	if err := st.CompleteSyncContext(context.WithoutCancel(ctx), syncID, ""); err != nil {
		return summary, fmt.Errorf("complete sync: %w", err)
	}
	completed = true
	return summary, nil
}

func (i *Importer) importDriveFile(ctx context.Context, client DriveClient, sourceID int64, file DriveFile, stagingDir string) (ImportSummary, error) {
	staged := filepath.Join(stagingDir, file.ID+"-"+filepath.Base(file.Name))
	// Defer cleanup before the download starts so a partial file from a
	// failed DownloadToFile is removed too, not just successful imports.
	// Scoping this to a per-file helper keeps defers from piling up
	// across many files in a single scheduled run.
	defer func() { _ = os.Remove(staged) }()

	item := store.SourceImportItem{
		SourceID:   sourceID,
		Provider:   "drive",
		ProviderID: file.ID,
		Name:       file.Name,
		Checksum:   file.Checksum,
		Size:       file.Size,
		ModifiedAt: sql.NullTime{Time: file.ModifiedTime, Valid: !file.ModifiedTime.IsZero()},
		Status:     "pending",
	}
	if err := i.store.UpsertSourceImportItem(ctx, item); err != nil {
		return ImportSummary{}, err
	}
	if err := client.DownloadToFile(ctx, file.ID, staged); err != nil {
		item.Status = "failed"
		item.ErrorMessage = sql.NullString{String: err.Error(), Valid: true}
		_ = i.store.UpsertSourceImportItem(ctx, item)
		// The next download would meet the same problem of the local disk.
		if _, local := errors.AsType[*os.PathError](err); local {
			return ImportSummary{}, err
		}
		return ImportSummary{}, &backupFileError{err}
	}
	summary, err := i.ImportPathIntoSource(ctx, sourceID, staged)
	if err != nil {
		item.Status = "failed"
		item.ErrorMessage = sql.NullString{String: err.Error(), Valid: true}
		_ = i.store.UpsertSourceImportItem(ctx, item)
		return summary, err
	}
	item.Status = "imported"
	item.ImportedAt = sql.NullTime{Time: time.Now(), Valid: true}
	item.RecordsImported = summary.SMSImported + summary.MMSImported + summary.CallsImported
	item.ErrorMessage = sql.NullString{}
	if err := i.store.UpsertSourceImportItem(ctx, item); err != nil {
		return summary, err
	}
	return summary, nil
}
