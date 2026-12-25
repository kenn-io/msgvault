package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// updateEarlierCopy gives the message an earlier PST archive saved this copy's
// folder label and, with attachment storage on, the attachments it lacks.
func updateEarlierCopy(
	ctx context.Context, st *store.Store, sourceID, messageID, labelID int64,
	attachmentsDir string, raw []byte, log *slog.Logger, images *remoteimage.Fetcher,
) error {
	if labelID != 0 {
		// A cancel checkpoints past this message, so save its folder label
		// even after one.
		if err := st.AddMessageLabels(context.WithoutCancel(ctx), messageID, []int64{labelID}); err != nil {
			return fmt.Errorf("add folder label: %w", err)
		}
	}
	if attachmentsDir == "" {
		return nil
	}
	err := repairSavedMessage(ctx, st, sourceID, attachmentsDir, messageID, raw, log, images)
	// The repair indexes this export's text, so index the saved message again.
	return errors.Join(err, st.RefreshStoredMessageFTSContext(context.WithoutCancel(ctx), messageID))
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
	relayType, relayValue := mime.RelayedSender(raw, parsed.From, mime.RelayedSenderRules(rules))
	participants, err := st.EnsureParticipantsBatch(ctx, parsed.From)
	if err != nil {
		return 0, fmt.Errorf("ensure participants: %w", err)
	}
	sender, err := messageSenderID(ctx, st, parsed, participants, relayType, relayValue)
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
