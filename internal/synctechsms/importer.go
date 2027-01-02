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
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/syncerr"
	"go.kenn.io/msgvault/internal/textimport"
)

type Importer struct {
	store        *store.Store
	opts         ImportOptions
	syncID       int64
	countedLarge map[string]bool
	// damagedWarnings holds the source IDs of messages that Sources lists for a
	// damaged attachment.
	damagedWarnings map[string]bool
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
	src, err := i.store.GetOrCreateSourceContext(ctx, SourceType, i.opts.OwnerPhone)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("get source: %w", err)
	}
	if phone, err := textimport.NormalizePhone(i.opts.OwnerPhone); err == nil && !i.opts.NoDefaultIdentity {
		identityops.ConfirmDefaultIdentity(ctx, io.Discard, i.store, src.ID, phone, phone, "phone-e164", i.logger())
	}
	syncID, err := i.store.StartSyncContext(ctx, src.ID, AdapterName)
	if err != nil {
		return ImportSummary{}, fmt.Errorf("start sync: %w", err)
	}
	scoped := *i
	scoped.syncID = syncID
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
	if err := i.store.UpdateSyncCheckpointContext(refreshCtx, syncID, &store.Checkpoint{
		MessagesProcessed: int64(summary.RecordsProcessed),
		MessagesAdded:     total,
	}); err != nil {
		_ = i.store.FailSyncContext(refreshCtx, syncID, err.Error())
		return summary, fmt.Errorf("update sync checkpoint: %w", err)
	}
	if err := i.store.RecomputeConversationStatsContext(refreshCtx, src.ID); err != nil {
		_ = i.store.FailSyncContext(refreshCtx, syncID, err.Error())
		return summary, fmt.Errorf("recompute conversation stats: %w", err)
	}
	if err := i.store.CompleteSyncContext(refreshCtx, syncID, ""); err != nil {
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
		return ImportSummary{}, &backupFileError{err}
	}
	return i.ImportFilesIntoSource(ctx, sourceID, files)
}

// ImportFilesIntoSource imports already-discovered backup files into an
// existing source without owning sync lifecycle. It reports a file it cannot
// read after importing the others.
func (i *Importer) ImportFilesIntoSource(ctx context.Context, sourceID int64, files []BackupFile) (summary ImportSummary, err error) {
	defer func() { syncerr.Recovered(recover(), &err) }()
	summary.FilesSeen = len(files)
	if i.opts.IncludeAttachments && i.opts.IncludeMMS && i.countedLarge == nil {
		i.countedLarge = make(map[string]bool)
		items, err := i.store.ListUnresolvedSyncItemErrors(ctx, sourceID)
		if err != nil {
			return summary, err
		}
		i.damagedWarnings = make(map[string]bool)
		for _, item := range items {
			if item.ErrorKind == store.SynctechAttachmentsDamaged {
				i.damagedWarnings[item.SourceMessageID] = true
			}
		}
	}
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
	batch := &recordBatch{summary: &summary, keys: make(map[string]bool)}
	var unreadable []error
	for _, file := range files {
		rc, err := file.Opener()
		if err != nil {
			unreadable = append(unreadable, fmt.Errorf("open backup file %s: %w", file.Name, err))
			continue
		}
		reader := newSurrogateReader(rc)
		var recordErr error
		readErr := parseEach(reader, func(record Record) error {
			recordErr = i.importRecord(ctx, sourceID, record, batch)
			return recordErr
		})
		summary.UnpairedSurrogates += reader.unpaired
		_ = rc.Close()
		if err := errors.Join(recordErr, batch.flush(ctx, i.store)); err != nil {
			return summary, fmt.Errorf("import backup file %s: %w", file.Name, err)
		}
		if readErr != nil {
			unreadable = append(unreadable, fmt.Errorf("import backup file %s: %w", file.Name, readErr))
			continue
		}
		summary.FilesImported++
	}
	if len(unreadable) > 0 {
		return summary, &backupFileError{errors.Join(unreadable...)}
	}
	return summary, nil
}

// backupFileError is a failure of single backup files. Other files can still
// be imported, unlike after an archive failure or a cancellation.
type backupFileError struct{ err error }

func (e *backupFileError) Error() string { return e.err.Error() }
func (e *backupFileError) Unwrap() error { return e.err }

type recordBatch struct {
	summary  *ImportSummary
	writes   []*store.MessagePersistData
	keys     map[string]bool
	rawBytes int
	added    ImportSummary
}

func (b *recordBatch) flush(ctx context.Context, st *store.Store) error {
	if len(b.writes) == 0 {
		return nil
	}
	ids, err := st.PersistMessagesContext(ctx, b.writes)
	if err != nil {
		b.writes = nil
		return err
	}
	b.summary.MessageIDs = append(b.summary.MessageIDs, ids...)
	b.summary.RecordsProcessed += len(ids)
	b.summary.SMSImported += b.added.SMSImported
	b.summary.MMSImported += b.added.MMSImported
	b.summary.CallsImported += b.added.CallsImported
	b.added, b.rawBytes = ImportSummary{}, 0
	clear(b.keys)
	clear(b.writes)
	b.writes = b.writes[:0]
	return nil
}

func (i *Importer) importRecord(ctx context.Context, sourceID int64, record Record, batch *recordBatch) error {
	var data *store.MessagePersistData
	var isNew bool
	var err error
	switch {
	case record.Kind == RecordSMS && i.opts.IncludeSMS && record.SMS != nil:
		data, isNew, err = i.importSMS(ctx, sourceID, *record.SMS, batch)
	case record.Kind == RecordMMS && i.opts.IncludeMMS && record.MMS != nil:
		data, isNew, err = i.importMMS(ctx, sourceID, *record.MMS, batch)
	case record.Kind == RecordCall && i.opts.IncludeCalls && record.Call != nil:
		data, isNew, err = i.importCall(ctx, sourceID, *record.Call, batch)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	if data == nil {
		batch.summary.RecordsProcessed++
		return nil
	}
	batch.writes = append(batch.writes, data)
	batch.keys[data.Message.SourceMessageID] = true
	if isNew {
		switch record.Kind {
		case RecordSMS:
			batch.added.SMSImported++
		case RecordMMS:
			batch.added.MMSImported++
		case RecordCall:
			batch.added.CallsImported++
		}
	}
	if data.Message.HasAttachments {
		if err := batch.flush(ctx, i.store); err != nil {
			return err
		}
		n, err := i.importMMSAttachments(ctx, sourceID, data.Message.SourceMessageID, *record.MMS)
		if err == nil {
			batch.summary.AttachmentsImported += n
		}
		return err
	}
	// Raw MMS records include media even when attachment import is off.
	batch.rawBytes += len(data.RawMIME)
	if len(batch.writes) >= 50 || batch.rawBytes >= 32<<20 {
		return batch.flush(ctx, i.store)
	}
	return nil
}

func (i *Importer) importSMS(ctx context.Context, sourceID int64, input SMS, batch *recordBatch) (*store.MessagePersistData, bool, error) {
	// A queued, outbox, and sent copy may all refer to one message.
	state := input.Type
	if smsOutgoingStage(state) > 0 {
		state = SMSTypeSent
	}
	key := smsHistoricalKey(input, state)
	if batch.keys[key] {
		if err := batch.flush(ctx, i.store); err != nil {
			return nil, false, err
		}
	}
	msgID, sms, preloaded, err := i.resolveSMSState(ctx, sourceID, input, batch)
	if err != nil {
		return nil, false, err
	}
	name := contactName(sms.Address, sms.ContactName.String)
	// A draft can have no number yet. As for MMS, the text then has only the
	// owner, and a received one has no sender.
	var remoteID int64
	if hasNumber(sms) {
		remoteID, err = i.participantID(ctx, sms.Address, name)
		if err != nil {
			return nil, false, err
		}
	} else {
		name = ""
	}
	ownerID, err := i.participantID(ctx, i.opts.OwnerPhone, "Me")
	if err != nil {
		return nil, false, err
	}
	members := []int64{ownerID}
	if remoteID != 0 {
		members = append(members, remoteID)
	}
	// Unsent texts are owner-authored and stay on the owner's side.
	fromMe := SMSFromOwner(sms.Type)
	senderID := remoteID
	recipientIDs := []int64{ownerID}
	if fromMe {
		senderID = ownerID
		recipientIDs = uniqueInt64s([]int64{remoteID})
	}
	recipients := textRecipientSets(senderID, recipientIDs)
	expected := textMessage(sourceID, msgID, "sms", senderID, fromMe, !SMSUnsent(sms.Type), sms.Timestamp, sms.Body, sms.Body, 0)
	if smsOutgoingStage(input.Type) > 0 {
		expected.IsSent.Bool = expected.IsSent.Bool || (preloaded != nil && preloaded.IsSent.Valid && preloaded.IsSent.Bool)
	}
	data, err := i.textSnapshot(expected, recipients, sms)
	if err != nil {
		return nil, false, err
	}
	unchanged, isNew, err := i.unchangedRecord(ctx, data, nil, nil, preloaded)
	if err != nil {
		return nil, isNew, err
	}
	if unchanged {
		// Archives imported before names carried their source still need
		// this source's name evidence.
		return nil, isNew, i.recordNativeContactName(ctx, sourceID, expected.ConversationID, remoteID, name)
	}
	convID, err := i.ensureConversation(ctx, sourceID, textConversationKey(members), name)
	if err != nil {
		return nil, false, err
	}
	for _, id := range members {
		if err := i.store.EnsureConversationParticipantContext(ctx, convID, id, "member"); err != nil {
			return nil, false, err
		}
	}
	expected.ConversationID = convID
	// Record the name before the message, so a cancellation after the
	// message commits cannot leave the name unrecorded.
	if err := i.recordNativeContactName(ctx, sourceID, convID, remoteID, name); err != nil {
		return nil, false, err
	}
	batch.keys[key] = true
	return data, isNew, nil
}

func (i *Importer) importMMS(ctx context.Context, sourceID int64, mms MMS, batch *recordBatch) (*store.MessagePersistData, bool, error) {
	ownerID, err := i.participantID(ctx, i.opts.OwnerPhone, "Me")
	if err != nil {
		return nil, false, err
	}
	participantIDs, senderID, recipients, err := i.mmsParticipants(ctx, mms, ownerID)
	if err != nil {
		return nil, false, err
	}
	body := mmsText(mms)
	srcIDPart := mms.MessageID.String
	if srcIDPart == "" {
		// Hash every text part, SMIL included, so MMS without m_id keep
		// the IDs earlier imports gave them.
		srcIDPart = mmsPartsText(mms, true)
	}
	msgID := stableID("mms", srcIDPart, recordTime(mms.Timestamp, mms.RawAttrs), sortedKey(participantIDs))
	var preloaded *store.StoredMessage
	if mms.MessageID.String == "" {
		msgID, preloaded, err = i.resolveMMSKey(ctx, sourceID, mms, srcIDPart, participantIDs, senderID, ownerID, batch)
		if err != nil {
			return nil, false, err
		}
	} else if batch.keys[msgID] {
		if err := batch.flush(ctx, i.store); err != nil {
			return nil, false, err
		}
	}
	attachmentCount := countImportableAttachments(mms, i.opts.IncludeAttachments)
	// Unsent messages belong to the owner, as in importSMS.
	expected := textMessage(sourceID, msgID, "mms", senderID, MMSFromOwner(mms.MessageBox), !MMSUnsent(mms.MessageBox), mms.Timestamp, body, mms.Subject.String, attachmentCount)
	data, err := i.textSnapshot(expected, recipients, mms)
	if err != nil {
		return nil, false, err
	}
	unchanged, isNew, err := i.unchangedRecord(ctx, data, &mms, nil, preloaded)
	if err != nil {
		return nil, isNew, err
	}
	if i.opts.IncludeAttachments && !i.countedLarge[msgID] && slices.ContainsFunc(mms.Parts, i.tooLarge) {
		i.countedLarge[msgID] = true
		batch.summary.AttachmentsTooLarge++
	}
	name := contactName("", mms.ContactName.String)
	kind := "direct_chat"
	if len(participantIDs) > 2 {
		kind = "group_chat"
	}
	if unchanged && kind == "group_chat" {
		return nil, isNew, i.store.SetConversationGroupChat(ctx, sourceID, expected.ConversationID)
	}
	if !unchanged {
		convID, err := i.store.EnsureConversationWithTypeContext(ctx, sourceID, textConversationKey(participantIDs), kind, name)
		if err != nil {
			return nil, false, err
		}
		for _, participantID := range participantIDs {
			if err := i.store.EnsureConversationParticipantContext(ctx, convID, participantID, "member"); err != nil {
				return nil, false, err
			}
		}
		expected.ConversationID = convID
	}
	if len(participantIDs) == 2 && name != "" {
		owner := i.canonicalAddress(i.opts.OwnerPhone)
		for _, addr := range mms.Addresses {
			address := i.canonicalAddress(addr.Address)
			if address == "" || addr.Address == "insert-address-token" || address == owner {
				continue
			}
			remoteID, err := i.participantID(ctx, addr.Address, name)
			if err != nil {
				return nil, isNew, err
			}
			if err := i.recordNativeContactName(ctx, sourceID, expected.ConversationID, remoteID, name); err != nil {
				return nil, isNew, err
			}
			break
		}
	}
	if unchanged {
		return nil, isNew, nil
	}
	return data, isNew, nil
}

// resolveMMSKey picks the source ID and archived row of an MMS without m_id.
// The sender keeps identical replies from different people apart. Earlier
// imports left it out of the key, so a row archived under that key keeps it for
// its own sender.
func (i *Importer) resolveMMSKey(ctx context.Context, sourceID int64, mms MMS, text string, participantIDs []int64, senderID, ownerID int64, batch *recordBatch) (string, *store.StoredMessage, error) {
	// Older imports used the owner when the sender was missing.
	keySender := cmp.Or(senderID, ownerID)
	senderKey := strconv.FormatInt(keySender, 10)
	ids := func(text string) []string {
		parts := []string{"mms", text, recordTime(mms.Timestamp, mms.RawAttrs), sortedKey(participantIDs)}
		return []string{stableID(parts...), stableID(append(parts, senderKey)...)}
	}
	keys := ids(text)
	if lookup := legacySurrogateText(text); lookup != text {
		keys = append(keys, ids(lookup)...)
	}
	rows, err := i.storedRows(ctx, sourceID, batch, keys, keys[2:], holdsText(func(m MMS) string { return mmsPartsText(m, true) }, legacySurrogateText(text), text))
	if err != nil {
		return "", nil, err
	}
	msgID := keys[1]
	for _, key := range keys {
		row := rows[key]
		if row.ID != 0 && (row.SenderID.Int64 == senderID || row.SenderID.Int64 == keySender) {
			msgID = key
			break
		}
	}
	row := rows[msgID]
	return msgID, &row, nil
}

func (i *Importer) importCall(ctx context.Context, sourceID int64, call Call, batch *recordBatch) (*store.MessagePersistData, bool, error) {
	remoteAddress := callParticipantAddress(call)
	msgID := stableID("call", remoteAddress, recordTime(call.Timestamp, call.RawAttrs), fmt.Sprint(call.Type), strconv.Itoa(call.DurationSeconds))
	if batch.keys[msgID] {
		if err := batch.flush(ctx, i.store); err != nil {
			return nil, false, err
		}
	}
	name := contactName(remoteAddress, call.ContactName.String)
	remoteID, err := i.participantID(ctx, remoteAddress, name)
	if err != nil {
		return nil, false, err
	}
	ownerID, err := i.participantID(ctx, i.opts.OwnerPhone, "Me")
	if err != nil {
		return nil, false, err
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
	data, err := i.textSnapshot(expected, recipients, call)
	if err != nil {
		return nil, false, err
	}
	unchanged, isNew, err := i.unchangedRecord(ctx, data, nil, &connected, nil)
	if err != nil {
		return nil, isNew, err
	}
	if unchanged {
		return nil, isNew, i.recordNativeContactName(ctx, sourceID, expected.ConversationID, remoteID, name)
	}
	convID, err := i.ensureConversation(ctx, sourceID, "calls:"+i.canonicalAddress(remoteAddress), name)
	if err != nil {
		return nil, false, err
	}
	if err := i.store.EnsureConversationParticipantContext(ctx, convID, remoteID, "member"); err != nil {
		return nil, false, err
	}
	if err := i.store.EnsureConversationParticipantContext(ctx, convID, ownerID, "member"); err != nil {
		return nil, false, err
	}
	expected.ConversationID = convID
	if err := i.recordNativeContactName(ctx, sourceID, convID, remoteID, name); err != nil {
		return nil, false, err
	}
	metadata := store.CallConnectedMetadata(connected)
	data.Metadata = &metadata
	return data, isNew, nil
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

func (i *Importer) logger() *slog.Logger {
	return cmp.Or(i.opts.Logger, slog.Default())
}

func (i *Importer) textSnapshot(msg *store.Message, recipients []store.RecipientSet, raw any) (*store.MessagePersistData, error) {
	rawJSON, err := json.Marshal(raw, json.Deterministic(true))
	if err != nil {
		return nil, fmt.Errorf("marshal raw record: %w", err)
	}
	return &store.MessagePersistData{
		Message: msg, BodyText: msg.Snippet, RawMIME: rawJSON, RawFormat: RawFormat,
		Recipients: recipients, PreserveLabels: true,
		IndexStoredFTS: true,
		OnFTSError: func(err error) error {
			i.logger().Warn("failed to update Synctech message FTS index", "source_message_id", msg.SourceMessageID, "message_type", msg.MessageType, "error", err)
			return nil
		},
	}, nil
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

func (i *Importer) unchangedRecord(ctx context.Context, data *store.MessagePersistData, mms *MMS, connected *int, preloaded *store.StoredMessage) (bool, bool, error) {
	expected, rawJSON := data.Message, data.RawMIME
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
		oldRaw, newRaw := jsontext.Value(bytes.Clone(stored.Raw)), jsontext.Value(bytes.Clone(rawJSON))
		if oldRaw.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)) == nil && newRaw.Canonicalize(jsontext.CanonicalizeRawInts(false), jsontext.CanonicalizeRawFloats(false)) == nil && bytes.Equal(oldRaw, newRaw) {
			rawJSON = stored.Raw
		}
	}
	isNew := stored.ID == 0
	if !stored.Matches(expected, rawJSON) || stored.HasAttachments != expected.HasAttachments {
		return false, isNew, nil
	}
	complete, err := i.completeRecord(ctx, stored, expected, data.Recipients, mms, connected)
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
		if i.damagedWarnings[expected.SourceMessageID] && !slices.ContainsFunc(refs, isUnavailable) {
			return false, nil // An earlier import saved the files but not that they recovered.
		}
		blobs, err := attachmentstore.New(packcatalog.New(i.store), i.opts.AttachmentsDir)
		if err != nil {
			return false, err
		}
		defer func() { _ = blobs.Close() }()
		for index, part := range mms.Parts {
			if len(part.Data) == 0 && !part.Damaged {
				continue
			}
			identity := i.mmsAttachmentIdentity(part, index)
			if part.Damaged {
				if !slices.ContainsFunc(refs, func(ref store.AttachmentRef) bool {
					return ref.SourcePartKey == identity.SourcePartKey && (ref.ContentHash != "" || isUnavailable(ref))
				}) {
					return false, nil
				}
				continue
			}
			skipped := i.tooLarge(part)
			if !skipped {
				hash := sha256.Sum256(part.Data)
				identity.ContentHash = hex.EncodeToString(hash[:])
			}
			found := false
			for _, ref := range refs {
				if ref.SourcePartKey == identity.SourcePartKey && ref.Filename == identity.Filename && ref.MimeType == identity.MIMEType && int64(ref.Size) == identity.Size && ref.ContentHash == identity.ContentHash {
					found = !skipped || (ref.State == attachmentpolicy.StateSkipped && ref.SkipReason == attachmentpolicy.SkipSizeCap)
					break
				}
			}
			if !found {
				return false, nil
			}
			if skipped {
				continue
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
	n := i.normalizeAddress(address)
	if n.Kind == textimport.AddressPhone {
		return i.store.EnsureParticipantByPhone(ctx, n.Value, displayName, ParticipantIdentifierType)
	}
	return i.store.EnsureParticipantByIdentifierContext(ctx, ParticipantIdentifierType, n.Value, displayName)
}

func (i *Importer) ownerCallingCode() string {
	return textimport.CallingCodeFromE164(i.opts.OwnerPhone)
}

func (i *Importer) normalizeAddress(address string) textimport.AddressNormalization {
	return textimport.NormalizeAddressWithCallingCode(address, i.ownerCallingCode())
}

func (i *Importer) canonicalAddress(address string) string {
	return i.normalizeAddress(address).Value
}

func contactName(address, value string) string {
	// A group of unsaved contacts is named "(Unknown), (Unknown)".
	if strings.ReplaceAll(value, "(Unknown), ", "") == "(Unknown)" && !strings.HasPrefix(address, "unknown-call:") {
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
	for id, title := range fallbackTitles(members, i.canonicalAddress(i.opts.OwnerPhone)) {
		if err := i.store.SetConversationTitle(ctx, sourceID, id, title); err != nil {
			return err
		}
	}
	return nil
}

// fallbackTitles titles empty and "(Unknown)" conversations with their
// members' numbers.
func fallbackTitles(members []store.SynctechMember, owner string) map[int64]string {
	numbers := make(map[int64][]string)
	for _, m := range members {
		if strings.HasPrefix(m.Address, "unknown-call:") || (m.Address == owner && m.MemberCount > 1) {
			continue
		}
		if contactName("", m.Title) == "" {
			numbers[m.ConversationID] = append(numbers[m.ConversationID], m.Address)
		}
	}
	titles := make(map[int64]string)
	for id, list := range numbers {
		titles[id] = strings.Join(list, ", ")
	}
	return titles
}

func (i *Importer) ensureConversation(ctx context.Context, sourceID int64, sourceConversationID, title string) (int64, error) {
	return i.store.EnsureConversationWithTypeContext(ctx, sourceID, sourceConversationID, "direct_chat", title)
}

func (i *Importer) mmsParticipants(ctx context.Context, mms MMS, ownerID int64) ([]int64, int64, []store.RecipientSet, error) {
	ids := []int64{ownerID}
	var senderID int64
	// Unsent messages belong to the owner, as in importSMS.
	fromMe := MMSFromOwner(mms.MessageBox)
	if fromMe {
		senderID = ownerID
	}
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
	if len(to)+len(cc)+len(bcc) == 0 || (!fromMe && !slices.Contains(to, ownerID) && !slices.Contains(cc, ownerID) && !slices.Contains(bcc, ownerID)) {
		to = append(to, ownerID)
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
		if len(part.Data) > 0 || part.Damaged {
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
		{Type: "from", ParticipantIDs: uniqueInt64s([]int64{senderID})},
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

func (i *Importer) mmsAttachmentIdentity(part MMSPart, index int) store.AttachmentWrite {
	key := fmt.Sprintf("synctech:mms:%d", index)
	if i.tooLarge(part) {
		key += ":skipped"
	}
	return store.AttachmentWrite{
		Filename:      cmp.Or(part.Filename.String, fmt.Sprintf("mms-part-%d", index)),
		MIMEType:      part.ContentType,
		Size:          int64(len(part.Data)),
		SourcePartKey: key,
	}
}

func (i *Importer) tooLarge(part MMSPart) bool {
	limit := i.opts.MaxAttachmentBytes
	if limit <= 0 {
		limit = DefaultMaxAttachmentBytes
	}
	return int64(len(part.Data)) > limit
}

func (i *Importer) attachmentLabel(mms MMS) string {
	owner := i.canonicalAddress(i.opts.OwnerPhone)
	sent := MMSFromOwner(mms.MessageBox)
	var numbers []string
	for _, addr := range mms.Addresses {
		if sent == (addr.Type == MMSAddressFrom) || addr.Address == "insert-address-token" {
			continue
		}
		n := i.normalizeAddress(addr.Address)
		if n.Value == "" || (sent && n.Value == owner) || slices.Contains(numbers, n.Value) {
			continue
		}
		if n.Kind == textimport.AddressPhone || strings.Trim(n.Value, "0123456789") == "" {
			numbers = append(numbers, n.Value)
		}
	}
	phones := strings.Join(numbers, ", ")
	if mms.Timestamp.IsZero() {
		return phones
	}
	date := mms.Timestamp.UTC().Format(time.DateOnly)
	if len(numbers) == 0 {
		return date
	}
	return phones + " · " + date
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
	catalog := packcatalog.New(i.store)
	refs, err := i.store.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return 0, err
	}
	stored := make(map[string]bool)
	for _, ref := range refs {
		stored[ref.SourcePartKey] = ref.ContentHash != ""
	}
	var damaged []store.AttachmentWrite
	for idx, part := range mms.Parts {
		identity := i.mmsAttachmentIdentity(part, idx)
		if part.Damaged && !stored[identity.SourcePartKey] {
			identity.Role = store.AttachmentRoleStandalone
			identity.RoleSource = store.AttachmentRoleSourceImporterSemantics
			identity.State, identity.SkipReason = attachmentpolicy.StateUnavailable, attachmentpolicy.SkipSourceUnavailable
			damaged = append(damaged, identity)
		}
	}
	kind := ""
	if slices.ContainsFunc(mms.Parts, i.tooLarge) {
		kind = store.SynctechAttachmentsTooLarge
	} else if len(damaged) > 0 {
		kind = store.SynctechAttachmentsDamaged
	}
	if kind != "" {
		if err := i.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: i.syncID, SourceMessageID: sourceMessageID, Phase: "ingest", Status: store.SyncRunItemStatusError,
			ErrorKind: kind, ErrorMessage: i.attachmentLabel(mms),
		}); err != nil {
			return 0, err
		}
		i.damagedWarnings[sourceMessageID] = kind == store.SynctechAttachmentsDamaged
	}
	// Mark these before saving other files, which can fail. The intact file has
	// the same key, so it later replaces the mark.
	for _, identity := range damaged {
		if err := i.store.UpsertAttachmentRecord(ctx, messageID, identity); err != nil {
			return 0, fmt.Errorf("mark damaged attachment: %w", err)
		}
	}
	count := 0
	for idx, part := range mms.Parts {
		if len(part.Data) == 0 {
			continue
		}
		identity := i.mmsAttachmentIdentity(part, idx)
		identity.Role = store.AttachmentRoleStandalone
		identity.RoleSource = store.AttachmentRoleSourceImporterSemantics
		if i.tooLarge(part) {
			identity.State, identity.SkipReason = attachmentpolicy.StateSkipped, attachmentpolicy.SkipSizeCap
			if err := i.store.UpsertAttachmentRecord(ctx, messageID, identity); err != nil {
				return count, fmt.Errorf("mark skipped attachment: %w", err)
			}
			continue
		}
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
		entry, err := catalog.GetAttachmentPackEntry(ctx, att.ContentHash)
		if err != nil {
			return count, err
		}
		if entry != nil {
			blobs, err := attachmentstore.New(catalog, i.opts.AttachmentsDir)
			if err != nil {
				return count, err
			}
			reader, _, readErr := blobs.Open(ctx, att.ContentHash)
			if readErr == nil {
				readErr = reader.Close()
			}
			closeErr := blobs.Close()
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, packstore.ErrPhysicalMissing) {
				readErr = catalog.DeletePackIndexEntryContext(ctx, att.ContentHash)
			}
			if err := errors.Join(readErr, closeErr); err != nil {
				return count, err
			}
		}
		identity.StoragePath = storagePath
		identity.ContentHash = att.ContentHash
		if err := i.store.UpsertAttachmentRecord(ctx, messageID, identity); err != nil {
			return count, fmt.Errorf("upsert attachment: %w", err)
		}
		count++
	}
	if kind == "" && i.damagedWarnings[sourceMessageID] {
		refs, err := i.store.MessageMIMEAttachmentsContext(ctx, messageID)
		if err != nil || slices.ContainsFunc(refs, isUnavailable) {
			return count, err
		}
		if err := i.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: i.syncID, SourceMessageID: sourceMessageID, Phase: "ingest", Status: store.SyncRunItemStatusResolved,
		}); err != nil {
			return count, err
		}
		delete(i.damagedWarnings, sourceMessageID)
	}
	return count, nil
}

func isUnavailable(ref store.AttachmentRef) bool {
	return ref.State == attachmentpolicy.StateUnavailable
}
