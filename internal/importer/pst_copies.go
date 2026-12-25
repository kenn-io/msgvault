package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// updateEarlierCopy gives the message an earlier PST archive saved this copy's
// folder label and, with image archiving on, the remote images it lacks. Its
// attachments stay as saved, since a later export may have lost or changed them.
func updateEarlierCopy(
	ctx context.Context, st *store.Store, messageID, labelID int64,
	attachmentsDir string, log *slog.Logger, images *remoteimage.Fetcher,
) error {
	if labelID != 0 {
		// A cancel checkpoints past this message, so save its folder label
		// even after one.
		if err := st.AddMessageLabels(context.WithoutCancel(ctx), messageID, []int64{labelID}); err != nil {
			return fmt.Errorf("add folder label: %w", err)
		}
	}
	if images == nil || attachmentsDir == "" {
		return nil
	}
	return archiveEarlierImages(ctx, st, attachmentsDir, messageID, log, images)
}

// archiveEarlierImages archives the remote images the saved message's own HTML
// names.
func archiveEarlierImages(
	ctx context.Context, st *store.Store, attachmentsDir string, messageID int64,
	log *slog.Logger, images *remoteimage.Fetcher,
) error {
	saved, err := st.GetMessageContext(ctx, messageID)
	if err != nil {
		return fmt.Errorf("read earlier copy: %w", err)
	}
	err = archiveSavedImages(ctx, st, attachmentsDir, messageID, saved.BodyHTML, log, images)
	return errors.Join(err, ctx.Err())
}

// unsavedPstAttachments returns the source message IDs an earlier import left
// without their attachments, or may have. Those copies don't count as archived.
func unsavedPstAttachments(items []store.SyncRunItem) map[string]bool {
	ids := make(map[string]bool)
	for _, item := range items {
		if strings.Contains(item.ErrorKind, "attachment") {
			ids[strings.TrimSuffix(strings.TrimSuffix(item.SourceMessageID, "#saving"), "#attachments")] = true
		}
	}
	return ids
}

// earlierPstCopy returns the message another PST archive already saved in this
// source with raw's Message-ID, date, and From address, or 0. A changed or newer
// export has new source message IDs, so only these show it's the same mail. It
// passes over copies in unsaved, or with no files saved when this one has some,
// unless this one leaves attachments out too.
func earlierPstCopy(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time, leavesOut bool, unsaved map[string]bool,
) (int64, error) {
	rfcID, _, _ := mime.ParseThreadingHeaders(raw)
	copies, err := st.PstCopiesByMessageIDContext(ctx, sourceID, rfcID, archivePrefix)
	if err != nil || len(copies) == 0 {
		return 0, err
	}
	// Read the ID, date, and sender the way ingestion saves them.
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	sanitizeMessageAddresses(parsed)
	sentAt, _ := mime.ResolveMessageDate(parsed.Date, parsed.ReceivedDates, fallbackDate, time.Now().UTC())
	if sentAt.IsZero() || mime.NormalizeMessageID(parsed.MessageID) != rfcID {
		return 0, nil
	}
	var from string
	if len(parsed.From) > 0 {
		from = parsed.From[0].Email
	}
	for _, c := range copies {
		if c.SentAt.Valid && c.SentAt.Time.Unix() == sentAt.Unix() && c.From == from && (leavesOut || !unsaved[c.SourceMessageID] && (!c.LacksFiles || len(parsed.Attachments) == 0)) {
			return c.ID, nil
		}
	}
	return 0, nil
}
