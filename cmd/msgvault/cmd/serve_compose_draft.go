package cmd

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/sourceops"
)

type draftComposeIntent struct {
	From              string
	Account           string
	SourceID          int64
	SourceIDSet       bool
	To                []string
	Cc                []string
	Bcc               []string
	Subject           string
	Body              string
	BeeperMaxRequests int
	BeeperTimeout     time.Duration
	JSON              bool
	// ConversationID selects a local chat draft instead of an IMAP draft.
	ConversationID int64
	ReplyTo        int64
}

func invalidDraftComposeArgs(format string, args ...any) (draftComposeIntent, error) {
	return draftComposeIntent{}, draftReplyError("invalid_args", fmt.Errorf(format, args...))
}

func parseDraftComposeArgs(args []string) (draftComposeIntent, error) {
	if !api.IsCLIRunDraftCompose(args) {
		return invalidDraftComposeArgs("expected %s as the first argument", api.CLIRunDraftComposeCommand)
	}
	var intent draftComposeIntent
	var fromSet, accountSet, sourceIDSet, subjectSet, bodySet, jsonSet, beeperRequestsSet, beeperTimeoutSet bool
	rest := args[1:]
	for len(rest) > 0 {
		arg := rest[0]
		rest = rest[1:]
		nameValue, ok := strings.CutPrefix(arg, "--")
		if !ok {
			return invalidDraftComposeArgs("draft-compose accepts flags only")
		}
		name, value, hasValue := strings.Cut(nameValue, "=")
		switch name {
		case draftFromFlag, "account", "source-id", "subject", "body", "to", "cc", "bcc", "conversation", "reply-to", beeperMaxRequestsFlag, beeperTimeoutFlag:
			if !hasValue {
				if len(rest) == 0 {
					return invalidDraftComposeArgs("--%s requires a value", name)
				}
				value, rest = rest[0], rest[1:]
			}
			switch name {
			case draftFromFlag:
				if fromSet {
					return invalidDraftComposeArgs("--from given more than once")
				}
				if strings.TrimSpace(value) == "" {
					return invalidDraftComposeArgs("--from must not be empty")
				}
				intent.From, fromSet = value, true
			case "account":
				if accountSet || strings.TrimSpace(value) == "" {
					return invalidDraftComposeArgs("--account must be given once with a value")
				}
				intent.Account, accountSet = strings.TrimSpace(value), true
			case "source-id":
				if sourceIDSet {
					return invalidDraftComposeArgs("--source-id given more than once")
				}
				id, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				if parseErr != nil || id <= 0 {
					return invalidDraftComposeArgs("source ID must be a positive integer")
				}
				intent.SourceID, intent.SourceIDSet, sourceIDSet = id, true, true
			case "conversation", "reply-to":
				id, parseErr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
				if parseErr != nil || id <= 0 {
					return invalidDraftComposeArgs("--%s must be a positive integer", name)
				}
				target := &intent.ReplyTo
				if name == "conversation" {
					target = &intent.ConversationID
				}
				if *target != 0 {
					return invalidDraftComposeArgs("--%s given more than once", name)
				}
				*target = id
			case beeperMaxRequestsFlag:
				n, err := strconv.Atoi(value)
				if err != nil || n < 1 || n > 128 || beeperRequestsSet {
					return invalidDraftComposeArgs("invalid beeper-max-requests")
				}
				intent.BeeperMaxRequests, beeperRequestsSet = n, true
			case beeperTimeoutFlag:
				d, err := time.ParseDuration(value)
				if err != nil || d <= 0 || d > 2*time.Minute || beeperTimeoutSet {
					return invalidDraftComposeArgs("invalid beeper-timeout")
				}
				intent.BeeperTimeout, beeperTimeoutSet = d, true
			case "subject":
				if subjectSet {
					return invalidDraftComposeArgs("--subject given more than once")
				}
				intent.Subject, subjectSet = value, true
			case "body":
				if bodySet {
					return invalidDraftComposeArgs("--body given more than once")
				}
				intent.Body, bodySet = value, true
			case "to":
				if strings.TrimSpace(value) == "" {
					return invalidDraftComposeArgs("--to must not be empty")
				}
				intent.To = append(intent.To, value)
			case "cc":
				if strings.TrimSpace(value) == "" {
					return invalidDraftComposeArgs("--cc must not be empty")
				}
				intent.Cc = append(intent.Cc, value)
			case "bcc":
				if strings.TrimSpace(value) == "" {
					return invalidDraftComposeArgs("--bcc must not be empty")
				}
				intent.Bcc = append(intent.Bcc, value)
			}
		case "json":
			if jsonSet || (hasValue && value != "true") {
				return invalidDraftComposeArgs("--json accepts one flag without a value")
			}
			intent.JSON, jsonSet = true, true
		case "log-level", "verbose", "log-sql", "log-sql-slow-ms":
			if !hasValue && name != "verbose" && name != "log-sql" && len(rest) > 0 {
				rest = rest[1:]
			}
		default:
			return invalidDraftComposeArgs("unknown flag --%s", name)
		}
	}
	if beeperRequestsSet != beeperTimeoutSet {
		return invalidDraftComposeArgs("beeper request/time controls must be paired")
	}
	if intent.ConversationID != 0 {
		if fromSet || accountSet || sourceIDSet || subjectSet || beeperRequestsSet || len(intent.To)+len(intent.Cc)+len(intent.Bcc) > 0 {
			return invalidDraftComposeArgs("--conversation accepts only --body, --reply-to, and --json")
		}
		return intent, nil
	}
	if intent.ReplyTo != 0 {
		return invalidDraftComposeArgs("--reply-to requires --conversation")
	}
	if !accountSet && !sourceIDSet {
		return invalidDraftComposeArgs("--account or --source-id is required")
	}
	if accountSet && sourceIDSet {
		return invalidDraftComposeArgs("--account and --source-id are mutually exclusive")
	}
	if len(intent.To)+len(intent.Cc)+len(intent.Bcc) == 0 {
		return invalidDraftComposeArgs("at least one of --to, --cc, or --bcc is required")
	}
	return intent, nil
}

func (a *storeAPIAdapter) runCLIComposeDraft(
	ctx context.Context,
	req api.CLIRunRequest,
	emit func(api.CLIRunEvent) error,
) error {
	if len(req.Env) != 0 || req.Cwd != "" {
		return draftReplyError("invalid_args", errors.New("draft-compose accepts no environment or working directory"))
	}
	intent, err := parseDraftComposeArgs(req.Args)
	if err != nil {
		return err
	}
	if intent.ConversationID != 0 {
		return a.runCLIChatDraftCreate(ctx, intent, req.Grant, emit)
	}
	source, resolveErr := sourceops.ResolveExactOneContext(ctx, a.store, sourceops.Selector{
		Account: intent.Account, SourceID: intent.SourceID, SourceIDSet: intent.SourceIDSet,
	})
	if resolveErr == nil && source.SourceType == "beeper" {
		return a.runBeeperDraftCreate(ctx, req.Grant, intent, source, emit)
	}
	if intent.BeeperMaxRequests != 0 {
		if req.Grant != nil {
			if resolveErr != nil {
				return draftReplyNotPermitted(errors.New("destination source is not available"))
			}
			if _, err := authorizeDelegatedDraftSource(req.Grant, source); err != nil {
				return err
			}
		}
		return draftReplyError("invalid_args", errors.New("beeper controls require an exact native Beeper source"))
	}
	target, from, _, err := a.resolveDraftTarget(
		ctx, nil, intent.Account, intent.SourceID, intent.SourceIDSet, intent.From, req.Grant, false,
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
	if target.source.SourceType == sourceTypeGmail {
		return a.runGmailNewDraft(ctx, target, draft, intent.JSON, emit)
	}
	return a.createDraft(ctx, target, draft, intent.JSON, emit)
}
