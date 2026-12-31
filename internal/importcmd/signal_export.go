package importcmd

import (
	"context"
	"errors"
	"maps"
	"slices"

	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/signalandroid"
	"go.kenn.io/msgvault/internal/signalexport"
)

// SignalExportOptions selects a readable Signal export and its owner's phone.
type SignalExportOptions struct {
	Dir, Phone        string
	NoDefaultIdentity bool
}

// SignalExport imports a native Signal readable export.
func (a Archive) SignalExport(ctx context.Context, opts SignalExportOptions) error {
	summary, err := runImport(ctx, a, func(ctx context.Context) (*signalexport.ImportSummary, error) {
		return signalexport.Import(ctx, a.Store, signalexport.ImportOptions{
			RootDir:        a.path(opts.Dir),
			Phone:          opts.Phone,
			AttachmentsDir: a.Config.AttachmentsDir(),
		})
	})
	a.noteInterrupt(ctx, "Re-run to continue.")
	if errors.Is(err, signalexport.ErrNewerFormat) {
		return err
	}
	if summary.SourceID != 0 {
		post := context.WithoutCancel(ctx)
		if !opts.NoDefaultIdentity {
			normalized := signalandroid.NormalizePhone(opts.Phone)
			identityops.ConfirmDefaultIdentity(post, a.Out, a.Store, summary.SourceID, normalized, normalized, "phone-e164", a.Logger)
		}
	}
	a.printf(
		"Messages: %d added, %d existing, %d changed existing (first snapshot retained)\n"+
			"Media: %d stored, %d missing\n"+
			"Records: %d empty, %d unrecognized\n",
		summary.MessagesAdded, summary.MessagesExisting, summary.MessagesChanged,
		summary.AttachmentsStored, summary.AttachmentsMissing,
		summary.EmptyFrames, summary.UnknownFrames,
	)
	for _, group := range []struct {
		name   string
		counts map[string]int64
	}{{"Skipped", summary.Skipped}, {"Omitted", summary.Omitted}, {"Missing media", summary.MediaMissing}} {
		for _, key := range slices.Sorted(maps.Keys(group.counts)) {
			if group.counts[key] > 0 {
				a.printf("%s %s: %d\n", group.name, key, group.counts[key])
			}
		}
	}
	if summary.SourceID != 0 {
		err = errors.Join(err, a.RefreshCache(ctx))
	}
	if err != nil {
		a.printf("Import failed. Re-run to continue. Committed messages are preserved.\n")
		return err
	}
	a.printf("Import complete. Coverage is limited to supported records; omissions are shown above.\n")
	return nil
}
