package importcmd

import (
	"context"
	"errors"
	"maps"
	"slices"

	"go.kenn.io/msgvault/internal/discord"
)

// DiscordPackageOptions selects an extracted Discord data package.
type DiscordPackageOptions struct {
	Dir               string
	NoDefaultIdentity bool
}

// DiscordPackage imports the sent messages of a Discord data package.
func (a Archive) DiscordPackage(ctx context.Context, opts DiscordPackageOptions) error {
	summary, importErr := runImport(ctx, a, func(ctx context.Context) (*discord.PackageSummary, error) {
		return discord.ImportPackage(ctx, a.Store, a.path(opts.Dir))
	})
	a.noteInterrupt(ctx, "Re-run to finish the import.")
	a.printf("Coverage: exporting account's sent messages only\n")
	a.printf("Channels: %d imported, %d skipped\nMessages: %d processed, %d added, %d updated, %d skipped\nAttachments: %d links without local media, %d unsupported links\n", summary.Channels, summary.ChannelsSkipped, summary.MessagesProcessed, summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped, summary.AttachmentLinks, summary.UnsupportedAttachmentLinks)
	for _, reason := range slices.Sorted(maps.Keys(summary.SkipReasons)) {
		label := reason
		switch reason {
		case "malformed_record":
			label = "invalid message"
		case "missing_id":
			label = "missing ID"
		case "empty_record":
			label = "empty message"
		case "unsupported_attachment_only":
			label = "unsupported attachment"
		}
		a.printf("Skipped %s: %d\n", label, summary.SkipReasons[reason])
	}
	identityErr := a.confirmSource(ctx, summary.SourceID, opts.NoDefaultIdentity)
	var cacheErr error
	if summary.SourceID != 0 {
		// Cache already committed snapshots even after cancellation or partial failure.
		cacheErr = a.RefreshCache(ctx)
	}
	return errors.Join(importErr, identityErr, cacheErr)
}
