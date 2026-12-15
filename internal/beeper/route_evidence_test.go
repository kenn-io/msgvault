package beeper

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// The real importer must capture authoritative bridge proof and the exact
// roster. A display label or provider user ID must not classify the network.
func TestImportMessagingRouteBridgeProof(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, accountJSON, status, reason string }{
		{"bridge", "{\"accountID\":\"account-a\",\"bridge\":{\"type\":\"whatsapp\"},\"status\":\"connected\"}", "archive_verified", ""},
		{"label only", "{\"accountID\":\"account-a\",\"network\":\"WhatsApp\"}", "unresolved", "network_unverified"},
		{"mismatched account", "{\"accountID\":\"account-b\",\"bridge\":{\"type\":\"whatsapp\"}}", "unresolved", "account_binding_mismatch"},
		{"service unavailable", "", "unresolved", "account_lookup_failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			f := newFakeBeeper(t)
			f.addChat(&fakeChat{ID: "!route:example.test", AccountID: "account-a", Network: "Display label", Type: "single", Title: "Avery Example", Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@whatsapp_synthetic:example.test", "fullName": "Avery Example"}}})
			provider := f.handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/accounts/account-a" {
					assertions.Equal(http.MethodGet, r.Method)
					if test.accountJSON == "" {
						// The provider requests immediate retries; exhaust the
						// real retry loop without a long backoff.
						w.Header().Set("Retry-After", "0")
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(test.accountJSON))
					return
				}
				provider(w, r)
			}))
			t.Cleanup(srv.Close)
			st := testutil.NewSQLiteTestStore(t)
			imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
			_, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
			requirements.NoError(err)
			var peer int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE display_name='Avery Example'`).Scan(&peer))
			person, _, err := st.CreatePersonFromParticipant(peer)
			requirements.NoError(err)
			page, err := st.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
			requirements.NoError(err)
			requirements.Len(page.Routes.Items, 1)
			assertions.Equal(test.status, page.Routes.Items[0].Status)
			if test.reason != "" {
				assertions.Contains(page.Routes.Items[0].Reasons, test.reason)
			} else {
				assertions.Equal("whatsapp", page.Routes.Items[0].Network)
			}
			if test.reason == "account_lookup_failed" {
				var failure string
				requirements.NoError(st.DB().QueryRowContext(t.Context(),
					"SELECT failure FROM source_messaging_route_failures WHERE source_id = ?",
					page.Routes.Items[0].SourceID,
				).Scan(&failure))
				assertions.Equal("account_lookup_failed", failure)
			}
			var raw string
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT metadata FROM conversations`).Scan(&raw))
			var metadata struct {
				Route *store.MessagingRouteEvidence `json:"messaging_route"`
			}
			requirements.NoError(json.Unmarshal([]byte(raw), &metadata))
			requirements.NotNil(metadata.Route)
			self := participantForBeeperUser(t, st, "@self:example.test")
			assertions.ElementsMatch([]int64{peer, self}, metadata.Route.ParticipantIDs)
			assertions.Equal([]int64{self}, metadata.Route.SelfParticipantIDs)
		})
	}
}

func TestCopySubsetPreservesImportedMessagingRouteFreshness(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	f := newFakeBeeper(t)
	now := time.Now().UTC()
	f.addChat(&fakeChat{
		ID: "!route:example.test", AccountID: "account-a", Type: "single",
		Title: "Avery Example", LastActivity: now,
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Avery Example"},
		},
		Msgs: []fakeMsg{
			{ID: "message-a", SortKey: 1, Timestamp: now.Add(-time.Minute), Text: "Hello", SenderID: "@peer:example.test", SenderName: "Avery Example"},
			{ID: "message-b", SortKey: 2, Timestamp: now, Text: "Hi", SenderID: "@self:example.test", IsSender: true},
		},
	})
	provider := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/account-a" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)
	sourcePath := filepath.Join(t.TempDir(), "msgvault.db")
	source, err := store.Open(sourcePath)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(source.Close()) })
	requirements.NoError(source.InitSchema())
	imp := NewImporter(source, NewClient(srv.URL, testToken, 10000))
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.NoError(err)
	account, err := source.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "account-a")
	requirements.NoError(err)
	requirements.True(account.LastSyncAt.Valid)
	var peer int64
	requirements.NoError(source.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE display_name='Avery Example'`).Scan(&peer))
	person, _, err := source.CreatePersonFromParticipant(peer)
	requirements.NoError(err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	before, err := source.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(before.Routes.Items, 1)
	requirements.Equal("archive_verified", before.Routes.Items[0].Status)
	requirements.NotNil(before.Routes.Items[0].SourceLastSyncAt)

	destinationDir := filepath.Join(t.TempDir(), "subset")
	result, err := store.CopySubset(t.Context(), sourcePath, destinationDir, 2, false)
	requirements.NoError(err)
	requirements.EqualValues(2, result.Messages)
	requirements.EqualValues(2, result.Participants, "the complete route roster must survive the copy")
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(destination.Close()) })
	after, err := destination.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(after.Routes.Items, 1)
	assertions.Equal("archive_verified", after.Routes.Items[0].Status, "reasons: %v", after.Routes.Items[0].Reasons)
	assertions.Equal(before.Routes.Items[0].SourceLastSyncAt, after.Routes.Items[0].SourceLastSyncAt)

	stale := now.Add(-8 * 24 * time.Hour)
	_, err = destination.DB().ExecContext(t.Context(), `UPDATE sources SET last_sync_at=? WHERE id=?`, stale, account.ID)
	requirements.NoError(err)
	aged, err := destination.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(aged.Routes.Items, 1)
	requirements.Contains(aged.Routes.Items[0].Reasons, "source_stale")

	resync := NewImporter(destination, NewClient(srv.URL, testToken, 10000))
	f.setMessageListFailure("!route:example.test", true)
	_, err = resync.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	var partial *PartialSyncError
	requirements.ErrorAs(err, &partial)
	failedAccount, err := destination.GetSourceByID(account.ID)
	requirements.NoError(err)
	assertions.Equal(stale, failedAccount.LastSyncAt.Time, "a partial run must not refresh source freshness")
	f.setMessageListFailure("!route:example.test", false)
	summary, err := resync.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.NoError(err)
	requirements.Zero(summary.Errors)
	refreshed, err := destination.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(refreshed.Routes.Items, 1)
	assertions.Equal("archive_verified", refreshed.Routes.Items[0].Status, "reasons: %v", refreshed.Routes.Items[0].Reasons)
	requirements.NotNil(refreshed.Routes.Items[0].SourceLastSyncAt)
	assertions.True(refreshed.Routes.Items[0].SourceLastSyncAt.After(stale))
}

func TestImportKeepsSourceRouteFailureForInvalidAccountMetadata(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, accountJSON, reason string
	}{
		{
			name:        "disconnected account",
			accountJSON: `{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"disconnected"}`,
			reason:      "account_not_connected",
		},
		{
			name:        "account binding mismatch",
			accountJSON: `{"accountID":"account-b","bridge":{"type":"whatsapp"},"status":"connected"}`,
			reason:      "account_binding_mismatch",
		},
		{
			name:        "missing bridge proof",
			accountJSON: `{"accountID":"account-a","status":"connected"}`,
			reason:      "network_unverified",
		},
		{
			name:        "missing bridge type",
			accountJSON: `{"accountID":"account-a","bridge":{},"status":"connected"}`,
			reason:      "network_unverified",
		},
		{
			name:        "whitespace bridge type",
			accountJSON: `{"accountID":"account-a","bridge":{"type":"  "},"status":"connected"}`,
			reason:      "network_unverified",
		},
		{
			name:        "missing status",
			accountJSON: `{"accountID":"account-a","bridge":{"type":"whatsapp"}}`,
			reason:      "account_not_connected",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			f := newFakeBeeper(t)
			provider := f.handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/accounts/account-a" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(test.accountJSON))
					return
				}
				provider(w, r)
			}))
			t.Cleanup(srv.Close)

			st := testutil.NewSQLiteTestStore(t)
			source, err := st.GetOrCreateSource("beeper", "account-a")
			requirements.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `UPDATE sources SET last_sync_at=CURRENT_TIMESTAMP WHERE id=?`, source.ID)
			requirements.NoError(err)
			participantID, err := st.EnsureParticipantByIdentifier("email", "avery@example.test", "Avery Example")
			requirements.NoError(err)
			person, _, err := st.CreatePersonFromParticipant(participantID)
			requirements.NoError(err)
			conversationID, err := st.EnsureConversationWithType(source.ID, "!quiet:example.test", "direct_chat", "Avery Example")
			requirements.NoError(err)
			requirements.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))
			requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), conversationID, store.MessagingRouteEvidence{
				ChatID:             "!quiet:example.test",
				AccountID:          "account-a",
				Network:            "whatsapp",
				ProviderType:       "single",
				ObservedAt:         time.Now().UTC(),
				MembershipComplete: true,
				ParticipantIDs:     []int64{participantID},
				SelfParticipantIDs: []int64{},
				MemberChatIDs:      []string{},
			}))
			query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
			before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(before.Routes.Items, 1)
			assertions.Equal("archive_verified", before.Routes.Items[0].Status)

			imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
			sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
			requirements.NoError(err)
			assertions.Zero(sum.ChatsProcessed, "the quiet archived chat was not revisited")

			after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(after.Routes.Items, 1)
			assertions.Equal("unresolved", after.Routes.Items[0].Status)
			assertions.Contains(after.Routes.Items[0].Reasons, test.reason)
			var failure string
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT failure FROM source_messaging_route_failures WHERE source_id=?`, source.ID).Scan(&failure))
			assertions.Equal(test.reason, failure)
		})
	}
}

func TestImportAccountLookupCancellationInvalidatesMessagingRoutes(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	accountLookupStarted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/accounts/account-a" {
			http.NotFound(w, r)
			return
		}
		close(accountLookupStarted)
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "account-a")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE sources SET last_sync_at=CURRENT_TIMESTAMP WHERE id=?`, source.ID)
	requirements.NoError(err)
	participantID, err := st.EnsureParticipantByIdentifier("email", "avery@example.test", "Avery Example")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	requirements.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!account-cancel:example.test", "direct_chat", "Avery Example")
	requirements.NoError(err)
	requirements.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))
	requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), conversationID, store.MessagingRouteEvidence{
		ChatID: "!account-cancel:example.test", AccountID: "account-a", Network: "whatsapp", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{participantID},
		SelfParticipantIDs: []int64{}, MemberChatIDs: []string{},
	}))
	requirements.NoError(st.SetSourceMessagingRouteFailureContext(t.Context(), source.ID, ""))
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(before.Routes.Items, 1)
	assertions.Equal("archive_verified", before.Routes.Items[0].Status)

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	go func() {
		<-accountLookupStarted
		cancel()
	}()
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	_, err = imp.Import(ctx, ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.ErrorIs(err, context.Canceled)
	select {
	case <-accountLookupStarted:
	default:
		requirements.FailNow("the account lookup did not start")
	}

	after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(after.Routes.Items, 1)
	assertions.Equal("unresolved", after.Routes.Items[0].Status)
	assertions.Contains(after.Routes.Items[0].Reasons, "account_lookup_failed")
	var failure string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT failure FROM source_messaging_route_failures WHERE source_id=?`, source.ID).Scan(&failure))
	assertions.Equal("account_lookup_failed", failure)
}

func TestImportClearsSourceRouteFailureAfterAccountLookupRecovers(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!quiet:example.test", AccountID: "account-a", Type: "single", Title: "Quiet Example",
		Participants: []map[string]any{{"id": "@quiet:example.test", "email": "quiet@example.test", "fullName": "Quiet Example"}},
	})
	provider := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/account-a" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "account-a")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE sources SET last_sync_at=CURRENT_TIMESTAMP WHERE id=?`, source.ID)
	requirements.NoError(err)
	participantID, err := st.EnsureParticipant("quiet@example.test", "Quiet Example", "example.test")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	requirements.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!quiet:example.test", "direct_chat", "Quiet Example")
	requirements.NoError(err)
	requirements.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))
	requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), conversationID, store.MessagingRouteEvidence{
		ChatID:             "!quiet:example.test",
		AccountID:          "account-a",
		Network:            "whatsapp",
		ProviderType:       "single",
		ObservedAt:         time.Now().UTC(),
		MembershipComplete: true,
		ParticipantIDs:     []int64{participantID},
		SelfParticipantIDs: []int64{},
		MemberChatIDs:      []string{},
	}))
	requirements.NoError(st.SetSourceMessagingRouteFailureContext(t.Context(), source.ID, "account_lookup_failed"))

	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.NoError(err)

	page, err := st.GetPersonMessagingRoutesContext(t.Context(), store.PersonMessagingRouteQuery{PersonUID: person.VCardUID})
	requirements.NoError(err)
	requirements.Len(page.Routes.Items, 1)
	assertions.Equal("archive_verified", page.Routes.Items[0].Status)
	assertions.NotContains(page.Routes.Items[0].Reasons, "account_lookup_failed")
}

// serial: changes tailScanInterval.
func TestImportMissingChatInvalidatesMessagingRoute(t *testing.T) {
	for _, test := range []struct {
		name      string
		limit     int
		completed bool
		full      bool
		subset    bool
	}{
		{name: "unfinished backfill", limit: 1},
		{name: "completed backfill", completed: true},
		{name: "completed backfill full sync", completed: true, full: true},
		{name: "copied archive", completed: true, subset: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
			f := newFakeBeeper(t)
			f.addChat(&fakeChat{
				ID: "!missing-route:example.test", AccountID: "account-a", Network: "Display label",
				Type: "single", Title: "Avery Example", LastActivity: base.Add(time.Minute),
				Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@avery:example.test", "fullName": "Avery Example"}},
				Msgs: []fakeMsg{
					{ID: "route-one", SortKey: 1, Timestamp: base, Text: "one", SenderID: "@avery:example.test", SenderName: "Avery Example"},
					{ID: "route-two", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "two", SenderID: "@avery:example.test", SenderName: "Avery Example"},
				},
			})
			f.addChat(&fakeChat{
				ID: "!surviving-anchor:example.test", AccountID: "account-a", Network: "Display label",
				Type: "group", Title: "Surviving anchor", LastActivity: time.Now().UTC().Truncate(time.Second),
				Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}},
				Msgs: []fakeMsg{{
					ID: "surviving-anchor-message", SortKey: 1, Timestamp: time.Now().UTC().Truncate(time.Second),
					Text: "anchor", SenderID: "@self:example.test", SenderName: "Self",
				}},
			})
			provider := f.handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/accounts/account-a" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
					return
				}
				provider(w, r)
			}))
			t.Cleanup(srv.Close)

			sourcePath := filepath.Join(t.TempDir(), "msgvault.db")
			originalStore := testutil.NewSQLiteTestStoreAt(t, sourcePath)
			st := originalStore
			imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
			first, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", Limit: test.limit, NoMedia: true})
			requirements.NoError(err)
			assertions.Equal(int64(2), first.ChatsProcessed)
			var peer int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE display_name='Avery Example'`).Scan(&peer))
			person, _, err := st.CreatePersonFromParticipant(peer)
			requirements.NoError(err)
			query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
			verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(verified.Routes.Items, 1)
			assertions.Equal("archive_verified", verified.Routes.Items[0].Status)

			source, err := st.GetOrCreateSource("beeper", "account-a")
			requirements.NoError(err)
			firstRun, err := st.GetLastSuccessfulSync(source.ID)
			requirements.NoError(err)
			firstState, err := LoadSyncState(firstRun.CursorAfter.String)
			requirements.NoError(err)
			requirements.NotNil(firstState.Chats["!missing-route:example.test"])
			requirements.Equal(test.completed, firstState.Chats["!missing-route:example.test"].Done)

			if test.subset {
				destinationDir := filepath.Join(t.TempDir(), "subset")
				result, err := store.CopySubset(t.Context(), sourcePath, destinationDir, 3, false)
				requirements.NoError(err)
				requirements.EqualValues(3, result.Messages)
				subset, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
				requirements.NoError(err)
				t.Cleanup(func() { requirements.NoError(subset.Close()) })
				st = subset
				imp = NewImporter(st, NewClient(srv.URL, testToken, 10000))
				var runs int
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runs))
				requirements.Zero(runs, "the copy has no cursor history to remember missing chats")
				copied, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(copied.Routes.Items, 1)
				requirements.Equal("archive_verified", copied.Routes.Items[0].Status)
			}

			// One chat disappears while another anchor survives, allowing sync to proceed.
			f.mu.Lock()
			for i, chat := range f.chats {
				if chat.ID == "!missing-route:example.test" {
					f.chats = append(f.chats[:i], f.chats[i+1:]...)
					break
				}
			}
			f.mu.Unlock()
			if test.completed && !test.full && !test.subset {
				// Activity-filtered listings cannot establish that a quiet chat disappeared.
				_, err = imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
				requirements.NoError(err)
				filtered, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(filtered.Routes.Items, 1)
				assertions.Equal("archive_verified", filtered.Routes.Items[0].Status)

				oldInterval := tailScanInterval
				tailScanInterval = 0
				t.Cleanup(func() { tailScanInterval = oldInterval })
				// A failed unfiltered listing must not turn omissions into disappearance.
				f.setChatSearchFailure(true)
				_, err = imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
				requirements.Error(err)
				failed, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(failed.Routes.Items, 1)
				assertions.Equal("archive_verified", failed.Routes.Items[0].Status)
				f.setChatSearchFailure(false)
			}
			second, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true, Full: test.full})
			requirements.NoError(err)
			assertions.Equal(int64(1), second.ChatsProcessed, "the surviving anchor chat is the only one revisited")

			after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(after.Routes.Items, 1)
			assertions.Equal("unresolved", after.Routes.Items[0].Status)
			assertions.Contains(after.Routes.Items[0].Reasons, "membership_incomplete")
			assertions.NotContains(after.Routes.Items[0].Reasons, "account_lookup_failed")
			assertions.Contains(after.Routes.Items[0].Reasons, "chat_gone")

			lastRun, err := st.GetLastSuccessfulSync(source.ID)
			requirements.NoError(err)
			state, err := LoadSyncState(lastRun.CursorAfter.String)
			requirements.NoError(err)
			requirements.NotNil(state.Chats["!missing-route:example.test"])
			assertions.True(state.Chats["!missing-route:example.test"].Done)

			if test.completed {
				var archived int
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id IN ('route-one', 'route-two') AND deleted_at IS NULL`).Scan(&archived))
				assertions.Equal(2, archived, "chat disappearance must retain archived messages")
			}
		})
	}
}

func TestImportUnfinishedChatFetchFailureInvalidatesMessagingRoute(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	chatID := "!unfinished-fetch-error:example.test"
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: chatID, AccountID: "account-a", Network: "Display label",
		Type: "single", Title: "Avery Example", LastActivity: base.Add(time.Minute),
		Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@avery:example.test", "fullName": "Avery Example"}},
		Msgs: []fakeMsg{
			{ID: "unfinished-fetch-one", SortKey: 1, Timestamp: base, Text: "one", SenderID: "@avery:example.test", SenderName: "Avery Example"},
			{ID: "unfinished-fetch-two", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "two", SenderID: "@avery:example.test", SenderName: "Avery Example"},
		},
	})
	f.addChat(&fakeChat{
		ID: "!surviving-fetch-anchor:example.test", AccountID: "account-a", Network: "Display label",
		Type: "group", Title: "Surviving anchor", LastActivity: time.Now().UTC().Truncate(time.Second),
		Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}},
		Msgs: []fakeMsg{{
			ID: "surviving-fetch-anchor-message", SortKey: 1, Timestamp: time.Now().UTC().Truncate(time.Second),
			Text: "anchor", SenderID: "@self:example.test", SenderName: "Self",
		}},
	})
	provider := f.handler()
	accountLookups := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/account-a" {
			accountLookups++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	first, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", Limit: 1, NoMedia: true})
	requirements.NoError(err)
	assertions.Equal(int64(2), first.ChatsProcessed)
	var peer int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE display_name='Avery Example'`).Scan(&peer))
	person, _, err := st.CreatePersonFromParticipant(peer)
	requirements.NoError(err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(verified.Routes.Items, 1)
	assertions.Equal("archive_verified", verified.Routes.Items[0].Status)

	// The unfinished chat is outside the incremental listing window, so the
	// importer probes it directly. A transient detail failure must invalidate
	// its old roster proof even though the account lookup still succeeds.
	f.setChatGetFailure(chatID, true)
	second, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.Error(err)
	requirements.ErrorContains(err, "partial Beeper sync: 1 fetch error(s)")
	assertions.Equal(int64(1), second.ChatsProcessed, "only the surviving anchor is processed")
	assertions.Equal(int64(1), second.FetchErrors)
	assertions.Equal(2, accountLookups, "both account lookups succeed")

	after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(after.Routes.Items, 1)
	assertions.Equal("unresolved", after.Routes.Items[0].Status)
	assertions.Contains(after.Routes.Items[0].Reasons, "membership_fetch_failed")
	assertions.NotContains(after.Routes.Items[0].Reasons, "account_lookup_failed")
	assertions.Contains(f.requests(), "/v1/chats/!unfinished-fetch-error:example.test?maxParticipantCount=-1")
}

func TestEnumerateUnfinishedChatBudgetExpiredProbeInvalidatesMessagingRoute(t *testing.T) {
	t.Parallel()
	testEnumerateUnfinishedChatProbeInterruptionInvalidatesMessagingRoute(t, false)
}

func TestEnumerateUnfinishedChatCanceledProbeInvalidatesMessagingRoute(t *testing.T) {
	t.Parallel()
	testEnumerateUnfinishedChatProbeInterruptionInvalidatesMessagingRoute(t, true)
}

func testEnumerateUnfinishedChatProbeInterruptionInvalidatesMessagingRoute(t *testing.T, cancelParent bool) {
	t.Helper()
	st := testutil.NewSQLiteTestStore(t)
	client := NewClient("http://beeper.test", testToken, 10000)
	imp := NewImporter(st, client)
	synctest.Test(t, func(t *testing.T) {
		assertions := assert.New(t)
		requirements := require.New(t)

		now := time.Now().UTC().Truncate(time.Second)
		base := now.Add(-30 * 24 * time.Hour)
		chatID := "!unfinished-budget-error:example.test"
		f := newFakeBeeper(t)
		f.addChat(&fakeChat{
			ID: chatID, AccountID: "account-a", Network: "Display label",
			Type: "single", Title: "Avery Example", LastActivity: base.Add(time.Minute),
			Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@avery:example.test", "fullName": "Avery Example"}},
			Msgs: []fakeMsg{
				{ID: "unfinished-budget-one", SortKey: 1, Timestamp: base, Text: "one", SenderID: "@avery:example.test", SenderName: "Avery Example"},
				{ID: "unfinished-budget-two", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "two", SenderID: "@avery:example.test", SenderName: "Avery Example"},
			},
		})
		f.addChat(&fakeChat{
			ID: "!surviving-budget-anchor:example.test", AccountID: "account-a", Network: "Display label",
			Type: "group", Title: "Surviving anchor", LastActivity: now,
			Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}},
			Msgs: []fakeMsg{{
				ID: "surviving-budget-anchor-message", SortKey: 1, Timestamp: now,
				Text: "anchor", SenderID: "@self:example.test", SenderName: "Self",
			}},
		})
		provider := f.handler()
		probeStarted := make(chan struct{})
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/accounts/account-a" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
				return
			}
			if r.URL.Path == "/v1/chats/"+chatID {
				close(probeStarted)
				<-r.Context().Done()
				return
			}
			provider(w, r)
		})
		imp.client.http.Transport = handlerTransport(handler)
		source, err := st.GetOrCreateSource("beeper", "account-a")
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), source.ID)
		requirements.NoError(err)
		participantID, err := st.EnsureParticipantByIdentifier("email", "avery@example.test", "Avery Example")
		requirements.NoError(err)
		person, _, err := st.CreatePersonFromParticipant(participantID)
		requirements.NoError(err)
		conversationID, err := st.EnsureConversationWithType(source.ID, chatID, "direct_chat", "Avery Example")
		requirements.NoError(err)
		requirements.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))
		requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), conversationID, store.MessagingRouteEvidence{
			ChatID: chatID, AccountID: "account-a", Network: "whatsapp", ProviderType: "single",
			ObservedAt: now, MembershipComplete: true, ParticipantIDs: []int64{participantID},
			SelfParticipantIDs: []int64{}, MemberChatIDs: []string{},
		}))
		account, err := imp.client.GetAccount(t.Context(), "account-a")
		requirements.NoError(err)
		requirements.Empty(accountRouteProofFailure(account, "account-a"))
		requirements.NoError(st.SetSourceMessagingRouteFailureContext(t.Context(), source.ID, ""))
		query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
		verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
		requirements.NoError(err)
		requirements.Len(verified.Routes.Items, 1)
		assertions.Equal("archive_verified", verified.Routes.Items[0].Status)

		state := NewSyncState()
		state.ListWatermark = formatWatermark(now)
		state.EnsureChat(chatID).Done = false
		syncID, err := st.StartSync(source.ID, sourceTypeBeeper)
		requirements.NoError(err)
		sum := &ImportSummary{}
		opts := ImportOptions{
			AccountID: "account-a", NoMedia: true, routeAccount: account,
		}
		ctx := t.Context()
		if cancelParent {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			t.Cleanup(cancel)
			go func() {
				<-probeStarted
				cancel()
			}()
		} else {
			opts.StopAt = time.Now().Add(2 * time.Second)
		}
		chats, err := imp.enumerateChats(ctx, syncID, source.ID, opts, state, now.Add(-reconcileWindow), false, sum)
		if cancelParent {
			requirements.ErrorIs(err, context.Canceled)
			assertions.False(sum.Stopped)
			assertions.Empty(chats)
		} else {
			requirements.NoError(err)
			assertions.True(sum.Stopped)
			assertions.Len(chats, 1, "the old unfinished chat is excluded from search and its probe stops the pass")
		}
		select {
		case <-probeStarted:
		default:
			requirements.FailNow("the direct unfinished-chat probe did not start")
		}
		after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
		requirements.NoError(err)
		requirements.Len(after.Routes.Items, 1)
		assertions.Equal("unresolved", after.Routes.Items[0].Status)
		if cancelParent {
			assertions.Contains(after.Routes.Items[0].Reasons, "membership_incomplete")
		} else {
			assertions.Contains(after.Routes.Items[0].Reasons, "membership_fetch_failed")
		}
		assertions.NotContains(after.Routes.Items[0].Reasons, "account_lookup_failed")
		requirements.NoError(st.CompleteSyncAndPreserveSourceCursorContext(t.Context(), syncID, source.ID, ""))
	})
}

func TestMessagingRouteRefreshInvalidatesIncompleteRoster(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	f := newFakeBeeper(t)
	srv := f.server()
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "account-a")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE sources SET last_sync_at=CURRENT_TIMESTAMP WHERE id=?`, source.ID)
	requirements.NoError(err)
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	opts := ImportOptions{AccountID: "account-a", routeAccount: &Account{AccountID: "account-a", Bridge: &AccountBridge{Type: "whatsapp"}, Status: "connected"}}
	ch := &Chat{ID: "!refresh:example.test", AccountID: "account-a", Type: "single"}
	ch.Participants.Items = []Participant{{ID: "@self:example.test", IsSelf: true}, {ID: "@avery:example.test", FullName: "Avery Example"}}
	ch.Participants.Total = 2
	fake := &fakeChat{ID: ch.ID, AccountID: ch.AccountID, Type: ch.Type, Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@avery:example.test", "fullName": "Avery Example"}}}
	f.addChat(fake)
	conv, _, _, err := imp.ensureConversation(t.Context(), 0, source.ID, ch, opts, &ImportSummary{})
	requirements.NoError(err)
	peer, _, err := st.ParticipantByIdentifierContext(t.Context(), participantIdentifierType, imp.res.identifierForUser("@avery:example.test"))
	requirements.NoError(err)
	requirements.NotZero(peer)
	person, _, err := st.CreatePersonFromParticipant(peer)
	requirements.NoError(err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(before.Routes.Items, 1)
	assertions.Equal("archive_verified", before.Routes.Items[0].Status)
	// A failed full-roster read must replace earlier complete proof even though
	// the archive retains members omitted by this truncated listing.
	ch.Participants.HasMore = true
	ch.Participants.Items = ch.Participants.Items[:1]
	f.setChatGetFailure(ch.ID, true)
	refreshed, _, _, err := imp.ensureConversation(t.Context(), 0, source.ID, ch, opts, &ImportSummary{})
	requirements.NoError(err)
	assertions.Equal(conv, refreshed)
	incomplete, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(incomplete.Routes.Items, 1)
	assertions.Equal("unresolved", incomplete.Routes.Items[0].Status)
	assertions.Contains(incomplete.Routes.Items[0].Reasons, "membership_incomplete")
	// A subsequent complete roster with that person removed clears the route.
	ch.Participants.HasMore = false
	f.setChatGetFailure(ch.ID, false)
	ch.Participants.Total = 1
	f.mu.Lock()
	fake.Participants = fake.Participants[:1]
	f.mu.Unlock()
	refreshed, _, _, err = imp.ensureConversation(t.Context(), 0, source.ID, ch, opts, &ImportSummary{})
	requirements.NoError(err)
	assertions.Equal(conv, refreshed)
	removed, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	assertions.Empty(removed.Routes.Items)
}

func TestUnfinishedChatRosterFetchInterruptionInvalidatesMessagingRoute(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name          string
		cancelContext bool
	}{
		{name: "scheduled budget expiry"},
		{name: "caller cancellation", cancelContext: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			st := testutil.NewSQLiteTestStore(t)
			client := NewClient("http://beeper.test", testToken, 10000)
			imp := NewImporter(st, client)
			synctest.Test(t, func(t *testing.T) {
				assertions := assert.New(t)
				requirements := require.New(t)

				requestStarted := make(chan struct{})
				handler := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					close(requestStarted)
					<-r.Context().Done()
				})

				f := newFakeBeeper(t)
				f.addChat(&fakeChat{ID: "!roster-interruption:example.test", AccountID: "account-a", Type: "single", Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}, {"id": "@avery:example.test", "fullName": "Avery Example"}}})
				imp.client.http.Transport = handlerTransport(f.handler())
				source, err := st.GetOrCreateSource("beeper", "account-a")
				requirements.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), source.ID)
				requirements.NoError(err)
				opts := ImportOptions{
					AccountID:    "account-a",
					routeAccount: &Account{AccountID: "account-a", Bridge: &AccountBridge{Type: "whatsapp"}, Status: "connected"},
				}
				ch := &Chat{ID: "!roster-interruption:example.test", AccountID: "account-a", Type: "single"}
				ch.Participants.Items = []Participant{
					{ID: "@self:example.test", IsSelf: true},
					{ID: "@avery:example.test", FullName: "Avery Example"},
				}
				ch.Participants.Total = 2
				_, _, _, err = imp.ensureConversation(t.Context(), 0, source.ID, ch, opts, &ImportSummary{})
				requirements.NoError(err)
				participantID := participantForBeeperUser(t, st, "@avery:example.test")
				person, _, err := st.CreatePersonFromParticipant(participantID)
				requirements.NoError(err)
				query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
				before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(before.Routes.Items, 1)
				assertions.Equal("archive_verified", before.Routes.Items[0].Status, before.Routes.Items[0].Reasons)

				imp.client.http.Transport = handlerTransport(handler)
				ch.Participants.HasMore = true
				ch.Participants.Items = ch.Participants.Items[:1]
				ctx := t.Context()
				if test.cancelContext {
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					t.Cleanup(cancel)
					go func() {
						<-requestStarted
						cancel()
					}()
				} else {
					opts.StopAt = time.Now().Add(500 * time.Millisecond)
				}
				_, _, _, err = imp.ensureConversation(ctx, 0, source.ID, ch, opts, &ImportSummary{})
				if test.cancelContext {
					requirements.ErrorIs(err, context.Canceled)
				} else {
					requirements.ErrorIs(err, errBeeperBudgetExpired)
				}
				select {
				case <-requestStarted:
				default:
					requirements.FailNow("the full-roster request did not start")
				}

				after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(after.Routes.Items, 1)
				assertions.Equal("unresolved", after.Routes.Items[0].Status)
				assertions.Contains(after.Routes.Items[0].Reasons, "membership_incomplete")
			})
		})
	}
}

// Media refresh does not reconcile the roster, so it clears route proof
// whatever it reads. Only a later sync that visits the chat restores it.
func TestMediaChatRefreshInvalidatesPriorRouteProof(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		chat       bool
		fail       bool
		wantReason string
	}{
		{name: "unchanged chat", chat: true, wantReason: "membership_incomplete"},
		{name: "failed refresh", chat: true, fail: true, wantReason: "membership_fetch_failed"},
		{name: "chat gone", wantReason: "chat_gone"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			f := newFakeBeeper(t)
			chatID := "!media-refresh:example.test"
			if test.chat {
				f.addChat(&fakeChat{
					ID: chatID, AccountID: "account-a", Type: "single",
					Participants: []map[string]any{{"id": "@avery:example.test", "fullName": "Avery Example"}},
				})
			}
			f.setChatGetFailure(chatID, test.fail)

			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("beeper", "account-a")
			requirements.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at=CURRENT_TIMESTAMP WHERE id=?`), source.ID)
			requirements.NoError(err)
			participantID, err := st.EnsureParticipantByIdentifier("email", "avery@example.test", "Avery Example")
			requirements.NoError(err)
			person, _, err := st.CreatePersonFromParticipant(participantID)
			requirements.NoError(err)
			conversationID, err := st.EnsureConversationWithType(source.ID, chatID, "direct_chat", "Avery Example")
			requirements.NoError(err)
			requirements.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))
			requirements.NoError(st.SetConversationMemberCount(conversationID, 1))
			requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), conversationID, store.MessagingRouteEvidence{
				ChatID:             chatID,
				AccountID:          "account-a",
				Network:            "whatsapp",
				ProviderType:       "single",
				ObservedAt:         time.Now().UTC(),
				MembershipComplete: true,
				ParticipantIDs:     []int64{participantID},
				SelfParticipantIDs: []int64{},
				MemberChatIDs:      []string{},
			}))
			query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
			before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(before.Routes.Items, 1)
			assertions.Equal("archive_verified", before.Routes.Items[0].Status)

			srv := f.server()
			t.Cleanup(srv.Close)
			imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
			refresh, err := imp.refreshChatContext(t.Context(), 0, source.ID, conversationID, chatID, &ImportSummary{})
			requirements.NoError(err)
			requirements.NotNil(refresh)
			assertions.Equal(test.chat && !test.fail, refresh.found)

			after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(after.Routes.Items, 1)
			assertions.Equal("unresolved", after.Routes.Items[0].Status)
			assertions.False(after.Routes.Items[0].MembershipComplete)
			assertions.Contains(after.Routes.Items[0].Reasons, test.wantReason)
			if !test.chat {
				f.addChat(&fakeChat{ID: chatID, AccountID: "account-a", Type: "single"})
				refresh, err = imp.refreshChatContext(t.Context(), 0, source.ID, conversationID, chatID, &ImportSummary{})
				requirements.NoError(err)
				requirements.True(refresh.found)
				restored, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(restored.Routes.Items, 1)
				assertions.NotContains(restored.Routes.Items[0].Reasons, "chat_gone")
				assertions.False(restored.Routes.Items[0].MembershipComplete)
			}
		})
	}
}

func TestResumedTailScanSkipsChatsAlreadyConfirmedGone(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	now := time.Now().UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!surviving:example.test", AccountID: "account-a", Type: "group", Title: "Surviving",
		LastActivity: now, Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}},
	})
	provider := f.handler()
	var mu sync.Mutex
	probes := map[string]int{}
	blockNextProbe := true
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatID, isProbe := strings.CutPrefix(r.URL.Path, "/v1/chats/!gone-")
		if !isProbe {
			provider(w, r)
			return
		}
		mu.Lock()
		probes[chatID]++
		block := blockNextProbe && probes[chatID] == 1 && len(probes) == 2
		mu.Unlock()
		if block {
			// The second distinct probe of the first run outlives its budget.
			<-r.Context().Done()
			return
		}
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	})
	st := testutil.NewSQLiteTestStore(t)
	client := NewClient("http://beeper.test", testToken, 10000)
	client.http.Transport = handlerTransport(handler)
	imp := NewImporter(st, client)
	source, err := st.GetOrCreateSource("beeper", "account-a")
	requirements.NoError(err)
	state := NewSyncState()
	state.TailScanStarted = tailScanCycleID(now)
	for _, chatID := range []string{"!gone-a:example.test", "!gone-b:example.test", "!gone-c:example.test"} {
		state.EnsureChat(chatID).Done = true
	}
	enumerate := func(budget time.Duration) ([]chatVisit, *ImportSummary) {
		syncID, err := st.StartSync(source.ID, sourceTypeBeeper)
		requirements.NoError(err)
		sum := &ImportSummary{}
		opts := ImportOptions{AccountID: "account-a", NoMedia: true, StopAt: time.Now().Add(budget)}
		chats, err := imp.enumerateChats(t.Context(), syncID, source.ID, opts, state, now.Add(-reconcileWindow), true, sum)
		requirements.NoError(err)
		requirements.NoError(imp.checkpointNowContext(t.Context(), syncID, state, sum))
		blob, err := state.Marshal()
		requirements.NoError(err)
		if sum.Stopped {
			requirements.NoError(st.CompleteSyncContext(t.Context(), syncID, blob))
		} else {
			requirements.NoError(st.CompleteSyncAndPreserveSourceCursorContext(t.Context(), syncID, source.ID, blob))
		}
		return chats, sum
	}

	_, first := enumerate(2 * time.Second)
	assertions.True(first.Stopped, "the blocked probe exhausts the first run's budget")
	mu.Lock()
	blockNextProbe = false
	confirmed := map[string]bool{}
	for chatID, count := range probes {
		if state.Chats["!gone-"+chatID].Gone {
			confirmed[chatID] = true
			assertions.Equal(1, count)
		}
	}
	mu.Unlock()
	requirements.Len(confirmed, 1, "exactly one chat was confirmed gone before the budget expired")

	state, err = imp.loadResumeState(t.Context(), source.ID, false)
	requirements.NoError(err)
	chats, second := enumerate(time.Minute)
	assertions.False(second.Stopped)
	requirements.Len(chats, 1)
	assertions.Equal("!surviving:example.test", chats[0].ID)
	mu.Lock()
	defer mu.Unlock()
	for chatID := range confirmed {
		assertions.Equal(1, probes[chatID], "a chat confirmed gone is not probed again")
	}
	for _, chatID := range []string{"!gone-a:example.test", "!gone-b:example.test", "!gone-c:example.test"} {
		assertions.True(state.Chats[chatID].Gone)
	}
}

func TestRouteEvidenceUsesServiceNetworkForBeeperBridgeTypes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ bridgeType, want string }{
		{bridgeType: "discordgo", want: "discord"},
		{bridgeType: "slackgo", want: "slack"},
		{bridgeType: "whatsapp", want: "whatsapp"},
		{bridgeType: " Telegram ", want: "telegram"},
	} {
		t.Run(test.bridgeType, func(t *testing.T) {
			account := &Account{AccountID: "account-a", Bridge: &AccountBridge{Type: test.bridgeType}, Status: "connected"}
			e := routeEvidenceFor(&Chat{ID: "!chat:example.test", AccountID: "account-a", Type: "single"},
				ImportOptions{AccountID: "account-a", routeAccount: account})
			assert.Equal(t, test.want, e.Network)
			assert.Empty(t, e.Failure)
		})
	}
}

// Route proof is written before a chat's messages are read. A chat that
// disappears in between must not keep that proof.
func TestChatMissingDuringMessageFetchInvalidatesMessagingRoute(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	now := time.Now().UTC().Truncate(time.Second)
	chatID := "!vanishing:example.test"
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: chatID, AccountID: "account-a", Type: "single", Title: "Avery Example", LastActivity: now,
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@avery:example.test", "fullName": "Avery Example"},
		},
		Msgs: []fakeMsg{{
			ID: "vanishing-one", SortKey: 1, Timestamp: now.Add(-time.Minute), Text: "one",
			SenderID: "@avery:example.test", SenderName: "Avery Example",
		}},
	})
	provider := f.handler()
	var mu sync.Mutex
	messagesGone := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/account-a" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
			return
		}
		mu.Lock()
		gone := messagesGone
		mu.Unlock()
		if gone && r.URL.Path == "/v1/chats/"+chatID+"/messages" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.NoError(err)
	var peer int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE display_name='Avery Example'`).Scan(&peer))
	person, _, err := st.CreatePersonFromParticipant(peer)
	requirements.NoError(err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(verified.Routes.Items, 1)
	requirements.Equal("archive_verified", verified.Routes.Items[0].Status)

	mu.Lock()
	messagesGone = true
	mu.Unlock()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	var partial *PartialSyncError
	requirements.ErrorAs(err, &partial)

	after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(after.Routes.Items, 1)
	assertions.Equal("unresolved", after.Routes.Items[0].Status)
	assertions.Contains(after.Routes.Items[0].Reasons, "membership_incomplete")
	var archived int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id='vanishing-one'`).Scan(&archived))
	assertions.Equal(1, archived, "archived messages stay when the chat disappears")
}

// A throttled account endpoint must not spend a scheduled run's budget: the
// lookup gives up, records the failure, and chats still sync.
// serial: changes routeProbeTimeout.
func TestScheduledImportSyncsChatsWhenAccountLookupIsThrottled(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	oldTimeout := routeProbeTimeout
	routeProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { routeProbeTimeout = oldTimeout })

	now := time.Now().UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!throttled:example.test", AccountID: "account-a", Type: "single", Title: "Avery Example",
		LastActivity: now,
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@avery:example.test", "fullName": "Avery Example"},
		},
		Msgs: []fakeMsg{{
			ID: "throttled-one", SortKey: 1, Timestamp: now.Add(-time.Minute), Text: "one",
			SenderID: "@avery:example.test", SenderName: "Avery Example",
		}},
	})
	provider := f.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/account-a" {
			w.Header().Set("Retry-After", "60")
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "account-a", NoMedia: true, StopAt: time.Now().Add(time.Minute),
	})
	requirements.NoError(err)
	assertions.False(sum.Stopped, "the account lookup must not consume the run budget")
	assertions.EqualValues(1, sum.ChatsProcessed)

	source, err := st.GetOrCreateSource("beeper", "account-a")
	requirements.NoError(err)
	var failure string
	requirements.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT failure FROM source_messaging_route_failures WHERE source_id=?`, source.ID,
	).Scan(&failure))
	assertions.Equal("account_lookup_failed", failure)
}

// When the only anchored chat disappears, sync and media backfill both stop
// before visiting any chat, so neither can clear that chat's route proof.
// Both record the re-anchor marker, which route lookup reports.
func TestReanchorRequiredKeepsRoutesUnresolved(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name string
		run  func(*Importer) error
	}{
		{name: "sync", run: func(imp *Importer) error {
			_, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
			return err
		}},
		{name: "media backfill", run: func(imp *Importer) error {
			_, err := imp.BackfillMedia(t.Context(), ImportOptions{AccountID: "account-a", AttachmentsDir: t.TempDir()})
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			now := time.Now().UTC().Truncate(time.Second)
			chatID := "!sole-anchor:example.test"
			f := newFakeBeeper(t)
			f.addChat(&fakeChat{
				ID: chatID, AccountID: "account-a", Type: "single", Title: "Avery Example", LastActivity: now,
				Participants: []map[string]any{
					{"id": "@self:example.test", "isSelf": true},
					{"id": "@avery:example.test", "fullName": "Avery Example"},
				},
				Msgs: []fakeMsg{{
					ID: "sole-anchor-one", SortKey: 1, Timestamp: now.Add(-time.Minute), Text: "one",
					SenderID: "@avery:example.test", SenderName: "Avery Example",
				}},
			})
			provider := f.handler()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/accounts/account-a" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
					return
				}
				provider(w, r)
			}))
			t.Cleanup(srv.Close)

			st := testutil.NewSQLiteTestStore(t)
			imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
			_, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
			requirements.NoError(err)
			var peer int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM participants WHERE display_name='Avery Example'`).Scan(&peer))
			person, _, err := st.CreatePersonFromParticipant(peer)
			requirements.NoError(err)
			query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
			verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(verified.Routes.Items, 1)
			requirements.Equal("archive_verified", verified.Routes.Items[0].Status)

			f.mu.Lock()
			f.chats = nil
			f.mu.Unlock()
			requirements.ErrorIs(test.run(imp), ErrNeedsReanchor)

			after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
			requirements.NoError(err)
			requirements.Len(after.Routes.Items, 1)
			assertions.Equal("unresolved", after.Routes.Items[0].Status)
			assertions.Contains(after.Routes.Items[0].Reasons, "source_reanchor_required")
		})
	}
}

// A chat synced earlier in a tail scan and deleted before the scan resumes
// is skipped without a probe, but it must not keep its route proof.
func TestResumedTailScanClearsProofForChatMissingSinceItsVisit(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)

	now := time.Now().UTC().Truncate(time.Second)
	chatID := "!deleted-mid-scan:example.test"
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!surviving:example.test", AccountID: "account-a", Type: "group", Title: "Surviving",
		LastActivity: now, Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}},
	})
	srv := f.server()
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "account-a")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE sources SET last_sync_at=CURRENT_TIMESTAMP WHERE id=?`, source.ID)
	requirements.NoError(err)
	participantID, err := st.EnsureParticipantByIdentifier("email", "avery@example.test", "Avery Example")
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	requirements.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, chatID, "direct_chat", "Avery Example")
	requirements.NoError(err)
	requirements.NoError(st.EnsureConversationParticipant(conversationID, participantID, "member"))
	requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), conversationID, store.MessagingRouteEvidence{
		ChatID: chatID, AccountID: "account-a", Network: "whatsapp", ProviderType: "single",
		ObservedAt: now, MembershipComplete: true, ParticipantIDs: []int64{participantID},
		SelfParticipantIDs: []int64{}, MemberChatIDs: []string{},
	}))
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	verified, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(verified.Routes.Items, 1)
	requirements.Equal("archive_verified", verified.Routes.Items[0].Status)

	state := NewSyncState()
	state.TailScanStarted = tailScanCycleID(now)
	visited := state.EnsureChat(chatID)
	visited.Done = true
	visited.TailProbed = state.TailScanStarted
	syncID, err := st.StartSync(source.ID, sourceTypeBeeper)
	requirements.NoError(err)
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	chats, err := imp.enumerateChats(t.Context(), syncID, source.ID, ImportOptions{AccountID: "account-a", NoMedia: true},
		state, now.Add(-reconcileWindow), true, &ImportSummary{})
	requirements.NoError(err)
	requirements.NoError(st.CompleteSyncAndPreserveSourceCursorContext(t.Context(), syncID, source.ID, ""))
	requirements.Len(chats, 1)
	for _, request := range f.requests() {
		assertions.NotContains(request, chatID, "the chat checked earlier in this scan is not probed again")
	}

	after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	requirements.NoError(err)
	requirements.Len(after.Routes.Items, 1)
	assertions.Equal("unresolved", after.Routes.Items[0].Status)
	assertions.Contains(after.Routes.Items[0].Reasons, "membership_incomplete")
}

// Probes of chats missing from an unfiltered listing run before listed chats
// sync. A throttled probe must not spend the scheduled budget: each run gives
// up after one probe timeout, defers the rest, and still syncs listed chats.
// serial: changes tailScanInterval, routeProbeTimeout.
func TestThrottledMissingChatProbesDoNotBlockListedChats(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	oldTimeout, oldInterval := routeProbeTimeout, tailScanInterval
	routeProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { routeProbeTimeout, tailScanInterval = oldTimeout, oldInterval })

	now := time.Now().UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	chat := func(id string, offset time.Duration) *fakeChat {
		return &fakeChat{
			ID: id, AccountID: "account-a", Type: "group", Title: id, LastActivity: now.Add(offset),
			Participants: []map[string]any{{"id": "@self:example.test", "isSelf": true}},
			Msgs: []fakeMsg{{
				ID: id + "-message", SortKey: 1, Timestamp: now.Add(offset), Text: "hello",
				SenderID: "@self:example.test", SenderName: "Self",
			}},
		}
	}
	healthy := chat("!healthy:example.test", 0)
	f.addChat(healthy)
	f.addChat(chat("!throttled-a:example.test", -time.Hour))
	f.addChat(chat("!throttled-b:example.test", -2*time.Hour))
	provider := f.handler()
	var mu sync.Mutex
	probes := 0
	throttled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chats/!throttled-a:example.test" || r.URL.Path == "/v1/chats/!throttled-b:example.test" {
			mu.Lock()
			active := throttled
			if active {
				probes++
			}
			mu.Unlock()
			if !active {
				provider(w, r)
				return
			}
			w.Header().Set("Retry-After", "60")
			http.Error(w, `{"error":"unavailable"}`, http.StatusServiceUnavailable)
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, testToken, 10000))
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a", NoMedia: true})
	requirements.NoError(err)

	// The seeding import verifies each listed roster, so the throttling
	// starts only once the chats leave the listing; every run is now an
	// unfiltered tail scan.
	mu.Lock()
	throttled = true
	mu.Unlock()
	f.mu.Lock()
	f.chats = []*fakeChat{healthy}
	f.mu.Unlock()
	tailScanInterval = 0
	for run := range 2 {
		mu.Lock()
		probes = 0
		mu.Unlock()
		sum, err := imp.Import(t.Context(), ImportOptions{
			AccountID: "account-a", NoMedia: true, StopAt: time.Now().Add(time.Minute),
		})
		var partial *PartialSyncError
		requirements.ErrorAs(err, &partial, "run %d", run)
		requirements.Len(sum.FailedChats, 2)
		var tallied int64
		var deferred int
		for _, id := range []string{"!throttled-a:example.test", "!throttled-b:example.test"} {
			cf := sum.FailedChats[id]
			requirements.NotNil(cf)
			assertions.EqualValues(1, cf.FetchErrors)
			if cf.LastError == "probe deferred after an earlier timeout" {
				deferred++
			} else {
				assertions.NotEmpty(cf.LastError)
			}
			tallied += cf.FetchErrors + cf.MediaErrors
		}
		assertions.Equal(1, deferred)
		assertions.Equal(tallied, sum.Errors)
		assertions.False(sum.Stopped, "run %d: probes must not consume the budget", run)
		assertions.EqualValues(1, sum.ChatsProcessed, "run %d: the listed chat still syncs", run)
		mu.Lock()
		assertions.Equal(1, probes, "run %d: one timed-out probe defers the rest", run)
		mu.Unlock()
	}
}

func TestAppliedRosterRefreshesRouteAccountAndMerge(t *testing.T) {
	for _, action := range []string{"account", "merge"} {
		for _, truncated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/truncated=%t", action, truncated), func(t *testing.T) {
				assertions, requirements := assert.New(t), require.New(t)
				f := newFakeBeeper(t)
				chat := budgetTestChat("!applied-route:example.test", 2, time.Now().Add(-48*time.Hour))
				chat.ParticipantsTruncated = truncated
				f.addChat(chat)
				imp, st := newHandlerTestImporter(t, f)
				t.Cleanup(func() { requirements.NoError(st.Close()) })
				source, err := st.GetOrCreateSource("beeper", "signal")
				requirements.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), source.ID)
				requirements.NoError(err)
				listing, err := imp.client.SearchChats(t.Context(), SearchChatsParams{AccountID: "signal"})
				requirements.NoError(err)
				requirements.Len(listing.Items, 1)
				detail := &listing.Items[0]
				opts := ImportOptions{AccountID: "signal", NoMedia: true, ShouldStop: func() bool { return false }, routeAccount: &Account{AccountID: "signal", Bridge: &AccountBridge{Type: "signal"}, Status: "connected"}}
				state := NewSyncState()
				_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
				requirements.NoError(err)
				requirements.Equal("done", state.Chats[chat.ID].RosterWork.Phase)
				peer := participantForBeeperUser(t, st, "@signal_ann:beeper.local")
				person, _, err := st.CreatePersonFromParticipant(peer)
				requirements.NoError(err)
				query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
				before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
				requirements.NoError(err)
				requirements.Len(before.Routes.Items, 1)
				assertions.Equal("archive_verified", before.Routes.Items[0].Status)
				if action == "account" {
					state.Chats[chat.ID].RosterWork.MemberFirst = false
					opts.routeAccount.Status = "disconnected"
					imp = NewImporter(st, imp.client)
					_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
					requirements.NoError(err)
					after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
					requirements.NoError(err)
					requirements.Len(after.Routes.Items, 1)
					assertions.Equal("unresolved", after.Routes.Items[0].Status)
					if truncated {
						assertions.Contains(after.Routes.Items[0].Reasons, "membership_incomplete")
						state.Chats[chat.ID].RosterWork.MemberFirst = true
						_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
						requirements.NoError(err)
						after, err = st.GetPersonMessagingRoutesContext(t.Context(), query)
						requirements.NoError(err)
						requirements.Len(after.Routes.Items, 1)
					}
					assertions.Contains(after.Routes.Items[0].Reasons, "account_not_connected")
					opts.routeAccount.Status = "connected"
					state.Chats[chat.ID].RosterWork.MemberFirst = false
					imp = NewImporter(st, imp.client)
					_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
					requirements.NoError(err)
					recovered, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
					requirements.NoError(err)
					requirements.Len(recovered.Routes.Items, 1)
					if truncated {
						assertions.Equal("unresolved", recovered.Routes.Items[0].Status)
						state.Chats[chat.ID].RosterWork.MemberFirst = true
						_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
						requirements.NoError(err)
						recovered, err = st.GetPersonMessagingRoutesContext(t.Context(), query)
						requirements.NoError(err)
						requirements.Len(recovered.Routes.Items, 1)
					}
					assertions.Equal("archive_verified", recovered.Routes.Items[0].Status)
				} else {
					state.Chats[chat.ID].RosterWork.MemberFirst = false
					detail.MergedIntoChatID = "!destination:example.test"
					detail.Merge = &ChatMerge{ChatIDs: []string{"!underlying:example.test"}}
					f.mu.Lock()
					chat.MergedIntoChatID = detail.MergedIntoChatID
					chat.Merge = detail.Merge
					f.mu.Unlock()
					opts.routeAccount.Status = "connected"
					imp = NewImporter(st, imp.client)
					_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
					requirements.NoError(err)
					merged, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
					requirements.NoError(err)
					requirements.Len(merged.Routes.Items, 1)
					if truncated {
						assertions.Equal("unresolved", merged.Routes.Items[0].Status)
						state.Chats[chat.ID].RosterWork.MemberFirst = true
						_, _, err = imp.syncChat(t.Context(), 0, source.ID, detail, opts, state, time.Time{}, false, false, &ImportSummary{})
						requirements.NoError(err)
						merged, err = st.GetPersonMessagingRoutesContext(t.Context(), query)
						requirements.NoError(err)
						requirements.Len(merged.Routes.Items, 1)
					}
					assertions.Equal("merged_container", merged.Routes.Items[0].Status)
					var raw string
					requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT metadata FROM conversations WHERE source_id = ? AND source_conversation_id = ?`), source.ID, chat.ID).Scan(&raw))
					var metadata struct {
						Route store.MessagingRouteEvidence `json:"messaging_route"`
					}
					requirements.NoError(json.Unmarshal([]byte(raw), &metadata))
					assertions.True(metadata.Route.Merged)
					assertions.Equal([]string{"!underlying:example.test"}, metadata.Route.MemberChatIDs)
					assertions.Equal("!destination:example.test", metadata.Route.MergedIntoChatID)
					assertions.True(metadata.Route.MembershipComplete)
					self := participantForBeeperUser(t, st, "@me:beeper.local")
					assertions.ElementsMatch([]int64{peer, self}, metadata.Route.ParticipantIDs)
					assertions.Equal([]int64{self}, metadata.Route.SelfParticipantIDs)
					assertions.Equal("done", state.Chats[chat.ID].RosterWork.Phase)
				}
			})
		}
	}
}

func TestImportMessagingRouteFollowsRemergedChat(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := newFakeBeeper(t)
	now := time.Now().UTC().Truncate(time.Second)
	merged := func(id string, at time.Time) *fakeChat {
		ch := budgetTestChat(id, 1, at)
		ch.AccountID = "beeper"
		ch.MemberAccountIDs = []string{"signal", "whatsapp"}
		ch.Merge = &ChatMerge{ChatIDs: []string{"!signal:example.test", "!whatsapp:example.test"}}
		ch.Msgs[0].AccountID = "signal"
		ch.Msgs[0].ChatID = ch.Merge.ChatIDs[0]
		return ch
	}
	old := merged("!old:example.test", now.Add(-48*time.Hour))
	f.addChat(old)
	anchor := budgetTestChat("!anchor:example.test", 1, now.Add(-time.Hour))
	anchor.Participants = anchor.Participants[:1]
	anchor.Msgs[0].SenderID = "@me:beeper.local"
	anchor.Msgs[0].IsSender = true
	f.addChat(anchor)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participantForBeeperUser(t, st, "@signal_ann:beeper.local"))
	requirements.NoError(err)
	// A legacy invalidation had no provider bindings or observation time.
	q := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	original, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	requirements.NoError(err)
	requirements.Len(original.Routes.Items, 1)
	requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), original.Routes.Items[0].ConversationID, store.MessagingRouteEvidence{}))
	before, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	requirements.NoError(err)
	requirements.Len(before.Routes.Items, 1)
	requirements.Equal(old.ID, before.Routes.Items[0].ProviderChatID)
	assertions.Subset(before.Routes.Items[0].Reasons, []string{"account_binding_mismatch", "chat_binding_mismatch", "membership_incomplete", "evidence_stale"})

	current := merged("!current:example.test", now)
	current.Participants[1] = map[string]any{"id": "@new:example.test", "fullName": "Other"}
	f.mu.Lock()
	f.chats = []*fakeChat{anchor, current}
	f.mu.Unlock()
	// Incremental discovery sees the newer chat before probing the quiet one.
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	requirements.False(latestBeeperState(t, imp).Chats[old.ID].Gone)
	incremental, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	requirements.NoError(err)
	requirements.Len(incremental.Routes.Items, 2)
	assertions.Equal(current.ID, incremental.Routes.Items[0].ProviderChatID)
	assertions.Equal(old.ID, incremental.Routes.Items[1].ProviderChatID)

	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	requirements.True(latestBeeperState(t, imp).Chats[old.ID].Gone)
	after, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	requirements.NoError(err)
	requirements.Len(after.Routes.Items, 2)
	route := after.Routes.Items[0]
	assertions.Equal(current.ID, route.ProviderChatID)
	assertions.Equal("merged_container", route.Status)
	assertions.Empty(route.BoundParticipantIDs)
	assertions.Contains(route.Reasons, "account_binding_mismatch")
	assertions.Contains(route.Reasons, "sender_only")
	assertions.NotContains(route.Reasons, "self_only")
	retired := after.Routes.Items[1]
	assertions.Equal(old.ID, retired.ProviderChatID)
	assertions.Equal("unresolved", retired.Status)
	assertions.Contains(retired.Reasons, "chat_gone")

	// A quiet re-listing restores the old roster route without a new message.
	f.addChat(old)
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	relisted, err := st.GetPersonMessagingRoutesContext(t.Context(), q)
	requirements.NoError(err)
	requirements.Len(relisted.Routes.Items, 2)
	assertions.Equal(old.ID, relisted.Routes.Items[1].ProviderChatID)
	assertions.Equal("merged_container", relisted.Routes.Items[1].Status)
	assertions.NotContains(relisted.Routes.Items[1].Reasons, "chat_gone")
}

func TestMergedRouteGoneCheckpointBackfill(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := newFakeBeeper(t)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	source, err := st.GetOrCreateSource("beeper", "signal")
	requirements.NoError(err)
	const chat = "!old:example.test"
	id, err := st.EnsureConversationWithType(source.ID, chat, "direct_chat", "Old")
	requirements.NoError(err)
	e := store.MessagingRouteEvidence{ChatID: chat, MembershipComplete: true}
	requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), id, e))
	state := NewSyncState()
	cs := state.EnsureChat(chat)
	cs.Done = true
	syncID, err := st.StartSync(source.ID, sourceTypeBeeper)
	requirements.NoError(err)
	enumerate := func() store.MessagingRouteEvidence {
		t.Helper()
		_, err := imp.enumerateChats(t.Context(), syncID, source.ID, ImportOptions{AccountID: "signal", NoMedia: true}, state, time.Time{}, true, &ImportSummary{})
		requirements.NoError(err)
		raw, err := st.GetConversationMetadataContext(t.Context(), id)
		requirements.NoError(err)
		var meta struct {
			Route store.MessagingRouteEvidence `json:"messaging_route"`
		}
		requirements.NoError(json.Unmarshal([]byte(raw.String), &meta))
		return meta.Route
	}
	f.setChatGetFailure(chat, true)
	failed := enumerate()
	assertions.False(failed.Gone)
	assertions.Equal("membership_fetch_failed", failed.Failure)
	assertions.False(cs.Gone)
	// A checkpoint from before route markers already knows the chat is gone.
	cs.Gone = true
	backfilled := enumerate()
	assertions.True(backfilled.Gone)
	assertions.False(backfilled.MembershipComplete)
	// A relisting that failed to checkpoint may already have cleared the
	// marker. Restore it when the saved checkpoint still sees a missing chat.
	requirements.NoError(st.SetConversationMessagingRouteEvidence(t.Context(), id, e))
	blob, err := state.Marshal()
	requirements.NoError(err)
	state, err = LoadSyncState(blob)
	requirements.NoError(err)
	assertions.True(enumerate().Gone)
	// Subset copies can have neither sync history nor route proof.
	state = NewSyncState()
	requirements.NoError(st.SetConversationMetadataContext(t.Context(), id, sql.NullString{}))
	f.setChatGetFailure(chat, false)
	assertions.True(enumerate().Gone)
	// Enumeration can checkpoint and stop before the next roster visit.
	state = NewSyncState()
	f.addChat(budgetTestChat(chat, 1, time.Now().Add(-48*time.Hour)))
	relisted := enumerate()
	assertions.False(relisted.Gone)
	assertions.False(relisted.MembershipComplete)
	assertions.False(state.Chats[chat].Gone)
}

func TestReanchorRetiresGoneMergedRoute(t *testing.T) {
	t.Parallel()
	f := newFakeBeeper(t)
	chat := budgetTestChat("!gone:example.test", 1, time.Now().UTC())
	chat.Merge = &ChatMerge{ChatIDs: []string{"!member:example.test"}}
	f.addChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantForBeeperUser(t, st, "@signal_ann:beeper.local"))
	require.NoError(t, err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	before, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	require.NoError(t, err)
	require.Len(t, before.Routes.Items, 1)
	require.Equal(t, "merged_container", before.Routes.Items[0].Status)
	require.NoError(t, st.SetConversationMessagingRouteEvidence(t.Context(), before.Routes.Items[0].ConversationID, store.MessagingRouteEvidence{}))
	f.mu.Lock()
	f.chats = nil
	f.mu.Unlock()
	transport := imp.client.http.Transport
	provider := f.handler()
	imp.client.http.Transport = handlerTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chats/"+chat.ID {
			writeJSON(t, w, map[string]string{"id": "!other:example.test"})
			return
		}
		provider(w, r)
	}))
	_, err = imp.Reanchor(t.Context(), ReanchorOptions{AccountID: "signal", Apply: true})
	require.ErrorContains(t, err, "mismatched chat ID")
	imp.client.http.Transport = transport
	_, err = imp.Reanchor(t.Context(), ReanchorOptions{
		AccountID: "signal", Apply: true,
		Resolutions: map[string]AnchorResolution{chat.ID: {Kind: AnchorResolutionKeepHistory}},
	})
	require.NoError(t, err)
	after, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
	require.NoError(t, err)
	require.Len(t, after.Routes.Items, 1)
	assert.Contains(t, after.Routes.Items[0].Reasons, "chat_gone")
	assert.True(t, latestBeeperState(t, imp).Chats[chat.ID].Gone)
}
