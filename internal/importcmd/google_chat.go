package importcmd

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/googlechat"
)

// GoogleChatOptions selects the extracted Takeout parts of one account.
type GoogleChatOptions struct {
	Dirs              []string
	Me                string
	NoDefaultIdentity bool
}

// GoogleChat imports extracted Google Chat Takeout parts.
func (a Archive) GoogleChat(ctx context.Context, opts GoogleChatOptions) error {
	roots := make([]string, len(opts.Dirs))
	for i, dir := range opts.Dirs {
		roots[i] = a.path(dir)
	}
	summary, err := runImport(ctx, a, func(ctx context.Context) (*googlechat.ImportSummary, error) {
		return googlechat.Import(ctx, a.Store, googlechat.ImportOptions{Me: opts.Me, Roots: roots, AttachmentsDir: a.Config.AttachmentsDir()})
	})
	a.noteInterrupt(ctx, "Re-run all supplied parts to continue.")
	// Always print committed partial results before returning any importer error.
	a.printf("Google Chat supplied input (coverage is not completeness):\n  Conversations: %d\n  Messages: %d supplied, %d added, %d duplicates, %d unsupported\n  Reactions: %d supplied\n  Unknown senders: %d; unparsed dates: %d; unsupported roster members: %d\n  Attachments: %d stored, %d missing (%d unsupported, %d oversized, %d ambiguous)\n  Memberships without supplied messages: %d\n  Duration: %s\n", summary.Conversations, summary.MessagesSupplied, summary.MessagesAdded, summary.Duplicates, summary.Unsupported, summary.ReactionsSupplied, summary.UnknownSenders, summary.DatesUnparsed, summary.UnknownMembers, summary.AttachmentsStored, summary.AttachmentsMissing, summary.AttachmentsUnsupported, summary.AttachmentsOversized, summary.AttachmentsAmbiguous, summary.MembershipWithoutMessages, summary.Duration.Round(time.Millisecond))
	if summary.SourceID != 0 {
		err = errors.Join(err, a.confirmSource(ctx, summary.SourceID, opts.NoDefaultIdentity), a.RefreshCache(ctx))
	}
	if err != nil {
		return fmt.Errorf("google chat import stopped; re-run all supplied parts: %w", err)
	}
	return nil
}
