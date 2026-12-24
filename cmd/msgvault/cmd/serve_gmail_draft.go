package cmd

import (
	"context"
	"database/sql"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/draftlint"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	msgsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	gmailDraftStatusCreated     = "created"
	gmailDraftStatusPending     = "pending"
	gmailDraftStatusLocalFailed = "remote_accepted_local_failed"
	gmailDraftDeleteOutcome     = "deleted"
	gmailDraftAbsentOutcome     = "already_absent"
)

// authorizeGmailDraft applies the daemon-start policy snapshot. Reads from
// the archive and owner-only send-as listing do not use this write grant.
func authorizeGmailDraft(policy []config.GmailDraftSource, sourceID int64, sourceType string) error {
	return authorizeDraftPolicy("gmail", policy, sourceID, sourceType)
}

// authorizeDraftPolicy checks a [[{provider}.drafts]] opt-in for the source.
func authorizeDraftPolicy(provider string, policy []config.GmailDraftSource, sourceID int64, sourceType string) error {
	if sourceType != provider {
		return draftReplyError("draft_disabled", fmt.Errorf("source %d is a %q source, not %s", sourceID, sourceType, provider))
	}
	for _, grant := range policy {
		if grant.SourceID == sourceID && grant.Enabled {
			return nil
		}
	}
	return draftReplyError("draft_disabled", fmt.Errorf("source %d has no enabled [[%s.drafts]] grant", sourceID, provider))
}

func gmailDraftScopeGate(ctx context.Context, cfg *config.Config, source *store.Source, required ...[]string) error {
	if source == nil {
		return draftReplyError("invalid_source", errors.New("missing Gmail source"))
	}
	if cfg != nil && cfg.OAuth.ServiceAccountKeyFor(sourceOAuthApp(source)) != "" {
		return nil
	}
	manager, err := oauthManagerCache(invocationFromContext(ctx))(ctx, sourceOAuthApp(source))
	if err != nil {
		return draftReplyError("invalid_source", err)
	}
	info, err := manager.InspectToken(ctx, source.Identifier)
	if err != nil && manager.CommandTokens() {
		return err
	}
	if len(info.Scopes) == 0 {
		return nil
	}
	for _, accepted := range required {
		if !oauth.GrantCoversAnyScope(info.Scopes, accepted) {
			return draftReplyError("insufficient_scope", fmt.Errorf(
				"saved Gmail grant for %s does not cover this operation; re-authorize with add-account %s --force",
				source.Identifier, source.Identifier,
			))
		}
	}
	return nil
}

func defaultGmailDraftClientFactory(ctx context.Context, source *store.Source) (gmail.DraftAPI, error) {
	client, err := buildAPIClient(ctx, source, oauthManagerCache(invocationFromContext(ctx)), nil)
	if err != nil {
		return nil, err
	}
	draftClient, ok := client.(gmail.DraftAPI)
	if !ok {
		_ = client.Close()
		return nil, fmt.Errorf("source %d did not return a Gmail draft client", source.ID)
	}
	return draftClient, nil
}

func validateGmailSendAs(entries []gmail.SendAs, from string) (gmail.SendAs, error) {
	for _, entry := range entries {
		if store.EqualIdentifier(entry.Email, from) &&
			(entry.Primary || strings.EqualFold(entry.VerificationStatus, "accepted")) {
			return entry, nil
		}
	}
	return gmail.SendAs{}, draftReplyError("invalid_from", errors.New("--from is not a primary or accepted Gmail send-as identity"))
}

type gmailDraftReplyOutput struct {
	draftRecipientAdvisory

	Status          string `json:"status"`
	DraftID         string `json:"draft_id,omitempty"`
	Revision        int64  `json:"revision,omitzero"`
	MessageID       int64  `json:"message_id,omitzero"`
	OperationRef    string `json:"operation_ref"`
	RFC822MessageID string `json:"rfc822_message_id"`
	SourceID        int64  `json:"source_id"`
	GmailDraftID    string `json:"gmail_draft_id,omitempty"`
	GmailMessageID  string `json:"gmail_message_id,omitempty"`
	ThreadID        string `json:"thread_id,omitempty"`
}

func (a *storeAPIAdapter) runGmailReplyDraft(
	ctx context.Context,
	intent draftReplyIntent,
	target draftReplyTarget,
	reply imaplib.ReplyDraft,
	messageIDValue string,
	emit func(api.CLIRunEvent) error,
) error {
	logger := a.logger
	if logger == nil {
		logger = loggerFromContext(ctx)
	}
	execution, err := a.store.AcquireSyncExecutionContext(ctx, target.source.ID)
	if err != nil {
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			return draftReplyError("sync_active", fmt.Errorf("source %d: %w", target.source.ID, err))
		}
		return draftReplyError("sync_lock_failed", fmt.Errorf("source %d: %w", target.source.ID, err))
	}
	released := false
	defer func() {
		if !released {
			_ = execution.Release()
		}
	}()
	finish := func(refresh bool) {
		if released {
			return
		}
		released = true
		if err := execution.Release(); err != nil {
			logger.Error("release source after Gmail draft write", "source_id", target.source.ID, "error", err)
		}
		if refresh {
			evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
			defer cancelEvidence()
			a.refreshDraftCache(evidenceCtx, target.source)
		}
	}

	clientFactory := a.gmailDraftClientFactory
	if clientFactory == nil {
		clientFactory = defaultGmailDraftClientFactory
	}
	client, err := clientFactory(ctx, target.source)
	if err != nil {
		return draftReplyError("invalid_source", fmt.Errorf("build Gmail client for source %d: %w", target.source.ID, err))
	}
	defer func() { _ = client.Close() }()
	sendAs, err := client.ListSendAs(ctx)
	if err != nil {
		return draftReplyError(gmailReadErrorCode(err), err)
	}
	sender := reply.Parsed.From[0]
	entry, err := validateGmailSendAs(sendAs, sender.Email)
	if err != nil {
		return err
	}
	if sender.Name == "" {
		name := strings.TrimSpace(entry.DisplayName)
		if name == "" {
			name, err = a.store.SentDisplayName(ctx, target.source.ID, sender.Email)
			if err != nil {
				return draftReplyError("draft_read_failed", err)
			}
		}
		if err := reply.SetSenderName(name); err != nil {
			return draftReplyError("invalid_from", err)
		}
	}
	// Only a reply joins an existing thread; compose and forward start one.
	var threadID string
	if target.parent != nil && !target.forward {
		threadID = target.parent.SourceConversationID
	}
	if strings.HasPrefix(threadID, "msgvault-archive:") {
		threadID = ""
	}
	draft, err := client.CreateDraft(ctx, reply.Raw, threadID)
	if err != nil {
		return emitGmailDraftReplyFailure(emit, intent.JSON, target, messageIDValue, err)
	}
	if draft == nil {
		return emitGmailDraftReplyFailure(emit, intent.JSON, target, messageIDValue,
			&gmail.DraftWriteError{State: gmail.DraftStateRemoteUnknown, Code: "remote_unknown", Err: errors.New("gmail create returned no draft")})
	}
	receipt := store.GmailDraftReceipt{
		SourceID: target.source.ID, GmailDraftID: draft.ID,
		GmailMessageID: draft.Message.ID, ThreadID: draft.Message.ThreadID,
	}
	result := gmailDraftReplyOutput{
		Status:          gmailDraftStatusCreated,
		OperationRef:    gmailDraftOperationRef(receipt),
		RFC822MessageID: messageIDValue, SourceID: target.source.ID,
		GmailDraftID: receipt.GmailDraftID, GmailMessageID: receipt.GmailMessageID,
		ThreadID: receipt.ThreadID,
	}
	evidenceCtx, cancel := localDraftEvidenceContext(ctx)
	defer cancel()
	localDraft, err := a.store.PersistGmailDraftContext(
		evidenceCtx, receipt, gmailDraftParticipants(reply.Parsed),
		gmailDraftReplyPersistData(target, reply, receipt, messageIDValue),
	)
	if err != nil {
		result.Status = gmailDraftStatusLocalFailed
		appendDraftLint(&result.draftRecipientAdvisory, target.lint)
		_ = emitGmailDraftReplyOutput(emit, cliStreamStderr, intent.JSON, result)
		finish(true)
		return draftReplyError(gmailDraftStatusLocalFailed, err)
	}
	result.DraftID = localDraft.DraftID
	result.Revision = localDraft.Revision
	result.MessageID = localDraft.CurrentMessageID
	if intent.JSON {
		result.draftRecipientAdvisory = a.draftRecipientAdvisory(ctx, result.MessageID, result.SourceID, target.grant)
	}
	appendDraftLint(&result.draftRecipientAdvisory, target.lint)
	outputErr := emitGmailDraftReplyOutput(emit, cliStreamStdout, intent.JSON, result)
	finish(true)
	if outputErr != nil {
		return draftReplyError("output_failed", outputErr)
	}
	return nil
}

func emitGmailDraftReplyFailure(
	emit func(api.CLIRunEvent) error,
	asJSON bool,
	target draftReplyTarget,
	rfc822 string,
	err error,
) error {
	code := gmailWriteErrorCode(err)
	result := gmailDraftReplyOutput{
		Status: code, OperationRef: fmt.Sprintf("%d:gmail:unknown", target.source.ID),
		RFC822MessageID: rfc822, SourceID: target.source.ID,
	}
	_ = emitGmailDraftReplyOutput(emit, cliStreamStderr, asJSON, result)
	return draftReplyError(code, gmailWriteCause(err))
}

func emitGmailDraftReplyOutput(
	emit func(api.CLIRunEvent) error,
	stream string,
	asJSON bool,
	output gmailDraftReplyOutput,
) error {
	if emit == nil {
		return nil
	}
	if asJSON {
		data, err := jsonv2.Marshal(output)
		if err != nil {
			return err
		}
		return emit(api.CLIRunEvent{Type: stream, Data: string(data) + "\n"})
	}
	if output.Status == gmailDraftStatusCreated {
		return emit(api.CLIRunEvent{Type: stream, Data: fmt.Sprintf(
			"created Gmail draft message %d (%s), operation %s, draft %s revision %d\n",
			output.MessageID, textutil.SanitizeTerminal(output.GmailMessageID),
			textutil.SanitizeTerminal(output.OperationRef), textutil.SanitizeTerminal(output.DraftID), output.Revision,
		) + draftLintText(draftlint.Result{Warnings: output.Warnings})})
	}
	if output.RFC822MessageID != "" {
		if err := emit(api.CLIRunEvent{Type: stream, Data: fmt.Sprintf(
			"Gmail draft operation %s, RFC822 Message-ID: %s, inspect operation %s\n",
			textutil.SanitizeTerminal(output.Status),
			textutil.SanitizeTerminal(output.RFC822MessageID),
			textutil.SanitizeTerminal(output.OperationRef),
		) + draftLintText(draftlint.Result{Warnings: output.Warnings})}); err != nil {
			return err
		}
		return nil
	}
	return emit(api.CLIRunEvent{Type: stream, Data: fmt.Sprintf(
		"Gmail draft operation %s, inspect operation %s\n",
		textutil.SanitizeTerminal(output.Status), textutil.SanitizeTerminal(output.OperationRef),
	)})
}

func gmailWriteErrorCode(err error) string {
	var writeErr *gmail.DraftWriteError
	if errors.As(err, &writeErr) && writeErr.Code != "" {
		return writeErr.Code
	}
	return "provider_rejected"
}

func gmailWriteCause(err error) error {
	var writeErr *gmail.DraftWriteError
	if errors.As(err, &writeErr) && writeErr.Err != nil {
		return writeErr.Err
	}
	return err
}

func gmailReadErrorCode(err error) string {
	if _, ok := errors.AsType[*gmail.NotFoundError](err); ok {
		return "provider_absent"
	}
	if gmail.IsInsufficientScopeError(err.Error()) {
		return "insufficient_scope"
	}
	return "provider_refused"
}

func gmailDraftOperationRef(receipt store.GmailDraftReceipt) string {
	return fmt.Sprintf("%d:gmail:%s", receipt.SourceID, receipt.GmailDraftID)
}

func gmailDraftParticipants(parsed *msgmime.Message) []store.ParticipantPersistData {
	addresses := append([]msgmime.Address(nil), parsed.From...)
	addresses = append(addresses, parsed.To...)
	addresses = append(addresses, parsed.Cc...)
	addresses = append(addresses, parsed.Bcc...)
	participants := make([]store.ParticipantPersistData, len(addresses))
	for i, address := range addresses {
		participants[i] = store.ParticipantPersistData{
			EmailAddress: address.Email, DisplayName: address.Name, Domain: address.Domain,
		}
	}
	return participants
}

func gmailDraftReplyPersistData(
	target draftReplyTarget,
	reply imaplib.ReplyDraft,
	receipt store.GmailDraftReceipt,
	messageIDValue string,
) func([]int64) *store.MessagePersistData {
	var parentID int64
	if target.parent != nil && !target.forward {
		parentID = target.parent.ID
	}
	return gmailDraftMessagePersistDataWithAttachments(target.source.ID, parentID, reply.Parsed, reply.Raw, receipt, messageIDValue, target.attachmentWrites)
}

// runGmailNewDraft writes a compose or forward draft through the same Gmail
// draft lifecycle a reply uses, after the checks createDraft applies to IMAP.
func (a *storeAPIAdapter) runGmailNewDraft(
	ctx context.Context,
	target draftReplyTarget,
	draft imaplib.ReplyDraft,
	asJSON bool,
	emit func(api.CLIRunEvent) error,
) error {
	messageIDValue, err := validateComposedDraftMetadata(draft)
	if err != nil {
		return err
	}
	return a.runGmailReplyDraft(ctx, draftReplyIntent{JSON: asJSON}, target, draft, messageIDValue, emit)
}

func gmailDraftMessagePersistData(
	sourceID int64,
	replyToMessageID int64,
	parsed *msgmime.Message,
	raw []byte,
	receipt store.GmailDraftReceipt,
	rfc822 string,
) func([]int64) *store.MessagePersistData {
	return gmailDraftMessagePersistDataWithAttachments(
		sourceID, replyToMessageID, parsed, raw, receipt, rfc822, nil,
	)
}

func gmailDraftMessagePersistDataWithAttachments(
	sourceID int64,
	replyToMessageID int64,
	parsed *msgmime.Message,
	raw []byte,
	receipt store.GmailDraftReceipt,
	rfc822 string,
	attachmentWrites *[]store.AttachmentWrite,
) func([]int64) *store.MessagePersistData {
	bodyText := parsed.GetBodyText()
	return func(ids []int64) *store.MessagePersistData {
		fromCount := len(parsed.From)
		if fromCount == 0 {
			return nil
		}
		at := 0
		fromIDs := ids[at : at+fromCount]
		at += fromCount
		toIDs := ids[at : at+len(parsed.To)]
		at += len(parsed.To)
		ccIDs := ids[at : at+len(parsed.Cc)]
		at += len(parsed.Cc)
		bccIDs := ids[at : at+len(parsed.Bcc)]
		toAddresses := gmailAddressStrings(parsed.To)
		ccAddresses := gmailAddressStrings(parsed.Cc)
		bccAddresses := gmailAddressStrings(parsed.Bcc)
		fromAddresses := gmailAddressStrings(parsed.From)
		return &store.MessagePersistData{
			Message: &store.Message{
				SourceID: sourceID, SourceMessageID: receipt.GmailMessageID,
				RFC822MessageID: sql.NullString{String: rfc822, Valid: rfc822 != ""},
				MessageType:     store.MessageTypeEmail, IsFromMe: true, IdentityDerivedIsFromMe: true,
				SenderID:         sql.NullInt64{Int64: fromIDs[0], Valid: true},
				ReplyToMessageID: sql.NullInt64{Int64: replyToMessageID, Valid: replyToMessageID > 0},
				Subject:          sql.NullString{String: parsed.Subject, Valid: parsed.Subject != ""},
				Snippet:          sql.NullString{String: strings.TrimSpace(bodyText), Valid: bodyText != ""},
				SentAt:           sql.NullTime{Time: parsed.Date, Valid: !parsed.Date.IsZero()},
				InternalDate:     sql.NullTime{Time: parsed.Date, Valid: !parsed.Date.IsZero()},
				SizeEstimate:     int64(len(raw)), ArchivedAt: time.Now(),
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: receipt.ThreadID,
				ConversationType:     "email_thread", Title: parsed.Subject,
			},
			BodyText: sql.NullString{String: bodyText, Valid: true},
			BodyHTML: sql.NullString{String: parsed.BodyHTML, Valid: parsed.BodyHTML != ""},
			RawMIME:  raw, RawFormat: "mime",
			Recipients: []store.RecipientSet{
				{Type: "from", ParticipantIDs: fromIDs, EmailAddresses: fromAddresses},
				{Type: "to", ParticipantIDs: toIDs, EmailAddresses: toAddresses},
				{Type: "cc", ParticipantIDs: ccIDs, EmailAddresses: ccAddresses},
				{Type: "bcc", ParticipantIDs: bccIDs, EmailAddresses: bccAddresses},
			},
			LabelRefs:                 []store.MessageLabelRef{{SourceLabelID: "DRAFT", Info: store.LabelInfo{Name: "DRAFT", Type: "system"}}},
			MIMEAttachmentReplacement: attachmentWrites,
			FTS: &store.FTSDoc{
				Subject: parsed.Subject, Body: bodyText, FromAddr: firstGmailAddress(parsed.From),
				ToAddrs: strings.Join(toAddresses, " "), CcAddrs: strings.Join(ccAddresses, " "),
			},
		}
	}
}

func gmailDraftAttachmentWrites(cfg *config.Config, attachments []msgmime.Attachment) ([]store.AttachmentWrite, error) {
	return gmailObservedAttachmentWrites(cfg, attachments, nil)
}

func gmailObservedAttachmentWrites(
	cfg *config.Config,
	attachments []msgmime.Attachment,
	retainedRefs []store.AttachmentRef,
) ([]store.AttachmentWrite, error) {
	attachmentsDir := ""
	if cfg != nil {
		attachmentsDir = cfg.AttachmentsDir()
	}
	writes := make([]store.AttachmentWrite, 0, len(attachments))
	used := make([]bool, len(retainedRefs))
	for i := range attachments {
		part := attachments[i]
		if part.Size == 0 {
			continue
		}
		if refIndex := matchForwardAttachmentRef(part, retainedRefs, used); refIndex >= 0 {
			used[refIndex] = true
			writes = append(writes, attachmentWriteFromRef(part, retainedRefs[refIndex]))
			continue
		}
		write, err := msgsync.StoreMIMEAttachment(attachmentsDir, &part)
		if err != nil {
			return nil, fmt.Errorf("store Gmail draft attachment %q: %w", part.Filename, err)
		}
		if write.StoragePath != "" {
			writes = append(writes, write)
		}
	}
	return writes, nil
}

func (a *storeAPIAdapter) observedGmailDraftAttachmentWrites(
	ctx context.Context,
	sourceID, currentMessageID int64,
	observed *gmail.Draft,
	parsed *msgmime.Message,
) ([]store.AttachmentWrite, bool, error) {
	if len(parsed.Attachments) == 0 {
		return nil, false, nil
	}
	for i := range parsed.Attachments {
		parsed.Attachments[i].Filename = textutil.EnsureUTF8(parsed.Attachments[i].Filename)
	}
	isForward := imaplib.IsGeneratedForward(observed.Message.Raw)
	var retainedRefs []store.AttachmentRef
	if isForward {
		currentRefs, err := a.store.MessageMIMEAttachmentsContext(ctx, currentMessageID)
		if err != nil {
			return nil, false, err
		}
		for _, ref := range currentRefs {
			if isStoredAttachmentRef(ref) {
				retainedRefs = append(retainedRefs, ref)
			}
		}
		if writes, err := prepareIMAPDraftAttachmentWrites(ctx, parsed, retainedRefs); err == nil && writes != nil {
			return writes, true, nil
		}
	}
	existing, err := a.store.MessageExistsBatchContext(ctx, sourceID, []string{observed.Message.ID})
	if err != nil {
		return nil, false, err
	}
	existingID, alreadyArchived := existing[observed.Message.ID]
	if alreadyArchived && !isForward {
		return nil, false, nil
	}
	if alreadyArchived {
		existingRefs, err := a.store.MessageMIMEAttachmentsContext(ctx, existingID)
		if err != nil {
			return nil, false, err
		}
		storedExisting := make([]store.AttachmentRef, 0, len(existingRefs))
		for _, ref := range existingRefs {
			if isStoredAttachmentRef(ref) {
				storedExisting = append(storedExisting, ref)
			}
		}
		if writes, err := prepareIMAPDraftAttachmentWrites(ctx, parsed, storedExisting); err == nil && writes != nil {
			return nil, false, nil
		}
		retainedRefs = append(retainedRefs, storedExisting...)
	}
	writes, err := gmailObservedAttachmentWrites(a.config, parsed.Attachments, retainedRefs)
	if err != nil {
		return nil, false, err
	}
	return writes, true, nil
}

func gmailAddressStrings(addresses []msgmime.Address) []string {
	result := make([]string, len(addresses))
	for i, address := range addresses {
		result[i] = address.Email
	}
	return result
}

func firstGmailAddress(addresses []msgmime.Address) string {
	if len(addresses) == 0 {
		return ""
	}
	return addresses[0].Email
}

type gmailDraftLifecycleReceipt struct {
	GmailDraftID   string `json:"gmail_draft_id"`
	GmailMessageID string `json:"gmail_message_id"`
	ThreadID       string `json:"thread_id"`
}

type gmailDraftLifecycleObservation struct {
	State          string `json:"state"`
	Code           string `json:"code,omitempty"`
	GmailDraftID   string `json:"gmail_draft_id,omitempty"`
	GmailMessageID string `json:"gmail_message_id,omitempty"`
	ThreadID       string `json:"thread_id,omitempty"`
	Present        bool   `json:"present"`
}

type gmailDraftLifecycleOutput struct {
	draftEnvelope
	draftRecipientAdvisory

	Status                           string                          `json:"status"`
	Provider                         string                          `json:"provider"`
	DraftID                          string                          `json:"draft_id"`
	Revision                         int64                           `json:"revision"`
	Lifecycle                        string                          `json:"lifecycle"`
	MessageID                        int64                           `json:"message_id"`
	SourceID                         int64                           `json:"source_id"`
	Receipt                          gmailDraftLifecycleReceipt      `json:"receipt"`
	Content                          string                          `json:"content,omitempty"`
	RawMIME                          string                          `json:"raw_mime,omitempty"`
	CandidateContent                 string                          `json:"candidate_content,omitempty"`
	PendingOperation                 string                          `json:"pending_operation,omitempty"`
	PendingCode                      string                          `json:"pending_code,omitempty"`
	PendingReplacementGmailMessageID string                          `json:"pending_replacement_gmail_message_id,omitempty"`
	ProviderObservation              *gmailDraftLifecycleObservation `json:"provider_observation,omitempty"`
	Observation                      *gmailDraftLifecycleObservation `json:"observation,omitempty"`
}

func (a *storeAPIAdapter) gmailDraftLifecycleOutput(
	ctx context.Context,
	draft store.GmailDraft,
	status string,
	providerObservation *gmailDraftLifecycleObservation,
	observation *gmailDraftLifecycleObservation,
) (gmailDraftLifecycleOutput, error) {
	body, raw, err := a.store.GetMessageBodyAndRawContext(ctx, draft.CurrentMessageID)
	if err != nil {
		return gmailDraftLifecycleOutput{}, fmt.Errorf("load managed Gmail draft MIME: %w", err)
	}
	output := gmailDraftLifecycleOutputWithoutMessage(
		draft, status, providerObservation, observation,
	)
	output.Content = body
	output.RawMIME = string(raw)
	return output, nil
}

func gmailDraftLifecycleOutputWithoutMessage(
	draft store.GmailDraft,
	status string,
	providerObservation *gmailDraftLifecycleObservation,
	observation *gmailDraftLifecycleObservation,
) gmailDraftLifecycleOutput {
	lifecycle := draftLifecycleActive
	if draft.DiscardedAt != nil {
		lifecycle = "discarded"
	}
	output := gmailDraftLifecycleOutput{
		Status: status, Provider: "gmail", DraftID: draft.DraftID,
		Revision: draft.Revision, Lifecycle: lifecycle, MessageID: draft.CurrentMessageID,
		SourceID: draft.SourceID,
		Receipt: gmailDraftLifecycleReceipt{
			GmailDraftID:   draft.CurrentReceipt.GmailDraftID,
			GmailMessageID: draft.CurrentReceipt.GmailMessageID,
			ThreadID:       draft.CurrentReceipt.ThreadID,
		},
		ProviderObservation: providerObservation, Observation: observation,
	}
	if draft.Pending != nil {
		output.PendingOperation = draft.Pending.Operation
		output.PendingCode = draft.Pending.Code
		output.CandidateContent = string(draft.Pending.Raw)
		output.PendingReplacementGmailMessageID = draft.Pending.ReplacementGmailMessageID
	}
	return output
}

func (a *storeAPIAdapter) reportGmailDraftAcceptedLocalFailure(
	emit func(api.CLIRunEvent) error,
	intent draftLifecycleIntent,
	claimed store.GmailDraft,
	replacement store.GmailDraftReceipt,
	replacementRaw []byte,
	cause error,
) error {
	output := gmailDraftLifecycleOutputWithoutMessage(
		claimed,
		"accepted_local_failed",
		&gmailDraftLifecycleObservation{
			State:          "present",
			Code:           "accepted_local_failed",
			GmailDraftID:   replacement.GmailDraftID,
			GmailMessageID: replacement.GmailMessageID,
			ThreadID:       replacement.ThreadID,
			Present:        true,
		},
		nil,
	)
	output.PendingOperation = store.GmailDraftOperationEdit
	output.PendingCode = "accepted_local_failed"
	output.CandidateContent = string(replacementRaw)
	output.PendingReplacementGmailMessageID = replacement.GmailMessageID
	if claimed.Pending != nil {
		output.PendingOperation = claimed.Pending.Operation
		if len(claimed.Pending.Raw) != 0 {
			output.CandidateContent = string(claimed.Pending.Raw)
		}
	}
	if err := emitGmailDraftLifecycleOutput(emit, cliStreamStderr, intent, output); err != nil {
		return draftReplyError("accepted_local_failed", errors.Join(cause, err))
	}
	return draftReplyError("accepted_local_failed", cause)
}

func emitGmailDraftLifecycleOutput(
	emit func(api.CLIRunEvent) error,
	stream string,
	intent draftLifecycleIntent,
	output gmailDraftLifecycleOutput,
) error {
	if emit == nil {
		return nil
	}
	appendDraftLint(&output.draftRecipientAdvisory, intent.lint)
	if intent.withholdsContent(output.RawMIME, output.CandidateContent) {
		output.Content = ""
		output.RawMIME = ""
		output.CandidateContent = ""
	}
	if intent.Operation == api.CLIRunDraftGetCommand && output.RawMIME != "" {
		output.draftEnvelope = readDraftEnvelope(output.RawMIME)
	}
	if intent.JSON {
		data, err := jsonv2.Marshal(output)
		if err != nil {
			return err
		}
		return emit(api.CLIRunEvent{Type: stream, Data: string(data) + "\n"})
	}
	var data strings.Builder
	fmt.Fprintf(&data, "draft %s revision %d %s\n",
		textutil.SanitizeTerminal(output.DraftID), output.Revision,
		textutil.SanitizeTerminal(output.Lifecycle))
	fmt.Fprintf(&data, "status: %s\n", textutil.SanitizeTerminal(output.Status))
	fmt.Fprintf(&data, "receipt (revision %d): %s\n", output.Revision,
		textutil.SanitizeTerminal(formatGmailDraftLifecycleReceipt(output.Receipt)))
	output.draftEnvelope.writeText(&data)
	fmt.Fprintf(&data, "content:\n%s\n",
		strings.TrimRight(textutil.SanitizeTerminalMultiline(output.Content), "\n"))
	if output.PendingOperation != "" {
		fmt.Fprintf(&data, "pending operation: %s\n", textutil.SanitizeTerminal(output.PendingOperation))
	}
	if output.CandidateContent != "" {
		fmt.Fprintf(&data, "candidate content:\n%s\n",
			strings.TrimRight(textutil.SanitizeTerminalMultiline(output.CandidateContent), "\n"))
	}
	if output.PendingReplacementGmailMessageID != "" {
		fmt.Fprintf(&data, "pending replacement Gmail message ID: %s\n",
			textutil.SanitizeTerminal(output.PendingReplacementGmailMessageID))
	}
	if output.Status == "accepted_local_failed" && output.ProviderObservation != nil &&
		output.ProviderObservation.State == "present" && output.ProviderObservation.Present {
		fmt.Fprintf(&data, "acknowledged replacement receipt: %s\n",
			textutil.SanitizeTerminal(formatGmailDraftLifecycleObservation(*output.ProviderObservation)))
	}
	if output.Observation != nil && output.Status == gmailDraftStatusPending {
		fmt.Fprintf(&data, "old provider receipt: %s\n",
			textutil.SanitizeTerminal(formatGmailDraftLifecycleObservation(*output.Observation)))
	}
	providerOutcome := output.PendingCode
	if providerOutcome == "" {
		observations := []*gmailDraftLifecycleObservation{output.ProviderObservation, output.Observation}
		if output.Status == gmailDraftStatusPending {
			observations = []*gmailDraftLifecycleObservation{output.Observation, output.ProviderObservation}
		}
		for _, observation := range observations {
			if observation == nil {
				continue
			}
			providerOutcome = observation.Code
			if providerOutcome == "" {
				providerOutcome = observation.State
			}
			if providerOutcome != "" {
				break
			}
		}
	}
	if providerOutcome != "" {
		fmt.Fprintf(&data, "provider outcome: %s\n", textutil.SanitizeTerminal(providerOutcome))
	}
	if output.Status == gmailDraftStatusPending || output.Status == "accepted_local_failed" {
		fmt.Fprintf(&data, "retry draft-%s with --revision %d to reconcile with Gmail\n", output.PendingOperation, output.Revision)
	}
	return emit(api.CLIRunEvent{Type: stream, Data: data.String() + draftLintText(intent.lint)})
}

func formatGmailDraftLifecycleReceipt(receipt gmailDraftLifecycleReceipt) string {
	return fmt.Sprintf("gmail_draft_id=%s gmail_message_id=%s thread_id=%s",
		receipt.GmailDraftID, receipt.GmailMessageID, receipt.ThreadID)
}

func formatGmailDraftLifecycleObservation(observation gmailDraftLifecycleObservation) string {
	return fmt.Sprintf("state=%s code=%s gmail_draft_id=%s gmail_message_id=%s thread_id=%s present=%t",
		observation.State, observation.Code, observation.GmailDraftID,
		observation.GmailMessageID, observation.ThreadID, observation.Present)
}

func (a *storeAPIAdapter) loadManagedGmailDraftSource(ctx context.Context, draft store.GmailDraft) (*store.Source, error) {
	source, err := a.store.GetSourceByIDContext(ctx, draft.SourceID)
	if err != nil {
		return nil, draftReplyError("invalid_source", err)
	}
	if err := authorizeGmailDraft(a.gmailDraftPolicy, source.ID, source.SourceType); err != nil {
		return nil, err
	}
	return source, nil
}

func gmailDraftDeleteOutcomeIsConfirmed(code string) bool {
	return code == gmailDraftDeleteOutcome || code == gmailDraftAbsentOutcome
}

func gmailDraftDeleteObservation(draft store.GmailDraft, code string) *gmailDraftLifecycleObservation {
	return &gmailDraftLifecycleObservation{
		State:          "absent",
		Code:           code,
		GmailDraftID:   draft.CurrentReceipt.GmailDraftID,
		GmailMessageID: draft.CurrentReceipt.GmailMessageID,
		ThreadID:       draft.CurrentReceipt.ThreadID,
		Present:        false,
	}
}

func (a *storeAPIAdapter) emitGmailDraftPending(
	ctx context.Context,
	intent draftLifecycleIntent,
	claimed store.GmailDraft,
	providerObservation *gmailDraftLifecycleObservation,
	code string,
	emit func(api.CLIRunEvent) error,
) {
	latest := claimed
	if loaded, err := a.store.GetGmailDraftContext(ctx, claimed.DraftID); err == nil {
		latest = loaded
	}
	output, err := a.gmailDraftLifecycleOutput(ctx, latest, gmailDraftStatusPending, providerObservation, nil)
	if err != nil {
		output = gmailDraftLifecycleOutputWithoutMessage(latest, gmailDraftStatusPending, providerObservation, nil)
	}
	if output.PendingCode == "" {
		output.PendingCode = code
	}
	_ = emitGmailDraftLifecycleOutput(emit, cliStreamStderr, intent, output)
}

func (a *storeAPIAdapter) recordGmailDraftUncertainOutcome(
	ctx context.Context,
	intent draftLifecycleIntent,
	claimed store.GmailDraft,
	code string,
	providerErr error,
	emit func(api.CLIRunEvent) error,
) error {
	evidenceCtx, cancel := localDraftEvidenceContext(ctx)
	defer cancel()
	recordErr := a.store.RecordGmailDraftOutcomeContext(evidenceCtx, intent.DraftID, intent.Revision, code, "")
	a.emitGmailDraftPending(evidenceCtx, intent, claimed, nil, code, emit)
	if recordErr != nil {
		return draftReplyError("local_persistence_failed", errors.Join(gmailWriteCause(providerErr), recordErr))
	}
	return draftReplyError(code, gmailWriteCause(providerErr))
}

func (a *storeAPIAdapter) completeGmailDraftDelete(
	ctx context.Context,
	intent draftLifecycleIntent,
	claimed store.GmailDraft,
	outcomeCode string,
	finish func(),
	refresh func(),
	emit func(api.CLIRunEvent) error,
) error {
	evidenceCtx, cancel := localDraftEvidenceContext(ctx)
	defer cancel()
	observation := gmailDraftDeleteObservation(claimed, outcomeCode)
	if err := a.store.RecordGmailDraftOutcomeContext(
		evidenceCtx, intent.DraftID, intent.Revision, outcomeCode, "",
	); err != nil {
		a.emitGmailDraftPending(evidenceCtx, intent, claimed, observation, outcomeCode, emit)
		return draftReplyError("local_persistence_failed", err)
	}
	finished, err := a.store.FinishGmailDraftDeleteContext(evidenceCtx, intent.DraftID, intent.Revision)
	if err != nil {
		a.emitGmailDraftPending(evidenceCtx, intent, claimed, observation, outcomeCode, emit)
		return draftReplyError("cleanup_local_failed", err)
	}
	finish()
	defer refresh()
	status := "deleted"
	if outcomeCode == gmailDraftAbsentOutcome {
		status = gmailDraftAbsentOutcome
	}
	output, err := a.gmailDraftLifecycleOutput(evidenceCtx, finished, status, nil, observation)
	if err != nil {
		return draftReplyError("draft_read_failed", err)
	}
	return emitGmailDraftLifecycleOutput(emit, cliStreamStdout, intent, output)
}

func (a *storeAPIAdapter) retryConfirmedGmailDraftDelete(
	ctx context.Context,
	intent draftLifecycleIntent,
	draft store.GmailDraft,
	emit func(api.CLIRunEvent) error,
) error {
	logger := a.logger
	if logger == nil {
		logger = loggerFromContext(ctx)
	}
	source, err := a.loadManagedGmailDraftSource(ctx, draft)
	if err != nil {
		return err
	}
	evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
	defer cancelEvidence()
	execution, err := a.store.AcquireSyncExecutionContext(evidenceCtx, source.ID)
	if err != nil {
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			return draftReplyError("sync_active", err)
		}
		return draftReplyError("sync_lock_failed", err)
	}
	released := false
	defer func() {
		if !released {
			_ = execution.Release()
		}
	}()
	finish := func() {
		if released {
			return
		}
		released = true
		if err := execution.Release(); err != nil {
			logger.Error("release source after Gmail draft delete retry", "source_id", source.ID, "error", err)
		}
	}
	refresh := func() {
		evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
		defer cancelEvidence()
		a.refreshDraftCache(evidenceCtx, source)
	}
	finished, err := a.store.FinishGmailDraftDeleteContext(evidenceCtx, intent.DraftID, intent.Revision)
	if err != nil {
		a.emitGmailDraftPending(evidenceCtx, intent, draft, gmailDraftDeleteObservation(draft, draft.Pending.Code), draft.Pending.Code, emit)
		return draftReplyError("cleanup_local_failed", err)
	}
	finish()
	defer refresh()
	status := "deleted"
	if draft.Pending.Code == gmailDraftAbsentOutcome {
		status = gmailDraftAbsentOutcome
	}
	output, err := a.gmailDraftLifecycleOutput(
		evidenceCtx, finished, status, nil, gmailDraftDeleteObservation(draft, draft.Pending.Code),
	)
	if err != nil {
		return draftReplyError("draft_read_failed", err)
	}
	return emitGmailDraftLifecycleOutput(emit, cliStreamStdout, intent, output)
}

// runDelegatedGmailDraftLifecycle authorizes a delegated get, edit, or delete
// of a managed Gmail draft before any revision, policy, lock, or provider work.
// imapErr is the failed IMAP lookup for the same draft ID.
func (a *storeAPIAdapter) runDelegatedGmailDraftLifecycle(
	ctx context.Context,
	intent draftLifecycleIntent,
	grant *agentgrant.Grant,
	imapErr error,
	emit func(api.CLIRunEvent) error,
) error {
	if intent.Operation == api.CLIRunDraftRecoverCommand || !errors.Is(imapErr, store.ErrIMAPDraftNotFound) {
		return draftReplyNotPermitted(imapErr)
	}
	draft, err := a.store.GetGmailDraftContext(ctx, intent.DraftID)
	if err != nil {
		return draftReplyNotPermitted(err)
	}
	canReadContent, err := a.authorizeDelegatedDraftLifecycle(ctx, intent, grant, draft.SourceID, draft.CurrentMessageID)
	if err != nil {
		return err
	}
	intent.MetadataOnly = !canReadContent
	intent.WithholdVerification = !grant.HasPermission(agentgrant.PermissionVerificationRead)
	return a.runCLIGmailDraftLifecycle(ctx, intent, draft, grant, emit)
}

func (a *storeAPIAdapter) runCLIGmailDraftLifecycle(
	ctx context.Context,
	intent draftLifecycleIntent,
	draft store.GmailDraft,
	grant *agentgrant.Grant,
	emit func(api.CLIRunEvent) error,
) error {
	if intent.Operation == api.CLIRunDraftGetCommand {
		output, err := a.gmailDraftLifecycleOutput(ctx, draft, "ok", &gmailDraftLifecycleObservation{State: "not_checked", Code: "not_checked"}, nil)
		if err != nil {
			return draftReplyError("draft_read_failed", err)
		}
		if grant != nil {
			if err := a.authorizeDelegatedDraftOutput(ctx, intent, grant, draft.SourceID, output.RawMIME, output.CandidateContent); err != nil {
				return err
			}
		}
		return emitGmailDraftLifecycleOutput(emit, cliStreamStdout, intent, output)
	}
	if draft.Revision != intent.Revision {
		return draftReplyError("revision_mismatch", fmt.Errorf("expected revision %d, found %d", intent.Revision, draft.Revision))
	}
	if draft.DiscardedAt != nil {
		if intent.Operation == api.CLIRunDraftDeleteCommand {
			output, err := a.gmailDraftLifecycleOutput(ctx, draft, "already_discarded", nil, nil)
			if err != nil {
				return draftReplyError("draft_read_failed", err)
			}
			if grant != nil {
				if err := a.authorizeDelegatedDraftOutput(ctx, intent, grant, draft.SourceID, output.RawMIME, output.CandidateContent); err != nil {
					return err
				}
			}
			return emitGmailDraftLifecycleOutput(emit, cliStreamStdout, intent, output)
		}
		return draftReplyError("draft_discarded", errors.New("discarded drafts cannot be edited"))
	}
	if draft.Pending != nil && draft.Pending.Operation == store.GmailDraftOperationDelete {
		if intent.Operation != api.CLIRunDraftDeleteCommand {
			return draftReplyError("pending_operation", store.ErrGmailDraftPending)
		}
		if gmailDraftDeleteOutcomeIsConfirmed(draft.Pending.Code) {
			return a.retryConfirmedGmailDraftDelete(ctx, intent, draft, emit)
		}
	}
	source, err := a.loadManagedGmailDraftSource(ctx, draft)
	if err != nil {
		return err
	}
	if err := gmailDraftScopeGate(ctx, a.config, source, oauth.ScopesGmailDraftWrite); err != nil {
		return err
	}
	pendingEdit := draft.Pending != nil && intent.Operation == api.CLIRunDraftEditCommand
	if intent.Operation == api.CLIRunDraftEditCommand && (draft.Pending == nil || intent.ValidateOnly) {
		if draft.Pending != nil && intent.ValidateOnly {
			return draftReplyError("pending_operation", store.ErrGmailDraftPending)
		}
		currentRaw, readErr := a.store.GetMessageRawContext(ctx, draft.CurrentMessageID)
		if readErr != nil {
			return draftReplyError("draft_read_failed", readErr)
		}
		if grant != nil {
			if _, err := a.authorizeDelegatedDraftContent(ctx, intent, grant, source.ID, currentRaw); err != nil {
				return err
			}
		}
		// A generated forward keeps its forwarded parts and may have an
		// empty note, as the IMAP edit path allows.
		replacement, buildErr := imaplib.BuildIMAPDraftReplacement(currentRaw, intent.Body, time.Now(), "")
		if buildErr != nil {
			if intent.ValidateOnly {
				return draftReplyError("invalid_draft", buildErr)
			}
		} else {
			if intent.ValidateOnly {
				if _, err := a.forwardDraftAttachmentWrites(ctx, draft.CurrentMessageID, replacement); err != nil {
					return draftReplyError("invalid_draft", err)
				}
			}
			lint, done, lintErr := a.gateDraftLint(emailDraftLintInput(draftEditLintKind(replacement.Raw), intent.Body, replacement), intent.draftLintOptions, intent.JSON, emit)
			if done || lintErr != nil {
				return lintErr
			}
			intent.lint = lint
		}
	}
	logger := a.logger
	if logger == nil {
		logger = loggerFromContext(ctx)
	}
	execution, err := a.store.AcquireSyncExecutionContext(ctx, source.ID)
	if err != nil {
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			return draftReplyError("sync_active", err)
		}
		return draftReplyError("sync_lock_failed", err)
	}
	released := false
	defer func() {
		if !released {
			_ = execution.Release()
		}
	}()
	finish := func() {
		if released {
			return
		}
		released = true
		if err := execution.Release(); err != nil {
			logger.Error("release source after Gmail draft lifecycle", "source_id", source.ID, "error", err)
		}
	}
	refresh := func() {
		evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
		defer cancelEvidence()
		a.refreshDraftCache(evidenceCtx, source)
	}
	draft, err = a.store.GetGmailDraftContext(ctx, intent.DraftID)
	if err != nil {
		return draftReplyError("draft_not_found", err)
	}
	if draft.Revision != intent.Revision {
		return draftReplyError("revision_mismatch", errors.New("draft changed while acquiring source ownership"))
	}
	clientFactory := a.gmailDraftClientFactory
	if clientFactory == nil {
		clientFactory = defaultGmailDraftClientFactory
	}
	client, err := clientFactory(ctx, source)
	if err != nil {
		return draftReplyError("invalid_source", err)
	}
	defer func() { _ = client.Close() }()
	observed, err := client.GetDraft(ctx, draft.CurrentReceipt.GmailDraftID)
	evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
	defer cancelEvidence()
	if err != nil {
		if _, ok := errors.AsType[*gmail.NotFoundError](err); ok && draft.Pending != nil && intent.Operation == api.CLIRunDraftDeleteCommand {
			_, abortErr := a.store.AbortGmailDraftContext(evidenceCtx, intent.DraftID, intent.Revision)
			if abortErr != nil {
				return draftReplyError("local_persistence_failed", abortErr)
			}
		}
		if _, ok := errors.AsType[*gmail.NotFoundError](err); ok && intent.Operation == api.CLIRunDraftDeleteCommand {
			claimed, claimErr := a.store.ClaimGmailDraftContext(evidenceCtx, intent.DraftID, intent.Revision, store.GmailDraftOperationDelete, nil)
			if claimErr != nil {
				return draftReplyError("claim_failed", claimErr)
			}
			return a.completeGmailDraftDelete(ctx, intent, claimed, gmailDraftAbsentOutcome, finish, refresh, emit)
		}
		code := gmailReadErrorCode(err)
		return draftReplyError(code, err)
	}
	recovered := draft.Pending != nil && draft.Pending.Operation == store.GmailDraftOperationEdit &&
		observed.Message.ID == draft.Pending.ReplacementGmailMessageID
	if draft.Pending != nil {
		// Release the resolved claim before retrying or adopting the observation.
		// Adoption also reuses a replacement already archived by sync.
		draft, err = a.store.AbortGmailDraftContext(evidenceCtx, intent.DraftID, intent.Revision)
		if err != nil {
			return draftReplyError("local_persistence_failed", err)
		}
	}
	if observed.Message.ID != draft.CurrentReceipt.GmailMessageID {
		parsed, parseErr := msgmime.Parse(observed.Message.Raw)
		if parseErr != nil {
			return draftReplyError("changed_externally", parseErr)
		}
		if _, messageErr := a.store.GetMessageContext(evidenceCtx, draft.CurrentMessageID); messageErr != nil {
			return draftReplyError("draft_read_failed", messageErr)
		}
		replyTo, replyToErr := a.store.GetMessageReplyToMessageIDContext(evidenceCtx, draft.CurrentMessageID)
		if replyToErr != nil {
			return draftReplyError("draft_read_failed", replyToErr)
		}
		observedReceipt := store.GmailDraftReceipt{
			SourceID: source.ID, GmailDraftID: observed.ID,
			GmailMessageID: observed.Message.ID, ThreadID: observed.Message.ThreadID,
		}
		participants := gmailDraftParticipants(parsed)
		writes, replaceAttachments, attachmentErr := a.observedGmailDraftAttachmentWrites(
			evidenceCtx, source.ID, draft.CurrentMessageID, observed, parsed,
		)
		if attachmentErr != nil {
			return draftReplyError("local_persistence_failed", attachmentErr)
		}
		var attachmentWrites *[]store.AttachmentWrite
		if replaceAttachments {
			attachmentWrites = &writes
		}
		adopted, adoptErr := a.store.AdoptGmailDraftObservationContext(
			evidenceCtx, intent.DraftID, intent.Revision, observedReceipt, participants,
			gmailDraftMessagePersistDataWithAttachments(source.ID, replyTo.Int64, parsed, observed.Message.Raw, observedReceipt,
				messageRFC822ID(parsed), attachmentWrites),
		)
		if adoptErr != nil {
			return draftReplyError("local_persistence_failed", adoptErr)
		}
		finish()
		defer refresh()
		status := "changed_externally"
		matched := false
		if recovered {
			status = "recovered"
			replacement, buildErr := imaplib.BuildIMAPDraftReplacement(observed.Message.Raw, intent.Body, time.Now(), "")
			matched = intent.Operation == api.CLIRunDraftEditCommand && buildErr == nil && replacement.Parsed.BodyText == parsed.BodyText
		}
		output, outputErr := a.gmailDraftLifecycleOutput(evidenceCtx, adopted, status, &gmailDraftLifecycleObservation{
			State: "changed", Code: status, GmailDraftID: observed.ID,
			GmailMessageID: observed.Message.ID, ThreadID: observed.Message.ThreadID, Present: true,
		}, nil)
		if outputErr != nil {
			return draftReplyError("draft_read_failed", outputErr)
		}
		// A provider edit can change From. Check the exact snapshot returned.
		if grant != nil {
			if err := a.authorizeDelegatedDraftOutput(evidenceCtx, intent, grant, adopted.SourceID, output.RawMIME, output.CandidateContent); err != nil {
				return err
			}
		}
		stream := cliStreamStderr
		if matched {
			intent.lint = draftlint.Check(draftlint.Input{Kind: draftEditLintKind(observed.Message.Raw), Channel: keyEmail, Body: intent.Body})
			stream = cliStreamStdout
		}
		if err := emitGmailDraftLifecycleOutput(emit, stream, intent, output); err != nil {
			return draftReplyError("output_failed", err)
		}
		if matched {
			return nil
		}
		if recovered {
			return draftReplyError("revision_mismatch", errors.New("pending edit recovered; review the new revision before retrying"))
		}
		return draftReplyError("changed_externally", errors.New("gmail draft changed outside msgvault"))
	}
	if intent.Operation == api.CLIRunDraftEditCommand {
		currentRaw, readErr := a.store.GetMessageRawContext(ctx, draft.CurrentMessageID)
		if readErr != nil {
			return draftReplyError("draft_read_failed", readErr)
		}
		replacement, buildErr := imaplib.BuildIMAPDraftReplacement(currentRaw, intent.Body, time.Now(), "")
		if buildErr != nil {
			return draftReplyError("invalid_draft", buildErr)
		}
		if pendingEdit {
			lint, done, lintErr := a.gateDraftLint(emailDraftLintInput(draftEditLintKind(replacement.Raw), intent.Body, replacement), intent.draftLintOptions, intent.JSON, emit)
			if done || lintErr != nil {
				return lintErr
			}
			intent.lint = lint
		}
		return a.runGmailDraftEdit(ctx, intent, draft, source, client, replacement, finish, refresh, emit)
	}
	return a.runGmailDraftDelete(ctx, intent, draft, client, finish, refresh, emit)
}

func (a *storeAPIAdapter) runGmailDraftEdit(
	ctx context.Context,
	intent draftLifecycleIntent,
	draft store.GmailDraft,
	source *store.Source,
	client gmail.DraftAPI,
	replacement imaplib.ReplyDraft,
	finish func(),
	refresh func(),
	emit func(api.CLIRunEvent) error,
) error {
	// An edited forward keeps its attachments, so carry their catalog rows over.
	writes, err := a.forwardDraftAttachmentWrites(ctx, draft.CurrentMessageID, replacement)
	if err != nil {
		return draftReplyError("invalid_draft", err)
	}
	var attachmentWrites *[]store.AttachmentWrite
	if writes != nil {
		attachmentWrites = &writes
	}
	claimed, err := a.store.ClaimGmailDraftContext(ctx, intent.DraftID, intent.Revision, store.GmailDraftOperationEdit, replacement.Raw)
	if err != nil {
		return draftReplyError("claim_failed", err)
	}
	updated, err := client.UpdateDraft(ctx, draft.CurrentReceipt.GmailDraftID, replacement.Raw, draft.CurrentReceipt.ThreadID)
	if err != nil {
		evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
		defer cancelEvidence()
		code := gmailWriteErrorCode(err)
		var writeErr *gmail.DraftWriteError
		if errors.As(err, &writeErr) && writeErr.State == gmail.DraftStateRejected ||
			errors.As(err, &writeErr) && writeErr.State == gmail.DraftStateCancelled {
			active, abortErr := a.store.AbortGmailDraftContext(evidenceCtx, intent.DraftID, intent.Revision)
			if abortErr != nil {
				return draftReplyError("local_persistence_failed", abortErr)
			}
			output, outputErr := a.gmailDraftLifecycleOutput(evidenceCtx, active, code, nil, nil)
			if outputErr == nil {
				_ = emitGmailDraftLifecycleOutput(emit, cliStreamStderr, intent, output)
			}
			return draftReplyError(code, gmailWriteCause(err))
		}
		return a.recordGmailDraftUncertainOutcome(ctx, intent, claimed, code, err, emit)
	}
	if updated == nil {
		return a.recordGmailDraftUncertainOutcome(
			ctx, intent, claimed, "remote_unknown", errors.New("gmail update returned no draft"), emit,
		)
	}
	evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
	defer cancelEvidence()
	replacementReceipt := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: updated.ID,
		GmailMessageID: updated.Message.ID, ThreadID: updated.Message.ThreadID,
	}
	if err := a.store.RecordGmailDraftOutcomeContext(evidenceCtx, intent.DraftID, intent.Revision, "accepted_local_failed", updated.Message.ID); err != nil {
		return a.reportGmailDraftAcceptedLocalFailure(
			emit, intent, claimed, replacementReceipt, replacement.Raw, err,
		)
	}
	replyTo, err := a.store.GetMessageReplyToMessageIDContext(evidenceCtx, draft.CurrentMessageID)
	if err != nil {
		return a.reportGmailDraftAcceptedLocalFailure(
			emit, intent, claimed, replacementReceipt, replacement.Raw, err,
		)
	}
	published, err := a.store.PublishGmailDraftReplacementContext(
		evidenceCtx, intent.DraftID, intent.Revision, updated.Message.ID,
		gmailDraftParticipants(replacement.Parsed),
		gmailDraftMessagePersistDataWithAttachments(source.ID, replyTo.Int64, replacement.Parsed, replacement.Raw, replacementReceipt, messageRFC822ID(replacement.Parsed), attachmentWrites),
	)
	if err != nil {
		return a.reportGmailDraftAcceptedLocalFailure(
			emit, intent, claimed, replacementReceipt, replacement.Raw, err,
		)
	}
	finish()
	defer refresh()
	output, err := a.gmailDraftLifecycleOutput(evidenceCtx, published, "edited", nil, nil)
	if err != nil {
		return draftReplyError("draft_read_failed", err)
	}
	return emitGmailDraftLifecycleOutput(emit, cliStreamStdout, intent, output)
}

func (a *storeAPIAdapter) runGmailDraftDelete(
	ctx context.Context,
	intent draftLifecycleIntent,
	draft store.GmailDraft,
	client gmail.DraftAPI,
	finish func(),
	refresh func(),
	emit func(api.CLIRunEvent) error,
) error {
	claimed, err := a.store.ClaimGmailDraftContext(ctx, intent.DraftID, intent.Revision, store.GmailDraftOperationDelete, nil)
	if err != nil {
		return draftReplyError("claim_failed", err)
	}
	err = client.DeleteDraft(ctx, draft.CurrentReceipt.GmailDraftID)
	if err != nil {
		evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
		defer cancelEvidence()
		code := gmailWriteErrorCode(err)
		var writeErr *gmail.DraftWriteError
		if errors.As(err, &writeErr) && writeErr.Code == "draft_absent" {
			return a.completeGmailDraftDelete(ctx, intent, claimed, gmailDraftAbsentOutcome, finish, refresh, emit)
		}
		if errors.As(err, &writeErr) && (writeErr.State == gmail.DraftStateRejected || writeErr.State == gmail.DraftStateCancelled) {
			active, abortErr := a.store.AbortGmailDraftContext(evidenceCtx, intent.DraftID, intent.Revision)
			if abortErr != nil {
				return draftReplyError("local_persistence_failed", abortErr)
			}
			output, outputErr := a.gmailDraftLifecycleOutput(evidenceCtx, active, code, nil, nil)
			if outputErr == nil {
				_ = emitGmailDraftLifecycleOutput(emit, cliStreamStderr, intent, output)
			}
			return draftReplyError(code, gmailWriteCause(err))
		}
		return a.recordGmailDraftUncertainOutcome(ctx, intent, claimed, code, err, emit)
	}
	return a.completeGmailDraftDelete(ctx, intent, claimed, gmailDraftDeleteOutcome, finish, refresh, emit)
}

func messageRFC822ID(parsed *msgmime.Message) string {
	id := msgmime.NormalizeMessageID(parsed.MessageID)
	if id == "" {
		return ""
	}
	return "<" + id + ">"
}

func parseDraftSendAsArgs(args []string) (string, bool, error) {
	if !api.IsCLIRunDraftSendAs(args) {
		return "", false, draftReplyError("invalid_args", errors.New("expected draft-send-as"))
	}
	var account string
	jsonOutput := false
	for _, arg := range args[1:] {
		if strings.HasPrefix(arg, "--json") {
			if arg != "--json" && arg != "--json=true" {
				return "", false, draftReplyError("invalid_args", errors.New("--json accepts no value"))
			}
			jsonOutput = true
			continue
		}
		if strings.HasPrefix(arg, "--log-") || arg == "--verbose" {
			continue
		}
		if account != "" || !utf8.ValidString(arg) || strings.TrimSpace(arg) == "" || strings.ContainsAny(arg, "\x00\r\n") {
			return "", false, draftReplyError("invalid_args", errors.New("draft-send-as requires one account"))
		}
		account = arg
	}
	if account == "" {
		return "", false, draftReplyError("invalid_args", errors.New("draft-send-as requires one account"))
	}
	return account, jsonOutput, nil
}

type gmailSendAsOutput struct {
	SourceID int64            `json:"source_id"`
	Account  string           `json:"account"`
	Entries  []gmailSendAsRow `json:"send_as"`
}

type gmailSendAsRow struct {
	Email              string `json:"email"`
	DisplayName        string `json:"display_name,omitempty"`
	Primary            bool   `json:"primary"`
	Default            bool   `json:"default"`
	VerificationStatus string `json:"verification_status"`
	ConfirmedIdentity  bool   `json:"confirmed_identity"`
}

func (a *storeAPIAdapter) runCLIDraftSendAs(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	if req.Grant != nil {
		return draftReplyNotPermitted(errors.New("gmail send-as listing is owner-only"))
	}
	if len(req.Env) != 0 || req.Cwd != "" {
		return draftReplyError("invalid_args", errors.New("draft-send-as accepts no environment or working directory"))
	}
	account, jsonOutput, err := parseDraftSendAsArgs(req.Args)
	if err != nil {
		return err
	}
	source, err := sourceops.ResolveExactOneContext(ctx, a.store, sourceops.Selector{Account: account, SourceType: "gmail"})
	if err != nil {
		return draftReplyError("invalid_source", err)
	}
	if err := gmailDraftScopeGate(ctx, a.config, source, oauth.ScopesGmailSendAsList); err != nil {
		return err
	}
	clientFactory := a.gmailDraftClientFactory
	if clientFactory == nil {
		clientFactory = defaultGmailDraftClientFactory
	}
	client, err := clientFactory(ctx, source)
	if err != nil {
		return draftReplyError("invalid_source", err)
	}
	defer func() { _ = client.Close() }()
	entries, err := client.ListSendAs(ctx)
	if err != nil {
		return draftReplyError(gmailReadErrorCode(err), err)
	}
	identities, err := a.store.ListAccountIdentitiesContext(ctx, source.ID)
	if err != nil {
		return draftReplyError("invalid_from", err)
	}
	output := gmailSendAsOutput{SourceID: source.ID, Account: source.Identifier, Entries: make([]gmailSendAsRow, len(entries))}
	confirmed, _ := confirmedDraftIdentities(identities)
	for i, entry := range entries {
		_, isConfirmed := confirmed[store.NormalizeIdentifierForCompare(entry.Email)]
		output.Entries[i] = gmailSendAsRow{
			Email: entry.Email, DisplayName: entry.DisplayName, Primary: entry.Primary,
			Default: entry.Default, VerificationStatus: entry.VerificationStatus,
			ConfirmedIdentity: isConfirmed,
		}
	}
	if emit == nil {
		return nil
	}
	if jsonOutput {
		data, err := jsonv2.Marshal(output)
		if err != nil {
			return draftReplyError("output_failed", err)
		}
		return emit(api.CLIRunEvent{Type: cliStreamStdout, Data: string(data) + "\n"})
	}
	var data strings.Builder
	for _, entry := range output.Entries {
		fmt.Fprintf(&data, "%s\t%s\tprimary=%t\tdefault=%t\tverification=%s\tconfirmed=%t\n",
			textutil.SanitizeTerminal(entry.Email), textutil.SanitizeTerminal(entry.DisplayName),
			entry.Primary, entry.Default, textutil.SanitizeTerminal(entry.VerificationStatus), entry.ConfirmedIdentity)
	}
	return emit(api.CLIRunEvent{Type: cliStreamStdout, Data: data.String()})
}
