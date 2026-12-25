package importer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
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

// earlierPstCopy returns the message another PST archive already saved in this
// source with raw's Message-ID, date, and sender, or 0. A changed or newer
// export has new source message IDs, so only these show it's the same mail.
func earlierPstCopy(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time, rules []mime.RelayedSenderRule,
) (int64, error) {
	rfcID, _, _ := mime.ParseThreadingHeaders(raw)
	copies, err := st.PstCopiesByMessageIDContext(ctx, sourceID, rfcID, archivePrefix)
	if err != nil || len(copies) == 0 {
		return 0, err
	}
	// Read the date and sender the way ingestion saves them.
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	sanitizeMessageAddresses(parsed)
	sentAt, _ := mime.ResolveMessageDate(parsed.Date, parsed.ReceivedDates, fallbackDate, time.Now().UTC())
	if sentAt.IsZero() {
		return 0, nil
	}
	sender, err := pstSenderID(ctx, st, raw, parsed, rules)
	if err != nil {
		return 0, err
	}
	for _, c := range copies {
		if c.SentAt.Valid && c.SentAt.Time.Unix() == sentAt.Unix() && c.SenderID == sender {
			return c.ID, nil
		}
	}
	return 0, nil
}

// pstSenderID returns the sender ingestion saves for parsed. It creates only the
// participant ingestion would, so a relayed message's From address gets none.
func pstSenderID(
	ctx context.Context, st *store.Store, raw []byte, parsed *mime.Message, rules []mime.RelayedSenderRule,
) (sql.NullInt64, error) {
	relayType, relayValue := mime.RelayedSender(raw, parsed.From, mime.RelayedSenderRules(rules))
	var participants map[string]int64
	if relayType == "" {
		var err error
		if participants, err = st.EnsureParticipantsBatch(ctx, parsed.From); err != nil {
			return sql.NullInt64{}, fmt.Errorf("ensure participants: %w", err)
		}
	}
	return messageSenderID(ctx, st, parsed, participants, relayType, relayValue)
}
