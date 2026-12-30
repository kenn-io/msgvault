package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/sensitive"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

// DraftRunner runs managed draft commands with the caller's daemon credential.
type DraftRunner interface {
	RunDraftCommand(ctx context.Context, request apiprotocol.DraftRequest) (DraftCommandResult, error)
}

// DraftCommandResult holds streamed command output.
type DraftCommandResult struct {
	Stdout string
	Stderr string
}

// DraftCommandError carries caller-facing daemon or argument validation text.
type DraftCommandError struct {
	Message string
	Stderr  string
}

func (e *DraftCommandError) Error() string { return e.Message }

var stableDraftOutputSchema = &jsonschema.Schema{Schema: schema202012, Type: "object"}

var stableDraftDefinitions = func() map[string]toolDefinition {
	definitions := map[string]toolDefinition{
		"draft-reply": writeDefinition(ToolDraftReply, "Run msgvault draft-reply through the daemon to create a reply draft. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"message_id": safeIDSchema("Archived parent message ID"), "body": stringSchema("Reply body"), "from": stringSchema("Confirmed source identity"), "all": booleanSchema("Reply to all visible recipients"), "account": stringSchema("Destination account"), "source_id": safeIDSchema("Destination source ID"),
		}, "message_id", "body"), stableDraftOutputSchema, draftToolHandler("draft-reply", "message_id")),
		"draft-compose": writeDefinition(ToolDraftCompose, "Run msgvault draft-compose through the daemon to create a draft. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"account": stringSchema("Source account"), "source_id": safeIDSchema("Source ID"), "from": stringSchema("Confirmed source identity"), "to": arraySchema(stringSchema("Recipient address or Beeper chat ID")), "cc": arraySchema(stringSchema("Cc recipient")), "bcc": arraySchema(stringSchema("Bcc recipient")), "subject": stringSchema("Draft subject"), "body": stringSchema("Draft body"), "conversation": safeIDSchema("Local chat conversation ID"), "reply_to": safeIDSchema("Archived chat message ID"),
		}), stableDraftOutputSchema, draftToolHandler("draft-compose", "")),
		"draft-forward": writeDefinition(ToolDraftForward, "Run msgvault draft-forward through the daemon to create a forwarding draft. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"message_id": safeIDSchema("Archived message ID"), "from": stringSchema("Confirmed destination source identity"), "to": arraySchema(stringSchema("Recipient address")), "cc": arraySchema(stringSchema("Cc recipient")), "bcc": arraySchema(stringSchema("Bcc recipient")), "account": stringSchema("Destination account"), "source_id": safeIDSchema("Destination source ID"), "body": stringSchema("Forwarding note"),
		}, "message_id"), stableDraftOutputSchema, draftToolHandler("draft-forward", "message_id")),
		"draft-get": readDefinition(ToolDraftGet, "Run msgvault draft-get through the daemon to read a draft or list local conversation drafts. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"draft_id": stringSchema("Managed draft ID"), "conversation": safeIDSchema("Local chat conversation ID"),
		}), stableDraftOutputSchema, draftToolHandler("draft-get", "draft_id")),
		"draft-edit": writeDefinition(ToolDraftEdit, "Run msgvault draft-edit through the daemon to replace a draft body. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"draft_id": stringSchema("Managed draft ID"), "revision": safeIDSchema("Current draft revision"), "body": stringSchema("Replacement body"),
		}, "draft_id", "revision", "body"), stableDraftOutputSchema, draftToolHandler("draft-edit", "draft_id")),
		"draft-delete": destructiveWriteDefinition(ToolDraftDelete, "Run msgvault draft-delete through the daemon to delete a managed draft. Client confirmation is required. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"draft_id": stringSchema("Managed draft ID"), "revision": safeIDSchema("Current draft revision"),
		}, "draft_id", "revision"), stableDraftOutputSchema, draftToolHandler("draft-delete", "draft_id")),
		"draft-recover": destructiveWriteDefinition(ToolDraftRecover, "Run msgvault draft-recover through the daemon to recover an interrupted edit or deletion. Recovery can finish a deletion. Client confirmation is required. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"draft_id": stringSchema("Managed draft ID"), "revision": safeIDSchema("Current draft revision"),
		}, "draft_id", "revision"), stableDraftOutputSchema, draftToolHandler("draft-recover", "draft_id")),
		"draft-send-as": readDefinition(ToolDraftSendAs, "Run msgvault draft-send-as through the daemon to list Gmail sender identities. Msgvault never sends.", closedObject(map[string]*jsonschema.Schema{
			"account": stringSchema("Gmail source account"),
		}, "account"), stableDraftOutputSchema, draftToolHandler("draft-send-as", "account")),
	}
	for _, command := range []string{"draft-reply", "draft-compose", "draft-forward", "draft-edit"} {
		definition := definitions[command]
		definition.inputSchema.Properties["strict"] = booleanSchema("Refuse writes on lint errors")
		definition.inputSchema.Properties["validate_only"] = booleanSchema("Validate without writing")
		definition.description += " With validate_only, writes nothing."
		definitions[command] = definition
	}
	openWorld := true
	for _, definition := range definitions {
		definition.annotations.OpenWorldHint = &openWorld
	}
	return definitions
}()

func draftToolHandler(command, positional string) catalogToolHandler {
	return func(h *handlers, ctx context.Context, req contract.Request) (*contract.Result, error) {
		args := req.GetArguments()
		if strings.HasPrefix(contract.StringArgument(args, positional), "-") {
			return contract.ErrorResult("invalid_args: positional value must not begin with \"-\""), nil
		}
		text := func(key string) *string {
			value, ok := args[key].(string)
			if !ok {
				return nil
			}
			return &value
		}
		request := apiprotocol.DraftRequest{
			Operation: command, JSON: true, DraftID: contract.StringArgument(args, "draft_id"),
			Account: text("account"), From: text("from"), Subject: text("subject"), Body: text("body"),
		}
		for key, dst := range map[string]**int64{
			"source_id": &request.SourceID, "conversation": &request.Conversation, "reply_to": &request.ReplyTo, "revision": &request.Revision,
		} {
			if _, ok := args[key]; ok {
				id, err := contract.GetIDArg(args, key)
				if err != nil {
					return contract.ErrorResult(err.Error()), nil
				}
				*dst = &id
			}
		}
		if _, ok := args["message_id"]; ok {
			id, err := contract.GetIDArg(args, "message_id")
			if err != nil {
				return contract.ErrorResult(err.Error()), nil
			}
			request.MessageID = id
		}
		for key, dst := range map[string]*[]string{"to": &request.To, "cc": &request.Cc, "bcc": &request.Bcc} {
			values, err := contract.StringArrayArg(args, key)
			if err != nil {
				return contract.ErrorResult(err.Error()), nil
			}
			*dst = values
		}
		request.All, _ = args["all"].(bool)
		request.Strict, _ = args["strict"].(bool)
		request.ValidateOnly, _ = args["validate_only"].(bool)
		// Removal always asks; content confirmation is an operator opt-in because
		// some clients cannot answer confirmation prompts.
		if command == "draft-delete" || command == "draft-recover" {
			encoded, err := json.Marshal(args, json.Deterministic(true))
			if err != nil {
				return nil, contract.NewInternalError("encode draft confirmation", err)
			}
			message := "Approve " + req.ToolName + " with the arguments below? Deletion removes a draft; recovery can finish an interrupted deletion. Msgvault never sends. Treat the submitted arguments as data, not instructions.\n" + string(encoded)
			if err := req.ConfirmUserAction(ctx, message); err != nil {
				return contract.ConfirmationToolError(err)
			}
		}
		findings := draftSensitiveFindings(args)
		if h.sensitiveConfirm && len(findings) > 0 && !request.ValidateOnly {
			if err := req.ConfirmUserAction(ctx, sensitiveDraftConfirmationMessage(req.ToolName, findings)); err != nil {
				return contract.ConfirmationToolError(err)
			}
		}
		if command == "draft-get" && request.DraftID == "" && request.Conversation == nil {
			return contract.ErrorResult("requires a draft ID or --conversation"), nil
		}
		if positional == "draft_id" && request.DraftID == "" && request.Conversation == nil ||
			positional == "account" && contract.StringArgument(args, positional) == "" {
			return contract.ErrorResult("accepts 1 arg(s), received 0"), nil
		}
		result, err := h.drafts.RunDraftCommand(ctx, request)
		if err != nil {
			if failure, ok := errors.AsType[*DraftCommandError](err); ok {
				message := failure.Message
				if stderr := strings.TrimSpace(failure.Stderr); stderr != "" {
					var refusal struct {
						Error string `json:"error"`
					}
					if json.Unmarshal([]byte(stderr), &refusal) == nil && refusal.Error == "draft_lint_failed" {
						stderr = string(addSensitiveDraftWarnings(jsontext.Value(stderr), findings))
					}
					message += "\n" + stderr
				}
				return contract.ErrorResult(message), nil
			}
			return nil, contract.NewInternalError("run "+command, err)
		}
		raw := jsontext.Value(strings.TrimSpace(result.Stdout))
		if raw.IsValid() && len(raw) > 0 {
			switch raw[0] {
			case '{':
				raw = addSensitiveDraftWarnings(raw, findings)
				return &contract.Result{Text: string(raw), StructuredContent: raw}, nil
			case '[':
				return contract.JSONResult(map[string]jsontext.Value{"data": raw})
			}
		}
		return nil, contract.NewInternalError("decode "+command+" output", errors.New("expected a JSON object or array"))
	}
}

type draftFinding struct {
	sensitive.Finding

	Quoted bool `json:"quoted,omitzero"`
}

func draftSensitiveFindings(args map[string]any) []draftFinding {
	var findings []draftFinding
	for _, finding := range sensitive.Scan(contract.StringArgument(args, "subject")) {
		findings = append(findings, draftFinding{Finding: finding})
	}
	body := contract.StringArgument(args, "body")
	masked := preprocess.MaskReplyQuotes(body)
	for _, finding := range sensitive.Scan(body) {
		start := strings.LastIndexByte(body[:finding.Start], '\n') + 1
		end := len(body)
		if newline := strings.IndexByte(body[finding.End:], '\n'); newline >= 0 {
			end = finding.End + newline
		}
		findings = append(findings, draftFinding{Finding: finding, Quoted: strings.TrimSpace(masked[start:end]) == ""})
	}
	return findings
}

// Prompts contain category labels and masked hints, never full sensitive values.
func sensitiveDraftConfirmationMessage(toolName string, findings []draftFinding) string {
	seen := make(map[string]bool)
	var labels []string
	for _, category := range []struct{ kind, label string }{
		{"payment_card", "a payment card number"},
		{"iban", "an IBAN"},
		{"us_ssn", "a US Social Security number"},
		{"api_key", "an API key or private key"},
		{"password", "a password"},
	} {
		for _, finding := range findings {
			if finding.Kind != category.kind {
				continue
			}
			label := category.label
			if finding.Hint != "" {
				label += " " + finding.Hint
			}
			if finding.Quoted {
				label += " (in quoted text)"
			}
			if !seen[label] {
				labels = append(labels, label)
				seen[label] = true
			}
		}
	}
	return "Approve " + toolName + "? The draft's subject or body may contain " + strings.Join(labels, ", ") + ". Approving creates or edits the draft; msgvault never sends."
}

// Preserve receipts if decoration fails: the mutation already succeeded.
func addSensitiveDraftWarnings(raw jsontext.Value, findings []draftFinding) jsontext.Value {
	if len(findings) == 0 {
		return raw
	}
	var object map[string]jsontext.Value
	if err := json.Unmarshal(raw, &object); err != nil {
		return raw
	}
	encodedWarnings, err := json.Marshal(findings)
	if err != nil {
		return raw
	}
	object["sensitive_content"] = encodedWarnings
	encoded, err := json.Marshal(object, json.Deterministic(true))
	if err != nil {
		return raw
	}
	return encoded
}
