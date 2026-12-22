package discord

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"time"

	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
)

// discordRederiveVersion identifies this package's derivation logic. Bump it
// when the same archived payload would produce different text or metadata, so existing
// archives re-derive on their next sync.
//
//	v1 — preserve Discord message flags and voice attachment metadata.
//	v2 — resolve channel mentions from archived names.
const discordRederiveVersion = "v2"

const discordRepairBatchSize = 500

func init() {
	rederive.Register(sourceTypeDiscord, discordRederiveVersion,
		func(ctx context.Context, s *store.Store, sourceID int64, progress func(string)) (*rederive.Summary, error) {
			return NewImporter(s, nil).RepairSource(ctx, sourceID, progress)
		})
}

// RepairSource derives Discord text and metadata from archived JSON without contacting
// Discord or changing raw messages or stored media.
func (imp *Importer) RepairSource(
	ctx context.Context, sourceID int64, progress func(string),
) (*rederive.Summary, error) {
	start := time.Now()
	sum := &rederive.Summary{}
	names, err := loadChannelNames(ctx, imp.store, sourceID)
	if err != nil {
		return sum, err
	}
	var afterID int64
	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		batch, err := imp.store.ScanArchivedRawMessagesContext(ctx,
			sourceID, discordRawFormat, afterID, discordRepairBatchSize,
		)
		if err != nil {
			return sum, err
		}
		if len(batch) == 0 {
			break
		}
		for i := range batch {
			if err := ctx.Err(); err != nil {
				return sum, err
			}
			item := &batch[i]
			afterID = item.MessageID
			sum.MessagesScanned++
			imp.repairMessage(ctx, item, sourceID, names, sum)
		}
		if progress != nil {
			progress(fmt.Sprintf("%d scanned, %d message metadata rewritten, %d attachments tagged",
				sum.MessagesScanned, sum.MessageMetadataRewritten, sum.AttachmentsTagged))
		}
	}
	sum.Duration = time.Since(start)
	return sum, nil
}

func (imp *Importer) repairMessage(ctx context.Context,
	item *store.ArchivedRawMessage, sourceID int64, names map[string]string, sum *rederive.Summary,
) {
	var message Message
	if err := json.Unmarshal(item.RawData, &message); err != nil {
		sum.Undecodable++
		return
	}

	mapped, err := mapMessage(&message, item.ConversationID, sourceID, names)
	if err != nil {
		sum.Errors++
		return
	}
	if err := imp.repairMessageMetadata(ctx, item.MessageID, mapped.Metadata, sum); err != nil {
		sum.Errors++
		return
	}

	if item.BodyText != mapped.BodyText || item.Snippet != mapped.Message.Snippet.String {
		body := sql.NullString{String: mapped.BodyText, Valid: mapped.BodyText != ""}
		if err := imp.store.RepairMessageBodyContext(ctx, item.MessageID, body, mapped.Message.Snippet); err != nil {
			sum.Errors++
			return
		}
		sum.BodiesRewritten++
	}
	attachmentMetadata := make(map[string]string, len(mapped.Attachments))
	if message.Flags&discordVoiceMessageFlag != 0 {
		for _, attachment := range mapped.Attachments {
			attachmentMetadata[attachment.SourceAttachmentID] = attachment.Metadata
		}
	}
	changed, err := imp.store.SetDiscordAttachmentMetadataContext(ctx, item.MessageID, attachmentMetadata)
	if err != nil {
		sum.Errors++
		return
	}
	sum.AttachmentsTagged += changed
}

func (imp *Importer) repairMessageMetadata(ctx context.Context,
	messageID int64, wanted jsontext.Value, sum *rederive.Summary,
) error {
	current, err := imp.store.GetMessageMetadataContext(ctx, messageID)
	if err != nil {
		return err
	}
	if current.Valid && jsonValuesEqual([]byte(current.String), wanted) {
		return nil
	}
	if err := imp.store.SetMessageMetadataContext(ctx, messageID, sql.NullString{
		String: string(wanted), Valid: len(wanted) > 0,
	}); err != nil {
		return err
	}
	sum.MessageMetadataRewritten++
	return nil
}

func jsonValuesEqual(left, right []byte) bool {
	var leftValue, rightValue any
	if json.Unmarshal(left, &leftValue) != nil || json.Unmarshal(right, &rightValue) != nil {
		return false
	}
	return reflect.DeepEqual(leftValue, rightValue)
}
