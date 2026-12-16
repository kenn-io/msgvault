package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/draftlint"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const overrideReplyGatesFlag = "override-reply-gates"

type draftLintOptions struct{ Strict, ValidateOnly, OverrideReplyGates bool }

func addDraftLintFlags(command *cobra.Command) {
	command.Flags().Bool("strict", false, "refuse writes on draft lint errors")
	command.Flags().Bool("validate-only", false, "validate the draft without writing")
}

func setDraftLintFlag(options *draftLintOptions, seen map[string]bool, name, value string, hasValue bool) error {
	const boolTrue = "true"
	if seen[name] || hasValue && value != boolTrue && value != "false" {
		return draftReplyError("invalid_args", fmt.Errorf("--%s accepts one boolean value", name))
	}
	seen[name] = true
	enabled := !hasValue || value == boolTrue
	switch name {
	case overrideReplyGatesFlag:
		options.OverrideReplyGates = enabled
	case "strict":
		options.Strict = enabled
	case "validate-only":
		options.ValidateOnly = enabled
	}
	return nil
}

func emailDraftLintInput(kind, body string, draft imaplib.ReplyDraft) draftlint.Input {
	in := draftlint.Input{Kind: kind, Channel: keyEmail, Body: body}
	for _, address := range draft.Parsed.To {
		in.To = append(in.To, draftMailbox(address.Email))
	}
	for _, address := range draft.Parsed.Cc {
		in.Cc = append(in.Cc, draftMailbox(address.Email))
	}
	for _, address := range draft.Parsed.Bcc {
		in.Bcc = append(in.Bcc, draftMailbox(address.Email))
	}
	return in
}

// draftEditLintKind lints an edited generated forward as a forward, whose
// note may be empty.
func draftEditLintKind(raw []byte) string {
	if imaplib.IsGeneratedForward(raw) {
		return "forward"
	}
	return "edit"
}

func draftMailbox(address string) string {
	return strings.TrimSuffix(strings.TrimPrefix((&mail.Address{Address: address}).String(), "<"), ">")
}

func emitDraftLintRefusal(emit func(api.CLIRunEvent) error, result draftlint.Result, asJSON bool) error {
	var data string
	if asJSON {
		encoded, err := json.Marshal(struct {
			Status   string              `json:"status"`
			Error    string              `json:"error"`
			Warnings []draftlint.Warning `json:"warnings"`
		}{"refused", "draft_lint_failed", result.Warnings})
		if err != nil {
			return err
		}
		data = string(encoded) + "\n"
	} else {
		data = "Refused.\n" + draftLintText(result)
	}
	return emit(api.CLIRunEvent{Type: cliStreamStderr, Data: data})
}
func draftLintText(result draftlint.Result) string {
	var b strings.Builder
	seen := make(map[[2]string]bool)
	for _, w := range result.Warnings {
		message := textutil.SanitizeTerminal(w.Message)
		key := [2]string{w.Severity, message}
		if seen[key] {
			continue
		}
		seen[key] = true
		fmt.Fprintf(&b, "%s: %s\n", w.Severity, message)
	}
	return b.String()
}
func appendDraftLint(advisory *draftRecipientAdvisory, result draftlint.Result) {
	advisory.Warnings = append(append([]draftlint.Warning(nil), result.Warnings...), advisory.Warnings...)
}

// gateDraftLint is shared by create and edit paths before new provider writes.
func (a *storeAPIAdapter) gateDraftLint(in draftlint.Input, options draftLintOptions, asJSON bool, emit func(api.CLIRunEvent) error) (draftlint.Result, bool, error) {
	in.Strict, in.Override = options.Strict, options.OverrideReplyGates
	result := draftlint.Check(in)
	if options.ValidateOnly {
		return result, true, emitValidatedDraft(emit, result, in, asJSON)
	}
	if options.Strict && result.Blocking() {
		if err := emitDraftLintRefusal(emit, result, asJSON); err != nil {
			return result, true, draftReplyError("output_failed", err)
		}
		return result, true, draftReplyError("draft_lint_failed", errors.New("draft lint contains error findings"))
	}
	return result, false, nil
}

// replyThreadLint runs only after authorization of the source and reply target.
// A restricted grant always gets the same partial notice, even on a fully
// visible thread. Never probe for messages outside its scope.
func (a *storeAPIAdapter) replyThreadLint(ctx context.Context, grant *agentgrant.Grant, incoming []string, sourceID, conversationID, targetID int64, envelope *store.DraftReplyEnvelope) (*draftlint.Thread, error) {
	const newest = "the newest message in the thread"
	thread := &draftlint.Thread{}
	if grant != nil {
		if !draftGrantCanRead(grant) {
			thread.Partial = newest + " or who the message was addressed to"
			return thread, nil
		}
		senders := map[int64][]string{sourceID: incoming}
		if envelope != nil && len(grant.Sources) > 1 {
			// Match current sources in the same snapshot as their identities.
			// Grant IDs are diagnostic and can change after a re-add.
			readCtx, release, err := a.store.BeginReadSnapshotContext(ctx)
			if err != nil {
				return nil, draftReplyError("local_store_failed", err)
			}
			defer release()
			ctx = readCtx
			sources, err := a.store.ListSourcesContext(ctx, "")
			if err != nil {
				return nil, draftReplyError("local_store_failed", err)
			}
			for _, src := range sources {
				if ref, ok := grant.MatchingSource(draftSourceRef(src)); ok && len(ref.IncomingSenderKeys) == 0 {
					senders[src.ID] = nil
				}
			}
		}
		ctx = sourcescope.WithIncomingSenders(ctx, senders)
		if len(incoming) > 0 {
			thread.Partial = newest
		}
	}
	facts, err := a.store.DraftThreadFactsContext(ctx, sourceID, conversationID, targetID, envelope)
	if err != nil {
		return nil, draftReplyError("local_store_failed", err)
	}
	thread.LatestMine = facts.LatestMine
	thread.CcOnly = facts.OnCc && !facts.OnTo
	thread.NotAddressed = facts.Group && !facts.MissingIdentity && !facts.Mentioned && !facts.ReplyToMine
	if facts.MissingThread {
		thread.Partial = "the thread this message belongs to"
	} else if facts.MissingLatest {
		thread.Partial = newest
	}
	if facts.MissingIdentity {
		if thread.Partial != "" {
			thread.Partial += " or "
		}
		thread.Partial += "your identity on this source"
	}
	return thread, nil
}
