package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/draftlint"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

type draftForwardProblem struct {
	Filename string `json:"filename,omitempty"`
	PartKey  string `json:"part_key,omitempty"`
	Reason   string `json:"reason"`
	Detail   string `json:"detail,omitempty"`
}

type draftForwardPreflightOutput struct {
	Status   string                `json:"status"`
	Problems []draftForwardProblem `json:"problems"`
}

func (a *storeAPIAdapter) runForwardDraft(
	ctx context.Context, intent draftComposeIntent, messageID int64,
	emit func(api.CLIRunEvent) error,
) error {
	target, from, _, err := a.resolveDraftTarget(
		ctx, &messageID, intent.Account, intent.SourceID, intent.SourceIDSet,
		intent.From, nil, false,
	)
	if err != nil {
		return err
	}
	parent, err := msgmime.Parse(target.raw)
	if err != nil {
		return draftReplyError("invalid_parent", fmt.Errorf("parse parent MIME: %w", err))
	}
	// Sync stores UTF-8-normalized filenames; match against the same form.
	for i := range parent.Attachments {
		parent.Attachments[i].Filename = textutil.EnsureUTF8(parent.Attachments[i].Filename)
	}
	maintenance := a.attachmentMaintenance
	if maintenance != nil && maintenance.Blob == nil {
		maintenance = nil
	}
	return attachmentjobs.WithMutation(ctx, maintenance, func(ctx context.Context) error {
		refs, err := a.store.MessageMIMEAttachmentsContext(ctx, target.parent.ID)
		if err != nil {
			return draftReplyError("attachment_preflight_failed", err)
		}
		if maintenance == nil && (len(refs) > 0 || len(parent.Attachments) > 0) {
			return a.emitDraftForwardPreflight(emit, intent.JSON, []draftForwardProblem{{Reason: "attachment_reader_unavailable"}})
		}
		attachments, problems := a.readForwardAttachments(ctx, parent, refs)
		if len(problems) != 0 {
			return a.emitDraftForwardPreflight(emit, intent.JSON, problems)
		}
		quotedText, forwardWarnings := forwardQuotedText(parent)
		draft, err := imaplib.BuildForward(imaplib.ForwardOptions{
			From: from, To: intent.To, Cc: intent.Cc, Bcc: intent.Bcc,
			Subject: parent.Subject, Body: intent.Body, QuotedHeader: forwardHeaderSummary(parent),
			QuotedText:  textutil.EnsureUTF8(quotedText),
			Attachments: attachments,
		}, time.Now(), "")
		if err != nil {
			return draftReplyError("invalid_forward_metadata", err)
		}
		writes, err := prepareIMAPDraftAttachmentWrites(ctx, draft.Parsed, refs)
		if err != nil {
			return a.emitDraftForwardPreflight(emit, intent.JSON, []draftForwardProblem{{
				Reason: "unrepresentable_attachment", Detail: err.Error(),
			}})
		}
		if _, err := validateComposedDraftMetadata(draft); err != nil {
			return err
		}
		lint, done, err := a.gateDraftLint(emailDraftLintInput("forward", intent.Body, draft), intent.draftLintOptions, intent.JSON, emit, forwardWarnings...)
		if done || err != nil {
			return err
		}
		target.lint = lint
		target.forward = true
		target.attachmentWrites = &writes
		if target.source.SourceType == sourceTypeGmail {
			return a.runGmailNewDraft(ctx, target, draft, intent.JSON, emit)
		}
		return a.createDraft(ctx, target, draft, intent.JSON, emit)
	})
}

func (a *storeAPIAdapter) readForwardAttachments(
	ctx context.Context,
	parsed *msgmime.Message,
	refs []store.AttachmentRef,
) ([]imaplib.ForwardAttachment, []draftForwardProblem) {
	attachments := make([]imaplib.ForwardAttachment, 0, len(parsed.Attachments))
	problems := make([]draftForwardProblem, 0)
	used := make([]bool, len(refs))
	boundHashes := make(map[string]bool, len(refs))
	for _, part := range parsed.Attachments {
		attachment := imaplib.ForwardAttachment{
			Filename: part.Filename, ContentType: part.ContentType, ContentID: part.ContentID,
			Disposition: part.Disposition, IsInline: part.IsInline, Content: part.Content,
		}
		index := matchForwardAttachmentRef(part, refs, used)
		if part.Size != 0 && index >= 0 {
			used[index] = true
			boundHashes[strings.ToLower(refs[index].ContentHash)] = true
		}
		if err := imaplib.ValidateForwardAttachment(attachment); err != nil {
			problems = append(problems, draftForwardProblem{
				Filename: part.Filename, PartKey: part.PartKey, Reason: "unrepresentable_attachment", Detail: err.Error(),
			})
			continue
		}
		if part.Size == 0 {
			// Sync stores no file or row for an empty part; forward it as is.
			attachments = append(attachments, attachment)
			continue
		}
		if index < 0 {
			problems = append(problems, draftForwardProblem{Filename: part.Filename, PartKey: part.PartKey, Reason: "missing_catalog_reference"})
			continue
		}
		ref := refs[index]
		if (ref.State != "" && ref.State != attachmentpolicy.StateStored) ||
			(ref.State == "" && ref.SkipReason != "") {
			state := string(ref.State)
			if state == "" {
				state = string(attachmentpolicy.StateSkipped)
			}
			problem := draftForwardProblem{Filename: ref.Filename, PartKey: part.PartKey, Reason: "attachment_" + state}
			if ref.SkipReason != "" {
				problem.Detail = string(ref.SkipReason)
			}
			problems = append(problems, problem)
			continue
		}
		reader, _, openErr := a.attachmentMaintenance.Blob.OpenStream(ctx, ref.ContentHash)
		if openErr != nil {
			problems = append(problems, draftForwardProblem{Filename: ref.Filename, PartKey: part.PartKey, Reason: "unreadable_file", Detail: openErr.Error()})
			continue
		}
		// Consume through EOF to verify the blob without retaining a second copy.
		size, readErr := io.Copy(io.Discard, reader)
		closeErr := reader.Close()
		if readErr != nil || closeErr != nil {
			detail := "read attachment failed"
			if readErr != nil {
				detail = readErr.Error()
			} else if closeErr != nil {
				detail = closeErr.Error()
			}
			problems = append(problems, draftForwardProblem{Filename: ref.Filename, PartKey: part.PartKey, Reason: "unreadable_file", Detail: detail})
			continue
		}
		if size != int64(part.Size) {
			problems = append(problems, draftForwardProblem{Filename: ref.Filename, PartKey: part.PartKey, Reason: "catalog_size_mismatch", Detail: fmt.Sprintf("parent part has %d bytes, read %d", part.Size, size)})
			continue
		}
		attachments = append(attachments, attachment)
	}
	for i, ref := range refs {
		// A keyless legacy row shadowed by a bound copy of its bytes is not a separate occurrence.
		if used[i] || (ref.SourcePartKey == "" && boundHashes[strings.ToLower(ref.ContentHash)]) {
			continue
		}
		problems = append(problems, draftForwardProblem{Filename: ref.Filename, PartKey: ref.SourcePartKey, Reason: "unrepresented_attachment"})
	}
	return attachments, problems
}

func (a *storeAPIAdapter) emitDraftForwardPreflight(
	emit func(api.CLIRunEvent) error,
	asJSON bool,
	problems []draftForwardProblem,
) error {
	output := draftForwardPreflightOutput{Status: "attachment_preflight_failed", Problems: problems}
	if emit != nil {
		if asJSON {
			data, err := json.Marshal(output, json.Deterministic(true))
			if err != nil {
				return draftReplyError("output_failed", err)
			}
			if err := emit(api.CLIRunEvent{Type: cliStreamStderr, Data: string(data) + "\n"}); err != nil {
				return draftReplyError("output_failed", err)
			}
		} else {
			var text strings.Builder
			text.WriteString("draft-forward refused before APPEND:\n")
			for _, problem := range problems {
				if problem.Filename != "" || problem.PartKey != "" {
					text.WriteString("attachment")
				}
				if problem.Filename != "" {
					fmt.Fprintf(&text, " %q", problem.Filename)
				}
				if problem.PartKey != "" {
					fmt.Fprintf(&text, " (%s)", problem.PartKey)
				}
				if problem.Filename != "" || problem.PartKey != "" {
					text.WriteString(": ")
				}
				text.WriteString(problem.Reason)
				if problem.Detail != "" {
					fmt.Fprintf(&text, " (%s)", problem.Detail)
				}
				text.WriteByte('\n')
			}
			if err := emit(api.CLIRunEvent{Type: cliStreamStderr, Data: text.String()}); err != nil {
				return draftReplyError("output_failed", err)
			}
		}
	}
	return draftReplyError("attachment_preflight_failed", errors.New("one or more archived attachments are unavailable"))
}

func forwardQuotedText(parent *msgmime.Message) (string, []draftlint.Warning) {
	if (!parent.BodyTextFromHTML && strings.TrimSpace(parent.BodyText) != "") || parent.BodyHTML == "" {
		return parent.BodyText, nil
	}
	visible := msgmime.ExtractHTMLVisibleText(parent.BodyHTML)
	if visible.Failed {
		return msgmime.HTMLBodyText(parent.BodyHTML), []draftlint.Warning{{
			Code:     draftlint.CodeHiddenHTMLUnchecked,
			Severity: "warn",
			Message:  "Could not check the HTML-only message for hidden text; review the forwarded quote for content that was hidden in the original.",
		}}
	}
	if visible.Unchecked {
		return visible.Text, []draftlint.Warning{{
			Code:     draftlint.CodeHiddenHTMLUnchecked,
			Severity: "warn",
			Message:  "Some inline styles in the HTML-only message could not be checked, so potentially visible text and links may have been omitted; compare the forwarded quote with the original before sending.",
		}}
	}
	if visible.Omitted {
		return visible.Text, []draftlint.Warning{{
			Code:     draftlint.CodeHiddenHTMLOmitted,
			Severity: "warn",
			Message:  "Hidden text in the HTML-only message was omitted from the forwarded quote (inline styles and hidden attributes only; stylesheet rules are not checked).",
		}}
	}
	return visible.Text, nil
}

func forwardHeaderSummary(parent *msgmime.Message) string {
	lines := make([]string, 0, 5)
	add := func(name, value string) {
		if value = strings.TrimSpace(textutil.EnsureUTF8(value)); value != "" {
			lines = append(lines, name+": "+value)
		}
	}
	add("From", forwardAddressList(parent.From))
	add("Date", parent.RawDateHeader)
	add("Subject", parent.Subject)
	add("To", forwardAddressList(parent.To))
	add("Cc", forwardAddressList(parent.Cc))
	return strings.Join(lines, "\r\n")
}

func forwardAddressList(addresses []msgmime.Address) string {
	values := make([]string, len(addresses))
	for i, address := range addresses {
		// Summary is body text, so write names unencoded.
		values[i] = address.Email
		if address.Name != "" {
			values[i] = address.Name + " <" + address.Email + ">"
		}
	}
	return strings.Join(values, ", ")
}
