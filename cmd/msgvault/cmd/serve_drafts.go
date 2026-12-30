package cmd

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

// RunDraft validates the operation before resolving a source or contacting a provider.
// Only the HTTP authentication layer supplies the grant.
func (a *storeAPIAdapter) RunDraft(ctx context.Context, req apiprotocol.DraftRequest, grant *agentgrant.Grant, emit func(api.CLIRunEvent) error) error {
	ctx = a.invocationContext(ctx)
	if grant != nil && (req.Operation == api.DraftForward || req.Operation == api.DraftSendAs) {
		return draftReplyNotPermitted(errors.New("draft operation requires owner access"))
	}
	if err := validateDraftRequest(req); err != nil {
		return draftReplyError("invalid_args", err)
	}
	lint := draftLintOptions{Strict: req.Strict, ValidateOnly: req.ValidateOnly}
	switch req.Operation {
	case api.DraftSendAs:
		return a.runDraftSendAs(ctx, *req.Account, req.JSON, emit)
	case api.DraftReply:
		return a.runReplyDraft(ctx, draftReplyIntent{
			draftLintOptions: lint, JSON: req.JSON, MessageID: req.MessageID, ReplyAll: req.All,
			Account: strings.TrimSpace(draftValue(req.Account)), From: draftValue(req.From), Body: *req.Body,
			SourceID: draftValue(req.SourceID), SourceIDSet: req.SourceID != nil,
		}, grant, emit)
	case api.DraftCompose, api.DraftForward:
		intent := draftComposeIntent{
			draftLintOptions: lint, JSON: req.JSON, To: req.To, Cc: req.Cc, Bcc: req.Bcc,
			Account: strings.TrimSpace(draftValue(req.Account)), From: draftValue(req.From),
			Body: draftValue(req.Body), Subject: draftValue(req.Subject),
			SourceID: draftValue(req.SourceID), SourceIDSet: req.SourceID != nil,
			ConversationID: draftValue(req.Conversation), ReplyTo: draftValue(req.ReplyTo),
		}
		if req.Operation == api.DraftForward {
			return a.runForwardDraft(ctx, intent, req.MessageID, emit)
		}
		return a.runComposeDraft(ctx, intent, grant, emit)
	default:
		return a.runDraftLifecycle(ctx, draftLifecycleIntent{
			draftLintOptions: lint, JSON: req.JSON, Operation: req.Operation,
			DraftID: req.DraftID, Revision: draftValue(req.Revision), Body: draftValue(req.Body),
			ConversationID: draftValue(req.Conversation),
		}, grant, emit)
	}
}

func draftValue[T string | int64](p *T) (v T) {
	if p != nil {
		return *p
	}
	return v
}

func validateDraftRequest(r apiprotocol.DraftRequest) error {
	for _, id := range []*int64{r.SourceID, r.Revision, r.Conversation, r.ReplyTo} {
		if id != nil && *id <= 0 {
			return errors.New("draft IDs and revision must be positive")
		}
	}
	if r.Account != nil && (strings.TrimSpace(*r.Account) == "" || r.SourceID != nil) {
		return errors.New("expected one nonempty account or source ID")
	}
	if r.From != nil && (*r.From == "" || r.Operation != api.DraftReply && strings.TrimSpace(*r.From) == "") {
		return errors.New("from must not be empty")
	}
	for _, list := range [][]string{r.To, r.Cc, r.Bcc} {
		for _, recipient := range list {
			if strings.TrimSpace(recipient) == "" {
				return errors.New("recipient must not be empty")
			}
		}
	}
	recipients := len(r.To)+len(r.Cc)+len(r.Bcc) > 0
	destination := r.Account != nil || r.SourceID != nil
	if r.Operation != api.DraftCompose && (r.Subject != nil || r.ReplyTo != nil) ||
		r.Operation != api.DraftReply && r.All ||
		r.Operation != api.DraftGet && r.Operation != api.DraftCompose && r.Conversation != nil {
		return errors.New("unsupported draft options")
	}
	switch r.Operation {
	case api.DraftReply, api.DraftCompose, api.DraftForward:
		if r.DraftID != "" || r.Revision != nil {
			return errors.New("cannot specify a draft ID or revision when creating a draft")
		}
		if r.Operation == api.DraftCompose {
			if r.MessageID != 0 || r.ReplyTo != nil && r.Conversation == nil {
				return errors.New("invalid compose message reference")
			}
			if r.Conversation != nil {
				if destination || recipients || r.From != nil || r.Subject != nil {
					return errors.New("conversation cannot be combined with mail fields")
				}
				return nil
			}
		} else if r.MessageID <= 0 {
			return errors.New("message ID must be positive")
		}
		if r.Operation == api.DraftReply {
			if recipients || r.Body == nil {
				return errors.New("reply requires a body and derives recipients from the parent")
			}
		} else if !destination || !recipients {
			return errors.New("destination and recipient required")
		}
		return nil
	case api.DraftSendAs, api.DraftGet, api.DraftEdit, api.DraftDelete, api.DraftRecover:
		if r.MessageID != 0 || recipients || r.From != nil || r.SourceID != nil ||
			r.Operation != api.DraftEdit && (r.Body != nil || r.Strict || r.ValidateOnly) {
			return errors.New("unsupported draft fields")
		}
	default:
		return errors.New("unknown draft operation")
	}
	if r.Operation == api.DraftSendAs {
		if r.Account == nil || !validDraftIdentifier(*r.Account) || r.DraftID != "" || r.Revision != nil {
			return errors.New("draft-send-as requires one account")
		}
		return nil
	}
	if r.Account != nil || (r.Operation == api.DraftGet) != (r.Revision == nil) {
		return errors.New("only edit, delete and recover require a revision")
	}
	if r.Conversation != nil {
		if r.DraftID != "" {
			return errors.New("draft-get requires a draft ID or a conversation")
		}
		return nil
	}
	if !validDraftIdentifier(r.DraftID) || r.Operation == api.DraftEdit && r.Body == nil {
		return errors.New("draft ID required and edit requires a body")
	}
	return nil
}

func validDraftIdentifier(s string) bool {
	return utf8.ValidString(s) && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "\x00\r\n")
}
