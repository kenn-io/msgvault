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

// pstMessageIngester stores a new PST message and then records the threading
// facts that ReconcilePstEmailThreadsContext reads when the import finishes.
func pstMessageIngester(images *remoteimage.Fetcher, rules []mime.RelayedSenderRule) rawMessageIngestFunc {
	ingest := strictRawMessageIngester(nil, rules)
	return func(
		ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string,
		labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time,
		log *slog.Logger,
	) error {
		// Files and images are added below, so a retry keeps files saved since.
		err := ingest(ctx, st, sourceID, identifier, "", labelIDs, sourceMsgID,
			rawHash, raw, fallbackDate, log)
		// A retryable failure or a cancel can come after the message is saved,
		// so its headers are still recorded, even after a cancel, for threading.
		if err != nil && !isEmlxRetryable(err) && ctx.Err() == nil {
			return err
		}
		id, headersErr := recordPstMessageHeaders(context.WithoutCancel(ctx), st, sourceID, sourceMsgID, raw)
		if id != 0 {
			err = errors.Join(err, emlxRetryable(updateEarlierCopy(ctx, st, []int64{id}, 0, raw, attachmentsDir, log, images)))
		}
		if err != nil && ctx.Err() != nil {
			// A cancel before the save leaves nothing to record.
			return err
		}
		return errors.Join(err, headersErr)
	}
}

func recordPstMessageHeaders(ctx context.Context, st *store.Store, sourceID int64, sourceMsgID string, raw []byte) (int64, error) {
	ids, err := st.MessageExistsBatchContext(ctx, sourceID, []string{sourceMsgID})
	if err != nil {
		return 0, fmt.Errorf("find imported PST message: %w", err)
	}
	id, ok := ids[sourceMsgID]
	if !ok {
		return 0, fmt.Errorf("imported PST message %q missing from source %d", sourceMsgID, sourceID)
	}
	return id, recordPstMessageHeadersByID(ctx, st, sourceID, id, raw)
}

func recordPstMessageHeadersByID(ctx context.Context, st *store.Store, sourceID, messageID int64, raw []byte) error {
	parsed, key := pstThreadHeaders(raw)
	if err := st.RecordPstEmailHeadersContext(ctx, sourceID, messageID,
		mime.StorableMessageID(parsed.MessageID), parsed.InReplyTo, key); err != nil {
		return fmt.Errorf("record PST headers for message %d: %w", messageID, err)
	}
	return nil
}

func pstThreadHeaders(raw []byte) (mime.Message, string) {
	rfcID, parent, refs := mime.ParseThreadingHeaders(raw)
	// This is another write boundary, including repair of existing rows.
	// Keep historical extraction exact, then omit unusable new header facts.
	parsed := mime.Message{MessageID: rfcID, InReplyTo: parent, References: refs}
	parsed.OmitNULIdentities()
	key := parsed.MessageID
	if parsed.InReplyTo != "" {
		key = parsed.InReplyTo
	}
	if len(parsed.References) > 0 {
		if root := mime.NormalizeMessageID(parsed.References[0]); root != "" {
			key = root
		}
	}
	return parsed, key
}
