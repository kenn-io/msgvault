package importcmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/scheduler/applejob"
	"go.kenn.io/msgvault/internal/vcard"
)

// IMessageOptions selects a Messages database. An empty DBPath or Me uses the
// saved [imessage] setting. A zero Limit imports everything, and a zero
// MaxMediaMB uses the configured limit.
type IMessageOptions struct {
	DateRange

	DBPath, Me    string
	Limit         int
	Contacts      string
	MessagesRoot  string
	NoAttachments bool
	MaxMediaMB    int64
	NoBuildCache  bool
}

// ClientOptions applies the saved [imessage] limits to manual and scheduled
// imports.
func (o IMessageOptions) ClientOptions(cfg *config.Config, logger *slog.Logger) ([]imessage.ClientOption, error) {
	after, before, err := o.Bounds()
	if err != nil {
		return nil, err
	}
	attachmentsDir, messagesRoot := cfg.AttachmentsDir(), o.MessagesRoot
	if o.NoAttachments {
		attachmentsDir, messagesRoot = "", ""
	}
	opts := []imessage.ClientOption{
		imessage.WithImessageLogger(logger),
		imessage.WithAttachments(attachmentsDir, messagesRoot, o.mediaPolicy(cfg)),
	}
	if !after.IsZero() {
		opts = append(opts, imessage.WithAfterDate(after))
	}
	if !before.IsZero() {
		opts = append(opts, imessage.WithBeforeDate(before))
	}
	if o.Limit > 0 {
		opts = append(opts, imessage.WithLimit(o.Limit))
	}
	return opts, nil
}

func (o IMessageOptions) mediaPolicy(cfg *config.Config) attachmentpolicy.Policy {
	policy := cfg.IMessage.MediaPolicy()
	if o.MaxMediaMB > 0 {
		policy.MaxBytes = o.MaxMediaMB << 20
	}
	return policy
}

// DefaultChatDBPath is where macOS keeps the Messages database.
func DefaultChatDBPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("get home directory: %w", err)
	}
	return filepath.Join(home, "Library", "Messages", "chat.db"), nil
}

func (a Archive) chatDBPath(flag string) (string, error) {
	path := a.path(cmp.Or(flag, a.Config.IMessage.DBPath))
	hint := ""
	if path == "" {
		var err error
		if path, err = DefaultChatDBPath(); err != nil {
			return "", err
		}
		hint = "\n\nMake sure you're running on macOS with Messages enabled"
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "", fmt.Errorf("iMessage database not found at %s%s", path, hint)
	}
	return path, nil
}

// IMessage imports a local Messages database without changing it.
func (a Archive) IMessage(ctx context.Context, opts IMessageOptions) error {
	chatDBPath, err := a.chatDBPath(opts.DBPath)
	if err != nil {
		return err
	}
	opts.MessagesRoot = a.path(opts.MessagesRoot)
	clientOpts, err := opts.ClientOptions(a.Config, a.Logger)
	if err != nil {
		return err
	}
	if me := cmp.Or(opts.Me, a.Config.IMessage.Me); me != "" {
		clientOpts = append(clientOpts, imessage.WithOwnerHandle(me))
	}
	client, err := imessage.NewClient(ctx, chatDBPath, clientOpts...)
	if err != nil {
		return fmt.Errorf("open iMessage database: %w", err)
	}
	defer func() { _ = client.Close() }()

	src, err := applejob.ResolveIMessageSource(ctx, a.Store)
	if err != nil {
		return fmt.Errorf("get or create source: %w", err)
	}
	if err := a.Migrate(ctx); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	startTime := time.Now()
	totalEstimate := client.CountFilteredMessages(ctx)
	a.printf("Importing iMessages from %s\n", cmp.Or(opts.DBPath, a.Config.IMessage.DBPath, chatDBPath))
	if totalEstimate > 0 {
		a.printf("Messages to import: ~%d\n", totalEstimate)
	}
	a.printDateRange(opts.DateRange)
	if opts.Limit > 0 {
		a.printf("Limit: %d messages\n", opts.Limit)
	}
	a.printf("\n")

	summary, err := applejob.ImportIMessage(ctx, a.Store, client, src.ID)
	interrupted := err != nil && ctx.Err() != nil
	if interrupted {
		a.printf("\nInterrupted.\n\nImport interrupted.\n")
	}
	if err != nil && !interrupted && !errors.Is(err, imessage.ErrAttachmentImport) {
		return fmt.Errorf("import failed: %w", err)
	}
	a.printIMessageSummary(summary, startTime, opts)
	finishErr := a.finishIMessage(ctx, summary, opts)
	if err == nil || interrupted {
		return finishErr
	}
	err = fmt.Errorf("import failed: %w", err)
	if finishErr != nil {
		return errors.Join(err, fmt.Errorf("finish iMessage import: %w", finishErr))
	}
	return err
}

// finishIMessage backfills contact names, refreshes generated chat titles, and
// publishes the result. An interrupted import still committed rows, so all of
// it runs after cancellation too.
func (a Archive) finishIMessage(ctx context.Context, summary *imessage.ImportSummary, opts IMessageOptions) error {
	ctx = context.WithoutCancel(ctx)
	changed := opts.Contacts != "" && a.applyIMessageContacts(ctx, opts.Contacts)
	n, err := a.Store.RetitleImessageChats(ctx)
	if err != nil {
		a.printf("\nWarning: could not refresh iMessage chat titles: %v\n", err)
	} else if n > 0 {
		a.printf("iMessage chat titles refreshed: %d\n", n)
		changed = true
	}
	if opts.NoBuildCache {
		return nil
	}
	if changed || (summary != nil && summary.DatesCleared > 0) {
		// Changed titles, names, and cleared dates keep their message IDs, so
		// the staleness check behind RefreshCache would miss them.
		return a.RebuildCache(ctx)
	}
	return a.RefreshCache(ctx)
}

// applyIMessageContacts names existing participants from a vCard file and
// reports whether it changed any. Names from earlier sources are kept.
func (a Archive) applyIMessageContacts(ctx context.Context, name string) bool {
	contacts, err := vcard.ParseFile(a.path(name))
	if err != nil {
		a.printf("\nWarning: could not read contacts %s: %v\n", name, err)
		return false
	}

	var phoneMatches, emailMatches int
	var phoneErrors, emailErrors int
	var firstPhoneErr, firstEmailErr error
	for _, c := range contacts {
		if c.FullName == "" {
			continue
		}
		for _, phone := range c.Phones {
			// Use the iMessage-scoped variant so legacy participants
			// whose display_name was poisoned with the raw phone string
			// (older import-imessage runs) get cleared and replaced.
			updated, err := a.Store.UpdateImessageParticipantDisplayNameByPhone(ctx, phone, c.FullName)
			if err != nil {
				firstPhoneErr = cmp.Or(firstPhoneErr, err)
				phoneErrors++
			} else if updated {
				phoneMatches++
			}
		}
		for _, email := range c.Emails {
			updated, err := a.Store.UpdateParticipantDisplayNameByEmail(ctx, email, c.FullName)
			if err != nil {
				firstEmailErr = cmp.Or(firstEmailErr, err)
				emailErrors++
			} else if updated {
				emailMatches++
			}
		}
	}

	a.printf("\nContacts applied:\n")
	a.printf("  Source:           %s (%d entries)\n", name, len(contacts))
	a.printf("  Names backfilled: %d by phone, %d by email\n", phoneMatches, emailMatches)
	if phoneErrors > 0 || emailErrors > 0 {
		a.warnf("Warning: %d phone update(s) and %d email update(s) failed.\n", phoneErrors, emailErrors)
		if firstPhoneErr != nil {
			a.warnf("  First phone error: %v\n", firstPhoneErr)
		}
		if firstEmailErr != nil {
			a.warnf("  First email error: %v\n", firstEmailErr)
		}
	}
	return phoneMatches > 0 || emailMatches > 0
}

func (a Archive) printIMessageSummary(summary *imessage.ImportSummary, startTime time.Time, opts IMessageOptions) {
	if summary == nil {
		return
	}
	// A custom database read without its Messages folder usually misses files.
	rootHint := ""
	if opts.DBPath != "" && opts.MessagesRoot == "" {
		rootHint = ", or pass --messages-root for a copied Messages folder"
	}
	elapsed := time.Since(startTime)
	a.printf("\niMessage import complete!\n")
	a.printf("  Duration:         %s\n", elapsed.Round(time.Second))
	a.printf("  Messages:         %d imported, %d added, %d updated\n", summary.MessagesImported, summary.MessagesAdded, summary.MessagesUpdated)
	a.printf("  Conversations:    %d\n", summary.ConversationsImported)
	a.printf("  Participants:     %d resolved\n", summary.ParticipantsResolved)
	if summary.TapbacksDropped > 0 {
		a.printf("  Tapbacks dropped: %d\n", summary.TapbacksDropped)
	}
	if summary.Skipped > 0 {
		a.printf("  Skipped:          %d\n", summary.Skipped)
	}
	if summary.AttachmentFailures > 0 {
		a.printf("  Attachment errors: %d messages\n", summary.AttachmentFailures)
	}
	if summary.AttachmentsUnavailable > 0 {
		a.printf("  Attachments unavailable: %d (file missing or unreadable%s; if unreadable %s)\n", summary.AttachmentsUnavailable, rootHint, fileutil.FullDiskAccessHint)
	}
	if summary.AttachmentsSkipped > 0 {
		a.printf("  Attachments skipped: %d (media policy or path outside the Messages folder%s)\n", summary.AttachmentsSkipped, rootHint)
	}
	if summary.BodiesUndecoded > 0 {
		a.printf("  Unreadable text:  %d %s\n", summary.BodiesUndecoded, clioutput.Plural(int64(summary.BodiesUndecoded), "error", "errors"))
	}
	if summary.DatesCleared > 0 {
		a.printf("  Dates cleared:    %d\n", summary.DatesCleared)
	}
	a.printRate(summary.MessagesImported, elapsed)
}
