package importcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/signalandroid"
)

// SignalOptions selects a decrypted Signal Android backup: its directory or its
// database.sqlite. An empty AttachmentsDir means the database's directory.
type SignalOptions struct {
	Path, Phone       string
	TrustPhone        bool
	DisplayName       string
	AttachmentsDir    string
	Limit             int
	NoDefaultIdentity bool
}

// resolveSignalInput returns the database and attachment paths.
func resolveSignalInput(input, attachmentsDir string) (dbPath, filesDir string, err error) {
	info, err := os.Stat(input)
	if err != nil {
		return "", "", fmt.Errorf("source not found: %w", err)
	}
	dbPath = input
	if info.IsDir() {
		dbPath = filepath.Join(input, "database.sqlite")
		if _, err := os.Stat(dbPath); err != nil {
			return "", "", fmt.Errorf("no database.sqlite in %s: %w", input, err)
		}
	}
	filesDir = attachmentsDir
	if filesDir == "" {
		filesDir = filepath.Dir(dbPath)
	} else if info, err := os.Stat(filesDir); err != nil || !info.IsDir() {
		return "", "", fmt.Errorf("attachments directory not found or not a directory: %s", filesDir)
	}
	return dbPath, filesDir, nil
}

// Signal imports a decrypted Signal Android backup.
func (a Archive) Signal(ctx context.Context, opts SignalOptions) error {
	dbPath, filesDir, err := resolveSignalInput(a.path(opts.Path), a.path(opts.AttachmentsDir))
	if err != nil {
		return err
	}
	importOpts := signalandroid.DefaultOptions()
	importOpts.Phone = opts.Phone
	importOpts.TrustPhone = opts.TrustPhone
	importOpts.DisplayName = opts.DisplayName
	importOpts.AttachmentFilesDir = filesDir
	importOpts.AttachmentsDir = a.Config.AttachmentsDir()
	importOpts.Limit = opts.Limit
	importOpts.Logger = a.Logger

	a.printf("Importing Signal messages from %s\n", dbPath)
	a.printf("Phone: %s\n", opts.Phone)
	if opts.Limit > 0 {
		a.printf("Limit: %d messages\n", opts.Limit)
	}
	a.printf("\n")

	summary, err := signalandroid.NewImporter(a.Store, &signalProgress{chatProgress{archive: a}}).Import(ctx, dbPath, importOpts)
	if ctx.Err() != nil {
		a.printf("\nInterrupted. Stopping...\n")
	}
	var postErr error
	if summary != nil && summary.SourceID != 0 {
		// Finish identity and migrations for the committed source after cancellation.
		post := context.WithoutCancel(ctx)
		if !opts.NoDefaultIdentity {
			source, sourceErr := a.Store.GetSourceByIDContext(post, summary.SourceID)
			if sourceErr != nil {
				postErr = sourceErr
			} else {
				phone := source.Identifier
				identityops.ConfirmDefaultIdentity(post, a.Out, a.Store, summary.SourceID, phone, phone, "phone-e164", a.Logger)
			}
		}
		if err := a.Migrate(post); err != nil {
			postErr = errors.Join(postErr, fmt.Errorf("post-source-create migrations: %w", err))
		}
	}
	if err != nil || postErr != nil {
		if err != nil {
			if ctx.Err() != nil {
				a.printf("\nImport interrupted. Run again to continue.\n")
			}
			err = fmt.Errorf("import failed: %w", err)
		}
		var cacheErr error
		if summary != nil && summary.SourceID != 0 {
			cacheErr = a.RefreshCache(ctx)
		}
		return errors.Join(err, postErr, cacheErr)
	}

	a.printf("\nImport complete!\n")
	a.printf("  Duration:       %s\n", summary.Duration.Round(time.Second))
	a.printf("  Chats:          %d imported, %d skipped\n", summary.ChatsProcessed, summary.ChatsSkipped)
	a.printf("  Messages:       %d processed, %d new, %d already archived, %d skipped\n",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped)
	if summary.MessagesEdited > 0 {
		a.printf("  Edited:         %d\n", summary.MessagesEdited)
	}
	a.printf("  Participants:   %d\n", summary.Participants)
	a.printf("  Reactions:      %d\n", summary.ReactionsAdded)
	a.printf("  Replies:        %d linked, %d unresolved\n", summary.RepliesLinked, summary.RepliesUnresolved)
	a.printf("  Attachments:    %d found, %d stored, %d missing or skipped\n",
		summary.AttachmentsFound, summary.AttachmentsStored, summary.AttachmentsMissing)
	if summary.Errors > 0 {
		a.printf("  Errors:         %d\n", summary.Errors)
	}
	return a.RefreshCache(ctx)
}
