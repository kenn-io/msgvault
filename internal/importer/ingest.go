package importer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// IngestRawMessage parses and stores a raw MIME message into the database.
// This is the shared ingestion path for all importers (mbox, emlx, etc.).
//
// Parameters:
//   - sourceID: the source row ID
//   - identifier: the source identifier (e.g. email address), used for is_from_me
//   - attachmentsDir: directory for attachment files (empty = skip disk storage)
//   - labelIDs: label IDs to apply to the message
//   - sourceMsgID: stable dedup key for source_message_id column
//   - rawHash: sha256 hex of raw bytes, used as thread fallback
//   - raw: the raw RFC 5322 MIME bytes
//   - fallbackDate: source timestamp used when MIME headers have no plausible date
//   - log: logger (must not be nil)
func IngestRawMessage(
	ctx context.Context, st *store.Store,
	sourceID int64, identifier, attachmentsDir string,
	labelIDs []int64, sourceMsgID, rawHash string,
	raw []byte, fallbackDate time.Time,
	log *slog.Logger, rules []mime.RelayedSenderRule,
) error {
	return ingestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil, "", rules)
}

// IngestRawMessageWithSentState saves the provider’s send state with the MIME it describes.
func IngestRawMessageWithSentState(
	ctx context.Context, st *store.Store,
	sourceID int64, identifier, attachmentsDir string,
	labelIDs []int64, sourceMsgID, rawHash string,
	raw []byte, fallbackDate time.Time,
	log *slog.Logger, rules []mime.RelayedSenderRule,
	sent sql.NullBool,
) error {
	return ingestRawMessageWithCompletion(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil, "", false, false, false, rules, sent)
}

type rawMessageIngestFunc func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error

func rawMessageIngester(images *remoteimage.Fetcher, rules []mime.RelayedSenderRule) rawMessageIngestFunc {
	return func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		return ingestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, images, "", rules)
	}
}

func strictRawMessageIngester(images *remoteimage.Fetcher, addFilesOnly bool, rules []mime.RelayedSenderRule) rawMessageIngestFunc {
	return func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		return ingestRawMessageWithCompletion(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, images, "", true, true, addFilesOnly, rules, sql.NullBool{})
	}
}

type attachmentCompletionError struct{ error }

type remoteImageCompletionError struct{ error }

func (e *remoteImageCompletionError) Unwrap() error { return e.error }

// OnlyErrorsOf reports whether every leaf in err matches target.
func OnlyErrorsOf(err, target error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			if !OnlyErrorsOf(child, target) {
				return false
			}
		}
		return len(joined.Unwrap()) > 0
	}
	if wrapped := errors.Unwrap(err); wrapped != nil {
		return OnlyErrorsOf(wrapped, target)
	}
	return errors.Is(err, target)
}

// messageSenderID returns the participant saved as a message's sender.
func messageSenderID(ctx context.Context, st *store.Store, parsed *mime.Message,
	participants map[string]int64, relayType, relayValue string,
) (sql.NullInt64, error) {
	if relayType != "" {
		id, err := st.EnsureParticipantByIdentifierContext(ctx, relayType, relayValue, strings.TrimSpace(parsed.From[0].Name))
		if err != nil {
			return sql.NullInt64{}, fmt.Errorf("ensure relay author: %w", err)
		}
		return sql.NullInt64{Int64: id, Valid: true}, nil
	}
	if len(parsed.From) > 0 && parsed.From[0].Email != "" {
		if id, ok := participants[parsed.From[0].Email]; ok {
			return sql.NullInt64{Int64: id, Valid: true}, nil
		}
	}
	return sql.NullInt64{}, nil
}

// failureKind returns kind, extended with the content an earlier failure
// of the same item left missing, so the item keeps needing that content
// through later failures of other kinds. For example, an image failure
// followed by a size failure records "directory_too_large+remote_image".
func failureKind(kind, previous string) string {
	for _, need := range []string{"attachment", "remote_image"} {
		if strings.Contains(previous, need) && !strings.Contains(kind, need) {
			kind += "+" + need
		}
	}
	return kind
}

// settlesOnRetry reports whether a clean import settles an item with the
// given failure kind: missing images need image archiving and attachment
// storage, and missing attachments need attachment storage.
func settlesOnRetry(kind string, images *remoteimage.Fetcher, attachmentsDir string) bool {
	if strings.Contains(kind, "remote_image") && (images == nil || attachmentsDir == "") {
		return false
	}
	return !strings.Contains(kind, "attachment") || attachmentsDir != ""
}

func importErrorKind(prefix string, err error) string {
	_, missingImages := errors.AsType[*remoteImageCompletionError](err)
	_, missingAttachments := errors.AsType[*attachmentCompletionError](err)
	switch {
	case missingImages && missingAttachments:
		return prefix + "_attachment_remote_image"
	case missingImages:
		return prefix + "_remote_image"
	case missingAttachments:
		return prefix + "_attachment"
	}
	if prefix == "directory" {
		return "directory_ingest_error"
	}
	return prefix + "_ingest"
}

func ingestRawMessage(
	ctx context.Context, st *store.Store,
	sourceID int64, identifier, attachmentsDir string,
	labelIDs []int64, sourceMsgID, rawHash string,
	raw []byte, fallbackDate time.Time,
	log *slog.Logger, images *remoteimage.Fetcher, threadID string, rules []mime.RelayedSenderRule,
) error {
	return ingestRawMessageWithCompletion(ctx, st, sourceID, identifier, attachmentsDir, labelIDs,
		sourceMsgID, rawHash, raw, fallbackDate, log, images, threadID, false, false, false, rules, sql.NullBool{})
}

// ingestRawMessageWithCompletion reports, when strict, attachment storage and
// search-index failures as retryable errors after the raw message commits,
// and remote-image failures too when requireImages is set.
// addFilesOnly keeps saved attachment rows and adds only the files they lack.
// Other importers retain the shared path's best-effort postcommit behavior.
// Fatally malformed MIME is complete once its raw and salvaged headers are
// archived: the same bytes always fail the same way.
func ingestRawMessageWithCompletion(ctx context.Context, st *store.Store,
	sourceID int64, identifier, attachmentsDir string, labelIDs []int64,
	sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time,
	log *slog.Logger, images *remoteimage.Fetcher, threadID string, strict, requireImages, addFilesOnly bool, rules []mime.RelayedSenderRule, sent sql.NullBool,
) error {
	parsed, data, err := prepareRawMessage(ctx, st, sourceID, identifier, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, threadID, strict, rules)
	if err != nil {
		return err
	}
	data.Message.IsSent = sent
	messageID, err := st.PersistMessageContext(ctx, data)
	if err != nil {
		return err
	}
	return completeSavedMessage(ctx, st, sourceID, attachmentsDir, messageID, parsed, data.Message.Subject.String, data.BodyText.String, data.BodyHTML.String, log, images, strict, requireImages, addFilesOnly)
}

func prepareRawMessage(ctx context.Context, st *store.Store,
	sourceID int64, identifier string, labelIDs []int64,
	sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time,
	log *slog.Logger, threadID string, strict bool, rules []mime.RelayedSenderRule,
) (*mime.Message, *store.MessagePersistData, error) {
	parsed, parseErr := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	// Speculative Apple Mail batches leave warnings to individual ingestion.
	if strict && parseErr != nil {
		if log == nil {
			return nil, nil, parseErr
		}
		log.Warn("archived malformed MIME with salvaged headers", "source_msg", sourceMsgID, "error", parseErr)
	}

	subject := textutil.EnsureUTF8(parsed.Subject)
	bodyText := textutil.EnsureUTF8(parsed.GetBodyText())
	bodyHTML := textutil.EnsureUTF8(parsed.BodyHTML)

	sanitizeMessageAddresses(parsed)

	allAddresses := make(
		[]mime.Address, 0,
		len(parsed.From)+len(parsed.To)+
			len(parsed.Cc)+len(parsed.Bcc),
	)
	relayType, relayValue := mime.RelayedSender(raw, parsed.From, mime.RelayedSenderRules(rules))
	if relayType == "" {
		allAddresses = append(allAddresses, parsed.From...)
	}
	allAddresses = append(allAddresses, parsed.To...)
	allAddresses = append(allAddresses, parsed.Cc...)
	allAddresses = append(allAddresses, parsed.Bcc...)
	participantMap, err := st.EnsureParticipantsBatch(ctx, allAddresses)
	if err != nil {
		return nil, nil, fmt.Errorf("ensure participants: %w", err)
	}

	senderID, err := messageSenderID(ctx, st, parsed, participantMap, relayType, relayValue)
	if err != nil {
		return nil, nil, err
	}

	isFromMe := isOwnerAuthored(parsed, identifier)

	if threadID == "" {
		threadID = threadKey(parsed, rawHash)
	}

	convSubject := subject
	if convSubject == "" {
		convSubject = "(no subject)"
	}
	conversationID, err := st.EnsureConversation(
		ctx,
		sourceID, threadID, convSubject,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("ensure conversation: %w", err)
	}

	now := time.Now().UTC()
	resolvedDate, dateSource := mime.ResolveMessageDate(parsed.Date, parsed.ReceivedDates, fallbackDate, now)
	if !parsed.Date.IsZero() && !mime.IsPlausibleDate(parsed.Date, now) {
		if log == nil {
			return nil, nil, fmt.Errorf("implausible email Date header: %v", parsed.Date)
		}
		log.Warn("ignored implausible email Date header", "source_message_id", sourceMsgID,
			"header_date", parsed.Date.UTC(), "replacement_source", dateSource)
	}
	var sentAt sql.NullTime
	if !resolvedDate.IsZero() {
		sentAt = sql.NullTime{Time: resolvedDate, Valid: true}
	}
	var internalDate sql.NullTime
	if !fallbackDate.IsZero() {
		internalDate = sql.NullTime{Time: fallbackDate.UTC(), Valid: true}
	}

	snippet := textutil.SnippetFromBody(bodyText)
	hasAttachments := len(parsed.Attachments) > 0
	attachmentCount := len(parsed.Attachments)

	rfcID := mime.StorableMessageID(mime.NormalizeMessageID(parsed.MessageID))
	rec := &store.Message{
		ConversationID:  conversationID,
		SourceID:        sourceID,
		SourceMessageID: sourceMsgID,
		RFC822MessageID: sql.NullString{String: rfcID, Valid: rfcID != ""},
		ListID:          sql.NullString{String: parsed.ListID, Valid: parsed.ListID != ""},
		MessageType:     "email",
		SentAt:          sentAt,
		InternalDate:    internalDate,
		SenderID:        senderID,
		IsFromMe:        isFromMe,
		Subject: sql.NullString{
			String: subject, Valid: subject != "",
		},
		Snippet: sql.NullString{
			String: snippet, Valid: snippet != "",
		},
		SizeEstimate:    int64(len(raw)),
		HasAttachments:  hasAttachments,
		AttachmentCount: attachmentCount,
	}

	// Build recipient sets
	recipientSets := []store.RecipientSet{
		buildRecipientSet("from", parsed.From, participantMap),
		buildRecipientSet("to", parsed.To, participantMap),
		buildRecipientSet("cc", parsed.Cc, participantMap),
		buildRecipientSet("bcc", parsed.Bcc, participantMap),
	}
	if relayType != "" {
		recipientSets[0] = store.RelayedFromRecipient(parsed.From[0], senderID.Int64)
	}

	return parsed, &store.MessagePersistData{
		Message:    rec,
		BodyText:   sql.NullString{String: bodyText, Valid: bodyText != ""},
		BodyHTML:   sql.NullString{String: bodyHTML, Valid: bodyHTML != ""},
		RawMIME:    raw,
		Recipients: recipientSets,
		LabelIDs:   labelIDs,
	}, nil
}

// isOwnerAuthored reports whether the owner wrote the message: as its first
// author, or as its explicit Sender when the owner is also a listed author.
func isOwnerAuthored(parsed *mime.Message, identifier string) bool {
	isOwner := func(addr mime.Address) bool { return strings.EqualFold(addr.Email, identifier) }
	if len(parsed.From) > 0 && isOwner(parsed.From[0]) {
		return true
	}
	return len(parsed.Sender) == 1 && isOwner(parsed.Sender[0]) && slices.ContainsFunc(parsed.From, isOwner)
}

func sanitizeMessageAddresses(parsed *mime.Message) {
	// Sanitize address fields in place so all downstream consumers
	// (participantMap, senderID lookup, buildRecipientSet) use consistent keys.
	for _, addrs := range [][]mime.Address{
		parsed.From, parsed.To, parsed.Cc, parsed.Bcc,
	} {
		for i := range addrs {
			addrs[i].Email = textutil.SanitizeUTF8(addrs[i].Email)
			addrs[i].Name = textutil.SanitizeUTF8(addrs[i].Name)
			addrs[i].Domain = textutil.SanitizeUTF8(addrs[i].Domain)
		}
	}
}

func repairSavedMessage(ctx context.Context, st *store.Store, sourceID int64, attachmentsDir string, messageID int64, raw []byte, log *slog.Logger, images *remoteimage.Fetcher) error {
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	sanitizeMessageAddresses(parsed)
	return completeSavedMessage(ctx, st, sourceID, attachmentsDir, messageID, parsed, textutil.EnsureUTF8(parsed.Subject), textutil.EnsureUTF8(parsed.GetBodyText()), textutil.EnsureUTF8(parsed.BodyHTML), log, images, true, true, false)
}

func emailFTSDoc(parsed *mime.Message, subject, body string) *store.FTSDoc {
	return &store.FTSDoc{
		Subject: subject, Body: body,
		FromAddr: joinEmails(parsed.From), ToAddrs: joinEmails(parsed.To), CcAddrs: joinEmails(parsed.Cc),
	}
}

func isImportCancellation(ctx context.Context, err error) bool {
	return ctx.Err() == context.Canceled && OnlyErrorsOf(err, context.Canceled)
}

func warnImageFailures(ctx context.Context, log *slog.Logger, messageID int64, failures []error) {
	for _, err := range failures {
		if !isImportCancellation(ctx, err) {
			log.Warn("failed to archive remote image", "message", messageID, "error", err)
		}
	}
}

// archiveSavedImages archives a saved message's remote images and returns an
// error if trying again could save more. An image that can never be saved does
// not keep the message unfinished.
func archiveSavedImages(ctx context.Context, st *store.Store, attachmentsDir string, messageID int64, bodyHTML string, log *slog.Logger, images *remoteimage.Fetcher) error {
	result := images.Archive(ctx, st, attachmentsDir, messageID, bodyHTML)
	warnImageFailures(ctx, log, messageID, result.Errors)
	if !result.Retry {
		return nil
	}
	return &remoteImageCompletionError{fmt.Errorf("archive remote images: %w", errors.Join(result.Errors...))}
}

func completeSavedMessage(ctx context.Context, st *store.Store, sourceID int64, attachmentsDir string, messageID int64, parsed *mime.Message, subject, bodyText, bodyHTML string, log *slog.Logger, images *remoteimage.Fetcher, strict, requireImages, addFilesOnly bool) error {
	var completionErr error
	incomplete := func(err error) {
		if strict {
			completionErr = errors.Join(completionErr, err)
		}
	}
	attachmentCount := len(parsed.Attachments)
	// The message row is committed. Finish its local attachment and search
	// writes so a cancellation cannot leave it permanently incomplete.
	postCommit := context.WithoutCancel(ctx)

	// Attachments: best-effort outside the transaction (file I/O).
	// Failures are logged but don't fail the ingest — the message,
	// body, and raw MIME are already committed. The attachment count
	// correction below updates metadata to reflect what stored.
	toStore := parsed.Attachments
	if addFilesOnly && attachmentsDir != "" {
		toStore = nil
		if err := addMissingFiles(postCommit, st, attachmentsDir, messageID, parsed.Attachments); err != nil {
			incomplete(err)
			log.Warn("failed to store attachments", "message", messageID, "error", err)
		}
	}
	for i := range toStore {
		att := &toStore[i]
		if err := storeAttachment(
			postCommit,
			st, attachmentsDir, messageID, att, strict,
		); err != nil {
			incomplete(&attachmentCompletionError{fmt.Errorf("store attachment: %w", err)})
			log.Warn("failed to store attachment",
				"message", messageID,
				"filename", att.Filename,
				"error", err,
			)
		}
	}

	// Correct attachment count if disk storage filtered some out
	// A retry of an archived message also restores counts that include its
	// archived remote images.
	if attachmentsDir != "" && len(parsed.Attachments) > 0 || strict {
		var storedCount int
		if err := st.DB().QueryRowContext(
			postCommit,
			st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`),
			messageID,
		).Scan(&storedCount); err != nil {
			incomplete(fmt.Errorf("count attachments: %w", err))
			log.Warn("failed to count stored attachments",
				"message", messageID, "error", err,
			)
		} else if attachmentsDir != "" || storedCount > attachmentCount {
			if err := st.RecomputeMessageAttachmentStatsContext(postCommit, messageID); err != nil {
				incomplete(fmt.Errorf("attachment metadata: %w", err))
				log.Warn("failed to update attachment metadata",
					"message", messageID, "error", err,
				)
			}
		}
	}

	if images != nil {
		err := archiveSavedImages(ctx, st, attachmentsDir, messageID, bodyHTML, log, images)
		// Without attachment storage, images are opted out along with attachments.
		if requireImages && attachmentsDir != "" {
			incomplete(err)
		}
	}

	// FTS: best-effort outside the transaction
	if st.FTS5Available() {
		doc := emailFTSDoc(parsed, subject, bodyText)
		if err := st.UpsertFTSContext(postCommit, messageID, doc.Subject, doc.Body, doc.FromAddr, doc.ToAddrs, doc.CcAddrs); err != nil {
			incomplete(fmt.Errorf("index message: %w", err))
			log.Warn("failed to upsert FTS",
				"message", messageID, "error", err,
			)
		}
	}

	if err := st.RecordEmailHeadersContext(postCommit, sourceID, messageID, "", parsed.InReplyTo); err != nil {
		// Keep the content failures, so a cancelled import still records them.
		return errors.Join(fmt.Errorf("record email reply header: %w", err), completionErr)
	}

	if strict {
		return errors.Join(emlxRetryable(completionErr), ctx.Err())
	}
	return ctx.Err()
}

func normalizeMessageID(id string) string {
	id = strings.TrimSpace(id)
	id = strings.Trim(id, "<>")
	return textutil.SanitizeUTF8(id)
}

func threadKey(parsed *mime.Message, rawHash string) string {
	if len(parsed.References) > 0 {
		if root := normalizeMessageID(parsed.References[0]); root != "" {
			return root
		}
	}
	if irt := normalizeMessageID(parsed.InReplyTo); irt != "" {
		return irt
	}
	if mid := normalizeMessageID(parsed.MessageID); mid != "" {
		return mid
	}
	return rawHash
}

func joinEmails(addrs []mime.Address) string {
	if len(addrs) == 0 {
		return ""
	}
	emails := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Email != "" {
			emails = append(emails, a.Email)
		}
	}
	return strings.Join(emails, " ")
}

// buildRecipientSet deduplicates addresses and returns a RecipientSet
// ready for store.PersistMessage.
func buildRecipientSet(recipientType string, addresses []mime.Address, participantMap map[string]int64) store.RecipientSet {
	rs := store.RecipientSet{Type: recipientType}
	if len(addresses) == 0 {
		return rs
	}

	// The envelope email is pinned at first occurrence, matching
	// display-name dedup.
	idToName := make(map[int64]string)
	idToEmail := make(map[int64]string)
	var orderedIDs []int64

	for _, addr := range addresses {
		if addr.Email == "" {
			continue
		}
		id, ok := participantMap[addr.Email]
		if !ok {
			continue
		}
		name := textutil.EnsureUTF8(addr.Name)
		if _, seen := idToName[id]; !seen {
			orderedIDs = append(orderedIDs, id)
			idToName[id] = name
			idToEmail[id] = addr.Email
			continue
		}
		if idToName[id] == "" && name != "" {
			idToName[id] = name
		}
	}

	rs.ParticipantIDs = orderedIDs
	rs.DisplayNames = make([]string, len(orderedIDs))
	rs.EmailAddresses = make([]string, len(orderedIDs))
	for i, id := range orderedIDs {
		rs.DisplayNames[i] = idToName[id]
		rs.EmailAddresses[i] = idToEmail[id]
	}
	return rs
}

func storeAttachment(
	ctx context.Context,
	st *store.Store, attachmentsDir string,
	messageID int64, att *mime.Attachment, includeEmpty bool,
) error {
	row, err := prepareAttachment(attachmentsDir, att, includeEmpty)
	if err != nil || row == nil {
		return err
	}
	return st.UpsertAttachmentRecord(ctx, messageID, *row)
}

func prepareAttachment(attachmentsDir string, att *mime.Attachment, includeEmpty bool) (*store.AttachmentWrite, error) {
	storeFile := export.StoreAttachmentFile
	if includeEmpty && !att.IsApplePlaceholder {
		storeFile = export.StoreAttachmentFileIncludingEmpty
	}
	storagePath, err := storeFile(attachmentsDir, att)
	if err != nil || storagePath == "" {
		return nil, err
	}
	role, roleSource := store.AttachmentRoleFromMIME(
		att.Disposition, att.IsInline, att.ContentID,
	)
	return &store.AttachmentWrite{
		Filename:      att.Filename,
		MIMEType:      att.ContentType,
		StoragePath:   storagePath,
		ContentHash:   att.ContentHash,
		Size:          int64(len(att.Content)),
		Role:          role,
		RoleSource:    roleSource,
		SourcePartKey: att.PartKey,
		ContentID:     att.ContentID,
	}, nil
}

const (
	mailBatchSize  = 50
	mailBatchBytes = 32 << 20
)

// prepareMailSnapshot stages the files and includes all local completion
// writes in the message transaction. Only use it for new mail without downloads.
func prepareMailSnapshot(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger, threadID string, rules []mime.RelayedSenderRule) (*store.MessagePersistData, error) {
	parsed, data, err := prepareRawMessage(ctx, st, sourceID, identifier, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, threadID, true, rules)
	if err != nil {
		return nil, err
	}
	metadata, err := store.EmailReplyMetadata(parsed.InReplyTo)
	if err != nil {
		return nil, err
	}
	if metadata.Valid {
		data.Metadata = &metadata
	}
	data.FTS = emailFTSDoc(parsed, data.Message.Subject.String, data.BodyText.String)
	for i := range parsed.Attachments {
		row, err := prepareAttachment(attachmentsDir, &parsed.Attachments[i], true)
		if err != nil {
			return nil, err
		}
		if row != nil {
			data.Attachments = append(data.Attachments, *row)
		}
	}
	if attachmentsDir != "" && len(parsed.Attachments) > 0 && len(data.Attachments) == 0 {
		data.Message.HasAttachments = false
		data.Message.AttachmentCount = 0
	}
	return data, nil
}
