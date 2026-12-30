package importcmd

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/textimport"
)

// SynctechSMSOptions selects an SMS Backup & Restore file or directory.
type SynctechSMSOptions struct {
	Path   string
	Import synctechsms.ImportOptions
}

// SynctechSMS imports SMS Backup & Restore exports.
func (a Archive) SynctechSMS(ctx context.Context, opts SynctechSMSOptions) error {
	if err := CheckSynctechOwnerPhone(ctx, a.Store, opts.Import.OwnerPhone); err != nil {
		return err
	}
	path := a.path(opts.Path)
	files, err := synctechsms.DiscoverBackupFiles(path)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("no SMS Backup & Restore backup found in %s", opts.Path)
	}
	opts.Import.AttachmentsDir = a.Config.AttachmentsDir()
	opts.Import.Logger = a.Logger
	summary, err := synctechsms.NewImporter(a.Store, opts.Import).ImportPath(ctx, path)
	if err != nil {
		return err
	}
	// This command reports its result on stderr.
	a.warnf("Imported %d SMS, %d MMS, %d calls, %d attachments from %d files\n",
		summary.SMSImported, summary.MMSImported, summary.CallsImported,
		summary.AttachmentsImported, summary.FilesImported)
	if summary.AttachmentsTooLarge > 0 {
		a.warnf("Messages with attachments left out for being over %d MiB: %d\n", synctechsms.DefaultMaxAttachmentBytes>>20, summary.AttachmentsTooLarge)
	}
	if summary.UnpairedSurrogates > 0 {
		a.warnf("Characters already broken in the scanned backup files (usually emoji): %d\n", summary.UnpairedSurrogates)
	}
	return nil
}

// ErrSynctechOwnerPhone rejects an owner phone that no earlier import used.
var ErrSynctechOwnerPhone = errors.New("--owner-phone must be an E.164 phone number (e.g., +447700900000); if you imported before, pass the number exactly as shown by 'msgvault list-accounts'")

// CheckSynctechOwnerPhone accepts an E.164 number, or the exact key of a source
// that already has messages. Older imports used the literal phone as the source
// key, and changing it would archive the same backup under a second source.
func CheckSynctechOwnerPhone(ctx context.Context, st *store.Store, phone string) error {
	if textimport.IsE164(phone) {
		return nil
	}
	source, err := st.GetSourceByTypeAndIdentifier(ctx, synctechsms.SourceType, phone)
	if errors.Is(err, store.ErrSourceNotFound) {
		return ErrSynctechOwnerPhone
	}
	if err != nil {
		return err
	}
	hasMessages, err := st.HasMessagesForSource(ctx, source.ID)
	if err != nil {
		return err
	}
	if !hasMessages {
		return ErrSynctechOwnerPhone
	}
	return nil
}
