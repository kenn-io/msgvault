package importcmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

// MailDirOptions selects a directory of raw messages.
type MailDirOptions struct {
	MailOptions

	Dir               string
	NoDefaultIdentity bool
}

// EML imports MailMate-style .mailbox directories of .eml files.
func (a Archive) EML(ctx context.Context, opts MailDirOptions) error {
	return a.mailDir(ctx, opts, importer.ImportEMLDir)
}

// Maildir imports a Maildir or Maildir++ archive.
func (a Archive) Maildir(ctx context.Context, opts MailDirOptions) error {
	return a.mailDir(ctx, opts, importer.ImportMaildir)
}

func (a Archive) mailDir(
	ctx context.Context, opts MailDirOptions,
	runImport func(context.Context, *store.Store, string, importer.EMLImportOptions) (*importer.EMLImportSummary, error),
) error {
	dir := a.path(opts.Dir)
	summary, err := runImport(ctx, a.Store, dir, importer.EMLImportOptions{
		SourceType:         opts.SourceType,
		Identifier:         opts.Identifier,
		NoResume:           opts.NoResume,
		CheckpointInterval: opts.CheckpointInterval,
		AttachmentsDir:     a.attachmentsDirUnless(opts.NoAttachments),
		RemoteImages:       a.RemoteImages,
		RelayedSenders:     a.Config.RelayedSenders,
		Logger:             a.Logger,
	})
	if err != nil {
		return errors.Join(err, a.RefreshCache(ctx))
	}
	if err := a.finishMailSource(ctx, summary.SourceID, opts.MailOptions, opts.NoDefaultIdentity); err != nil {
		return errors.Join(err, a.RefreshCache(ctx))
	}

	a.printf("Mailboxes: %d/%d\n", summary.MailboxesImported, summary.MailboxesTotal)
	a.printf("Messages: %d added, %d updated, %d skipped, %d error(s)\n",
		summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped, summary.Errors)
	if summary.WasResumed {
		a.printf("Resumed from the previous checkpoint.\n")
	}
	if summary.SourceID != 0 {
		if err := a.printNotImported(context.WithoutCancel(ctx), summary.SourceID, dir); err != nil {
			a.Logger.Warn("list files not imported", "error", err)
		}
	}

	resultErr := ctx.Err()
	if resultErr == nil && summary.HardErrors {
		resultErr = fmt.Errorf("import completed with %d errors", summary.Errors)
	}
	return errors.Join(resultErr, a.RefreshCache(ctx))
}

// notImportedCauses explains each directory import failure.
var notImportedCauses = map[string]string{
	"directory_read_error":              "couldn't read the file",
	"directory_too_large":               "over the size limit",
	"directory_ingest_error":            "couldn't save it",
	"directory_attachment":              "missing attachments",
	"directory_remote_image":            "missing images",
	"directory_attachment_remote_image": "missing attachments and images",
}

// printNotImported lists up to three files under root that are still not imported.
func (a Archive) printNotImported(ctx context.Context, sourceID int64, root string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	items, err := a.Store.ListUnresolvedSyncItemErrors(ctx, sourceID)
	if err != nil {
		return err
	}
	var lines []string
	for _, item := range items {
		rel, err := filepath.Rel(absRoot, item.SourceMessageID)
		if cause, ok := notImportedCauses[store.UnresolvedBaseKind(item.ErrorKind)]; ok && err == nil && filepath.IsLocal(rel) {
			lines = append(lines, fmt.Sprintf("  %s: %s", rel, cause))
		}
	}
	if len(lines) == 0 {
		return nil
	}
	a.printf("Not imported:\n")
	for _, line := range lines[:min(3, len(lines))] {
		a.printf("%s\n", line)
	}
	if len(lines) > 3 {
		a.printf("  and %d more\n", len(lines)-3)
	}
	return nil
}
