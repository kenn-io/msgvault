package synctechsms

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/textimport"
)

type Importer struct {
	store *store.Store
	opts  ImportOptions
	// recordedNames holds the contact names this import already recorded, so
	// a reimport of unchanged records writes each name once, not per record.
	recordedNames map[recordedName]struct{}
}

type recordedName struct {
	conversationID, participantID int64
	value                         string
}

func NewImporter(st *store.Store, opts ImportOptions) *Importer {
	return &Importer{store: st, opts: opts}
}

func (i *Importer) ImportPath(ctx context.Context, path string) (ImportSummary, error) {
	if strings.TrimSpace(i.opts.OwnerPhone) == "" {
		return ImportSummary{}, errors.New("owner phone is required for synctech-sms imports")
	}
	src, err := i.store.GetOrCreateSource(SourceType, i.opts.OwnerPhone)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("get source: %w", err)
	}
	syncID, err := i.store.StartSync(src.ID, AdapterName)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("start sync: %w", err)
	}
	scoped := *i
	scoped.store = i.store.ScopedToSync(src.ID, syncID)
	i = &scoped
	summary, importErr := i.ImportPathIntoSource(ctx, src.ID, path)
	total := int64(summary.SMSImported + summary.MMSImported + summary.CallsImported)
	// Messages written before a failure or cancel stay committed, so their
	// conversations need current statistics either way.
	refreshCtx := context.WithoutCancel(ctx)
	if importErr != nil {
		if len(summary.MessageIDs) > 0 {
			if err := i.store.RecomputeConversationStatsContext(refreshCtx, src.ID); err != nil {
				importErr = errors.Join(importErr, fmt.Errorf("recompute conversation stats: %w", err))
			}
		}
		if err := i.store.FailSyncWithCheckpointContext(refreshCtx, syncID, importErr.Error(), &store.Checkpoint{MessagesProcessed: int64(summary.RecordsProcessed), MessagesAdded: total}); err != nil {
			importErr = errors.Join(importErr, fmt.Errorf("fail sync: %w", err))
		}
		return summary, importErr
	}
	if err := i.store.UpdateSyncCheckpoint(syncID, &store.Checkpoint{
		MessagesProcessed: int64(summary.RecordsProcessed),
		MessagesAdded:     total,
	}); err != nil {
		_ = i.store.FailSync(syncID, err.Error())
		return summary, fmt.Errorf("update sync checkpoint: %w", err)
	}
	if err := i.store.RecomputeConversationStatsContext(refreshCtx, src.ID); err != nil {
		_ = i.store.FailSync(syncID, err.Error())
		return summary, fmt.Errorf("recompute conversation stats: %w", err)
	}
	if err := i.store.CompleteSync(syncID, ""); err != nil {
		return summary, fmt.Errorf("complete sync: %w", err)
	}
	return summary, nil
}

// ImportPathIntoSource imports Synctech SMS backup records into an existing
// source without starting, completing, or failing a sync run. Callers that own
// a broader lifecycle, such as Google Drive polling, use this to avoid nested
// sync_runs.
func (i *Importer) ImportPathIntoSource(ctx context.Context, sourceID int64, path string) (ImportSummary, error) {
	if strings.TrimSpace(i.opts.OwnerPhone) == "" {
		return ImportSummary{}, errors.New("owner phone is required for synctech-sms imports")
	}
	files, err := DiscoverBackupFiles(path)
	if err != nil {
		return ImportSummary{}, err
	}
	return i.ImportFilesIntoSource(ctx, sourceID, files)
}

// ImportFilesIntoSource imports already-discovered backup files into an
// existing source without owning sync lifecycle.
func (i *Importer) ImportFilesIntoSource(ctx context.Context, sourceID int64, files []BackupFile) (summary ImportSummary, err error) {
	summary.FilesSeen = len(files)
	if err := i.repairUnknownNames(ctx, sourceID); err != nil {
		return summary, fmt.Errorf("repair unknown contact names: %w", err)
	}
	// A failed or cancelled import can still have committed messages.
	defer func() {
		if titleErr := i.titleUnnamedConversations(context.WithoutCancel(ctx), sourceID); titleErr != nil {
			err = errors.Join(err, fmt.Errorf("title unnamed conversations: %w", titleErr))
		}
	}()
	i.recordedNames = make(map[recordedName]struct{})
	for _, file := range files {
		rc, err := file.Opener()
		if err != nil {
			return summary, fmt.Errorf("open backup file %s: %w", file.Name, err)
		}
		reader := newSurrogateReader(rc)
		err = parseEach(reader, func(record Record) error {
			return i.importRecord(ctx, sourceID, record, &summary)
		})
		summary.UnpairedSurrogates += reader.unpaired
		_ = rc.Close()
		if err != nil {
			return summary, fmt.Errorf("import backup file %s: %w", file.Name, err)
		}
		summary.FilesImported++
	}
	return summary, nil
}

func (i *Importer) importRecord(ctx context.Context, sourceID int64, record Record, summary *ImportSummary) error {
	var id int64
	var isNew bool
	var attachments int
	var err error
	switch {
	case record.Kind == RecordSMS && i.opts.IncludeSMS && record.SMS != nil:
		id, isNew, err = i.importSMS(ctx, sourceID, *record.SMS)
	case record.Kind == RecordMMS && i.opts.IncludeMMS && record.MMS != nil:
		id, attachments, isNew, err = i.importMMS(ctx, sourceID, *record.MMS)
	case record.Kind == RecordCall && i.opts.IncludeCalls && record.Call != nil:
		id, isNew, err = i.importCall(ctx, sourceID, *record.Call)
	default:
		return nil
	}
	if err == nil || id != 0 {
		summary.RecordsProcessed++
	}
	if id != 0 {
		summary.MessageIDs = append(summary.MessageIDs, id)
	}
	if id != 0 && isNew {
		switch record.Kind {
		case RecordSMS:
			summary.SMSImported++
		case RecordMMS:
			summary.MMSImported++
		case RecordCall:
			summary.CallsImported++
		}
	}
	if err == nil {
		summary.AttachmentsImported += attachments
	}
	return err
}

func (i *Importer) importSMS(ctx context.Context, sourceID int64, input SMS) (int64, bool, error) {
	msgID, sms, preloaded, err := i.resolveSMSState(ctx, sourceID, input)
	if err != nil {
		return 0, false, err
	}
	name := contactName(sms.Address, sms.ContactName.String)
	remoteID, err := i.participantID(ctx, sms.Address, name)
	if err != nil {
		return 0, false, err
	}
	ownerID, err := i.participantID(ctx, i.opts.OwnerPhone, "Me")
	if err != nil {
		return 0, false, err
	}
	// Unsent texts are owner-authored and stay on the owner's side.
	fromMe := SMSFromOwner(sms.Type)
	senderID := remoteID
	recipientIDs := []int64{ownerID}
	if fromMe {
		senderID = ownerID
		recipientIDs = []int64{remoteID}
	}
	recipients := textRecipientSets(senderID, recipientIDs)
	expected := textMessage(sourceID, msgID, "sms", senderID, fromMe, !SMSUnsent(sms.Type), sms.Timestamp, sms.Body, sms.Body, 0)
	if smsOutgoingStage(input.Type) > 0 {
		expected.IsSent.Bool = expected.IsSent.Bool || (preloaded != nil && preloaded.IsSent.Valid && preloaded.IsSent.Bool)
	}
	unchanged, isNew, err := i.unchangedRecord(ctx, expected, sms, recipients, nil, nil, preloaded)
	if err != nil {
		return 0, isNew, err
	}
	if unchanged {
		// Archives imported before names carried their source still need
		// this source's name evidence.
		return 0, isNew, i.recordNativeContactName(ctx, sourceID, expected.ConversationID, remoteID, name)
	}
	convID, err := i.ensureConversation(ctx, sourceID, textConversationKey([]int64{ownerID, remoteID}), name)
	if err != nil {
		return 0, false, err
	}
	if err := i.store.EnsureConversationParticipantContext(ctx, convID, remoteID, "member"); err != nil {
		return 0, false, err
	}
	if err := i.store.EnsureConversationParticipantContext(ctx, convID, ownerID, "member"); err != nil {
		return 0, false, err
	}
	expected.ConversationID = convID
	// Record the name before the message, so a cancellation after the
	// message commits cannot leave the name unrecorded.
	if err := i.recordNativeContactName(ctx, sourceID, convID, remoteID, name); err != nil {
		return 0, false, err
	}
	id, err := i.upsertTextMessage(ctx, expected, recipients, sms)
	return id, isNew, err
}

func (i *Importer) importMMS(ctx context.Context, sourceID int64, mms MMS) (int64, int, bool, error) {
	ownerID, err := i.participantID(ctx, i.opts.OwnerPhone, "Me")
	if err != nil {
		return 0, 0, false, err
	}
	participantIDs, senderID, recipients, err := i.mmsParticipants(ctx, mms, ownerID)
	if err != nil {
		return 0, 0, false, err
	}
	body := mmsText(mms)
	srcIDPart := mms.MessageID.String
	if srcIDPart == "" {
		// Hash every text part, SMIL included, so MMS without m_id keep
		// the IDs earlier imports gave them.
		srcIDPart = mmsPartsText(mms, true)
	}
	msgID := stableID("mms", srcIDPart, mms.Timestamp.String(), sortedKey(participantIDs))
	var preloaded *store.StoredMessage
	if mms.MessageID.String == "" {
		msgID, preloaded, err = i.resolveMMSKey(ctx, sourceID, mms, srcIDPart, participantIDs, senderID)
		if err != nil {
			return 0, 0, false, err
		}
	}
	attachmentCount := countImportableAttachments(mms, i.opts.IncludeAttachments)
	// Unsent messages belong to the owner, as in importSMS.
	expected := textMessage(sourceID, msgID, "mms", senderID, MMSFromOwner(mms.MessageBox), !MMSUnsent(mms.MessageBox), mms.Timestamp, body, mms.Subject.String, attachmentCount)
	unchanged, isNew, err := i.unchangedRecord(ctx, expected, mms, recipients, &mms, nil, preloaded)
	if err != nil {
		return 0, 0, isNew, err
	}
	name := contactName("", mms.ContactName.String)
	if !unchanged {
		convID, err := i.ensureConversation(ctx, sourceID, textConversationKey(participantIDs), name)
		if err != nil {
			return 0, 0, false, err
		}
		for _, participantID := range participantIDs {
			if err := i.store.EnsureConversationParticipantContext(ctx, convID, participantID, "member"); err != nil {
				return 0, 0, false, err
			}
		}
		expected.ConversationID = convID
	}
	if len(participantIDs) == 2 && name != "" {
		owner := canonicalAddress(i.opts.OwnerPhone)
		for _, addr := range mms.Addresses {
			address := canonicalAddress(addr.Address)
			if address == "" || addr.Address == "insert-address-token" || address == owner {
				continue
			}
			remoteID, err := i.participantID(ctx, addr.Address, name)
			if err != nil {
				return 0, 0, isNew, err
			}
			if err := i.recordNativeContactName(ctx, sourceID, expected.ConversationID, remoteID, name); err != nil {
				return 0, 0, isNew, err
			}
			break
		}
	}
	if unchanged {
		return 0, 0, isNew, nil
	}
	id, err := i.upsertTextMessage(ctx, expected, recipients, mms)
	if err != nil {
		return id, 0, isNew, err
	}
	imported, err := i.importMMSAttachments(ctx, sourceID, msgID, mms)
	return id, imported, isNew, err
}

// resolveMMSKey picks the source ID and archived row of an MMS without m_id.
// The sender keeps identical replies from different people apart. Earlier
// imports left it out of the key, so a row archived under that key keeps it for
// its own sender.
func (i *Importer) resolveMMSKey(ctx context.Context, sourceID int64, mms MMS, text string, participantIDs []int64, senderID int64) (string, *store.StoredMessage, error) {
	senderKey := strconv.FormatInt(senderID, 10)
	ids := func(text string) []string {
		parts := []string{"mms", text, mms.Timestamp.String(), sortedKey(participantIDs)}
		return []string{stableID(parts...), stableID(append(parts, senderKey)...)}
	}
	keys := ids(text)
	if lookup := legacySurrogateText(text); lookup != text {
		keys = append(keys, ids(lookup)...)
	}
	rows, err := i.storedRows(ctx, sourceID, keys, keys[2:], holdsText(func(m MMS) string { return mmsPartsText(m, true) }, legacySurrogateText(text), text))
	if err != nil {
		return "", nil, err
	}
	msgID := keys[1]
	for _, key := range keys {
		if rows[key].SenderID.Int64 == senderID {
			msgID = key
			break
		}
	}
	row := rows[msgID]
	return msgID, &row, nil
}

func (i *Importer) importCall(ctx context.Context, sourceID int64, call Call) (int64, bool, error) {
	remoteAddress := callParticipantAddress(call)
	msgID := stableID("call", remoteAddress, call.Timestamp.String(), fmt.Sprint(call.Type), strconv.Itoa(call.DurationSeconds))
	name := contactName(remoteAddress, call.ContactName.String)
	remoteID, err := i.participantID(ctx, remoteAddress, name)
	if err != nil {
		return 0, false, err
	}
	ownerID, err := i.participantID(ctx, i.opts.OwnerPhone, "Me")
	if err != nil {
		return 0, false, err
	}
	fromMe := call.Type == CallOutgoing
	senderID := remoteID
	recipientIDs := []int64{ownerID}
	if fromMe {
		senderID = ownerID
		recipientIDs = []int64{remoteID}
	}
	recipients := textRecipientSets(senderID, recipientIDs)
	body := fmt.Sprintf("Call %s, %d seconds", callTypeLabel(call.Type), call.DurationSeconds)
	// Only incoming and outgoing calls connected; a voicemail's duration is
	// the recording, not a conversation.
	connected := 0
	if call.Type == CallIncoming || call.Type == CallOutgoing {
		connected = call.DurationSeconds
	}
	expected := textMessage(sourceID, msgID, store.MessageTypeSynctechCall, senderID, fromMe, true, call.Timestamp, body, body, 0)
	unchanged, isNew, err := i.unchangedRecord(ctx, expected, call, recipients, nil, &connected, nil)
	if err != nil {
		return 0, isNew, err
	}
	if unchanged {
		return 0, isNew, i.recordNativeContactName(ctx, sourceID, expected.ConversationID, remoteID, name)
	}
	convID, err := i.ensureConversation(ctx, sourceID, "calls:"+canonicalAddress(remoteAddress), name)
	if err != nil {
		return 0, false, err
	}
	if err := i.store.EnsureConversationParticipantContext(ctx, convID, remoteID, "member"); err != nil {
		return 0, false, err
	}
	if err := i.store.EnsureConversationParticipantContext(ctx, convID, ownerID, "member"); err != nil {
		return 0, false, err
	}
	expected.ConversationID = convID
	if err := i.recordNativeContactName(ctx, sourceID, convID, remoteID, name); err != nil {
		return 0, false, err
	}
	id, err := i.upsertTextMessage(ctx, expected, recipients, call)
	if err != nil {
		return id, isNew, err
	}
	if err := i.store.SetMessageMetadataContext(ctx, id, store.CallConnectedMetadata(connected)); err != nil {
		return id, isNew, fmt.Errorf("record call length: %w", err)
	}
	return id, isNew, nil
}

func (i *Importer) recordNativeContactName(ctx context.Context, sourceID, conversationID, participantID int64, value string) error {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	key := recordedName{conversationID, participantID, value}
	if _, ok := i.recordedNames[key]; ok {
		return nil
	}
	_, err := i.store.RecordContactObservationContext(ctx, participantID, store.ParticipantContactObservationInput{
		SourceID:       &sourceID,
		ConversationID: &conversationID,
		AddressKind:    store.ContactAddressDisplayName,
		OriginalValue:  value,
		Envelope:       store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	if err != nil {
		return fmt.Errorf("record native contact name: %w", err)
	}
	if i.recordedNames != nil {
		i.recordedNames[key] = struct{}{}
	}
	return nil
}

func (i *Importer) upsertTextMessage(ctx context.Context, msg *store.Message, recipients []store.RecipientSet, raw any) (int64, error) {
	id, err := i.store.UpsertMessageContext(ctx, msg)
	if err != nil {
		return 0, fmt.Errorf("upsert message: %w", err)
	}
	// The message row has committed, so later failures still return its ID:
	// the caller must refresh conversation statistics for it.
	if err := i.store.UpsertMessageBodyContext(ctx, id, msg.Snippet, sql.NullString{}); err != nil {
		return id, fmt.Errorf("upsert body: %w", err)
	}
	rawJSON, err := json.Marshal(raw, json.Deterministic(true))
	if err != nil {
		return id, fmt.Errorf("marshal raw record: %w", err)
	}
	if err := i.store.UpsertMessageRawWithFormatContext(ctx, id, rawJSON, RawFormat); err != nil {
		return id, fmt.Errorf("upsert raw record: %w", err)
	}
	for _, set := range recipients {
		if err := i.store.ReplaceMessageRecipientSetContext(ctx, id, set); err != nil {
			return id, fmt.Errorf("replace %s recipient: %w", set.Type, err)
		}
	}
	// The message is saved; index it even when a stop request arrives now,
	// or it stays out of search until a reimport.
	if err := i.store.UpsertFTSContext(context.WithoutCancel(ctx), id, msg.Subject.String, msg.Snippet.String, "", "", ""); err != nil {
		slog.Warn("failed to update Synctech message FTS index",
			"message_id", id,
			"message_type", msg.MessageType,
			"error", err)
	}
	return id, nil
}

func textMessage(sourceID int64, sourceMessageID, messageType string, senderID int64, fromMe, sent bool, sentAt time.Time, body, subject string, attachmentCount int) *store.Message {
	return &store.Message{
		SourceID:        sourceID,
		SourceMessageID: sourceMessageID,
		MessageType:     messageType,
		SentAt:          sql.NullTime{Time: sentAt, Valid: !sentAt.IsZero()},
		SenderID:        sql.NullInt64{Int64: senderID, Valid: senderID != 0},
		IsFromMe:        fromMe,
		IsSent:          sql.NullBool{Bool: sent, Valid: true},
		Subject:         sql.NullString{String: subject, Valid: subject != ""},
		Snippet:         sql.NullString{String: body, Valid: body != ""},
		SizeEstimate:    int64(len(body)),
		HasAttachments:  attachmentCount > 0,
		AttachmentCount: attachmentCount,
	}
}

func (i *Importer) unchangedRecord(ctx context.Context, expected *store.Message, raw any, recipients []store.RecipientSet, mms *MMS, connected *int, preloaded *store.StoredMessage) (bool, bool, error) {
	rawJSON, err := json.Marshal(raw, json.Deterministic(true))
	if err != nil {
		return false, false, fmt.Errorf("marshal raw record: %w", err)
	}
	var stored store.StoredMessage
	if preloaded != nil {
		stored = *preloaded
	} else {
		rows, err := i.store.StoredMessagesContext(ctx, expected.SourceID, RawFormat, []string{expected.SourceMessageID})
		if err != nil {
			return false, false, err
		}
		stored = rows[expected.SourceMessageID]
	}
	expected.ConversationID = stored.ConversationID
	if !bytes.Equal(stored.Raw, rawJSON) && stored.Raw != nil {
		oldRaw, newRaw := jsontext.Value(bytes.Clone(stored.Raw)), jsontext.Value(rawJSON)
		if oldRaw.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)) == nil && newRaw.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)) == nil && bytes.Equal(oldRaw, newRaw) {
			rawJSON = stored.Raw
		}
	}
	isNew := stored.ID == 0
	if !stored.Matches(expected, rawJSON) || stored.HasAttachments != expected.HasAttachments {
		return false, isNew, nil
	}
	complete, err := i.completeRecord(ctx, stored, expected, recipients, mms, connected)
	return complete, isNew, err
}

func (i *Importer) completeRecord(ctx context.Context, stored store.StoredMessage, expected *store.Message, recipients []store.RecipientSet, mms *MMS, connected *int) (bool, error) {
	id := stored.ID
	if stored.IsSent != expected.IsSent || stored.Subject != expected.Subject {
		return false, nil
	}
	match, err := i.store.MessageRecipientsMatchContext(ctx, id, recipients)
	if err != nil || !match {
		return false, err
	}
	match, err = i.store.TolerantMessageContentMatchesContext(ctx, id, expected.Snippet, store.FTSDoc{Subject: expected.Subject.String, Body: expected.Snippet.String})
	// Search is best effort, so retry its write when comparison fails.
	match = match && err == nil
	if !match {
		return false, nil
	}
	if connected != nil {
		metadata, err := i.store.GetMessageMetadataContext(ctx, id)
		if err != nil {
			return false, err
		}
		want := store.CallConnectedMetadata(*connected)
		if metadata.Valid != want.Valid {
			return false, nil
		}
		if metadata.Valid {
			var got struct {
				Seconds *int `json:"call_connected_seconds"`
			}
			valid := json.Unmarshal([]byte(metadata.String), &got) == nil
			if !valid || got.Seconds == nil || *got.Seconds != *connected {
				return false, nil
			}
		}
	}
	if mms != nil && i.opts.IncludeAttachments {
		refs, err := i.store.MessageMIMEAttachmentsContext(ctx, id)
		if err != nil {
			return false, err
		}
		blobs, err := attachmentstore.New(packcatalog.New(i.store), i.opts.AttachmentsDir)
		if err != nil {
			return false, err
		}
		defer func() { _ = blobs.Close() }()
		for index, part := range mms.Parts {
			if len(part.Data) == 0 {
				continue
			}
			identity := mmsAttachmentIdentity(part, index)
			hash := sha256.Sum256(part.Data)
			identity.ContentHash = hex.EncodeToString(hash[:])
			found := false
			for _, ref := range refs {
				if ref.SourcePartKey == identity.SourcePartKey && ref.Filename == identity.Filename && ref.MimeType == identity.MIMEType && int64(ref.Size) == identity.Size && ref.ContentHash == identity.ContentHash {
					found = true
					break
				}
			}
			if !found {
				return false, nil
			}
			reader, _, err := blobs.OpenStream(ctx, identity.ContentHash)
			missing := errors.Is(err, os.ErrNotExist) || errors.Is(err, packstore.ErrPhysicalMissing)
			if missing {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			// OpenStream checks the content hash as it is read.
			_, readErr := io.Copy(io.Discard, reader)
			if err := errors.Join(readErr, reader.Close()); err != nil {
				return false, fmt.Errorf("read stored attachment: %w", err)
			}
		}
	}
	return true, nil
}

func (i *Importer) participantID(ctx context.Context, address, displayName string) (int64, error) {
	n := textimport.NormalizeAddress(address)
	if n.Kind == textimport.AddressPhone {
		return i.store.EnsureParticipantByPhone(ctx, n.Value, displayName, ParticipantIdentifierType)
	}
	return i.store.EnsureParticipantByIdentifierContext(ctx, ParticipantIdentifierType, n.Value, displayName)
}

func contactName(address, value string) string {
	if value == "(Unknown)" && !strings.HasPrefix(address, "unknown-call:") {
		return ""
	}
	return value
}

func (i *Importer) repairUnknownNames(ctx context.Context, sourceID int64) error {
	rows, err := i.store.SynctechMembers(ctx, sourceID)
	if err != nil {
		return err
	}
	var repairs []store.ParticipantDisplayNameRepair
	for _, row := range rows {
		if row.DisplayName == "(Unknown)" && !strings.HasPrefix(row.Address, "unknown-call:") {
			repairs = append(repairs, store.ParticipantDisplayNameRepair{ParticipantID: row.ParticipantID})
		}
	}
	if err := i.store.RepairParticipantDisplayNames(ctx, repairs); err != nil {
		return err
	}
	return i.store.SupersedeSynctechUnknownNames(ctx, sourceID)
}

func (i *Importer) titleUnnamedConversations(ctx context.Context, sourceID int64) error {
	members, err := i.store.SynctechMembers(ctx, sourceID)
	if err != nil {
		return err
	}
	for id, title := range fallbackTitles(members, canonicalAddress(i.opts.OwnerPhone)) {
		if err := i.store.SetConversationTitle(ctx, sourceID, id, title); err != nil {
			return err
		}
	}
	return nil
}

// fallbackTitles refreshes empty, placeholder, and member-based titles.
func fallbackTitles(members []store.SynctechMember, owner string) map[int64]string {
	current := make(map[int64]string)
	numbers, labels := make(map[int64][]string), make(map[int64][]string)
	for _, m := range members {
		if strings.HasPrefix(m.Address, "unknown-call:") || (m.Address == owner && m.MemberCount > 1) {
			continue
		}
		current[m.ConversationID] = m.Title
		numbers[m.ConversationID] = append(numbers[m.ConversationID], m.Address)
		labels[m.ConversationID] = append(labels[m.ConversationID], cmp.Or(m.RecordedName, m.Address))
	}
	titles := make(map[int64]string)
	for id, title := range current {
		if title == "" || title == "(Unknown)" || matchesMemberTitle(title, numbers[id], labels[id]) {
			titles[id] = strings.Join(labels[id], ", ")
		}
	}
	return titles
}

func matchesMemberTitle(title string, numbers, labels []string) bool {
	for i, number := range numbers {
		if i == len(numbers)-1 {
			return title == number || title == labels[i]
		}
		rest, ok := strings.CutPrefix(title, labels[i]+", ")
		if !ok {
			rest, ok = strings.CutPrefix(title, number+", ")
			if !ok {
				return false
			}
		}
		title = rest
	}
	return false
}

func (i *Importer) ensureConversation(ctx context.Context, sourceID int64, sourceConversationID, title string) (int64, error) {
	return i.store.EnsureConversationWithTypeContext(ctx, sourceID, sourceConversationID, "direct_chat", title)
}

func (i *Importer) mmsParticipants(ctx context.Context, mms MMS, ownerID int64) ([]int64, int64, []store.RecipientSet, error) {
	ids := []int64{ownerID}
	senderID := ownerID
	// Unsent messages belong to the owner, as in importSMS.
	fromMe := MMSFromOwner(mms.MessageBox)
	var to, cc, bcc []int64
	for _, addr := range mms.Addresses {
		if strings.TrimSpace(addr.Address) == "" || addr.Address == "insert-address-token" {
			continue
		}
		id, err := i.participantID(ctx, addr.Address, "")
		if err != nil {
			return nil, 0, nil, err
		}
		ids = append(ids, id)
		switch addr.Type {
		case MMSAddressFrom:
			if !fromMe {
				senderID = id
			}
		case MMSAddressCC:
			cc = append(cc, id)
		case MMSAddressBCC:
			bcc = append(bcc, id)
		default:
			// Older backups can omit the type or use an unknown value.
			to = append(to, id)
		}
	}
	if len(to)+len(cc)+len(bcc) == 0 {
		to = []int64{ownerID}
	}
	// Include empty roles so reimports remove stale recipients.
	recipients := append(textRecipientSets(senderID, uniqueInt64s(to)),
		store.RecipientSet{Type: "cc", ParticipantIDs: uniqueInt64s(cc)},
		store.RecipientSet{Type: "bcc", ParticipantIDs: uniqueInt64s(bcc)})
	return uniqueInt64s(ids), senderID, recipients, nil
}

func stableID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonicalAddress(address string) string {
	n := textimport.NormalizeAddress(address)
	return n.Value
}

func callParticipantAddress(call Call) string {
	number := strings.TrimSpace(call.Number)
	if number != "" && !strings.EqualFold(number, "null") {
		return number
	}
	return fmt.Sprintf("unknown-call:%d", call.Presentation)
}

// textConversationKey returns the conversation key shared by SMS and MMS so
// one-on-one threads between the same participants stay unified across both
// message types. Call logs use a different prefix so they remain separate.
func textConversationKey(participantIDs []int64) string {
	return "text:" + sortedKey(participantIDs)
}

// countImportableAttachments returns the number of MMS parts that will be
// written to disk so the parent message records the right has_attachments
// and attachment_count up front.
func countImportableAttachments(mms MMS, include bool) int {
	if !include {
		return 0
	}
	count := 0
	for _, part := range mms.Parts {
		if len(part.Data) > 0 {
			count++
		}
	}
	return count
}

func sortedKey(ids []int64) string {
	cp := append([]int64(nil), ids...)
	slices.Sort(cp)
	parts := make([]string, len(cp))
	for idx, id := range cp {
		parts[idx] = strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ",")
}

func uniqueInt64s(ids []int64) []int64 {
	seen := make(map[int64]bool, len(ids))
	var out []int64
	for _, id := range ids {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

func textRecipientSets(senderID int64, to []int64) []store.RecipientSet {
	return []store.RecipientSet{
		{Type: "from", ParticipantIDs: []int64{senderID}},
		{Type: "to", ParticipantIDs: to},
	}
}

// mmsText returns the readable MMS body. SMIL parts only lay out the
// slideshow, so they stay in the raw source but not in the body.
func mmsText(m MMS) string {
	return mmsPartsText(m, false)
}

func mmsPartsText(m MMS, includeSMIL bool) string {
	var parts []string
	for _, p := range m.Parts {
		if p.Text.Valid && (includeSMIL || !isSMIL(p.ContentType)) {
			parts = append(parts, p.Text.String)
		}
	}
	return strings.Join(parts, "\n")
}

func isSMIL(contentType string) bool {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.TrimSpace(mediaType)
	return strings.EqualFold(mediaType, "application/smil") || strings.EqualFold(mediaType, "application/smil+xml")
}

func callTypeLabel(t CallType) string {
	switch t {
	case CallIncoming:
		return "incoming"
	case CallOutgoing:
		return "outgoing"
	case CallMissed:
		return "missed"
	case CallVoicemail:
		return "voicemail"
	case CallRejected:
		return "rejected"
	case CallRefused:
		return "refused"
	default:
		return "unknown"
	}
}

func mmsAttachmentIdentity(part MMSPart, index int) store.AttachmentWrite {
	filename := part.Filename.String
	if filename == "" {
		filename = fmt.Sprintf("mms-part-%d", index)
	}
	return store.AttachmentWrite{
		Filename:      filename,
		MIMEType:      part.ContentType,
		Size:          int64(len(part.Data)),
		SourcePartKey: fmt.Sprintf("synctech:mms:%d", index),
	}
}

func (i *Importer) importMMSAttachments(ctx context.Context, sourceID int64, sourceMessageID string, mms MMS) (int, error) {
	if !i.opts.IncludeAttachments {
		return 0, nil
	}
	if strings.TrimSpace(i.opts.AttachmentsDir) == "" {
		return 0, errors.New("attachments directory is required when importing MMS attachments")
	}
	// Filter by source_id: source_message_id is unique only per source
	// (the messages table key is (source_id, source_message_id)), so two
	// SyncTech sources backing up the same conversation can produce
	// colliding hashes and would otherwise attach to the wrong row.
	var messageID int64
	if err := i.store.DB().QueryRowContext(ctx, i.store.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`), sourceID, sourceMessageID).Scan(&messageID); err != nil {
		return 0, fmt.Errorf("lookup MMS message for attachments: %w", err)
	}
	maxBytes := i.opts.MaxAttachmentBytes
	if maxBytes <= 0 {
		maxBytes = 25 << 20
	}
	count := 0
	for idx, part := range mms.Parts {
		if len(part.Data) == 0 {
			continue
		}
		if int64(len(part.Data)) > maxBytes {
			return count, fmt.Errorf("MMS attachment %d exceeds maximum size", idx)
		}
		identity := mmsAttachmentIdentity(part, idx)
		att := &mime.Attachment{
			Filename:    identity.Filename,
			ContentType: identity.MIMEType,
			Content:     part.Data,
		}
		storagePath, err := export.StoreAttachmentFile(i.opts.AttachmentsDir, att)
		if err != nil {
			return count, fmt.Errorf("store MMS attachment: %w", err)
		}
		// A missing pack can leave a stale index entry even after the loose
		// content has been restored and verified by StoreAttachmentFile.
		entry, err := i.store.GetAttachmentPackEntry(ctx, att.ContentHash)
		if err != nil {
			return count, err
		}
		if entry != nil {
			blobs, err := attachmentstore.New(packcatalog.New(i.store), i.opts.AttachmentsDir)
			if err != nil {
				return count, err
			}
			reader, _, readErr := blobs.Open(ctx, att.ContentHash)
			if readErr == nil {
				readErr = reader.Close()
			}
			closeErr := blobs.Close()
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, packstore.ErrPhysicalMissing) {
				readErr = i.store.DeletePackIndexEntryContext(ctx, att.ContentHash)
			}
			if err := errors.Join(readErr, closeErr); err != nil {
				return count, err
			}
		}
		identity.StoragePath = storagePath
		identity.ContentHash = att.ContentHash
		identity.Role = store.AttachmentRoleStandalone
		identity.RoleSource = store.AttachmentRoleSourceImporterSemantics
		if err := i.store.UpsertAttachmentRecord(ctx, messageID, identity); err != nil {
			return count, fmt.Errorf("upsert attachment: %w", err)
		}
		count++
	}
	return count, nil
}
