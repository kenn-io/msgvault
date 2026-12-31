package repaircmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
)

type DerivedOptions struct {
	SourceTypes, Identifiers []string
	AttachmentMessage        string
	SourceID                 int64
}

func (rt Runtime) RepairDerived(ctx context.Context, out io.Writer, opts DerivedOptions) error {
	s := rt.Store
	if opts.AttachmentMessage != "" {
		service := syncer.New(nil, s, &syncer.Options{AttachmentsDir: rt.Config.AttachmentsDir()})
		if err := service.RepairMessageAttachments(ctx, syncer.RepairRequest{Reference: opts.AttachmentMessage, SourceID: opts.SourceID}); err != nil {
			return fmt.Errorf("repair message attachments: %w", err)
		}
		_, _ = fmt.Fprintln(out, "Attachments restored")
		return rt.Refresh(ctx)
	}

	sources, err := opts.targets(ctx, s)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		_, _ = fmt.Fprintln(out, "No matching sources")
		return nil
	}

	for _, src := range sources {
		label := src.SourceType + "/" + src.Identifier
		rerr := repairDerivedSource(ctx, out, s, src)
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(out, "\nInterrupted — re-run repair-derived to finish (idempotent).")
			return errors.Join(ctx.Err(), rt.Refresh(ctx))
		}
		if rerr != nil {
			return errors.Join(
				fmt.Errorf("repair failed for %s: %w", label, rerr),
				rt.Refresh(ctx),
			)
		}
	}

	return rt.Refresh(ctx)
}

// repairDerivedSource runs a source's re-derivation passes, then
// derives its pending account attribution, printing a summary of each.
func repairDerivedSource(ctx context.Context, out io.Writer, s *store.Store, src *store.Source) error {
	label := src.SourceType + "/" + src.Identifier
	progress := func(msg string) { _, _ = fmt.Fprintf(out, "  %s: %s\n", label, msg) }
	textSum, err := rederive.Run(ctx, s, src.SourceType, src.Identifier, src.ID, progress)
	if err != nil {
		return err
	}
	if textSum.MessagesScanned > 0 {
		_, _ = fmt.Fprint(out, formatRepairDerivedSummary(label, textSum))
	}
	if textSum.Undecodable > 0 {
		_, _ = fmt.Fprintf(out, "  Couldn't read archived records: %d left unchanged\n", textSum.Undecodable)
	}
	if textSum.Errors > 0 {
		_, _ = fmt.Fprintf(out, "  %d errors — re-run to retry\n", textSum.Errors)
	}
	report := func(sum store.AccountAttributionRepairSummary) {
		progress(fmt.Sprintf("account attribution: %d messages", sum.Scanned))
	}
	sum, attributionErr := s.RepairAccountAttributionContext(ctx, src.ID, report)
	if attributionErr == nil && sum.Scanned > 0 {
		_, _ = fmt.Fprint(out, formatAccountAttributionSummary(label, sum))
	}
	// Linkage does not read attribution, so one failing leaves the other to run.
	linkage, linkageErr := s.RepairEmailLinkageContext(ctx, src.ID, func(sum store.EmailLinkageRepairSummary) {
		progress(fmt.Sprintf("Indexing %d emails", sum.Scanned))
	})
	if linkageErr == nil && linkage.Scanned > 0 {
		_, _ = fmt.Fprintf(out, "%s: indexed %d emails (%d incomplete)\n", label, linkage.Scanned, linkage.Incomplete)
	}
	return errors.Join(attributionErr, linkageErr)
}

func formatRepairDerivedSummary(label string, sum *rederive.Summary) string {
	return fmt.Sprintf(
		"%s: %d messages scanned, %d message metadata rewritten, %d bodies rewritten, %d attachments tagged (%s)\n",
		label, sum.MessagesScanned, sum.MessageMetadataRewritten, sum.BodiesRewritten,
		sum.AttachmentsTagged, sum.Duration.Round(time.Second),
	)
}

func formatAccountAttributionSummary(label string, sum store.AccountAttributionRepairSummary) string {
	out := fmt.Sprintf("%s: account attribution derived for %d messages\n", label, sum.Scanned)
	if sum.Undecodable > 0 {
		out += fmt.Sprintf("  %d had unreadable delivery headers — attributed from their recipients and sender\n",
			sum.Undecodable)
	}
	return out
}

// targets resolves the sources this run should repair, narrowed
// by the --source-type and --identifier flags. Every source can hold pending
// account attribution, so a flag value is known when it has a typed pass or
// names a type this archive holds. An unknown source type is an error rather
// than a silent no-op, so a typo does not look like a clean run.
func (opts DerivedOptions) targets(ctx context.Context, s *store.Store) ([]*store.Source, error) {
	all, err := s.ListSourcesContext(ctx, "")
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, t := range rederive.SourceTypes() {
		known[t] = true
	}
	for _, src := range all {
		known[src.SourceType] = true
	}
	wantType := map[string]bool{}
	for _, t := range opts.SourceTypes {
		if !known[t] {
			return nil, fmt.Errorf("no source of type %q to repair (available: %s)",
				t, strings.Join(slices.Sorted(maps.Keys(known)), ", "))
		}
		wantType[t] = true
	}
	wantID := map[string]bool{}
	for _, id := range opts.Identifiers {
		wantID[id] = true
	}

	var out []*store.Source
	for _, src := range all {
		if len(wantType) > 0 && !wantType[src.SourceType] {
			continue
		}
		if len(wantID) > 0 && !wantID[src.Identifier] {
			continue
		}
		out = append(out, src)
	}
	return out, nil
}
