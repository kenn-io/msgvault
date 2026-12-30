package dedupcmd

import (
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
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

// ValidateChatFlags rejects conflicting or incomplete chat requests before routing.
func (opts *Options) ValidateChatFlags() error {
	if !opts.AcrossConversations {
		if len(opts.chatPairs) > 0 {
			return errors.New("--pair requires --across-conversations")
		}
		return nil
	}
	if opts.sourceID != 0 || opts.planConfirmed || opts.planFingerprint != "" || len(opts.sourcePlans) != 0 {
		return errors.New("internal email dedup plan flags cannot be used with --across-conversations")
	}
	if opts.account == "" {
		return errors.New("--across-conversations requires --account")
	}
	if !opts.DryRun && !opts.yes {
		return errors.New("--across-conversations requires --dry-run or --yes")
	}
	if !opts.DryRun && len(opts.chatPairs) == 0 {
		return errors.New("--yes requires at least one reviewed --pair")
	}
	for _, v := range opts.chatPairs {
		if _, err := parseChatPair(v); err != nil {
			return err
		}
	}
	return nil
}

func (opts *Options) runChat(cmd *cobra.Command, st *store.Store, dbPath string, sourceID int64) error {
	source, err := st.GetSourceByIDContext(cmd.Context(), sourceID)
	if err != nil {
		return err
	}
	if source.SourceType != "beeper" {
		return errors.New("--across-conversations requires a Beeper source")
	}
	if opts.DryRun {
		plan, err := st.PlanChatDuplicates(cmd.Context(), sourceID)
		if err != nil {
			return fmt.Errorf("scan chat duplicates: %w", err)
		}
		if len(plan.Pairs) == 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No candidate conversation pairs.")
		}
		matched := 0
		for _, p := range plan.Pairs {
			matched += p.Matched
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Archive %d %q → live %d %q: possible overlap %d (needs review %d), unmatched archive %d, live %d; uncertain archive %d, live %d", p.ArchiveConversationID, p.ArchiveTitle, p.LiveConversationID, p.LiveTitle, p.Matched, p.Ambiguous, p.ArchiveUnmatched, p.LiveUnmatched, p.ArchiveAmbiguous, p.LiveAmbiguous)
			if p.Matched > p.Ambiguous {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "; --pair %d:%d:%s", p.ArchiveConversationID, p.LiveConversationID, p.Fingerprint)
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Possible overlaps: %d; messages needing review: %d; skipped deleted at source: %d\n", matched, plan.NeedsReview, plan.SkippedDeleted)
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Dry run complete. No changes made.")
		return nil
	}
	selections := make([]chatdedup.ChatPairSelection, 0, len(opts.chatPairs))
	for _, v := range opts.chatPairs {
		p, err := parseChatPair(v)
		if err != nil {
			return err
		}
		selections = append(selections, p)
	}
	if !opts.noBackup {
		backupPath := fmt.Sprintf("%s.dedup-backup-%s", dbPath, time.Now().Format("20060102-150405"))
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Backing up database to %s...\n", filepath.Base(backupPath))
		if err := st.BackupDatabaseContext(cmd.Context(), backupPath); err != nil {
			return fmt.Errorf("backup database: %w", err)
		}
	}
	batch := fmt.Sprintf("dedup-%s-chat-%s", time.Now().Format("20060102-150405"), randomBatchToken())
	count, err := st.HideChatDuplicates(cmd.Context(), sourceID, batch, selections)
	if err != nil {
		return fmt.Errorf("hide chat duplicates: %w", err)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Hidden %d messages in batch %s.\nTo undo: msgvault deduplicate --undo %s\n", count, batch, batch)
	return nil
}
