package cmd

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/chatdedup"
)

func parseChatPair(value string) (chatdedup.ChatPairSelection, error) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 {
		return chatdedup.ChatPairSelection{}, errors.New("invalid --pair: expected archive:live:fingerprint")
	}
	a, e1 := strconv.ParseInt(parts[0], 10, 64)
	l, e2 := strconv.ParseInt(parts[1], 10, 64)
	digest, e3 := hex.DecodeString(parts[2])
	if e1 != nil || e2 != nil || a <= 0 || l <= 0 || a == l || e3 != nil || len(digest) != 32 || parts[2] != strings.ToLower(parts[2]) {
		return chatdedup.ChatPairSelection{}, errors.New("invalid --pair: expected archive:live:fingerprint")
	}
	return chatdedup.ChatPairSelection{ArchiveConversationID: a, LiveConversationID: l, Fingerprint: parts[2]}, nil
}
func validateChatDeduplicateFlags() error {
	if !dedupAcrossConversations {
		if len(dedupChatPairs) > 0 {
			return errors.New("--pair requires --across-conversations")
		}
		return nil
	}
	if dedupSourceID != 0 || dedupPlanConfirmed || dedupPlanFingerprint != "" || len(dedupSourcePlans) != 0 {
		return errors.New("internal email dedup plan flags cannot be used with --across-conversations")
	}
	if dedupAccount == "" {
		return errors.New("--across-conversations requires --account")
	}
	if !dedupDryRun && !dedupYes {
		return errors.New("--across-conversations requires --dry-run or --yes")
	}
	if !dedupDryRun && len(dedupChatPairs) == 0 {
		return errors.New("--yes requires at least one reviewed --pair")
	}
	for _, v := range dedupChatPairs {
		if _, err := parseChatPair(v); err != nil {
			return err
		}
	}
	return nil
}
func resolveChatDeduplicateSourceID(ctx context.Context, st *store.Store, input string) (int64, error) {
	sources, err := st.GetSourcesByIdentifierOrDisplayNameContext(ctx, input)
	if err != nil {
		return 0, opserr.Internal(fmt.Errorf("look up source for %q: %w", input, err))
	}
	beeperSources := filterSources(append([]*store.Source(nil), sources...), func(src *store.Source) bool {
		return src != nil && src.SourceType == sourceTypeBeeper
	})
	if len(beeperSources) == 1 {
		return beeperSources[0].ID, nil
	}
	if len(beeperSources) > 1 {
		names := make([]string, 0, len(beeperSources))
		for _, s := range beeperSources {
			names = append(names, fmt.Sprintf("%s (%s, id=%d)", s.Identifier, s.SourceType, s.ID))
		}
		return 0, opserr.Invalid(fmt.Errorf("ambiguous account %q matches multiple Beeper sources: %v", input, names))
	}
	if len(sources) > 0 {
		return 0, opserr.Invalid(errors.New("--across-conversations requires a Beeper source"))
	}
	_, cerr := st.GetCollectionByNameContext(ctx, input)
	switch {
	case cerr == nil:
		return 0, opserr.Invalid(fmt.Errorf("%q is a collection, not an account", input))
	case errors.Is(cerr, store.ErrCollectionNotFound):
	default:
		return 0, opserr.Internal(fmt.Errorf("look up collection %q: %w", input, cerr))
	}
	return 0, opserr.NotFound(fmt.Errorf("no account found for %q (try 'msgvault list-accounts')", input))
}

func runDeduplicateChat(cmd *cobra.Command, st *store.Store, dbPath string, sourceID int64) error {
	source, err := st.GetSourceByIDContext(cmd.Context(), sourceID)
	if err != nil {
		return err
	}
	if source.SourceType != sourceTypeBeeper {
		return errors.New("--across-conversations requires a Beeper source")
	}
	if dedupDryRun {
		plan, err := st.PlanChatDuplicates(cmd.Context(), sourceID)
		if err != nil {
			return fmt.Errorf("scan chat duplicates: %w", err)
		}
		if len(plan.Pairs) == 0 {
			fmt.Println("No candidate conversation pairs.")
		}
		matched := 0
		for _, p := range plan.Pairs {
			matched += p.Matched
			fmt.Printf("Archive %d %q → live %d %q: possible overlap %d (needs review %d), unmatched archive %d, live %d; uncertain archive %d, live %d", p.ArchiveConversationID, p.ArchiveTitle, p.LiveConversationID, p.LiveTitle, p.Matched, p.Ambiguous, p.ArchiveUnmatched, p.LiveUnmatched, p.ArchiveAmbiguous, p.LiveAmbiguous)
			if p.Matched > p.Ambiguous {
				fmt.Printf("; --pair %d:%d:%s", p.ArchiveConversationID, p.LiveConversationID, p.Fingerprint)
			}
			fmt.Println()
		}
		fmt.Printf("Possible overlaps: %d; messages needing review: %d; skipped deleted at source: %d\n", matched, plan.NeedsReview, plan.SkippedDeleted)
		fmt.Println("Dry run complete. No changes made.")
		return nil
	}
	selections := make([]chatdedup.ChatPairSelection, 0, len(dedupChatPairs))
	for _, v := range dedupChatPairs {
		p, err := parseChatPair(v)
		if err != nil {
			return err
		}
		selections = append(selections, p)
	}
	if !dedupNoBackup {
		backupPath := fmt.Sprintf("%s.dedup-backup-%s", dbPath, time.Now().Format("20060102-150405"))
		fmt.Printf("Backing up database to %s...\n", filepath.Base(backupPath))
		if err := backupDatabase(st, backupPath); err != nil {
			return fmt.Errorf("backup database: %w", err)
		}
	}
	batch := fmt.Sprintf("dedup-%s-chat-%s", time.Now().Format("20060102-150405"), randomBatchToken())
	count, err := st.HideChatDuplicates(cmd.Context(), sourceID, batch, selections)
	if err != nil {
		return fmt.Errorf("hide chat duplicates: %w", err)
	}
	fmt.Printf("Hidden %d messages in batch %s.\nTo undo: msgvault deduplicate --undo %s\n", count, batch, batch)
	return nil
}
