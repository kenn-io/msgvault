package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jhillyerd/enmime/v2"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/draftlint"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

var (
	errDraftReplyBodyRequired = errors.New("--body is required")
)

const (
	draftReplyStatusCreated     = "created"
	draftReplyStatusLocalFailed = "remote_accepted_local_failed"
)

type draftReplyIntent struct {
	draftLintOptions

	MessageID   int64
	From        string
	Body        string
	JSON        bool
	ReplyAll    bool
	Account     string
	SourceID    int64
	SourceIDSet bool
}

// draftReplyTarget is the archived parent message and the granted source
// mailbox that will hold the reply.
type draftReplyTarget struct {
	lint             draftlint.Result
	parent           *store.APIMessage
	parentSource     *store.Source
	source           *store.Source
	mailbox          string
	raw              []byte
	forward          bool
	attachmentWrites *[]store.AttachmentWrite
	grant            *agentgrant.Grant
}

type draftReplyOutput struct {
	draftRecipientAdvisory

	Status          string `json:"status"`
	DraftID         string `json:"draft_id,omitempty"`
	Revision        int64  `json:"revision,omitzero"`
	MessageID       int64  `json:"message_id,omitzero"`
	OperationRef    string `json:"operation_ref"`
	RFC822MessageID string `json:"rfc822_message_id"`
	SourceID        int64  `json:"source_id"`
	Mailbox         string `json:"mailbox"`
	UID             uint32 `json:"uid"`
	UIDValidity     uint32 `json:"uidvalidity"`
}

// draftReplyError pairs the fixed code a client sees with the cause the
// daemon logs. Causes must never include flag values or message content.
func draftReplyError(code string, cause error) error {
	return &api.CLIRunCodedError{Code: code, Err: cause}
}

func draftReplyNotPermitted(cause error) error {
	return draftReplyError("not_permitted", cause)
}

func invalidDraftReplyArgs(format string, args ...any) (draftReplyIntent, error) {
	return draftReplyIntent{}, draftReplyError("invalid_args", fmt.Errorf(format, args...))
}

func parseDraftReplyArgs(args []string) (draftReplyIntent, error) {
	if !api.IsCLIRunDraftReply(args) {
		return invalidDraftReplyArgs("expected %s as the first argument", api.CLIRunDraftReplyCommand)
	}
	var intent draftReplyIntent
	lintSeen := map[string]bool{}
	var positional string
	var fromSet, bodySet, jsonSet, allSet, accountSet, sourceIDSet bool
	rest := args[1:]
	for len(rest) > 0 {
		arg := rest[0]
		rest = rest[1:]
		nameValue, ok := strings.CutPrefix(arg, "--")
		if !ok {
			if positional != "" {
				return invalidDraftReplyArgs("expected exactly one message ID")
			}
			positional = arg
			continue
		}
		name, value, hasValue := strings.Cut(nameValue, "=")
		switch name {
		case draftFromFlag, "body", "account", "source-id":
			if !hasValue {
				if len(rest) == 0 {
					return invalidDraftReplyArgs("--%s requires a value", name)
				}
				value, rest = rest[0], rest[1:]
			}
			if (name == draftFromFlag && fromSet) || (name == "body" && bodySet) ||
				(name == "account" && accountSet) || (name == "source-id" && sourceIDSet) {
				return invalidDraftReplyArgs("--%s given more than once", name)
			}
			switch name {
			case draftFromFlag:
				intent.From, fromSet = value, true
			case "body":
				intent.Body, bodySet = value, true
			case "account":
				if strings.TrimSpace(value) == "" {
					return invalidDraftReplyArgs("--account must not be empty")
				}
				intent.Account, accountSet = strings.TrimSpace(value), true
			case "source-id":
				id, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				if parseErr != nil || id <= 0 {
					return invalidDraftReplyArgs("source ID must be a positive integer")
				}
				intent.SourceID, intent.SourceIDSet, sourceIDSet = id, true, true
			}
		case "all":
			if allSet || (hasValue && value != "true") {
				return invalidDraftReplyArgs("--all accepts one flag without a value")
			}
			intent.ReplyAll, allSet = true, true
		case "strict", "validate-only":
			if err := setDraftLintFlag(&intent.draftLintOptions, lintSeen, name, value, hasValue); err != nil {
				return draftReplyIntent{}, err
			}
		case "json":
			if jsonSet {
				return invalidDraftReplyArgs("--json given more than once")
			}
			if hasValue && value != "true" {
				return invalidDraftReplyArgs("--json accepts no value")
			}
			intent.JSON, jsonSet = true, true
		case "log-level", "verbose", "log-sql", "log-sql-slow-ms":
			// The client forwards root logging flags to every daemon command.
			// This route runs in-process on the daemon's logger, so the flag
			// has nothing to configure. Consume its value and move on.
			if !hasValue && name != "verbose" && name != "log-sql" && len(rest) > 0 {
				rest = rest[1:]
			}
		default:
			return invalidDraftReplyArgs("unknown flag --%s", name)
		}
	}
	if fromSet && intent.From == "" {
		return invalidDraftReplyArgs("--from must not be empty")
	}
	if !bodySet {
		return invalidDraftReplyArgs("--body is required")
	}
	id, err := strconv.ParseInt(positional, 10, 64)
	if err != nil || id <= 0 {
		return invalidDraftReplyArgs("message ID must be a positive integer")
	}
	intent.MessageID = id
	if intent.SourceIDSet && intent.Account != "" {
		return invalidDraftReplyArgs("--account and --source-id are mutually exclusive")
	}
	return intent, nil
}

func marshalDraftReplyOutput(output draftReplyOutput) []byte {
	data, err := json.Marshal(output, json.Deterministic(true))
	if err != nil {
		return []byte("{\"status\":\"output_encoding_failed\"}")
	}
	return data
}

func authorizeIMAPDraft(policy []config.IMAPDraftSource, sourceID int64, sourceType string) (string, error) {
	if sourceType != "imap" {
		return "", draftReplyError("draft_disabled", fmt.Errorf("source %d is a %q source, not imap", sourceID, sourceType))
	}
	for _, grant := range policy {
		if grant.SourceID == sourceID && grant.Enabled {
			if err := imaplib.ValidateDraftMailbox(grant.Mailbox); err != nil {
				return "", draftReplyError("invalid_mailbox", fmt.Errorf("[[imap.drafts]] grant for source %d: %w", sourceID, err))
			}
			return grant.Mailbox, nil
		}
	}
	return "", draftReplyError("draft_disabled", fmt.Errorf("source %d has no enabled [[imap.drafts]] grant", sourceID))
}

func draftSourceRef(source *store.Source) agentgrant.SourceRef {
	return agentgrant.SourceRef{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}
}

func parseDraftSender(value string) (*mail.Address, string, error) {
	addresses, err := mail.ParseAddressList(strings.TrimSpace(value))
	if err != nil || len(addresses) != 1 || addresses[0] == nil || addresses[0].Address == "" {
		return nil, "", errors.New("expected exactly one mailbox identity")
	}
	address := addresses[0]
	if !strings.Contains(address.Address, "@") || strings.ContainsAny(address.Address, "\r\n") {
		return nil, "", errors.New("mailbox identity is malformed")
	}
	return address, store.NormalizeIdentifierForCompare(address.Address), nil
}

// parseStoredMailbox parses an address stored in bare addr-spec form, where
// a local part such as "first last" has lost the quotes header syntax needs.
func parseStoredMailbox(value string) (*mail.Address, string, error) {
	// Tabs and controls can't go in a draft header and vanish from terminal output.
	if strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return nil, "", errors.New("mailbox identity is malformed")
	}
	address, key, err := parseDraftSender((&mail.Address{Address: value}).String())
	// String rewrites invalid UTF-8, which would name a different mailbox.
	if err == nil && address.Address != value {
		return nil, "", errors.New("mailbox identity is malformed")
	}
	return address, key, err
}

func confirmedDraftIdentities(identities []store.AccountIdentity) (map[string]string, []string) {
	selected := make(map[string]string, len(identities))
	all := make([]string, 0, len(identities))
	for _, identity := range identities {
		if identity.ConfirmedAt.IsZero() {
			continue
		}
		address, key, err := parseDraftSender(identity.Address)
		if err != nil {
			continue
		}
		if _, seen := selected[key]; seen {
			continue
		}
		selected[key] = address.String()
		all = append(all, address.Address)
	}
	return selected, all
}

func (a *storeAPIAdapter) selectDraftSender(
	identities []store.AccountIdentity,
	parentRecipients []store.MessageRecipient,
	requested string,
	grant *agentgrant.Grant,
	source *store.Source,
) (string, []string, error) {
	eligible, selfAddresses := confirmedDraftIdentities(identities)
	ref := draftSourceRef(source)
	if requested == "" {
		matches := make(map[string]string)
		for _, recipient := range parentRecipients {
			_, key, err := parseDraftSender(recipient.EnvelopeAddress)
			if err != nil {
				continue
			}
			if value, ok := eligible[key]; ok {
				matches[key] = value
			}
		}
		if len(matches) > 1 && grant != nil {
			for key := range matches {
				if !grant.AllowsSender(agentgrant.PermissionDraftCreate, ref, key) {
					delete(matches, key)
				}
			}
			if len(matches) == 0 {
				return "", nil, draftReplyNotPermitted(errors.New("the grant allows none of the parent's addressed identities"))
			}
		}
		if len(matches) > 1 {
			return "", nil, draftReplyError("from_ambiguous", errors.New("--from is required when the parent addresses multiple confirmed identities"))
		}
		for _, value := range matches {
			requested = value
		}
	}
	if requested != "" {
		address, key, err := parseDraftSender(requested)
		if err != nil {
			return "", nil, draftReplyError("invalid_from", err)
		}
		if _, ok := eligible[key]; !ok {
			return "", nil, draftReplyError("invalid_from", errors.New("--from is not a confirmed identity on the selected source"))
		}
		if grant != nil && !grant.AllowsSender(agentgrant.PermissionDraftCreate, ref, key) {
			return "", nil, draftReplyNotPermitted(errors.New("selected sender is not in the grant"))
		}
		return address.String(), selfAddresses, nil
	}

	candidates := make([]string, 0, len(eligible))
	for key, value := range eligible {
		if grant != nil && !grant.AllowsSender(agentgrant.PermissionDraftCreate, ref, key) {
			continue
		}
		candidates = append(candidates, value)
	}
	if len(candidates) == 0 {
		if grant != nil {
			return "", nil, draftReplyNotPermitted(errors.New("the grant has no eligible sender identity on the selected source"))
		}
		return "", nil, draftReplyError("invalid_from", errors.New("the selected source has no confirmed mailbox identity"))
	}
	if len(candidates) > 1 {
		return "", nil, draftReplyError("from_ambiguous", errors.New("--from is required when the selected source has multiple eligible identities"))
	}
	return candidates[0], selfAddresses, nil
}

// draftParentRecipients returns every address the parent was sent to, from the
// archive and from its original headers, along with the original email.
func (a *storeAPIAdapter) draftParentRecipients(ctx context.Context, parentID int64) ([]store.MessageRecipient, []byte, error) {
	var parentRecipients []store.MessageRecipient
	for _, role := range []string{"to", "cc", "bcc"} {
		recipients, err := a.store.GetMessageRecipientsContext(ctx, parentID, role)
		if err != nil {
			return nil, nil, draftReplyError("invalid_parent", fmt.Errorf("load parent %s recipients: %w", role, err))
		}
		parentRecipients = append(parentRecipients, recipients...)
	}
	raw, err := a.store.GetMessageRawContext(ctx, parentID)
	if err != nil {
		return nil, nil, draftReplyError("invalid_parent", fmt.Errorf("load raw MIME for message %d: %w", parentID, err))
	}
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, draftReplyError("invalid_parent", fmt.Errorf("read parent headers: %w", err))
	}
	for _, role := range []string{"To", "Cc"} {
		addresses, err := enmime.ParseAddressList(strings.Join(message.Header[role], ", "))
		if err != nil {
			continue
		}
		for _, address := range addresses {
			parentRecipients = append(parentRecipients, store.MessageRecipient{EnvelopeAddress: address.Address})
		}
	}
	return parentRecipients, raw, nil
}

// resolveDraftTarget authorizes the parent and destination sources before it
// reads parent recipients or original MIME, and it completes sender, policy,
// and provider configuration checks before any IMAP or Gmail write.
func (a *storeAPIAdapter) resolveDraftTarget(
	ctx context.Context,
	parentID *int64,
	account string,
	sourceID int64,
	sourceIDSet bool,
	requestedFrom string,
	grant *agentgrant.Grant,
	isReply bool,
) (draftReplyTarget, string, []string, error) {
	if grant != nil && parentID != nil {
		var release func()
		var err error
		ctx, release, err = a.store.BeginReadSnapshotContext(ctx)
		if err != nil {
			return draftReplyTarget{}, "", nil, draftReplyNotPermitted(errors.New("parent source is not available"))
		}
		defer release()
	}
	var parentSource *store.Source
	if parentID != nil {
		var err error
		parentSource, err = a.store.GetMessageSourceContext(ctx, *parentID)
		if err != nil {
			if grant != nil {
				return draftReplyTarget{}, "", nil, draftReplyNotPermitted(errors.New("parent source is not available"))
			}
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_parent", fmt.Errorf("load parent source: %w", err))
		}
		selected, err := authorizeDelegatedDraftSource(grant, parentSource)
		if err != nil {
			return draftReplyTarget{}, "", nil, err
		}
		if grant != nil {
			ctx = sourcescope.WithIncomingSenders(ctx, map[int64][]string{parentSource.ID: selected.IncomingSenderKeys})
			allowed, err := a.store.IncomingMessageAllowed(ctx, *parentID)
			if err != nil || !allowed {
				return draftReplyTarget{}, "", nil, draftReplyNotPermitted(errors.New("parent source is not available"))
			}
			if err := a.authorizeDelegatedDraftParent(ctx, grant, *parentID); err != nil {
				return draftReplyTarget{}, "", nil, err
			}
		}
	}

	var source *store.Source
	var err error
	if sourceIDSet || strings.TrimSpace(account) != "" {
		source, err = sourceops.ResolveExactOneContext(ctx, a.store, sourceops.Selector{
			Account: account, SourceID: sourceID, SourceIDSet: sourceIDSet,
		})
		if err != nil {
			if grant != nil {
				return draftReplyTarget{}, "", nil, draftReplyNotPermitted(errors.New("destination source is not available"))
			}
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_source", fmt.Errorf("resolve destination source: %w", err))
		}
	} else if parentSource != nil && (parentSource.SourceType == "imap" || parentSource.SourceType == sourceTypeGmail) {
		source = parentSource
	} else if parentSource != nil {
		return draftReplyTarget{}, "", nil, draftReplyError("invalid_source", errors.New("an offline parent requires --account or --source-id for a live destination"))
	} else {
		return draftReplyTarget{}, "", nil, draftReplyError("invalid_source", errors.New("--account or --source-id is required"))
	}

	if _, err := authorizeDelegatedDraftSource(grant, source); err != nil {
		return draftReplyTarget{}, "", nil, err
	}
	identities, err := a.store.ListAccountIdentitiesContext(ctx, source.ID)
	if err != nil {
		return draftReplyTarget{}, "", nil, draftReplyError("invalid_from", fmt.Errorf("list identities for source %d: %w", source.ID, err))
	}
	var parentRecipients []store.MessageRecipient
	var raw []byte
	if isReply && parentID != nil && requestedFrom == "" {
		parentRecipients, raw, err = a.draftParentRecipients(ctx, *parentID)
		if err != nil {
			return draftReplyTarget{}, "", nil, err
		}
	}
	from, selfAddresses, err := a.selectDraftSender(identities, parentRecipients, requestedFrom, grant, source)
	if err != nil {
		return draftReplyTarget{}, "", nil, err
	}
	// Mail sent from the parent's account is also mine.
	if parentSource != nil && parentSource.ID != source.ID {
		own, err := a.store.ListAccountIdentitiesContext(ctx, parentSource.ID)
		if err != nil {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_from", fmt.Errorf("list identities for source %d: %w", parentSource.ID, err))
		}
		_, addresses := confirmedDraftIdentities(own)
		selfAddresses = append(selfAddresses, addresses...)
	}
	var mailbox string
	switch source.SourceType {
	case "imap":
		mailbox, err = authorizeIMAPDraft(a.draftPolicy, source.ID, source.SourceType)
		if err != nil {
			return draftReplyTarget{}, "", nil, err
		}
		if !source.SyncConfig.Valid {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_source", fmt.Errorf("source %d has no sync config", source.ID))
		}
		imapConfig, err := imaplib.ConfigFromJSON(source.SyncConfig.String)
		if err != nil {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_source", fmt.Errorf("source %d sync config: %w", source.ID, err))
		}
		if imapConfig.Identifier() != source.Identifier {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_source", fmt.Errorf("source %d sync config identifier does not match the source", source.ID))
		}
		sender, _, err := parseDraftSender(from)
		if err != nil {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_from", err)
		}
		if sender.Name == "" {
			sender.Name, err = sentDisplayName(ctx, a.store, source.ID, sender.Address)
			if err != nil {
				return draftReplyTarget{}, "", nil, draftReplyError("draft_read_failed", err)
			}
			from = sender.String()
		}
	case sourceTypeGmail:
		// A reply joins the parent's Gmail thread, so it must stay on the parent's
		// source. Compose has no parent, and a forward starts a new thread.
		if isReply && parentSource != nil && parentSource.ID != source.ID {
			return draftReplyTarget{}, "", nil, draftReplyError("draft_disabled", errors.New("gmail draft replies must use the parent source"))
		}
		if err := authorizeGmailDraft(a.gmailDraftPolicy, source.ID, source.SourceType); err != nil {
			return draftReplyTarget{}, "", nil, err
		}
		// Replies, new messages and forwards check saved permissions before
		// validation, so a preview fails the way a save would.
		if err := gmailDraftScopeGate(ctx, a.config, source, oauth.ScopesGmailDraftWrite, oauth.ScopesGmailSendAsList); err != nil {
			return draftReplyTarget{}, "", nil, err
		}
	default:
		return draftReplyTarget{}, "", nil, draftReplyError("draft_disabled", fmt.Errorf("source %d is a %q source", source.ID, source.SourceType))
	}

	target := draftReplyTarget{parentSource: parentSource, source: source, mailbox: mailbox, grant: grant}
	if parentID != nil {
		parent, err := a.store.GetMessageContext(ctx, *parentID)
		if err != nil {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_parent", fmt.Errorf("load message %d: %w", *parentID, err))
		}
		if !store.IsEmailMessageType(parent.MessageType) {
			return draftReplyTarget{}, "", nil, draftReplyError("invalid_parent", errors.New("parent message is not an email"))
		}
		if raw == nil {
			raw, err = a.store.GetMessageRawContext(ctx, parent.ID)
			if err != nil {
				return draftReplyTarget{}, "", nil, draftReplyError("invalid_parent", fmt.Errorf("load raw MIME for message %d: %w", parent.ID, err))
			}
		}
		target.parent, target.raw = parent, raw
	}
	return target, from, selfAddresses, nil
}

func (a *storeAPIAdapter) runCLIReplyDraft(
	ctx context.Context,
	req api.CLIRunRequest,
	emit func(api.CLIRunEvent) error,
) error {
	if len(req.Env) != 0 || req.Cwd != "" {
		return draftReplyError("invalid_args", errors.New("draft-reply accepts no environment or working directory"))
	}
	intent, err := parseDraftReplyArgs(req.Args)
	if err != nil {
		return err
	}
	target, from, selfAddresses, err := a.resolveDraftTarget(
		ctx, &intent.MessageID, intent.Account, intent.SourceID, intent.SourceIDSet,
		intent.From, req.Grant, true,
	)
	if err != nil {
		return err
	}
	reply, err := imaplib.BuildReplyWithOptions(target.raw, from, intent.Body, imaplib.ReplyOptions{
		ReplyAll: intent.ReplyAll, SelfAddresses: selfAddresses, Sent: a.store.MessageSentConfirmed(ctx, target.parent.ID),
	}, time.Now(), "")
	if err != nil {
		return draftReplyError("invalid_reply_metadata", err)
	}
	messageIDValue, err := validateComposedDraftMetadata(reply)
	if err != nil {
		return err
	}
	lint, done, err := a.gateDraftLint(emailDraftLintInput("reply", intent.Body, reply), intent.draftLintOptions, intent.JSON, emit)
	if done || err != nil {
		return err
	}
	target.lint = lint
	if target.source.SourceType == sourceTypeGmail {
		return a.runGmailReplyDraft(ctx, intent, target, reply, messageIDValue, emit)
	}
	return a.createDraft(ctx, target, reply, intent.JSON, emit)
}

// refreshDraftCache runs the daemon's best-effort analytics rebuild once the
// draft is durable, so aggregate views include it before the next sync. A
// failure is logged and never changes the result the client already received.
func (a *storeAPIAdapter) refreshDraftCache(ctx context.Context, source *store.Source) {
	if a.draftCacheRefresh == nil {
		return
	}
	if err := a.draftCacheRefresh(ctx, source.Identifier); err != nil {
		if errors.Is(err, context.Canceled) {
			return
		}
		if a.logger != nil {
			a.logger.Error("draft analytics cache refresh failed", "source_id", source.ID, "error", err)
		}
	}
}

// authorizeDelegatedDraftSource returns the granted source for a draft. The
// owner path has no grant. Check source scope before disclosing draft policy.
func authorizeDelegatedDraftSource(grant *agentgrant.Grant, source *store.Source) (agentgrant.SourceRef, error) {
	if grant == nil {
		return agentgrant.SourceRef{}, nil
	}
	selected, ok := grant.MatchingSource(draftSourceRef(source))
	if !ok || !grant.HasPermission(agentgrant.PermissionDraftCreate) {
		return agentgrant.SourceRef{}, draftReplyNotPermitted(fmt.Errorf("source %d is not in grant %s", source.ID, grant.ID))
	}
	return selected, nil
}

// authorizeDelegatedDraftParent checks that the agent may read the message it
// replies to, because the reply shows it the recipients and the subject.
func (a *storeAPIAdapter) authorizeDelegatedDraftParent(ctx context.Context, grant *agentgrant.Grant, parentID int64) error {
	if !grant.HasPermission(agentgrant.PermissionMessageRead) {
		return draftReplyNotPermitted(errors.New("a reply shows the recipients and subject of the message, which needs message.read"))
	}
	if grant.HasPermission(agentgrant.PermissionVerificationRead) {
		return nil
	}
	parent := []store.APIMessage{{ID: parentID}}
	if err := a.store.PopulateMessageBodiesContext(ctx, parent); err != nil {
		return draftReplyNotPermitted(errors.New("parent content classification is unavailable"))
	}
	if parent[0].BodyText == "" && parent[0].BodyHTML == "" {
		// Reading the message would take the body from the original email.
		raw, err := a.store.GetMessageRawContext(ctx, parentID)
		if err == nil {
			var parsed *mime.Message
			if parsed, err = mime.Parse(raw); err == nil {
				parent[0].BodyText, parent[0].BodyHTML = parsed.BodyText, parsed.BodyHTML
			}
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return draftReplyNotPermitted(errors.New("parent content classification is unavailable"))
		}
	}
	if store.HasVerificationContent(parent[0]) {
		return draftReplyNotPermitted(errors.New("the message has verification content, which needs verification.read"))
	}
	return nil
}

func validateComposedDraftMetadata(draft imaplib.ReplyDraft) (string, error) {
	if draft.Parsed == nil || len(draft.Parsed.From) != 1 || len(draft.Parsed.To)+len(draft.Parsed.Cc)+len(draft.Parsed.Bcc) == 0 {
		return "", draftReplyError("invalid_reply_metadata", errors.New("draft needs one From and at least one recipient"))
	}
	messageIDValue := mime.NormalizeMessageID(draft.Parsed.MessageID)
	if messageIDValue == "" {
		return "", draftReplyError("invalid_reply_metadata", errors.New("composed draft has no usable Message-ID"))
	}
	return "<" + messageIDValue + ">", nil
}

func (a *storeAPIAdapter) createDraft(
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

	// Hold the source's sync lock from APPEND through local publication so a
	// concurrent sync cannot reconcile a stale mailbox snapshot over the draft.
	execution, err := a.store.AcquireSyncExecutionContext(ctx, target.source.ID)
	if err != nil {
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			return draftReplyError("sync_active", fmt.Errorf("source %d: %w", target.source.ID, err))
		}
		return draftReplyError("sync_lock_failed", fmt.Errorf("source %d: %w", target.source.ID, err))
	}
	defer func() { _ = execution.Release() }()

	clientFactory := a.draftClientFactory
	if clientFactory == nil {
		clientFactory = defaultDraftClientFactory
	}
	client, err := clientFactory(ctx, target.source)
	if err != nil {
		return draftReplyError("invalid_source", fmt.Errorf("build IMAP client for source %d: %w", target.source.ID, err))
	}
	defer func() { _ = client.Close() }()
	receipt, err := a.appendDraftReplyWithClient(ctx, client, target, draft.Raw, emit)
	if err != nil {
		return err
	}
	receiptModel := store.IMAPDraftReceipt{
		SourceID: target.source.ID, Mailbox: target.mailbox,
		UIDValidity: receipt.UIDValidity, UID: receipt.UID,
	}
	result := draftReplyOutput{
		Status:          draftReplyStatusCreated,
		OperationRef:    draftOperationRef(receiptModel),
		RFC822MessageID: messageIDValue,
		SourceID:        target.source.ID,
		Mailbox:         target.mailbox,
		UID:             receipt.UID,
		UIDValidity:     receipt.UIDValidity,
	}
	evidenceCtx, cancelEvidence := localDraftEvidenceContext(ctx)
	defer cancelEvidence()
	draftRecord, err := a.store.PersistIMAPDraftContext(evidenceCtx, receiptModel, draftReplyParticipants(draft.Parsed), func(ids []int64) *store.MessagePersistData {
		return draftReplyPersistData(target, draft, receiptModel, messageIDValue, ids)
	})
	if err != nil {
		result.Status = draftReplyStatusLocalFailed
		appendDraftLint(&result.draftRecipientAdvisory, target.lint)
		_ = emitDraftReplyOutput(emit, cliStreamStderr, asJSON, result)
		return draftReplyError(draftReplyStatusLocalFailed, err)
	}
	defer a.releaseDraftSourceAndRefreshCache(ctx, target.source, execution)
	result.DraftID = draftRecord.DraftID
	result.Revision = draftRecord.Revision
	result.MessageID = draftRecord.CurrentMessageID
	if asJSON {
		result.draftRecipientAdvisory = a.draftRecipientAdvisory(ctx, result.MessageID, result.SourceID, target.grant)
	}
	appendDraftLint(&result.draftRecipientAdvisory, target.lint)
	if err := emitDraftReplyOutput(emit, cliStreamStdout, asJSON, result); err != nil {
		return draftReplyError("output_failed", err)
	}
	_ = client.Close()
	return nil
}

func defaultDraftClientFactory(ctx context.Context, source *store.Source) (*imaplib.Client, error) {
	client, err := buildAPIClient(ctx, source, oauthManagerCache(invocationFromContext(ctx)), nil)
	if err != nil {
		return nil, err
	}
	imapClient, ok := client.(*imaplib.Client)
	if !ok {
		return nil, fmt.Errorf("source %d did not produce an IMAP client", source.ID)
	}
	return imapClient, nil
}

func (a *storeAPIAdapter) appendDraftReplyWithClient(
	ctx context.Context,
	client *imaplib.Client,
	target draftReplyTarget,
	raw []byte,
	emit func(api.CLIRunEvent) error,
) (imaplib.DraftAppendResult, error) {
	receipt, err := client.AppendDraft(ctx, target.mailbox, raw)
	if err != nil {
		if emit != nil {
			_ = emit(api.CLIRunEvent{Type: cliStreamStderr, Data: receipt.Code + "\n"})
		}
		if appendErr, ok := errors.AsType[*imaplib.DraftAppendError](err); ok {
			err = appendErr.Err
		}
		return receipt, draftReplyError(receipt.Code, err)
	}
	return receipt, nil
}

func draftReplyParticipants(parsed *mime.Message) []store.ParticipantPersistData {
	addresses := append([]mime.Address(nil), parsed.From...)
	addresses = append(addresses, parsed.To...)
	addresses = append(addresses, parsed.Cc...)
	addresses = append(addresses, parsed.Bcc...)
	participants := make([]store.ParticipantPersistData, 0, len(addresses))
	for _, address := range addresses {
		participants = append(participants, store.ParticipantPersistData{
			EmailAddress: address.Email,
			DisplayName:  address.Name,
			Domain:       address.Domain,
		})
	}
	return participants
}

// draftReplyPersistData builds the local row set for the accepted draft. ids
// holds the participant IDs in From-then-To order.
func draftReplyPersistData(
	target draftReplyTarget,
	reply imaplib.ReplyDraft,
	receipt store.IMAPDraftReceipt,
	messageIDValue string,
	ids []int64,
) *store.MessagePersistData {
	parsed := reply.Parsed
	fromCount := len(parsed.From)
	toCount := len(parsed.To)
	ccCount := len(parsed.Cc)
	bccCount := len(parsed.Bcc)
	toAddresses := addressStrings(parsed.To)
	ccAddresses := addressStrings(parsed.Cc)
	bccAddresses := addressStrings(parsed.Bcc)
	fromAddresses := addressStrings(parsed.From)
	var conversationKey string
	var replyToMessageID sql.NullInt64
	if target.forward { // forwards start their own conversation
		conversationKey = fmt.Sprintf("draft-forward-%d-%d-%s", receipt.SourceID, receipt.UIDValidity, store.IMAPDraftSourceMessageID(receipt))
	} else if target.parent != nil {
		conversationKey = target.parent.SourceConversationID
		replyToMessageID = sql.NullInt64{Int64: target.parent.ID, Valid: true}
		if conversationKey == "" {
			conversationKey = fmt.Sprintf("draft-reply-%d", target.parent.ID)
		}
		if target.parentSource != nil && target.parentSource.ID != target.source.ID {
			conversationKey = fmt.Sprintf("draft-reply-%d-%d-%s", target.parentSource.ID, target.source.ID, conversationKey)
		}
	} else {
		conversationKey = fmt.Sprintf("draft-compose-%d-%d-%s", receipt.SourceID, receipt.UIDValidity, store.IMAPDraftSourceMessageID(receipt))
	}
	at := fromCount
	fromIDs := ids[:fromCount]
	toIDs := ids[at : at+toCount]
	at += toCount
	ccIDs := ids[at : at+ccCount]
	at += ccCount
	bccIDs := ids[at : at+bccCount]
	return &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        target.source.ID,
			SourceMessageID: store.IMAPDraftSourceMessageID(receipt),
			RFC822MessageID: sql.NullString{String: messageIDValue, Valid: true},
			MessageType:     "email", IsFromMe: true, IdentityDerivedIsFromMe: true,
			SenderID:         sql.NullInt64{Int64: fromIDs[0], Valid: true},
			ReplyToMessageID: replyToMessageID,
			Subject:          sql.NullString{String: parsed.Subject, Valid: parsed.Subject != ""},
			Snippet:          sql.NullString{String: strings.TrimSpace(parsed.BodyText), Valid: parsed.BodyText != ""},
			SentAt:           sql.NullTime{Time: parsed.Date, Valid: !parsed.Date.IsZero()},
			InternalDate:     sql.NullTime{Time: parsed.Date, Valid: !parsed.Date.IsZero()},
			SizeEstimate:     int64(len(reply.Raw)), ArchivedAt: time.Now(),
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: conversationKey,
			ConversationType:     "email_thread", Title: parsed.Subject,
		},
		BodyText: sql.NullString{String: parsed.BodyText, Valid: true},
		RawMIME:  reply.Raw, RawFormat: "mime",
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: fromIDs, EmailAddresses: fromAddresses},
			{Type: "to", ParticipantIDs: toIDs, EmailAddresses: toAddresses},
			{Type: "cc", ParticipantIDs: ccIDs, EmailAddresses: ccAddresses},
			{Type: "bcc", ParticipantIDs: bccIDs, EmailAddresses: bccAddresses},
		},
		FTS: &store.FTSDoc{
			Subject:  parsed.Subject,
			Body:     parsed.BodyText,
			FromAddr: parsed.From[0].Email,
			ToAddrs:  strings.Join(toAddresses, " "),
			CcAddrs:  strings.Join(ccAddresses, " "),
		},
		MIMEAttachmentReplacement: target.attachmentWrites,
	}
}

func emitDraftReplyOutput(emit func(api.CLIRunEvent) error, stream string, asJSON bool, result draftReplyOutput) error {
	if emit == nil {
		return nil
	}
	var text string
	switch {
	case asJSON:
		text = string(marshalDraftReplyOutput(result)) + "\n"
	case result.Status == draftReplyStatusCreated:
		text = fmt.Sprintf("created draft message %d (%s|%d|%d), operation %s, draft %s revision %d\n",
			result.MessageID, result.Mailbox, result.UIDValidity, result.UID, result.OperationRef, result.DraftID, result.Revision)
	default:
		text = fmt.Sprintf("remote accepted; local persistence failed, inspect operation %s\n", result.OperationRef)
	}
	if !asJSON && (result.Status == draftReplyStatusCreated || result.Status == draftReplyStatusLocalFailed) {
		text += draftLintText(draftlint.Result{Warnings: result.Warnings})
	}
	return emit(api.CLIRunEvent{Type: stream, Data: text})
}

func draftOperationRef(receipt store.IMAPDraftReceipt) string {
	return fmt.Sprintf("%d:%s|%d:%d", receipt.SourceID, receipt.Mailbox, receipt.UIDValidity, receipt.UID)
}

// sentDisplayName returns the most frequent name used to send from this mailbox.
func sentDisplayName(ctx context.Context, st *store.Store, sourceID int64, email string) (string, error) {
	var dialect store.Dialect = &store.SQLiteDialect{}
	if st.IsPostgreSQL() {
		dialect = &store.PostgreSQLDialect{}
	}
	const address = `LOWER(TRIM(mr.email_address))`
	var name string
	query := `SELECT TRIM(mr.display_name) FROM message_recipients mr
 JOIN messages m ON m.id=mr.message_id JOIN sources src ON src.id=m.source_id
 WHERE m.source_id=? AND mr.recipient_type='from' AND ` + address + `=?
 AND TRIM(mr.display_name)<>'' AND LOWER(TRIM(mr.display_name))<>` + address + `
 AND ` + store.SentConfirmedSQL(dialect, "", "m", "src") + `
 GROUP BY TRIM(mr.display_name)
 ORDER BY COUNT(*) DESC, MAX(m.sent_at) DESC NULLS LAST, MAX(m.id) DESC LIMIT 1`
	err := store.ReadDBContext(ctx, st.DB()).QueryRowContext(ctx, st.Rebind(query), sourceID, store.NormalizeIdentifierForCompare(email)).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return strings.Join(strings.Fields(name), " "), err
}
