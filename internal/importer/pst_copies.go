package importer

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// earlierPstCopy returns the message another PST archive already saved in this
// source with raw's Message-ID, date, and sender, or 0. A changed or newer
// export has new source message IDs, so only these show it's the same mail.
// Copies listed in incomplete still miss content, so they don't count.
func earlierPstCopy(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time, rules []mime.RelayedSenderRule, incomplete map[string]bool,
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
		if !incomplete[c.SourceMessageID] && c.SentAt.Valid && c.SentAt.Time.Unix() == sentAt.Unix() && c.SenderID == sender {
			return c.ID, nil
		}
	}
	return 0, nil
}
