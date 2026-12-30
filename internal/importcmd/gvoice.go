package importcmd

import (
	"context"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/gvoice"
	"go.kenn.io/msgvault/internal/identityops"
)

// GvoiceOptions selects a Takeout Voice folder. DateRange bounds the messages,
// and a zero Limit imports everything.
type GvoiceOptions struct {
	DateRange

	Dir               string
	Limit             int
	NoDefaultIdentity bool
}

func (o GvoiceOptions) clientOptions() ([]gvoice.ClientOption, error) {
	after, before, err := o.Bounds()
	if err != nil {
		return nil, err
	}
	var opts []gvoice.ClientOption
	if !after.IsZero() {
		opts = append(opts, gvoice.WithAfterDate(after))
	}
	if !before.IsZero() {
		opts = append(opts, gvoice.WithBeforeDate(before))
	}
	if o.Limit > 0 {
		opts = append(opts, gvoice.WithLimit(o.Limit))
	}
	return opts, nil
}

// Gvoice imports Google Voice history from a Takeout export.
func (a Archive) Gvoice(ctx context.Context, opts GvoiceOptions) error {
	clientOpts, err := opts.clientOptions()
	if err != nil {
		return err
	}
	clientOpts = append(clientOpts, gvoice.WithLogger(a.Logger), gvoice.WithAttachmentsDir(a.Config.AttachmentsDir()))
	client, err := gvoice.NewClient(a.path(opts.Dir), clientOpts...)
	if err != nil {
		return fmt.Errorf("open Google Voice takeout: %w", err)
	}
	defer func() { _ = client.Close() }()

	phone := client.Identifier()
	src, err := a.Store.GetOrCreateSourceContext(ctx, "google_voice", phone)
	if err != nil {
		return fmt.Errorf("get or create source: %w", err)
	}

	startTime := time.Now()
	a.printf("Importing Google Voice from %s\n", opts.Dir)
	a.printDateRange(opts.DateRange)
	if opts.Limit > 0 {
		a.printf("Limit: %d messages\n", opts.Limit)
	}
	a.printf("\n")

	summary, err := client.Import(ctx, a.Store, src.ID)
	if err != nil {
		if ctx.Err() != nil {
			a.printf("\nInterrupted.\n")
			a.printf("\nImport interrupted.\n")
			a.printGvoiceSummary(summary, startTime)
			return a.RefreshCache(ctx)
		}
		return fmt.Errorf("import failed: %w", err)
	}

	// The import committed. A stop request that lands now must not skip
	// recording the owner or the migration that follows.
	post := context.WithoutCancel(ctx)
	// The owner must be confirmed before the migration, which would otherwise
	// add legacy identities first and suppress it.
	if !opts.NoDefaultIdentity && strings.HasPrefix(phone, "+") {
		identityops.ConfirmDefaultIdentity(post, a.Out, a.Store, src.ID, phone, phone, "phone-e164", a.Logger)
	}
	if err := a.Migrate(post); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	a.printGvoiceSummary(summary, startTime)
	return a.RefreshCache(ctx)
}

func (a Archive) printGvoiceSummary(summary *gvoice.ImportSummary, startTime time.Time) {
	if summary == nil {
		return
	}
	elapsed := time.Since(startTime)
	a.printf("\nGoogle Voice import complete!\n")
	a.printf("  Duration:         %s\n", elapsed.Round(time.Second))
	a.printf("  Messages:         %d imported\n", summary.MessagesImported)
	a.printf("  Conversations:    %d\n", summary.ConversationsImported)
	a.printf("  Participants:     %d resolved\n", summary.ParticipantsResolved)
	if summary.Skipped > 0 {
		a.printf("  Skipped:          %d\n", summary.Skipped)
	}
	a.printRate(summary.MessagesImported, elapsed)
}
