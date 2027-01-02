package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	imapv2 "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	msgsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
)

// Run afterRead at the next query after the first MIME read completes, or
// after more reads when skip is set.
// Only the timing is controlled; storage, sync, and authorization run normally.
type draftContentReadHandler struct {
	slog.Handler

	afterRead func()
	skip      int32
	reads     atomic.Int32
}

func (h *draftContentReadHandler) Enabled(context.Context, slog.Level) bool {
	return true
}

func (h *draftContentReadHandler) Handle(_ context.Context, record slog.Record) error {
	var statement, requestID string
	record.Attrs(func(attr slog.Attr) bool {
		switch attr.Key {
		case "stmt":
			statement = attr.Value.String()
		case "request_id":
			requestID = attr.Value.String()
		}
		return true
	})
	if requestID == "draft-sync-race" {
		if h.reads.Load() > h.skip {
			h.afterRead()
		}
		if strings.Contains(statement, "FROM message_raw") {
			h.reads.Add(1)
		}
	}
	return nil
}

func TestDelegatedDraftLifecycleConcurrentIMAPSync(t *testing.T) {
	for _, tc := range []struct {
		name, operation, sender        string
		allowed, pending, validateOnly bool
	}{
		{"get excluded sender", api.DraftGet, "other@example.test", false, false, false},
		{"get excluded candidate sender", api.DraftGet, "other@example.test", false, true, false},
		{"get allowed candidate sender", api.DraftGet, "alice@example.com", true, true, false},
		{"get allowed sender", api.DraftGet, "alice@example.com", true, false, false},
		{"edit excluded sender", api.DraftEdit, "other@example.test", false, false, false},
		{"delete excluded sender", api.DraftDelete, "other@example.test", false, false, false},
		{"preview excluded sender", api.DraftEdit, "other@example.test", false, false, true},
		{"preview allowed sender", api.DraftEdit, "alice@example.com", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			addr, user := testutil.StartIMAPMemServerWithSpecialUse(t,
				map[string]int{"INBOX": 0, "Drafts": 0, "Sent": 0},
				map[string][]imapv2.MailboxAttr{"Drafts": {imapv2.MailboxAttrDrafts}, "Sent": {imapv2.MailboxAttrSent}},
			)
			const original = "From: alice@example.com\r\nTo: bob@example.com\r\nMessage-ID: <draft-race@example.test>\r\nSubject: Draft\r\n\r\noriginal body"
			fixture := newReviewManagedLifecycleFixtureOnServer(t, addr, func() {
				testutil.AppendIMAPRawMessage(t, user, "Drafts", []byte(original))
			})
			// Match the fixture to this server's mailbox epoch and original MIME.
			control, err := imapclient.DialInsecure(addr, nil)
			require.NoError(err)
			t.Cleanup(func() { _ = control.Close() })
			require.NoError(control.Login(testutil.IMAPTestUsername, testutil.IMAPTestPassword).Wait())
			selected, err := control.Select("Drafts", nil).Wait()
			require.NoError(err)
			_, err = fixture.store.DB().ExecContext(t.Context(), fixture.store.Rebind("UPDATE imap_drafts SET current_uidvalidity = ? WHERE draft_id = ?"), selected.UIDValidity, fixture.draft.DraftID)
			require.NoError(err)
			_, err = fixture.store.DB().ExecContext(t.Context(), fixture.store.Rebind("UPDATE imap_message_memberships SET uidvalidity = ? WHERE message_id = ?"), selected.UIDValidity, fixture.draft.CurrentMessageID)
			require.NoError(err)
			message, err := fixture.store.GetMessage(fixture.draft.CurrentMessageID)
			require.NoError(err)
			archivedID, err := fixture.store.PersistMessage(&store.MessagePersistData{
				Message: &store.Message{
					SourceID: fixture.source.ID, SourceMessageID: "Drafts|1", ConversationID: message.ConversationID,
					MessageType: store.MessageTypeEmail, RFC822MessageID: sql.NullString{String: "<draft-race@example.test>", Valid: true},
				},
				BodyText: sql.NullString{String: "original body", Valid: true}, RawMIME: []byte(original),
			})
			require.NoError(err)
			require.Equal(fixture.draft.CurrentMessageID, archivedID)
			syncedRaw := strings.NewReplacer("alice@example.com", tc.sender, "original body", "synced body").Replace(original)
			if tc.validateOnly {
				syncedRaw = strings.Replace(syncedRaw, "bob@example.com", "changed@example.test", 1)
			}
			testutil.AppendIMAPRawMessage(t, user, "Sent", []byte(syncedRaw))

			client := imaplib.NewClient(fixture.config, testutil.IMAPTestPassword)
			t.Cleanup(func() { _ = client.Close() })
			opts := msgsync.DefaultOptions()
			opts.SourceType = "imap"
			syncer := msgsync.New(client, fixture.store, opts)
			// The first finished sync refreshes the planner statistics, which needs
			// every connection. The sync below runs inside a read that holds one, so
			// finish another sync first.
			other, err := fixture.store.GetOrCreateSource("gmail", "other-account@example.test")
			require.NoError(err)
			run, err := fixture.store.StartSync(other.ID, "full")
			require.NoError(err)
			require.NoError(fixture.store.CompleteSync(run, ""))
			var synced atomic.Bool
			if tc.pending {
				_, err := fixture.store.ClaimIMAPDraftContext(t.Context(), fixture.draft.DraftID, 1, store.IMAPDraftOperationEdit, []byte(original))
				require.NoError(err)
				_, err = syncer.Full(t.Context(), fixture.source.Identifier)
				require.NoError(err)
				synced.Store(true)
			}
			previous := slog.Default()
			slog.SetDefault(slog.New(&draftContentReadHandler{
				Handler: slog.DiscardHandler,
				afterRead: func() {
					if synced.CompareAndSwap(false, true) {
						_, syncErr := syncer.Full(t.Context(), fixture.source.Identifier)
						require.NoError(syncErr)
					}
				},
			}))
			t.Cleanup(func() { slog.SetDefault(previous) })

			grant := &agentgrant.Grant{
				ID:          "sender-scoped",
				Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate, agentgrant.PermissionDraftEdit, agentgrant.PermissionDraftDelete},
				Sources:     []agentgrant.SourceRef{{Type: "imap", Identifier: fixture.source.Identifier, SenderKeys: []string{"alice@example.com"}}},
			}
			if tc.pending {
				grant.Sources[0].SenderKeys = []string{tc.sender}
			}
			args := []string{tc.operation, fixture.draft.DraftID, "--json"}
			if tc.operation != api.DraftGet {
				args = append(args, "--revision", "1")
			}
			if tc.operation == api.DraftEdit {
				args = append(args, "--body", "delegated body")
			}
			if tc.validateOnly {
				args = append(args, "--validate-only")
			}
			providerCalls := 0
			factory := fixture.adapter.draftClientFactory
			fixture.adapter.draftClientFactory = func(ctx context.Context, source *store.Source) (*imaplib.Client, error) {
				providerCalls++
				return factory(ctx, source)
			}
			var events []api.CLIRunEvent
			err = fixture.adapter.RunDraft(sqltrace.WithRequestID(t.Context(), "draft-sync-race"), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
				events = append(events, event)
				return nil
			})
			assert.True(synced.Load())
			if tc.allowed {
				require.NoError(err)
				require.Len(events, 1)
				if tc.validateOnly {
					output := lintObject(t, events)
					assert.Equal("validated", output["status"])
					recipients, ok := output["recipients"].(map[string]any)
					require.True(ok)
					assert.Equal([]any{"changed@example.test"}, recipients["to"])
				} else {
					var output draftLifecycleOutput
					require.NoError(json.Unmarshal([]byte(events[0].Data), &output))
					assert.Equal("synced body", output.Content)
					assert.Contains(output.RawMIME, "From: "+tc.sender+"\r\n")
					assert.Contains(output.RawMIME, "synced body")
					if tc.pending {
						assert.Equal(original, output.CandidateContent)
					}
				}
			} else {
				require.Error(err)
				assert.Equal("not_permitted", err.Error())
				assert.Empty(events)
			}
			assert.Zero(providerCalls)
			latest, err := fixture.store.GetIMAPDraftContext(t.Context(), fixture.draft.DraftID)
			require.NoError(err)
			assert.Equal(int64(1), latest.Revision)
			archived, err := fixture.store.GetMessage(latest.CurrentMessageID)
			require.NoError(err)
			assert.Equal(tc.sender, archived.FromEmail)
			assert.Equal("synced body", archived.BodyText)
			assert.Equal(fixture.draft.CurrentMessageID, latest.CurrentMessageID)
		})
	}
}

func TestDelegatedGmailEditPreviewConcurrentArchiveRefresh(t *testing.T) {
	for _, tc := range []struct {
		sender  string
		allowed bool
	}{
		{"owner@example.test", true},
		{"other@example.test", false},
	} {
		t.Run(tc.sender, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			f := newGmailDraftTestFixture(t)
			draft := f.seedDraft(t)
			grant := delegatedGmailDraftGrant(f, []agentgrant.Permission{agentgrant.PermissionDraftEdit}, f.source.SourceType, f.source.Identifier)
			raw := strings.NewReplacer("owner@example.test", tc.sender, "sender@example.test", "changed@example.test").Replace(
				string(gmailDraftTestRaw("refreshed", "gmail-original@example.test")),
			)
			var refreshed atomic.Bool
			previous := slog.Default()
			slog.SetDefault(slog.New(&draftContentReadHandler{
				Handler: slog.DiscardHandler,
				afterRead: func() {
					if refreshed.CompareAndSwap(false, true) {
						require.NoError(f.store.UpsertMessageRawWithFormatContext(t.Context(), draft.CurrentMessageID, []byte(raw), "mime"))
					}
				},
			}))
			t.Cleanup(func() { slog.SetDefault(previous) })

			var events []api.CLIRunEvent
			err := f.adapter.RunDraft(sqltrace.WithRequestID(t.Context(), "draft-sync-race"), testDraftRequest(t, []string{"draft-edit", draft.DraftID, "--revision", "1", "--body", "Thanks", "--validate-only", "--json"}), grant, func(event api.CLIRunEvent) error {
				events = append(events, event)
				return nil
			})
			require.True(refreshed.Load())
			if tc.allowed {
				require.NoError(err)
				output := lintObject(t, events)
				assert.Equal("validated", output["status"])
				recipients, ok := output["recipients"].(map[string]any)
				require.True(ok)
				assert.Equal([]any{"changed@example.test"}, recipients["to"])
			} else {
				require.EqualError(err, "not_permitted")
				assert.Empty(events)
			}
			assert.Zero(f.client.getCalls)
			assert.Zero(f.client.updateCalls)
			latest, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(err)
			assert.Equal(draft, latest)
		})
	}
}

// An agent may change a Gmail draft only while the archived sender is in its
// grant. The sender changes here after the early checks, before the provider.
func TestDelegatedGmailLifecycleConcurrentArchiveRefresh(t *testing.T) {
	const allowed, excluded = "alias@example.test", "other@example.test"
	for _, tc := range []struct {
		name, operation, sender string
		skip                    int32
		confirmed               bool
	}{
		{name: "edit excluded sender", operation: api.DraftEdit, sender: excluded, skip: 1},
		{name: "edit allowed sender", operation: api.DraftEdit, sender: allowed, skip: 1},
		{name: "delete excluded sender", operation: api.DraftDelete, sender: excluded},
		{name: "delete allowed sender", operation: api.DraftDelete, sender: allowed},
		{name: "confirmed delete excluded sender", operation: api.DraftDelete, sender: excluded, confirmed: true},
		{name: "confirmed delete allowed sender", operation: api.DraftDelete, sender: allowed, confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newGmailDraftTestFixture(t)
			draft := f.seedDraft(t)
			f.client.updateDraft = &gmail.Draft{ID: draft.CurrentReceipt.GmailDraftID, Message: gmail.RawMessage{ID: "gmail-message-edited", ThreadID: draft.CurrentReceipt.ThreadID}}
			if tc.confirmed {
				_, err := f.store.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationDelete, nil)
				require.NoError(err)
				require.NoError(f.store.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, draft.Revision, gmailDraftDeleteOutcome, ""))
			}
			before, err := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(err)
			grant := delegatedGmailDraftGrant(f, []agentgrant.Permission{agentgrant.PermissionDraftEdit, agentgrant.PermissionDraftDelete},
				f.source.SourceType, f.source.Identifier, []string{"owner@example.test", allowed})
			raw := strings.ReplaceAll(string(gmailDraftTestRaw("refreshed", "gmail-original@example.test")), "owner@example.test", tc.sender)
			var refreshed atomic.Bool
			previous := slog.Default()
			slog.SetDefault(slog.New(&draftContentReadHandler{
				Handler: slog.DiscardHandler, skip: tc.skip,
				afterRead: func() {
					if refreshed.CompareAndSwap(false, true) {
						assert.NoError(f.store.UpsertMessageRawWithFormatContext(t.Context(), draft.CurrentMessageID, []byte(raw), "mime"))
					}
				},
			}))
			t.Cleanup(func() { slog.SetDefault(previous) })

			args := []string{tc.operation, draft.DraftID, "--revision", "1", "--json"}
			if tc.operation == api.DraftEdit {
				args = append(args, "--body", "Thanks")
			}
			var events []api.CLIRunEvent
			err = f.adapter.RunDraft(sqltrace.WithRequestID(t.Context(), "draft-sync-race"), testDraftRequest(t, args), grant, func(event api.CLIRunEvent) error {
				events = append(events, event)
				return nil
			})
			require.True(refreshed.Load())
			after, readErr := f.store.GetGmailDraftContext(t.Context(), draft.DraftID)
			require.NoError(readErr)
			if tc.sender == excluded {
				require.EqualError(err, "not_permitted")
				assert.Empty(events)
				assert.Zero(f.client.getCalls + f.client.updateCalls + f.client.deleteCalls)
				assert.Equal(before, after)
				return
			}
			require.NoError(err)
			require.Len(events, 1)
			wantUpdates, wantDeletes := 0, 0
			switch {
			case tc.operation == api.DraftEdit:
				wantUpdates = 1
			case !tc.confirmed:
				wantDeletes = 1
			}
			assert.Equal(wantUpdates, f.client.updateCalls)
			assert.Equal(wantDeletes, f.client.deleteCalls)
			assert.Equal(tc.operation == api.DraftDelete, after.DiscardedAt != nil)
		})
	}
}
