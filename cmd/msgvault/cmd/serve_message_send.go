package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/draftlint"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

type messageSendIntent struct {
	Account     string
	SourceID    int64
	SourceIDSet bool
	To          string
	Body        string
	File        string
	ReplyTo     int64
	JSON        bool
}

type messageSendOutput struct {
	Status             string              `json:"status"`
	Reason             string              `json:"reason,omitempty"`
	SourceID           int64               `json:"source_id"`
	ChatID             string              `json:"chat_id"`
	PolicyScope        string              `json:"policy_scope,omitempty"`
	PersonUID          string              `json:"person_uid,omitempty"`
	ConflictPersonUIDs []string            `json:"conflict_person_uids,omitempty"`
	PendingMessageID   string              `json:"pending_message_id,omitempty"`
	ReplyToMessageID   string              `json:"reply_to_message_id,omitempty"`
	FileName           string              `json:"file_name,omitempty"`
	Warnings           []draftlint.Warning `json:"warnings,omitempty"`
}

func invalidMessageSendArgs(format string, args ...any) (messageSendIntent, error) {
	return messageSendIntent{}, draftReplyError("invalid_args", fmt.Errorf(format, args...))
}

func parseMessageSendArgs(args []string) (messageSendIntent, error) {
	if !api.IsCLIRunMessageSend(args) {
		return invalidMessageSendArgs("expected %s as the command", api.CLIRunMessageSendCommand)
	}
	var intent messageSendIntent
	seen := map[string]bool{}
	rest := args[2:]
	for len(rest) > 0 {
		nameValue, ok := strings.CutPrefix(rest[0], "--")
		rest = rest[1:]
		if !ok {
			return invalidMessageSendArgs("message send accepts flags only")
		}
		name, value, hasValue := strings.Cut(nameValue, "=")
		if seen[name] {
			return invalidMessageSendArgs("--%s given more than once", name)
		}
		seen[name] = true
		// Boolean flags never take the next argument as their value.
		switch name {
		case "json", "verbose", "log-sql":
			enabled := true
			if hasValue {
				var err error
				if enabled, err = strconv.ParseBool(value); err != nil {
					return invalidMessageSendArgs("--%s accepts one boolean value", name)
				}
			}
			if name == "json" {
				intent.JSON = enabled
			}
			continue
		}
		if !hasValue {
			if len(rest) == 0 {
				return invalidMessageSendArgs("--%s requires a value", name)
			}
			value, rest = rest[0], rest[1:]
		}
		switch name {
		case cmdUseAccount:
			intent.Account = strings.TrimSpace(value)
		case "source-id", "reply-to":
			id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if err != nil || id <= 0 {
				return invalidMessageSendArgs("--%s must be a positive integer", name)
			}
			if name == "source-id" {
				intent.SourceID, intent.SourceIDSet = id, true
			} else {
				intent.ReplyTo = id
			}
		case "to":
			intent.To = strings.TrimSpace(value)
		case "body":
			intent.Body = value
		case "file":
			intent.File = value
		case "log-level", "log-sql-slow-ms":
			// The client forwards root logging flags; the daemon's own logging applies.
		default:
			return invalidMessageSendArgs("unknown flag --%s", name)
		}
	}
	switch {
	case (intent.Account == "") == !intent.SourceIDSet:
		return invalidMessageSendArgs("give exactly one of --account or --source-id")
	case intent.To == "":
		return invalidMessageSendArgs("--to names the archived chat")
	case seen["file"] && intent.File == "":
		return invalidMessageSendArgs("--file must name a file")
	case strings.ContainsRune(intent.Body, 0):
		return invalidMessageSendArgs("--body must be text")
	case strings.TrimSpace(intent.Body) == "" && intent.File == "":
		return invalidMessageSendArgs("give --body, --file, or both")
	}
	if strings.TrimSpace(intent.Body) == "" {
		intent.Body = ""
	}
	return intent, nil
}

// runCLIMessageSend sends one owner-requested message to an archived Beeper
// chat. Local checks run first; the provider is contacted only inside the
// chat delivery admission, so a refused recipient never reaches Beeper.
func (a *storeAPIAdapter) runCLIMessageSend(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	if req.Grant != nil {
		return draftReplyNotPermitted(errors.New("sending is owner only"))
	}
	intent, err := parseMessageSendArgs(req.Args)
	if err != nil {
		return err
	}
	source, err := sourceops.ResolveExactOneContext(ctx, a.store, sourceops.Selector{
		Account: intent.Account, SourceID: intent.SourceID, SourceIDSet: intent.SourceIDSet,
	})
	if err != nil {
		code := "invalid_source"
		if opserr.KindOf(err) == opserr.KindInternal {
			code = "provider_unavailable"
		}
		return draftReplyError(code, err)
	}
	if err := authorizeDraftPolicy("beeper", a.beeperDraftPolicy, source.ID, source.SourceType); err != nil {
		return err
	}
	output := messageSendOutput{SourceID: source.ID, ChatID: intent.To}
	chats, err := a.store.ConversationMetadataBatchContext(ctx, source.ID, []string{intent.To})
	if err != nil {
		return draftReplyError("provider_unavailable", err)
	}
	if _, ok := chats[intent.To]; !ok {
		return draftReplyError("chat_not_found", errors.New("chat is not archived under the selected source"))
	}
	if intent.Body != "" {
		lint := draftlint.Check(draftlint.Input{Kind: "compose", Channel: "chat", Body: intent.Body})
		if lint.Blocking() {
			if err := emitDraftLintRefusal(emit, lint, intent.JSON); err != nil {
				return draftReplyError("output_failed", err)
			}
			return draftReplyError("draft_lint_failed", errors.New("message text contains draft lint errors"))
		}
		output.Warnings = lint.Warnings
	}
	var file *os.File
	if intent.File != "" {
		if file, err = openMessageSendFile(req.Cwd, intent.File); err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		output.FileName = filepath.Base(file.Name())
	}
	var replyTo *store.APIMessage
	if intent.ReplyTo != 0 {
		replyTo, err = a.store.GetMessageContext(ctx, intent.ReplyTo)
		if err != nil && !errors.Is(err, store.ErrMessageNotFound) {
			return draftReplyError("provider_unavailable", err)
		}
		if err != nil || replyTo.SourceID != source.ID || replyTo.SourceConversationID != intent.To {
			return draftReplyError("invalid_reply_target", errors.New("--reply-to must name an archived message in this chat"))
		}
		output.ReplyToMessageID = replyTo.SourceMessageID
	}
	client, err := a.beeperDraftClient()
	if err != nil {
		return err
	}
	write, err := a.ownSource(ctx, source)
	if err != nil {
		return err
	}
	defer write.release()
	states, err := a.store.WithChatDeliveryAdmissionContext(ctx, source.ID, intent.To, func(ctx context.Context) error {
		return sendBeeperMessage(ctx, client, source, intent, replyTo, file, &output)
	})
	admission, _ := errors.AsType[*store.DeliveryAdmissionError](err)
	applyMessageSendPolicyStates(&output, states)
	stream := cliStreamStdout
	switch {
	case err == nil:
		output.Status = "accepted"
	case admission != nil && !admission.ProviderAttempted:
		output.Status, output.Reason = admission.Code, admission.Reason
		err = draftReplyError(admission.Code, err)
	default:
		code := "provider_unavailable"
		if coded, ok := errors.AsType[*api.CLIRunCodedError](err); ok {
			code = coded.Code
		}
		output.Status = code
		err = draftReplyError(code, err)
	}
	if err != nil {
		stream = cliStreamStderr
	}
	if emitErr := emitMessageSend(emit, stream, intent.JSON, output); emitErr != nil && err == nil {
		return draftReplyError("output_failed", emitErr)
	}
	return err
}

// openMessageSendFile opens the one attachment on the daemon host. A relative
// path needs the caller's working directory, which only the local daemon has.
func openMessageSendFile(cwd, path string) (*os.File, error) {
	if !filepath.IsAbs(path) {
		if cwd == "" {
			return nil, draftReplyError("invalid_args", errors.New("--file must be an absolute path without a working directory"))
		}
		path = filepath.Join(cwd, path)
	}
	file, err := os.Open(path) // #nosec G304 -- owner-only command names a file on its own host.
	if err != nil {
		return nil, draftReplyError("invalid_args", err)
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("--file must name a regular file")
	}
	if err != nil {
		_ = file.Close()
		return nil, draftReplyError("invalid_args", err)
	}
	return file, nil
}

// sendBeeperMessage checks the live chat and reply target, then uploads the
// file and posts the message once. Only the final post can leave the outcome
// unknown.
func sendBeeperMessage(ctx context.Context, client *desktop.Client, source *store.Source, intent messageSendIntent, replyTo *store.APIMessage, file *os.File, output *messageSendOutput) error {
	chat, err := client.GetChat(ctx, intent.To)
	switch {
	case errors.Is(err, desktop.ErrNotFound):
		return draftReplyError("chat_not_found", err)
	case err != nil:
		return draftReplyError("provider_unavailable", err)
	case chat.ID != intent.To || chat.AccountID != source.Identifier:
		return draftReplyError("provider_identity_mismatch", errors.New("beeper returned another chat"))
	case chat.Merge != nil:
		return draftReplyError("not_supported", errors.New("send to a member chat, not a merged chat"))
	case !chat.IsDirect():
		// Archived route proof can be days old; a chat that has since become
		// a group would reach recipients the delivery policy never admitted.
		output.Reason = "chat_not_direct"
		return draftReplyError("draft_required", errors.New("beeper no longer reports a direct chat"))
	}
	if replyTo != nil {
		if err := client.VerifyArchivedMessage(ctx, intent.To, replyTo.SourceMessageID, replyTo.SentAt); err != nil {
			code := "provider_unavailable"
			if errors.Is(err, desktop.ErrNotFound) || errors.Is(err, desktop.ErrArchivedMessageMismatch) {
				code = "invalid_reply_target"
			}
			return draftReplyError(code, err)
		}
	}
	params := desktop.SendParams{Text: intent.Body, ReplyToMessageID: output.ReplyToMessageID}
	if file != nil {
		if params.UploadID, err = client.UploadAsset(ctx, file, output.FileName); err != nil {
			return draftReplyError(beeperSendFailureCode(err, false), err)
		}
	}
	receipt, err := client.SendMessage(ctx, intent.To, params)
	if err != nil {
		return draftReplyError(beeperSendFailureCode(err, true), err)
	}
	output.ChatID, output.PendingMessageID = receipt.ChatID, receipt.PendingMessageID
	return nil
}

// beeperSendFailureCode classifies a failed write. A 3xx or 4xx answer is a
// rejection; any other failure of the final post may still have sent.
func beeperSendFailureCode(err error, posting bool) string {
	if writeErr, ok := errors.AsType[*desktop.WriteError](err); ok {
		if writeErr.Status >= 300 && writeErr.Status < 500 {
			return "provider_rejected"
		}
		if posting {
			return "remote_unknown"
		}
	}
	return "provider_unavailable"
}

func applyMessageSendPolicyStates(output *messageSendOutput, states []store.DeliveryPolicyState) {
	if len(states) == 0 {
		return
	}
	output.PersonUID, output.PolicyScope = states[0].PersonUID, states[0].InheritanceSource
	if len(states) == 1 {
		return
	}
	bestRank := 0
	for _, other := range states[1:] {
		if other.PersonUID != "" {
			output.ConflictPersonUIDs = append(output.ConflictPersonUIDs, other.PersonUID)
		}
		if other.EffectivePolicy == store.DeliverySendAllowed || other.InheritanceSource == "" {
			continue
		}
		rank := messageSendPolicyScopeRank(other.InheritanceSource)
		if rank > bestRank {
			bestRank = rank
			output.PolicyScope = other.InheritanceSource
		}
	}
}

func messageSendPolicyScopeRank(scope string) int {
	switch scope {
	case "person_default":
		return 3
	case store.DeliveryScopeSource:
		return 2
	case "system_default":
		return 1
	default:
		return 1
	}
}

func emitMessageSend(emit func(api.CLIRunEvent) error, stream string, asJSON bool, output messageSendOutput) error {
	if emit == nil {
		return nil
	}
	if asJSON {
		data, err := json.Marshal(output)
		if err != nil {
			return err
		}
		return emit(api.CLIRunEvent{Type: stream, Data: string(data) + "\n"})
	}
	var b strings.Builder
	fmt.Fprintf(&b, "status: %s\n", textutil.SanitizeTerminal(output.Status))
	if output.Reason != "" {
		fmt.Fprintf(&b, "reason: %s\n", textutil.SanitizeTerminal(output.Reason))
	}
	fmt.Fprintf(&b, "beeper chat: %s\n", textutil.SanitizeTerminal(output.ChatID))
	if output.PersonUID != "" {
		fmt.Fprintf(&b, "person: %s\n", textutil.SanitizeTerminal(output.PersonUID))
	}
	if len(output.ConflictPersonUIDs) > 0 {
		sanitized := make([]string, len(output.ConflictPersonUIDs))
		for i, uid := range output.ConflictPersonUIDs {
			sanitized[i] = textutil.SanitizeTerminal(uid)
		}
		fmt.Fprintf(&b, "conflict person: %s\n", strings.Join(sanitized, ", "))
	}
	if output.PolicyScope != "" {
		fmt.Fprintf(&b, "policy: %s\n", textutil.SanitizeTerminal(output.PolicyScope))
	}
	if output.PendingMessageID != "" {
		fmt.Fprintf(&b, "pending message: %s\n", textutil.SanitizeTerminal(output.PendingMessageID))
	}
	if output.FileName != "" {
		fmt.Fprintf(&b, "file: %s\n", textutil.SanitizeTerminal(output.FileName))
	}
	if output.Status == "remote_unknown" {
		b.WriteString("Beeper may have sent this message. Read the chat before sending again.\n")
	}
	return emit(api.CLIRunEvent{Type: stream, Data: b.String() + draftLintText(draftlint.Result{Warnings: output.Warnings})})
}
