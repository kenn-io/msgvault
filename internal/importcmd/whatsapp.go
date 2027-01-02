package importcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/whatsapp"
)

// WhatsAppOptions selects an Android or Apple WhatsApp database.
type WhatsAppOptions struct {
	DateRange

	Path, Phone, DisplayName string
	MediaDir, Contacts       string
	// KeyFile holds the key of an encrypted backup. Nil means a plain database.
	KeyFile           *string
	Limit             int
	Full              bool
	NoDefaultIdentity bool
	NoBuildCache      bool
}

// Validate reports a mistake in the options that needs no file access.
func (o WhatsAppOptions) Validate() error {
	if o.Phone == "" {
		return errors.New("--phone is required for WhatsApp import (E.164 format, e.g., +447700900000)")
	}
	if !strings.HasPrefix(o.Phone, "+") {
		return fmt.Errorf("phone number must be in E.164 format (starting with +), got %q", o.Phone)
	}
	after, before, err := o.Bounds()
	if err != nil {
		return err
	}
	if !after.IsZero() && !before.IsZero() && !after.Before(before) {
		return fmt.Errorf("--after %s must be earlier than --before %s", o.After, o.Before)
	}
	return nil
}

// WhatsApp imports a WhatsApp database.
func (a Archive) WhatsApp(ctx context.Context, opts WhatsAppOptions) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	after, before, err := opts.Bounds()
	if err != nil {
		return err
	}
	sourcePath, mediaDir := a.path(opts.Path), a.path(opts.MediaDir)
	if _, err := os.Stat(sourcePath); err != nil {
		return fmt.Errorf("source file not found: %w", err)
	}
	if mediaDir != "" {
		if info, err := os.Stat(mediaDir); err != nil || !info.IsDir() {
			return fmt.Errorf("media directory not found or not a directory: %s", opts.MediaDir)
		}
	}

	inputPath := sourcePath
	if opts.KeyFile != nil {
		file, err := os.Open(a.path(*opts.KeyFile))
		var key string
		if err == nil {
			key, err = providercredentials.ReadSecret(file)
			_ = file.Close()
		}
		if err != nil {
			// Leave the path out: it may be the key itself, passed by mistake.
			if pathErr, ok := errors.AsType[*os.PathError](err); ok {
				err = pathErr.Err
			}
			return fmt.Errorf("cannot read the key file: %w; set --key-file to the path of a text file that contains the 64-digit key", err)
		}
		dir, err := config.MkTempDir("msgvault-whatsapp-", a.Config.Data.DataDir)
		if err != nil {
			return fmt.Errorf("cannot make a temporary directory for the decrypted backup: %w; check its free space and permissions, then try again", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		inputPath = filepath.Join(dir, "msgstore.db")
		if err := whatsapp.DecryptCrypt15(ctx, sourcePath, key, inputPath); err != nil {
			return err
		}
	}

	importOpts := whatsapp.DefaultOptions()
	importOpts.Phone = opts.Phone
	importOpts.DisplayName = opts.DisplayName
	importOpts.MediaDir = mediaDir
	importOpts.AttachmentsDir = a.Config.AttachmentsDir()
	importOpts.Limit = opts.Limit
	importOpts.Full = opts.Full
	importOpts.After = after
	importOpts.Before = before

	a.printf("Importing WhatsApp messages from %s\n", opts.Path)
	a.printf("Phone: %s\n", opts.Phone)
	if opts.MediaDir != "" {
		a.printf("Media: %s\n", opts.MediaDir)
	}
	if opts.Limit > 0 {
		a.printf("Limit: %d messages\n", opts.Limit)
	}
	if opts.After != "" {
		a.printf("After: %s\n", opts.After)
	}
	if opts.Before != "" {
		a.printf("Before: %s\n", opts.Before)
	}
	a.printf("\n")

	summary, err := runImport(ctx, a, func(ctx context.Context) (*whatsapp.ImportSummary, error) {
		return whatsapp.NewImporter(a.Store, &whatsappProgress{chatProgress{archive: a}}).Import(ctx, inputPath, importOpts)
	})
	if err != nil {
		if ctx.Err() != nil {
			a.printf("\nImport interrupted. Run again to continue.\n")
			return a.refreshUnless(ctx, opts.NoBuildCache)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	if summary.SourceID != 0 && !opts.NoDefaultIdentity {
		// The import committed. A stop request that lands now must not skip
		// recording the owner.
		identityops.ConfirmDefaultIdentity(context.WithoutCancel(ctx), a.Out, a.Store, summary.SourceID, opts.Phone, opts.Phone, "phone-e164", a.Logger)
	}

	if opts.Contacts != "" {
		a.printf("\nImporting contacts from %s...\n", opts.Contacts)
		matched, total, err := whatsapp.ImportContacts(ctx, a.Store, a.path(opts.Contacts))
		if err != nil {
			return fmt.Errorf("contact import: %w", err)
		}
		a.printf("  Contacts: %d in file, %d phone numbers matched to participants\n", total, matched)
	}

	a.printf("\nImport complete!\n")
	a.printf("  Duration:       %s\n", summary.Duration.Round(time.Second))
	a.printf("  Chats:          %d\n", summary.ChatsProcessed)
	a.printf("  Messages:       %d processed, %d added, %d updated, %d skipped\n",
		summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped)
	if summary.EmptyMessages > 0 {
		a.printf("  Empty messages: %d (imported without text or attachment)\n", summary.EmptyMessages)
	}
	if summary.MediaMessagesSkipped > 0 {
		a.printf("  Media skipped:  %d (uncaptioned media messages not imported)\n", summary.MediaMessagesSkipped)
	}
	a.printf("  Participants:   %d\n", summary.Participants)
	a.printf("  Reactions:      %d\n", summary.ReactionsAdded)
	a.printf("  Attachments:    %d found", summary.AttachmentsFound)
	if summary.MediaCopied > 0 {
		a.printf(", %d copied", summary.MediaCopied)
	}
	if summary.MediaMissing > 0 {
		a.printf(", %d missing", summary.MediaMissing)
	}
	if summary.MediaOversized > 0 {
		a.printf(", %d skipped (over %d MiB)", summary.MediaOversized, importOpts.MaxMediaFileSize>>20)
	}
	a.printf("\n")
	if summary.Errors > 0 {
		a.printf("  Errors:         %d\n", summary.Errors)
	}
	if summary.MessagesAdded > 0 {
		a.printf("  Rate:           %.0f messages/sec\n", float64(summary.MessagesAdded)/summary.Duration.Seconds())
	}
	return a.refreshUnless(ctx, opts.NoBuildCache)
}

// WhatsAppTextOptions selects one unpacked per-chat TXT export.
type WhatsAppTextOptions struct {
	Path              string
	Import            whatsapp.TextOptions
	NoDefaultIdentity bool
	NoBuildCache      bool
}

// WhatsAppText imports a per-chat TXT export.
func (a Archive) WhatsAppText(ctx context.Context, opts WhatsAppTextOptions) error {
	opts.Import.AttachmentsDir = a.Config.AttachmentsDir()
	opts.Import.MediaDir = a.path(opts.Import.MediaDir)
	input, err := whatsapp.LoadText(ctx, a.path(opts.Path), opts.Import)
	if err != nil {
		return fmt.Errorf("import WhatsApp TXT: %w", err)
	}
	summary, importErr := runImport(ctx, a, func(ctx context.Context) (whatsapp.TextSummary, error) {
		return whatsapp.NewImporter(a.Store, nil).ImportText(ctx, input)
	})
	if summary.SourceID == 0 {
		return fmt.Errorf("import WhatsApp TXT: %w", importErr)
	}
	// Committed rows and their source must remain visible after cancellation.
	post := context.WithoutCancel(ctx)
	if !opts.NoDefaultIdentity {
		phone := opts.Import.Phone
		identityops.ConfirmDefaultIdentity(post, a.Out, a.Store, summary.SourceID, phone, phone, "phone-e164", a.Logger)
	}
	resultErr := errors.Join(importErr, a.refreshUnless(post, opts.NoBuildCache))
	status := "complete"
	if resultErr != nil {
		status = "incomplete"
	}
	a.printf("Import %s: %d records, %d notices, %d added, %d unchanged\n", status, summary.Records, summary.Notices, summary.Added, summary.Unchanged)
	a.printf("Indistinguishable duplicates: %d\n", summary.DuplicateAmbiguity)
	a.printf("Media: %d stored, %d missing, %d omitted, %d unsafe/unsupported, %d oversized\n", summary.MediaStored, summary.MediaMissing, summary.MediaOmitted, summary.MediaSkipped, summary.MediaOversized)
	if opts.Import.Me != "" && summary.Records > 0 && summary.FromMe == 0 {
		a.printf("Warning: no messages matched --me %q.\n", opts.Import.Me)
	}
	if resultErr != nil {
		return fmt.Errorf("import WhatsApp TXT: %w", resultErr)
	}
	return nil
}
