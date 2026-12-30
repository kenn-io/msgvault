package deletioncmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// markMissingSampleSize is how many missing messages a real or refused run
// names. A dry run names them all.
const markMissingSampleSize = 20

// MarkMissing reports what the listing changes and, unless dryRun is set,
// applies it. changed is true once a write was attempted.
func MarkMissing(ctx context.Context, out io.Writer, s *store.Store, sourceID int64, listed importer.MessagePresenceListing, maxFraction float64, dryRun bool) (changed bool, err error) {
	plan, planErr := importer.PlanMissingByMessageID(ctx, s, sourceID, listed, maxFraction)
	if planErr != nil && !errors.Is(planErr, importer.ErrTooManyMissing) {
		return false, planErr
	}
	limit := markMissingSampleSize
	if dryRun && planErr == nil {
		limit = len(plan.Missing)
	}
	if err := writeMissingMessages(ctx, out, s, plan, limit); err != nil {
		return false, err
	}
	summary := "%d live messages (%d without a usable Message-ID); marked %d deleted, restored %d\n"
	if dryRun || planErr != nil {
		summary = "%d live messages (%d without a usable Message-ID); would mark %d deleted, restore %d; nothing changed\n"
	} else {
		changed = len(plan.Missing)+len(plan.Restored) > 0
		if err := plan.Apply(ctx, s); err != nil {
			return changed, err
		}
	}
	if _, err := fmt.Fprintf(out, summary, plan.Live, plan.Unverifiable, len(plan.Missing), len(plan.Restored)); err != nil {
		return changed, fmt.Errorf("write mark-missing summary: %w", err)
	}
	return changed, planErr
}

func writeMissingMessages(ctx context.Context, out io.Writer, s *store.Store, plan importer.PresencePlan, limit int) error {
	if _, err := fmt.Fprintf(out, "Source %d: %s %s\n", plan.Source.ID, plan.Source.SourceType, textutil.SanitizeTerminal(plan.Source.Identifier)); err != nil {
		return fmt.Errorf("write mark-missing source: %w", err)
	}
	if len(plan.Missing) == 0 {
		return nil
	}
	if _, err := fmt.Fprintln(out, "Missing from the listing (ID, date, subject):"); err != nil {
		return fmt.Errorf("write missing messages: %w", err)
	}
	shown := plan.Missing[:min(limit, len(plan.Missing))]
	for ids := range slices.Chunk(shown, 500) {
		messages, err := s.GetArchivedMessagesSummariesByIDsContext(ctx, ids)
		if err != nil {
			return fmt.Errorf("load missing messages: %w", err)
		}
		for _, m := range messages {
			date := "undated"
			if !m.SentAt.IsZero() {
				date = m.SentAt.Format("2006-01-02")
			}
			if _, err := fmt.Fprintf(out, "  %d  %s  %s\n", m.ID, date, textutil.SanitizeTerminal(m.Subject)); err != nil {
				return fmt.Errorf("write missing messages: %w", err)
			}
		}
	}
	if more := len(plan.Missing) - len(shown); more > 0 {
		if _, err := fmt.Fprintf(out, "  and %d more\n", more); err != nil {
			return fmt.Errorf("write missing messages: %w", err)
		}
	}
	return nil
}
