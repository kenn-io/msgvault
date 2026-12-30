package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/sourceops"
)

type draftComposeIntent struct {
	draftLintOptions

	From        string
	Account     string
	SourceID    int64
	SourceIDSet bool
	To          []string
	Cc          []string
	Bcc         []string
	Subject     string
	Body        string
	JSON        bool
	// ConversationID selects a local chat draft instead of an IMAP draft.
	ConversationID int64
	ReplyTo        int64
}

func (a *storeAPIAdapter) runComposeDraft(
	ctx context.Context, intent draftComposeIntent, grant *agentgrant.Grant,
	emit func(api.CLIRunEvent) error,
) error {
	if intent.ConversationID != 0 {
		return a.runCLIChatDraftCreate(ctx, intent, grant, emit)
	}
	if source, err := sourceops.ResolveExactOneContext(ctx, a.store, sourceops.Selector{
		Account: intent.Account, SourceID: intent.SourceID, SourceIDSet: intent.SourceIDSet,
	}); err == nil && source.SourceType == "beeper" {
		return a.runBeeperDraftCreate(ctx, grant, intent, source, emit)
	}
	target, from, _, err := a.resolveDraftTarget(
		ctx, nil, intent.Account, intent.SourceID, intent.SourceIDSet, intent.From, grant, false,
	)
	if err != nil {
		return err
	}
	draft, err := imaplib.BuildCompose(imaplib.ComposeOptions{
		From: from, To: intent.To, Cc: intent.Cc, Bcc: intent.Bcc,
		Subject: intent.Subject, Body: intent.Body,
	}, time.Now(), "")
	if err != nil {
		return draftReplyError("invalid_compose_metadata", err)
	}
	if _, err := validateComposedDraftMetadata(draft); err != nil {
		return err
	}
	lint, done, err := a.gateDraftLint(emailDraftLintInput("compose", intent.Body, draft), intent.draftLintOptions, intent.JSON, emit)
	if done || err != nil {
		return err
	}
	target.lint = lint
	if target.source.SourceType == sourceTypeGmail {
		return a.runGmailNewDraft(ctx, target, draft, intent.JSON, emit)
	}
	return a.createDraft(ctx, target, draft, intent.JSON, emit)
}
