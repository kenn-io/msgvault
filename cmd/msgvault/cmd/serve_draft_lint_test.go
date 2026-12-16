package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/draftlint"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func lintRun(t *testing.T, a *storeAPIAdapter, grant *agentgrant.Grant, args ...string) ([]api.CLIRunEvent, error) {
	t.Helper()
	var events []api.CLIRunEvent
	req := api.CLIRunRequest{Args: args, Grant: grant}
	//nolint:unparam // The event callback contract requires an error return.
	var emit = func(e api.CLIRunEvent) error { events = append(events, e); return nil }
	switch args[0] {
	case "draft-reply":
		return eventsWithError(&events, func() error { return a.runCLIReplyDraft(t.Context(), req, emit) })
	case "draft-compose":
		return eventsWithError(&events, func() error { return a.runCLIComposeDraft(t.Context(), req, emit) })
	case "draft-forward":
		return eventsWithError(&events, func() error { return a.runCLIForwardDraft(t.Context(), req, emit) })
	default:
		return eventsWithError(&events, func() error { return a.runCLIDraftLifecycle(t.Context(), req, emit) })
	}
}
func eventsWithError(events *[]api.CLIRunEvent, run func() error) ([]api.CLIRunEvent, error) {
	err := run()
	return *events, err
}
func lintObject(t *testing.T, events []api.CLIRunEvent) map[string]any {
	t.Helper()
	require.NotEmpty(t, events)
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(events[0].Data), &got))
	return got
}
func assertDraftRows(t *testing.T, st *store.Store) {
	t.Helper()
	for _, table := range []string{"imap_drafts", "gmail_drafts", "chat_drafts", "beeper_drafts", "attachments"} {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&n))
		assert.Zero(t, n, table)
	}
}
func TestDraftReplyStrictRefuses(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	calls := 0
	a.draftClientFactory = func(context.Context, *store.Source) (*imaplib.Client, error) {
		calls++
		return nil, errors.New("unexpected provider call")
	}
	args := []string{"draft-reply", strconv.FormatInt(f.parentID, 10), "--from", testutil.IMAPTestUsername, "--body", "Hi FIRST_NAME", "--strict"}
	events, err := lintRun(t, a, nil, append(args, "--json")...)
	require.EqualError(err, "draft_lint_failed")
	got := lintObject(t, events)
	assert.Equal("refused", got["status"])
	assert.Equal(cliStreamStderr, events[0].Type)
	events, err = lintRun(t, a, nil, args...)
	require.EqualError(err, "draft_lint_failed")
	require.NotEmpty(events)
	assert.Contains(events[0].Data, "Refused.")
	assert.Contains(events[0].Data, "error: The text contains a template placeholder.")
	for _, code := range []string{"draft_lint_failed", "unresolved_placeholder"} {
		assert.NotContains(events[0].Data, code)
	}
	assert.NotContains(events[0].Data, `{"`)
	args = []string{"draft-forward", strconv.FormatInt(f.parentID, 10), "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", "a@example.com", "--body", "FIRST_NAME", "--json"}
	events, err = lintRun(t, a, nil, append(args, "--validate-only")...)
	require.NoError(err)
	assert.Equal(false, lintObject(t, events)["valid"])
	_, err = lintRun(t, a, nil, append(args, "--strict")...)
	require.EqualError(err, "draft_lint_failed")
	assert.Zero(calls)
	assertDraftRows(t, f.store)
}

func TestDraftLintRepeatedFindingsOutput(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	in := draftlint.Input{Channel: "chat", Body: "FIRST_NAME LAST_NAME <URL> <URL>"}
	result := draftlint.Check(in)
	var events []api.CLIRunEvent
	emit := func(event api.CLIRunEvent) error { events = append(events, event); return nil }
	require.NoError(emitValidatedDraft(emit, result, in, false))
	require.Len(events, 1)
	assert.Equal(1, strings.Count(events[0].Data, "error: The text contains a template placeholder."))
	assert.Equal(1, strings.Count(events[0].Data, "warn: The text contains a template placeholder."))
	events = nil
	require.NoError(emitValidatedDraft(emit, result, in, true))
	got := lintObject(t, events)
	warnings, ok := got["warnings"].([]any)
	require.True(ok)
	assert.Len(warnings, 4)
}

func TestDraftCreateLocalFailureReportsLint(t *testing.T) {
	for _, provider := range []string{"imap", "gmail"} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/json=%t", provider, asJSON), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				var events []api.CLIRunEvent
				var err error
				if provider == "imap" {
					f := newDraftReplyFixture(t)
					conversation, createErr := f.store.EnsureConversation(t.Context(), f.source.ID, "stale", "Stale")
					require.NoError(createErr)
					_, createErr = f.store.PersistMessage(&store.MessagePersistData{Message: &store.Message{SourceID: f.source.ID, SourceMessageID: "Drafts|1", ConversationID: conversation, MessageType: store.MessageTypeEmail, Subject: sql.NullString{String: "Stale", Valid: true}}, BodyText: sql.NullString{String: "stale", Valid: true}, RawMIME: []byte("Subject: Stale\r\n\r\nstale\r\n")})
					require.NoError(createErr)
					args := []string{"--body", "FIRST_NAME"}
					if asJSON {
						args = append(args, "--json")
					}
					events, err = f.run(t, f.grantedAdapter(), args...)
					require.EqualError(err, "remote_accepted_local_failed")
				} else {
					f := newSQLiteGmailDraftTestFixture(t)
					_, createErr := f.store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_gmail_create BEFORE INSERT ON gmail_drafts BEGIN SELECT RAISE(FAIL, 'injected failure'); END`)
					require.NoError(createErr)
					events, err = f.create(t, "FIRST_NAME", asJSON)
					require.EqualError(err, "remote_accepted_local_failed")
					assert.Equal(1, f.client.createCalls)
				}
				require.Len(events, 1)
				assert.Equal(cliStreamStderr, events[0].Type)
				if asJSON {
					assert.Contains(events[0].Data, `"code":"unresolved_placeholder"`)
				} else {
					assert.Contains(events[0].Data, "error: The text contains a template placeholder.")
				}
			})
		}
	}
}
func TestDraftReplyLintAndProvenanceWarnings(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newDraftReplyFixture(t)
	events, err := f.run(t, f.grantedAdapter(), "--body", "Hi FIRST_NAME", "--json")
	require.NoError(err)
	warnings, ok := lintObject(t, events)["warnings"].([]any)
	require.True(ok)
	require.NotEmpty(warnings)
	first, ok := warnings[0].(map[string]any)
	require.True(ok)
	assert.Equal("unresolved_placeholder", first["code"])
	assert.Equal("error", first["severity"])
	found := false
	for _, w := range warnings {
		warning, ok := w.(map[string]any)
		require.True(ok)
		found = found || warning["code"] == "recipient_provenance"
	}
	assert.True(found)
}

func TestValidateOnlyWritesNothing(t *testing.T) {
	assert := assert.New(t)

	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	a.draftClientFactory = func(context.Context, *store.Source) (*imaplib.Client, error) {
		assert.Fail("validation contacted provider")
		return nil, errors.New("unexpected call")
	}
	events, err := f.run(t, a, "--body", "Hi FIRST_NAME", "--validate-only", "--strict", "--json")
	require.NoError(t, err)
	got := lintObject(t, events)
	assert.Equal("validated", got["status"])
	assert.Equal(false, got["valid"])
	assert.NotContains(got, "draft_id")
	assert.NotContains(got, "recipient_provenance_status")
	assertDraftRows(t, f.store)
}
func TestGmailDraftReplyValidateOnlyChecksScopes(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	_, state := setupCommandOAuth(t)
	putCommandToken(t, state, f.source.Identifier, []string{oauth.ScopeGmailCompose})
	state.cfg.OAuth.Tokens.ReadCommand = testutil.SecretCommand(t, "read-once")
	f.adapter.config = state.cfg
	var events []api.CLIRunEvent
	err := f.adapter.runCLIReplyDraft(withInvocation(t.Context(), state), api.CLIRunRequest{Args: []string{
		"draft-reply", strconv.FormatInt(f.parentID, 10), "--body", "Thanks", "--validate-only", "--json",
	}}, func(event api.CLIRunEvent) error {
		events = append(events, event)
		return nil
	})
	require.EqualError(t, err, "insufficient_scope")
	assert.Empty(t, events)
	assert.Zero(t, f.client.listCalls)
	assert.Zero(t, f.client.createCalls)
	assertDraftRows(t, f.store)
}

func TestValidateOnlyReplyAllMatchesCreate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newDraftReplyFixture(t)
	raw, err := f.store.GetMessageRawContext(t.Context(), f.parentID)
	require.NoError(err)
	require.NoError(f.store.UpsertMessageRaw(f.parentID, bytes.Replace(raw, []byte("Subject:"), []byte("Cc: copy@example.com\r\nSubject:"), 1)))
	a := f.grantedAdapter()
	events, err := f.run(t, a, "--body", "ok", "--all", "--validate-only", "--json")
	require.NoError(err)
	recipients, ok := lintObject(t, events)["recipients"].(map[string]any)
	require.True(ok)
	events, err = f.run(t, a, "--body", "ok", "--all", "--json")
	require.NoError(err)
	var created draftReplyOutput
	require.NoError(json.Unmarshal([]byte(events[0].Data), &created))
	raw, err = f.store.GetMessageRawContext(t.Context(), created.MessageID)
	require.NoError(err)
	parsed, err := msgmime.Parse(raw)
	require.NoError(err)
	assert.Equal([]any{"copy@example.com"}, recipients["cc"])
	for _, field := range []struct {
		name   string
		values []msgmime.Address
	}{{"to", parsed.To}, {"cc", parsed.Cc}, {"bcc", parsed.Bcc}} {
		values := make([]any, 0, len(field.values))
		for _, v := range field.values {
			values = append(values, v.Email)
		}
		assert.Equal(values, recipients[field.name], field.name)
	}
}

func TestDraftLintParsers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	for _, flag := range []string{"strict", "validate-only", "override-reply-gates"} {
		for _, value := range []string{"", "=true", "=false", "=invalid", "duplicate"} {
			flags := []string{"--" + flag + value}
			if value == "duplicate" {
				flags = []string{"--" + flag + "=false", "--" + flag}
			}
			args := append([]string{"draft-reply", "1", "--body", "ok"}, flags...)
			parsed, err := parseDraftReplyArgs(args)
			if value == "=invalid" || value == "duplicate" {
				require.Error(err)
				continue
			}
			require.NoError(err)
			enabled := value != "=false"
			want := draftLintOptions{}
			switch flag {
			case "strict":
				want.Strict = enabled
			case "validate-only":
				want.ValidateOnly = enabled
			case "override-reply-gates":
				want.OverrideReplyGates = enabled
			}
			assert.Equal(want, parsed.draftLintOptions)
		}
	}

	got, err := parseDraftComposeArgs([]string{"draft-compose", "--source-id", "1", "--to", "a@example.com", "--body", "ok", "--strict"})
	require.NoError(err)
	assert.True(got.Strict)
	forward, err := parseDraftForwardArgs([]string{"draft-forward", "1", "--source-id", "1", "--to", "a@example.com", "--body", "ok", "--validate-only"})
	require.NoError(err)
	assert.True(forward.ValidateOnly)

	for _, command := range []string{"draft-get", "draft-delete", "draft-recover"} {
		args := []string{command, "draft"}
		if command != "draft-get" {
			args = append(args, "--revision", "1")
		}
		for _, flag := range []string{"strict", "validate-only"} {
			_, err := parseDraftLifecycleArgs(append(append([]string{}, args...), "--"+flag+"=false"))
			require.NoError(err)
			_, err = parseDraftLifecycleArgs(append(append([]string{}, args...), "--"+flag))
			require.Error(err)
		}
	}
}

func TestValidateOnlyEditWritesNothing(t *testing.T) {
	t.Run("imap", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		f := newDraftReplyFixture(t)
		a := f.grantedAdapter()
		events, err := f.run(t, a, "--body", "ok", "--json")
		require.NoError(err)
		var created draftReplyOutput
		require.NoError(json.Unmarshal([]byte(events[0].Data), &created))
		before, err := f.store.GetMessageRawContext(t.Context(), created.MessageID)
		require.NoError(err)
		a.draftClientFactory = func(context.Context, *store.Source) (*imaplib.Client, error) {
			assert.Fail("edit validation contacted provider")
			return nil, errors.New("unexpected call")
		}
		events, err = lintRun(t, a, nil, "draft-edit", created.DraftID, "--revision", "1", "--body", "Hi FIRST_NAME", "--validate-only", "--json")
		require.NoError(err)
		assert.Equal(false, lintObject(t, events)["valid"])
		draft, err := f.store.GetIMAPDraftContext(t.Context(), created.DraftID)
		require.NoError(err)
		assert.Equal(int64(1), draft.Revision)
		assert.Nil(draft.Pending)
		after, err := f.store.GetMessageRawContext(t.Context(), created.MessageID)
		require.NoError(err)
		assert.Equal(before, after)
	})
	t.Run("gmail lock", func(t *testing.T) {
		f := newGmailDraftTestFixture(t)
		draft := f.seedDraft(t)
		f.client.getDraft.Message.ID = "gmail-message-external-attachment"
		f.client.getDraft.Message.Raw = gmailDraftTestRawWithAttachment("gmail-external-attachment@example.test")
		_, err := f.lifecycle(t, api.CLIRunDraftEditCommand, draft, "candidate")
		require.EqualError(t, err, "changed_externally")
		adopted, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
		require.NoError(t, err)
		ownership, err := f.store.AcquireSyncExecutionContext(t.Context(), f.source.ID)
		require.NoError(t, err)
		t.Cleanup(func() { _ = ownership.Release() })
		events, err := lintRun(t, f.adapter, nil, "draft-edit", adopted.DraftID, "--revision", strconv.FormatInt(adopted.Revision, 10), "--body", "candidate", "--validate-only", "--json")
		require.EqualError(t, err, "invalid_draft")
		assert.Empty(t, events)
	})
}

// New messages and forwards check both saved permission sets before a
// preview, as replies do, so a preview fails the way the save would.
func TestGmailNewDraftValidateOnlyChecksScopes(t *testing.T) {
	for _, command := range []string{"draft-compose", "draft-forward"} {
		for _, scope := range []string{oauth.ScopeGmailReadonly, oauth.ScopeGmailCompose} {
			t.Run(command+"/"+scope, func(t *testing.T) {
				f := newGmailDraftTestFixture(t)
				_, state := setupCommandOAuth(t)
				putCommandToken(t, state, f.source.Identifier, []string{scope})
				f.adapter.config = state.cfg
				args := []string{command}
				if command == "draft-forward" {
					args = append(args, strconv.FormatInt(f.parentID, 10))
				}
				args = append(args, "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", "to@example.test", "--body", "Thanks", "--validate-only", "--json")
				if command == "draft-compose" {
					args = append(args, "--subject", "Topic")
				}
				var events []api.CLIRunEvent
				emit := func(event api.CLIRunEvent) error {
					events = append(events, event)
					return nil
				}
				ctx := withInvocation(t.Context(), state)
				var err error
				if command == "draft-compose" {
					err = f.adapter.runCLIComposeDraft(ctx, api.CLIRunRequest{Args: args}, emit)
				} else {
					err = f.adapter.runCLIForwardDraft(ctx, api.CLIRunRequest{Args: args}, emit)
				}
				require.EqualError(t, err, "insufficient_scope")
				assert.Empty(t, events)
				assert.Zero(t, f.client.createCalls)
			})
		}
	}
}

// Editing a generated Gmail forward previews and saves like the IMAP path:
// the forwarded parts stay, and an empty note passes even under --strict.
func TestGmailForwardEditAllowsEmptyNote(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	var created []api.CLIRunEvent
	require.NoError(t, f.adapter.runCLIForwardDraft(t.Context(), api.CLIRunRequest{Args: []string{
		"draft-forward", strconv.FormatInt(f.parentID, 10), "--source-id", strconv.FormatInt(f.source.ID, 10),
		"--to", "to@example.test", "--body", "note", "--json",
	}}, func(e api.CLIRunEvent) error { created = append(created, e); return nil }))
	require.Len(t, created, 1)
	var out gmailDraftReplyOutput
	require.NoError(t, json.Unmarshal([]byte(created[0].Data), &out))
	draft, err := f.store.GetGmailDraft(out.DraftID)
	require.NoError(t, err)
	edit := func(body string, flags ...string) ([]api.CLIRunEvent, error) {
		t.Helper()
		var events []api.CLIRunEvent
		args := append([]string{"draft-edit", draft.DraftID, "--revision", strconv.FormatInt(draft.Revision, 10), "--body", body, "--json"}, flags...)
		err := f.adapter.runCLIDraftLifecycle(t.Context(), api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		})
		return events, err
	}
	for _, body := range []string{"updated note", ""} {
		events, err := edit(body, "--validate-only", "--strict")
		require.NoError(t, err, body)
		require.Len(t, events, 1)
		var preview struct {
			Status   string              `json:"status"`
			Valid    bool                `json:"valid"`
			Warnings []draftlint.Warning `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal([]byte(events[0].Data), &preview))
		assert.Equal(t, "validated", preview.Status)
		assert.True(t, preview.Valid, "%q: %v", body, preview.Warnings)
	}
	assert.Zero(t, f.client.getCalls)
	assert.Zero(t, f.client.updateCalls)

	currentRaw, err := f.store.GetMessageRaw(draft.CurrentMessageID)
	require.NoError(t, err)
	f.client.getDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
		ID: draft.CurrentReceipt.GmailMessageID, ThreadID: draft.CurrentReceipt.ThreadID, Raw: currentRaw,
	}}
	f.client.updateDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{
		ID: "edited-message", ThreadID: draft.CurrentReceipt.ThreadID,
	}}
	_, err = edit("", "--strict")
	require.NoError(t, err)
	assert.Equal(t, 1, f.client.updateCalls)
}

func TestGmailDraftEditValidateOnlyChecksScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newGmailDraftTestFixture(t)
	draft := f.seedDraft(t)
	_, state := setupCommandOAuth(t)
	putCommandToken(t, state, f.source.Identifier, oauth.ScopesGmailReadonly)
	f.adapter.config = state.cfg
	var scopeEvents []api.CLIRunEvent
	err := f.adapter.runCLIDraftLifecycle(withInvocation(t.Context(), state), api.CLIRunRequest{Args: []string{
		"draft-edit", draft.DraftID, "--revision", "1", "--body", "Thanks", "--validate-only", "--json",
	}}, func(event api.CLIRunEvent) error {
		scopeEvents = append(scopeEvents, event)
		return nil
	})
	require.EqualError(err, "insufficient_scope")
	assert.Empty(scopeEvents)
	assert.Zero(f.client.getCalls)
	assert.Zero(f.client.updateCalls)
}

func TestDraftChatPreviewAndLint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "synthetic")
	require.NoError(err)
	id, err := st.EnsureConversationWithType(source.ID, "C1", "channel", "General")
	require.NoError(err)
	a := &storeAPIAdapter{store: st}
	for _, scoped := range []bool{true, false} {
		grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, Sources: []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}}
		want := "invalid_destination"
		if !scoped {
			grant.Sources[0].Identifier = "other"
			want = "not_permitted"
		}
		_, err := lintRun(t, a, grant, "draft-compose", "--conversation", strconv.FormatInt(id, 10), "--reply-to", "99999", "--body", "Thanks", "--validate-only")
		require.EqualError(err, want)
	}
	events, err := lintRun(t, a, nil, "draft-compose", "--conversation", strconv.FormatInt(id, 10), "--body", "Hi Sam,", "--validate-only", "--json")
	require.NoError(err)
	assert.Nil(lintObject(t, events)["recipients"])
	_, err = lintRun(t, a, nil, "draft-compose", "--conversation", strconv.FormatInt(id, 10), "--body", "Hi FIRST_NAME", "--strict", "--json")
	require.EqualError(err, "draft_lint_failed")
	assertDraftRows(t, st)
	events, err = lintRun(t, a, nil, "draft-compose", "--conversation", strconv.FormatInt(id, 10), "--body", "FIRST_NAME", "--json")
	require.NoError(err)
	created := lintObject(t, events)
	assert.Contains(events[0].Data, "unresolved_placeholder")
	draftID, ok := created["draft_id"].(string)
	require.True(ok)
	draft, err := st.GetChatDraftContext(t.Context(), draftID)
	require.NoError(err)
	_, err = lintRun(t, a, nil, "draft-edit", draftID, "--revision", "1", "--body", "Hi FIRST_NAME", "--validate-only", "--json")
	require.NoError(err)
	after, err := st.GetChatDraftContext(t.Context(), draftID)
	require.NoError(err)
	assert.Equal(draft, after)
	_, err = lintRun(t, a, nil, "draft-edit", draftID, "--revision", "1", "--body", "LAST_NAME", "--strict", "--json")
	require.EqualError(err, "draft_lint_failed")
	after, err = st.GetChatDraftContext(t.Context(), draftID)
	require.NoError(err)
	assert.Equal(int64(1), after.Revision)
	events, err = lintRun(t, a, nil, "draft-edit", draftID, "--revision", "1", "--body", "LAST_NAME", "--json")
	require.NoError(err)
	assert.Contains(events[0].Data, "unresolved_placeholder")
}

func TestDraftBeeperPreviewAndLint(t *testing.T) {
	t.Run("blank", func(t *testing.T) {
		f := newBeeperDraftFixture(t)
		for _, edit := range []bool{false, true} {
			t.Run(fmt.Sprintf("edit=%t", edit), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)

				args := []string{"draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", beeperDraftTestChat}
				if edit {
					draft, err := f.create(t, nil, "existing")
					require.NoError(err)
					args = []string{"draft-edit", draft.DraftID, "--revision", strconv.FormatInt(draft.Revision, 10)}
				}
				beforeRequests, beforePatches := f.beeper.counts()
				events, err := lintRun(t, f.adapter, nil, append(args, "--body", "  ", "--validate-only", "--json")...)
				require.NoError(err)
				got := lintObject(t, events)
				assert.Equal(false, got["valid"])
				warnings, ok := got["warnings"].([]any)
				require.True(ok)
				require.Len(warnings, 1)
				warning, ok := warnings[0].(map[string]any)
				require.True(ok)
				assert.Equal("empty_body", warning["code"])
				_, err = lintRun(t, f.adapter, nil, append(args, "--body", "\x00", "--validate-only", "--json")...)
				require.EqualError(err, "invalid_args")
				_, err = lintRun(t, f.adapter, nil, append(args, "--body", "  ")...)
				require.EqualError(err, "invalid_args")
				requests, patches := f.beeper.counts()
				assert.Equal(beforeRequests, requests)
				assert.Equal(beforePatches, patches)
			})
		}
	})
	t.Run("archived", func(t *testing.T) {
		f := newBeeperDraftFixture(t)
		for _, otherAccount := range []bool{false, true} {
			t.Run(fmt.Sprintf("other_account=%t", otherAccount), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)

				chatID := "!missing:beeper.local"
				if otherAccount {
					other, err := f.store.GetOrCreateSource("beeper", "other-account")
					require.NoError(err)
					_, err = f.store.EnsureConversationWithType(other.ID, chatID, "channel", "Other chat")
					require.NoError(err)
				}
				_, err := lintRun(t, f.adapter, nil, "draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", chatID, "--body", "Thanks", "--validate-only", "--json")
				require.EqualError(err, "chat_not_found")
				require.ErrorContains(errors.Unwrap(err), "not archived under the selected source")
				requests, patches := f.beeper.counts()
				assert.Zero(requests)
				assert.Zero(patches)
				assertDraftRows(t, f.store)
			})
		}
	})
	t.Run("pending and duplicate", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		f := newBeeperDraftFixture(t)
		draft, err := f.store.CreateBeeperDraftContext(t.Context(), f.source.ID, beeperDraftTestChat, "original")
		require.NoError(err)
		grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, Sources: []agentgrant.SourceRef{{ID: f.source.ID, Type: f.source.SourceType, Identifier: f.source.Identifier}}}
		events, err := lintRun(t, f.adapter, grant, "draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", "  "+beeperDraftTestChat+"  ", "--body", "Thanks", "--validate-only", "--json")
		require.EqualError(err, "draft_exists")
		assert.Equal(draft.DraftID, lintObject(t, events)["draft_id"])
		_, err = lintRun(t, f.adapter, nil, "draft-edit", draft.DraftID, "--revision", "1", "--body", "Hi FIRST_NAME", "--validate-only", "--json")
		require.EqualError(err, "pending_operation")
		pending, err := f.store.GetBeeperDraftContext(t.Context(), draft.DraftID)
		require.NoError(err)
		assert.Equal(draft, pending)
		draft, err = f.store.FinishBeeperDraftContext(t.Context(), draft.DraftID, draft.Revision, "original")
		require.NoError(err)
		_, err = lintRun(t, f.adapter, nil, "draft-edit", draft.DraftID, "--revision", "1", "--body", "Hi FIRST_NAME", "--validate-only", "--json")
		require.NoError(err)
		requests, patches := f.beeper.counts()
		assert.Zero(requests)
		assert.Zero(patches)
		after, err := f.store.GetBeeperDraftContext(t.Context(), draft.DraftID)
		require.NoError(err)
		assert.Equal(draft, after)
	})
	t.Run("lint", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		f := newBeeperDraftFixture(t)
		_, err := lintRun(t, f.adapter, nil, "draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", beeperDraftTestChat, "--body", "Hi FIRST_NAME", "--strict", "--json")
		require.EqualError(err, "draft_lint_failed")
		requests, patches := f.beeper.counts()
		assert.Zero(requests)
		assert.Zero(patches)
		assertDraftRows(t, f.store)
		created, err := f.run(t, nil, "draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--to", beeperDraftTestChat, "--body", "FIRST_NAME")
		require.NoError(err)
		require.NotEmpty(created.Warnings)
		assert.Equal("unresolved_placeholder", created.Warnings[0].Code)
		_, err = f.run(t, nil, "draft-edit", created.DraftID, "--revision", "1", "--body", "LAST_NAME", "--strict")
		require.EqualError(err, "draft_lint_failed")
		after, err := f.store.GetBeeperDraftContext(t.Context(), created.DraftID)
		require.NoError(err)
		assert.Equal(int64(1), after.Revision)
	})
}

func addReplyThreadMessage(t *testing.T, f draftReplyFixture, from string) int64 {
	t.Helper()
	ref, err := f.store.MessageConversation(t.Context(), f.parentID)
	require.NoError(t, err)
	sender, err := f.store.EnsureParticipant(from, "", "example.test")
	require.NoError(t, err)
	id, err := f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: f.source.ID, SourceMessageID: "INBOX|" + from, ConversationID: ref.ConversationID,
			MessageType: store.MessageTypeEmail, SenderID: sql.NullInt64{Int64: sender, Valid: true},
			SentAt: sql.NullTime{Time: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), Valid: true},
		},
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{from}}},
	})
	require.NoError(t, err)
	return id
}

func TestDraftReplyLatestMine(t *testing.T) {
	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	require.NoError(t, f.store.AddAccountIdentity(f.source.ID, "alias@example.test", "manual"))
	addReplyThreadMessage(t, f, "ALIAS@example.test")
	events, err := f.run(t, a, "--body", "Thanks", "--strict", "--json")
	require.EqualError(t, err, "draft_lint_failed")
	assert.Contains(t, events[0].Data, "latest_message_is_mine")
	events, err = f.run(t, a, "--body", "Thanks", "--validate-only", "--json")
	require.NoError(t, err)
	assert.Equal(t, false, lintObject(t, events)["valid"])
	_, err = f.run(t, a, "--body", "Hi {{name}}", "--strict", "--override-reply-gates")
	require.EqualError(t, err, "draft_lint_failed")
	assertDraftRows(t, f.store)
	events, err = f.run(t, a, "--body", "Thanks", "--strict", "--override-reply-gates", "--json")
	require.NoError(t, err)
	var receipt draftReplyOutput
	require.NoError(t, json.Unmarshal([]byte(events[0].Data), &receipt))
	assert.Equal(t, "created", receipt.Status)
	require.NotEmpty(t, receipt.Warnings)
	assert.Equal(t, "latest_message_is_mine", receipt.Warnings[0].Code)
	assert.Equal(t, "warn", receipt.Warnings[0].Severity)
}

func TestDraftReplyPartialCheck(t *testing.T) {
	for _, tc := range []struct {
		name     string
		read     agentgrant.Permission
		wantPart string
	}{
		{"write only", "", "who the message was addressed to"},
		{"limited", agentgrant.PermissionMessageRead, "the newest message in the thread"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDraftReplyFixture(t)
			a := f.grantedAdapter()
			ref := draftSourceRef(f.source)
			ref.SenderKeys = []string{store.NormalizeIdentifierForCompare(testutil.IMAPTestUsername)}
			grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate}, Sources: []agentgrant.SourceRef{ref}}
			if tc.read != "" {
				grant.Permissions = append(grant.Permissions, tc.read)
				grant.Sources[0].IncomingSenderKeys = []string{"sender@example.com", testutil.IMAPTestUsername}
			}
			addReplyThreadMessage(t, f, testutil.IMAPTestUsername)
			refuse := func() string {
				t.Helper()
				events, err := f.runAs(t, a, grant, "--body", "Thanks", "--strict", "--override-reply-gates", "--json")
				require.EqualError(t, err, "draft_lint_failed")
				require.Len(t, events, 1)
				return events[0].Data
			}
			before := refuse()
			hidden := addReplyThreadMessage(t, f, "hidden@example.test")
			assert.Equal(t, before, refuse())
			_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind("UPDATE messages SET sent_at = NULL WHERE id = ?"), hidden)
			require.NoError(t, err)
			assert.Equal(t, before, refuse())
			_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind("UPDATE messages SET received_at = ? WHERE id = ?"), time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), hidden)
			require.NoError(t, err)
			assert.Contains(t, before, tc.wantPart)
			assert.NotContains(t, before, "@")
			assert.NotContains(t, before, "Parent body")
			assertDraftRows(t, f.store)

			events, err := f.runAs(t, a, grant, "--body", "Thanks", "--json")
			require.NoError(t, err)
			var receipt draftReplyOutput
			require.NoError(t, json.Unmarshal([]byte(events[0].Data), &receipt))
			require.Equal(t, "created", receipt.Status)
			warnings := receipt.Warnings
			if tc.read != "" {
				require.Len(t, warnings, 2)
				assert.Equal(t, "latest_message_is_mine", warnings[0].Code)
				warnings = warnings[1:]
			}
			require.Len(t, warnings, 1)
			assert.Equal(t, "thread_check_partial", warnings[0].Code)
			assert.Equal(t, "warn", warnings[0].Severity)
			assert.Contains(t, warnings[0].Message, "partial")
			assert.Contains(t, before, warnings[0].Message)

			grant.Permissions = append(grant.Permissions, agentgrant.PermissionSearchRead)
			grant.Sources[0].IncomingSenderKeys = nil
			events, err = f.runAs(t, a, grant, "--body", "Thanks", "--strict", "--validate-only", "--json")
			require.NoError(t, err)
			assert.Equal(t, true, lintObject(t, events)["valid"])
			assert.NotContains(t, events[0].Data, "thread_check_partial")
		})
	}
}

func TestDraftReplyUnverifiableThread(t *testing.T) {
	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	thread, err := a.replyThreadLint(t.Context(), nil, nil, f.source.ID, 0, f.parentID, nil)
	require.NoError(t, err)
	assert.Contains(t, thread.Partial, "the thread this message belongs to")

	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind("UPDATE messages SET sent_at = NULL WHERE id = ?"), f.parentID)
	require.NoError(t, err)
	events, err := f.run(t, a, "--body", "Thanks", "--strict")
	require.EqualError(t, err, "draft_lint_failed")
	assert.Contains(t, events[0].Data, "the newest message in the thread")
	events, err = f.run(t, a, "--body", "Thanks", "--json")
	require.NoError(t, err)
	assert.Equal(t, "created", lintObject(t, events)["status"])
	assert.Contains(t, events[0].Data, "thread_check_partial")
}

func TestGmailDraftReplyCcOnly(t *testing.T) {
	f := newGmailDraftTestFixture(t)
	require.NoError(t, f.store.AddAccountIdentity(f.source.ID, "SHOP@example.test", "manual"))
	setDraftParentRecipient(t, f.store, f.parentID, "cc")
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind("UPDATE messages SET sent_at = ? WHERE id = ?"), time.Now(), f.parentID)
	require.NoError(t, err)
	args := []string{"draft-reply", strconv.FormatInt(f.parentID, 10), "--from", f.source.Identifier, "--body", "Thanks", "--json", "--strict"}
	events, err := lintRun(t, f.adapter, nil, args...)
	require.EqualError(t, err, "draft_lint_failed")
	assert.Contains(t, events[0].Data, "cc_only")
	assert.Zero(t, f.client.listCalls)
	assert.Zero(t, f.client.createCalls)
	events, err = lintRun(t, f.adapter, nil, append(args, "--override-reply-gates")...)
	require.NoError(t, err)
	assert.Equal(t, "created", lintObject(t, events)["status"])
	assert.Contains(t, events[0].Data, "cc_only")
}

func TestDraftChatReplyGates(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("slack", "T1:U1")
	require.NoError(t, err)
	id, err := st.EnsureConversationWithType(src.ID, "C1", "channel", "General")
	require.NoError(t, err)
	_, err = st.EnsureParticipantByIdentifier("slack", src.Identifier, "Owner")
	require.NoError(t, err)
	peer, err := st.EnsureParticipantByIdentifier("slack", "T1:U2", "Peer")
	require.NoError(t, err)
	target, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{SourceID: src.ID, ConversationID: id, SourceMessageID: "target", MessageType: "slack",
			SenderID: sql.NullInt64{Int64: peer, Valid: true}, SentAt: sql.NullTime{Time: time.Now(), Valid: true}},
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{peer}, DisplayNames: []string{"Peer"}}},
	})
	require.NoError(t, err)
	a := &storeAPIAdapter{store: st}
	args := []string{"draft-compose", "--conversation", strconv.FormatInt(id, 10), "--body", "Thanks", "--json", "--strict"}
	events, err := lintRun(t, a, nil, append(args, "--validate-only")...)
	require.NoError(t, err)
	assert.Equal(t, true, lintObject(t, events)["valid"])
	_, err = lintRun(t, a, nil, append(args, "--override-reply-gates")...)
	require.EqualError(t, err, "invalid_args")

	args = append(args, "--reply-to", strconv.FormatInt(target, 10))
	for _, preview := range []string{"--validate-only", "--validate-only=false"} {
		grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionMessageRead}}
		for _, ref := range []agentgrant.SourceRef{{Type: "slack", Identifier: "other"}, {Type: "slack", Identifier: src.Identifier, IncomingSenderKeys: []string{"allowed@example.test"}}} {
			grant.Sources = []agentgrant.SourceRef{ref}
			events, err = lintRun(t, a, grant, append(args, preview)...)
			require.EqualError(t, err, "not_permitted")
			assert.Empty(t, events)
		}
	}
	events, err = lintRun(t, a, nil, append(args, "--validate-only")...)
	require.NoError(t, err)
	assert.Equal(t, false, lintObject(t, events)["valid"])
	assert.Contains(t, events[0].Data, "not_addressed")
	_, err = lintRun(t, a, nil, args...)
	require.EqualError(t, err, "draft_lint_failed")
	assertDraftRows(t, st)
	events, err = lintRun(t, a, nil, append(args, "--override-reply-gates")...)
	require.NoError(t, err)
	assert.Equal(t, "created", lintObject(t, events)["status"])
	assert.Contains(t, events[0].Data, "not_addressed")
}

func TestDraftThreadDiscordUnresolvedParent(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("discord", "guild")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithType(src.ID, "C1", "channel", "General")
	require.NoError(t, err)
	me, err := st.EnsureParticipantByIdentifier("discord_user_id", "123", "Owner")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "123", "manual"))
	peer, err := st.EnsureParticipant("peer@example.test", "Peer", "example.test")
	require.NoError(t, err)
	ref := sql.NullString{String: `{"discord_message_type":19,"referenced_message_id":"missing-parent"}`, Valid: true}
	sent := sql.NullTime{Time: time.Now(), Valid: true}
	target, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message:  &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "question", MessageType: "discord", SentAt: sent},
		Metadata: &ref,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{peer}, EmailAddresses: []string{"peer@example.test"}},
			{Type: "mention", ParticipantIDs: []int64{me}},
		},
	})
	require.NoError(t, err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message:  &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "sibling", MessageType: "discord", SentAt: sent, IsFromMe: true},
		Metadata: &ref,
	})
	require.NoError(t, err)
	a := &storeAPIAdapter{store: st}
	args := []string{"draft-compose", "--conversation", strconv.FormatInt(conv, 10), "--reply-to", strconv.FormatInt(target, 10), "--body", "Thanks", "--json"}
	strict := slices.Concat(args, []string{"--strict", "--override-reply-gates"})
	events, err := lintRun(t, a, nil, append(strict, "--validate-only")...)
	require.NoError(t, err)
	assert.Equal(t, false, lintObject(t, events)["valid"])
	refuse := func(grant *agentgrant.Grant) string {
		t.Helper()
		events, err := lintRun(t, a, grant, strict...)
		require.EqualError(t, err, "draft_lint_failed")
		require.Len(t, events, 1)
		return events[0].Data
	}
	refusal := refuse(nil)
	assert.Contains(t, refusal, "the thread this message belongs to")
	assert.NotContains(t, refusal, "missing-parent")
	assertDraftRows(t, st)
	events, err = lintRun(t, a, nil, args...)
	require.NoError(t, err)
	var receipt chatDraftOutput
	require.NoError(t, json.Unmarshal([]byte(events[0].Data), &receipt))
	assert.Equal(t, "created", receipt.Status)
	require.Len(t, receipt.Warnings, 1)
	assert.Equal(t, "thread_check_partial", receipt.Warnings[0].Code)
	assert.Equal(t, "warn", receipt.Warnings[0].Severity)

	grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionMessageRead},
		Sources: []agentgrant.SourceRef{{Type: "discord", Identifier: src.Identifier, IncomingSenderKeys: []string{"peer@example.test"}}}}
	before := refuse(grant)
	sent.Time = sent.Time.Add(-time.Hour)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "missing-parent", MessageType: "discord", SentAt: sent})
	require.NoError(t, err)
	require.NoError(t, st.ResolveDeferredMessageRepliesContext(t.Context(), src.ID, "discord", 10))
	assert.Equal(t, before, refuse(grant))
	events, err = lintRun(t, a, nil, append(strict, "--validate-only")...)
	require.NoError(t, err)
	assert.Equal(t, true, lintObject(t, events)["valid"])
	assert.Contains(t, events[0].Data, "latest_message_is_mine")
}

func TestDraftReplyGatesThroughAgentCLI(t *testing.T) {
	f := newDraftReplyFixture(t)
	server := mcpDraftTestDaemon(t, f.grantedAdapter(), nil)
	addReplyThreadMessage(t, f, testutil.IMAPTestUsername)
	for _, read := range []bool{false, true} {
		permissions := []string{"draft.create"}
		if read {
			permissions = append(permissions, "message.read")
		}
		ctx := mcpDraftAgentContext(t, server, f.source.ID, permissions)
		root := newTestRootCmd()
		root.SetContext(ctx)
		root.AddCommand(newDraftReplyCommand())
		silenceUsageInRunE(root)
		root.SetArgs([]string{"draft-reply", strconv.FormatInt(f.parentID, 10), "--body", "Follow up", "--strict", "--override-reply-gates", "--json"})
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		err := root.ExecuteContext(ctx)
		if !read {
			require.Error(t, err)
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), "the newest message in the thread")
			assert.NotContains(t, stderr.String(), "latest_message_is_mine")
			assertDraftRows(t, f.store)
			continue
		}
		require.NoError(t, err)
		assert.Contains(t, stdout.String(), "latest_message_is_mine")
		assert.Contains(t, stdout.String(), `"status":"created"`)
	}
}

func TestDraftOverrideRequiresReply(t *testing.T) {
	for _, to := range []string{"recipient@example.test", beeperDraftTestChat} {
		_, err := parseDraftComposeArgs([]string{"draft-compose", "--source-id", "1", "--to", to, "--body", "Thanks", "--override-reply-gates"})
		require.EqualError(t, err, "invalid_args")
	}
	_, err := parseDraftComposeArgs([]string{"draft-compose", "--conversation", "1", "--body", "Thanks", "--override-reply-gates=false"})
	require.NoError(t, err)
	_, err = parseDraftForwardArgs([]string{"draft-forward", "1", "--source-id", "1", "--to", "recipient@example.test", "--override-reply-gates=false"})
	require.NoError(t, err)
	_, err = parseDraftForwardArgs([]string{"draft-forward", "1", "--source-id", "1", "--to", "recipient@example.test", "--override-reply-gates"})
	require.EqualError(t, err, "invalid_args")
}

func TestDraftReplyIgnoresUnsentDraft(t *testing.T) {
	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	_, err := f.run(t, a, "--body", "First draft", "--strict")
	require.NoError(t, err)
	events, err := f.run(t, a, "--body", "Another draft", "--strict", "--validate-only", "--json")
	require.NoError(t, err)
	assert.Equal(t, true, lintObject(t, events)["valid"])
}

func TestDraftReplyMixedDates(t *testing.T) {
	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	id := addReplyThreadMessage(t, f, testutil.IMAPTestUsername)
	date := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		received, internal any
		want               string
	}{
		{nil, nil, "thread_check_partial"},
		{date, nil, "latest_message_is_mine"},
		{nil, date, "latest_message_is_mine"},
	} {
		_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(
			"UPDATE messages SET sent_at = NULL, received_at = ?, internal_date = ? WHERE id = ?"), tc.received, tc.internal, id)
		require.NoError(t, err)
		args := []string{"--body", "Thanks", "--strict", "--json"}
		if tc.want == "thread_check_partial" {
			args = append(args, "--override-reply-gates")
		}
		events, err := f.run(t, a, args...)
		require.EqualError(t, err, "draft_lint_failed")
		assert.Contains(t, events[0].Data, tc.want)
		assert.Equal(t, tc.want == "thread_check_partial", strings.Contains(events[0].Data, "thread_check_partial"))
	}
	assertDraftRows(t, f.store)
}

func TestDraftReplyOriginalEnvelope(t *testing.T) {
	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	require.NoError(t, f.store.AddAccountIdentity(f.source.ID, "shop@example.test", "manual"))
	raw, err := f.store.GetMessageRaw(f.parentID)
	require.NoError(t, err)
	for _, tc := range []struct {
		role, snapshot, headers string
		ccOnly                  bool
	}{
		{"cc", "shop@example.test", "To: peer@example.test", true},
		{"to", "shop@example.test", "Cc: SHOP@example.test", false},
		{"to", "", "To: peer@example.test\r\nCc: SHOP@example.test", true},
		{"to", "peer@example.test", "To: peer@example.test\r\nCc: SHOP@example.test", true},
		{"cc", "shop@example.test", "To: peer@example.test\r\nTo: SHOP@example.test", false},
	} {
		_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind("UPDATE message_recipients SET recipient_type = ?, email_address = ? WHERE message_id = ? AND recipient_type IN ('to','cc')"), tc.role, tc.snapshot, f.parentID)
		require.NoError(t, err)
		require.NoError(t, f.store.UpsertMessageRaw(f.parentID, bytes.Replace(raw, []byte("To: "+testutil.IMAPTestUsername), []byte(tc.headers), 1)))
		events, err := f.run(t, a, "--body", "Thanks", "--validate-only", "--strict", "--json")
		require.NoError(t, err)
		assert.Equal(t, !tc.ccOnly, lintObject(t, events)["valid"])
		assert.Equal(t, tc.ccOnly, strings.Contains(events[0].Data, "cc_only"))
	}
}

func TestDraftReplyDelegatedOfflineParent(t *testing.T) {
	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	destination := draftSourceRef(f.source)
	destination.SenderKeys = []string{store.NormalizeIdentifierForCompare(testutil.IMAPTestUsername)}
	offline, err := f.store.GetOrCreateSource("mbox", "import@example.test")
	require.NoError(t, err)
	conv, err := f.store.EnsureConversation(t.Context(), offline.ID, "import", "Imported")
	require.NoError(t, err)
	grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionMessageRead}, Sources: []agentgrant.SourceRef{draftSourceRef(offline), destination}}
	owner, err := f.store.EnsureParticipant(testutil.IMAPTestUsername, "", "example.test")
	require.NoError(t, err)
	f.parentID, err = f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message:    &store.Message{SourceID: offline.ID, ConversationID: conv, SourceMessageID: "question", MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}},
		RawMIME:    []byte("From: sender@example.test\r\nSubject: Imported\r\nMessage-ID: <question@example.test>\r\n\r\nQuestion\r\n"),
		Recipients: []store.RecipientSet{{Type: "cc", ParticipantIDs: []int64{owner}, EmailAddresses: []string{testutil.IMAPTestUsername}}},
	})
	require.NoError(t, err)
	imported := f
	imported.source = offline
	addReplyThreadMessage(t, imported, testutil.IMAPTestUsername)
	events, err := f.runAs(t, a, grant, "--source-id", strconv.FormatInt(f.source.ID, 10), "--body", "Thanks", "--strict", "--json")
	require.EqualError(t, err, "draft_lint_failed")
	assert.Contains(t, events[0].Data, "cc_only")
	assert.Contains(t, events[0].Data, "latest_message_is_mine")
	assert.NotContains(t, events[0].Data, "thread_check_partial")
	assertDraftRows(t, f.store)
}

func TestDraftReplyIMAPSent(t *testing.T) {
	f := newDraftReplyFixture(t)
	id := addReplyThreadMessage(t, f, "historical@example.test")
	require.NoError(t, f.store.SetMessageMetadata(id, sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true}))
	events, err := f.run(t, f.grantedAdapter(), "--body", "Thanks", "--strict", "--json")
	require.EqualError(t, err, "draft_lint_failed")
	assert.Contains(t, events[0].Data, "latest_message_is_mine")
	assertDraftRows(t, f.store)
}

func TestDraftReplyGrantAliases(t *testing.T) {
	f := newDraftReplyFixture(t)
	other, err := f.store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	raw, err := f.store.GetMessageRaw(f.parentID)
	require.NoError(t, err)
	require.NoError(t, f.store.UpsertMessageRaw(f.parentID, bytes.Replace(raw, []byte("To: "), []byte("To: alias@example.test\r\nCc: "), 1)))
	ref := draftSourceRef(f.source)
	ref.SenderKeys = []string{store.NormalizeIdentifierForCompare(testutil.IMAPTestUsername)}
	grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionMessageRead}, Sources: []agentgrant.SourceRef{ref}}
	preview := func() string {
		t.Helper()
		events, err := f.runAs(t, f.grantedAdapter(), grant, "--body", "Thanks", "--strict", "--validate-only", "--json")
		require.NoError(t, err)
		require.Len(t, events, 1)
		return events[0].Data
	}
	before := preview()
	require.Contains(t, before, "cc_only")
	require.NoError(t, f.store.AddAccountIdentity(other.ID, "ALIAS@example.test", "manual"))
	assert.Equal(t, before, preview())
	// A grant follows a re-added source by type and identifier, not its old ID.
	grant.Sources = append(grant.Sources, agentgrant.SourceRef{ID: other.ID + 1, Type: other.SourceType, Identifier: other.Identifier})
	assert.NotContains(t, preview(), "cc_only")
	grant.Sources[1].IncomingSenderKeys = []string{"peer@example.test"}
	assert.Equal(t, before, preview())
}

func TestDraftChatUnknownIdentity(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "owner@example.test")
	require.NoError(t, err)
	id, err := st.EnsureConversationWithType(src.ID, "group", "group_chat", "Group")
	require.NoError(t, err)
	target, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: id, SourceMessageID: "chat:group:1", MessageType: "teams", SentAt: sql.NullTime{Time: time.Now(), Valid: true}})
	require.NoError(t, err)
	a := &storeAPIAdapter{store: st}
	args := []string{"draft-compose", "--conversation", strconv.FormatInt(id, 10), "--reply-to", strconv.FormatInt(target, 10), "--body", "Thanks", "--json"}
	events, err := lintRun(t, a, nil, append(args, "--strict", "--override-reply-gates")...)
	require.EqualError(t, err, "draft_lint_failed")
	assert.Contains(t, events[0].Data, "your identity on this source")
	assert.NotContains(t, events[0].Data, "not_addressed")
	assertDraftRows(t, st)
	events, err = lintRun(t, a, nil, args...)
	require.NoError(t, err)
	var receipt chatDraftOutput
	require.NoError(t, json.Unmarshal([]byte(events[0].Data), &receipt))
	assert.Equal(t, "created", receipt.Status)
	require.Len(t, receipt.Warnings, 1)
	assert.Equal(t, "thread_check_partial", receipt.Warnings[0].Code)
	assert.Equal(t, "warn", receipt.Warnings[0].Severity)
}
