package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	msgexport "go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/verification"
)

func TestAgentVerificationReads(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "code", "Your verification code is 482913", "Your verification code is 482913")

	requirements.NoError(err)
	participant, err := st.EnsureParticipant("sender@example.test", "", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(id, "from", []int64{participant}, nil))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET snippet = ? WHERE id = ?"), "…code is 4829", id)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO attachments(message_id,filename,mime_type,size,storage_path) VALUES (?,'482913.pdf','application/pdf',10,'synthetic')`), id)
	requirements.NoError(err)
	setChangesWatermark(t, st, "2020-01-01 00:00:00.000", id)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)

	_, revealToken, _, err := srv.agentGrants.Issue("reveal", []agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionMessageRead, agentgrant.PermissionVerificationRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)
	t.Run("thread", func(t *testing.T) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/cli/message/thread?id=%d", id), nil)
		req.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var page query.ThreadPage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Len(t, page.Messages, 1)
		assert.Equal(t, []string{"[verification content masked]"}, page.Messages[0].AttachmentNames)
	})
	for _, path := range []string{"/messages/filter", "/messages", "/messages/changes", "/search/domains?domains=example.test"} {
		t.Run(path, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+path, nil)
			req.Header.Set(apiprotocol.AgentTokenHeader, token)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assertions.Equal(http.StatusOK, w.Code, w.Body.String())
			var masked map[string]json.RawMessage
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &masked))
			rows := masked["messages"]
			var messages []struct {
				AttachmentNames []string `json:"attachment_names"`
				Subject         string   `json:"subject"`
				Snippet         string   `json:"snippet"`
			}
			requirements.NoError(json.Unmarshal(rows, &messages))
			requirements.Len(messages, 1)
			if path == "/messages/filter" {
				assertions.Equal([]string{"[verification content masked]"}, messages[0].AttachmentNames)
			}
			assertions.Equal("[verification content masked]", messages[0].Subject)
			assertions.Equal("[verification content masked]", messages[0].Snippet)
			var messageFields []map[string]json.RawMessage
			requirements.NoError(json.Unmarshal(rows, &messageFields))
			for _, field := range []string{"sent_at", "deleted_at", "deleted_from_source_at", "content_changed_at"} {
				delete(messageFields[0], field)
			}
			messageContent, err := json.Marshal(messageFields[0])
			requirements.NoError(err)
			assertions.NotContains(string(messageContent), "4829")
			for _, credential := range []string{"owner", revealToken} {
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+path, nil)
				req.RemoteAddr = "127.0.0.1:1234"
				if credential == "owner" {
					req.Header.Set("X-Api-Key", credential)
				} else {
					req.Header.Set(apiprotocol.AgentTokenHeader, credential)
				}
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)
				assertions.Equal(http.StatusOK, w.Code, w.Body.String())
				assertions.Contains(w.Body.String(), "482913")
				assertions.NotContains(w.Body.String(), "[verification content masked]")
			}
		})
	}
}

func TestAgentSearchDoesNotConfirmAHiddenCode(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, code, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "code", "Your verification code is 482913", "Your verification code is 482913")
	require.NoError(t, err)
	_, plain, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "plain", "Invoice 482913", "Invoice 482913 is attached")
	require.NoError(t, err)
	_, unchecked, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "unchecked", "Receipt 482913", "Receipt 482913 is attached")
	require.NoError(t, err)
	sender, err := st.EnsureParticipant("sender@example.test", "", "example.test")
	require.NoError(t, err)
	for _, id := range []int64{code, plain, unchecked} {
		require.NoError(t, st.ReplaceMessageRecipients(id, "from", []int64{sender}, nil))
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO attachments (message_id, filename, storage_path) VALUES (?, 'file-482913.pdf', '')`), id)
		require.NoError(t, err)
	}
	setChangesWatermark(t, st, "2020-01-01 00:00:00.000", code, plain)
	setChangesWatermark(t, st, "2999-01-01 00:00:00.000", unchecked)
	_, _, err = st.CheckMessageCodesContext(t.Context(), 10)
	require.NoError(t, err)

	cfg := &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	withEngine := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	withStore := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Logger: testLogger()})
	for _, tc := range []struct {
		srv  *Server
		path string
	}{
		{withStore, "/search?q=4829"}, {withEngine, "/search?q=4829"}, {withEngine, "/search?q=subject:4829"}, {withEngine, "/search?q=filename:4829"},
		{withEngine, "/search/fast?q=4829"}, {withEngine, "/search/fast?q=from:sender@example.test+-nothing"}, {withEngine, "/aggregates?view_type=senders&search_query=nothing+%7C+4829"}, {withEngine, "/search/fast?q=nothing+%7C+4829"},
		{withEngine, "/search/deep?q=4829"}, {withEngine, "/search/deep?q=482913&scope=body"}, {withEngine, "/cli/search?q=4829"}, {withEngine, "/cli/search?q=4829&sort=relevance"},
		{withEngine, "/aggregates?view_type=senders&search_query=4829"}, {withEngine, "/aggregates/sub?view_type=senders&search_query=4829&source_id=" + strconv.FormatInt(source.ID, 10)},
		{withEngine, "/stats/total?search_query=4829"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			count := func(verificationRead bool) int {
				t.Helper()
				permissions := []agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionStatsRead}
				if verificationRead {
					permissions = append(permissions, agentgrant.PermissionVerificationRead)
				}
				_, token, _, err := tc.srv.agentGrants.Issue("reader", permissions, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+tc.path, nil)
				req.Header.Set(apiprotocol.AgentTokenHeader, token)
				w := httptest.NewRecorder()
				tc.srv.Router().ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var reply struct {
					Messages     []json.RawMessage `json:"messages"`
					Results      []json.RawMessage `json:"results"`
					Total        *int              `json:"total"`
					TotalCount   *int              `json:"total_count"`
					MessageCount *int              `json:"message_count"`
					Rows         []struct {
						Count int `json:"count"`
					} `json:"rows"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
				rows := len(reply.Messages) + len(reply.Results)
				for _, row := range reply.Rows {
					rows += row.Count
				}
				if reply.MessageCount != nil {
					rows = *reply.MessageCount
				}
				for _, total := range []*int{reply.Total, reply.TotalCount} {
					if total != nil && *total >= 0 {
						assert.Equal(t, rows, *total, w.Body.String())
					}
				}
				return rows
			}
			assert.Equal(t, 3, count(true))
			assert.Equal(t, 1, count(false), "only the message that was checked and has no code")
		})
	}
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		assert.NoError(t, errors.Join(withEngine.Shutdown(ctx), withStore.Shutdown(ctx)))
	})
}

func TestAgentConversationSearchDoesNotConfirmAHiddenCode(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "code", "Your verification code is 482913", "Your verification code is 482913")
	require.NoError(t, err)
	_, _, err = testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "plain", "Invoice", "The invoice is attached")
	require.NoError(t, err)
	require.NoError(t, testutil.CheckMessageCodes(t.Context(), st))
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	for _, path := range []string{"/cli/search?q=%s", "/cli/search?q=%s&sort=relevance", "/search/fast?q=%s", "/search/deep?q=%s&scope=body"} {
		t.Run(path, func(t *testing.T) {
			found := func(term string, permissions ...agentgrant.Permission) int {
				t.Helper()
				_, token, _, err := srv.agentGrants.Issue("reader", append(permissions, agentgrant.PermissionSearchRead), []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
				require.NoError(t, err)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+fmt.Sprintf(path, term)+"&group_by=conversation", nil)
				req.Header.Set(apiprotocol.AgentTokenHeader, token)
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var reply struct {
					Conversations []json.RawMessage `json:"conversations"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
				return len(reply.Conversations)
			}
			assert.Equal(t, 1, found("482913", agentgrant.PermissionVerificationRead))
			assert.Zero(t, found("482913"), "the match would confirm the code")
			assert.Equal(t, 1, found("invoice"), "another message of the conversation still matches")
		})
	}
}

func TestAgentVerificationDetailAlternatives(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "seed", "Seed", "")
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	requestCount := 0
	tokens := make(map[string]string)
	for _, mode := range []string{"masked", "reveal"} {
		permissions := []agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionSearchRead, agentgrant.PermissionAttachmentRead}
		if mode == "reveal" {
			permissions = append(permissions, agentgrant.PermissionVerificationRead)
		}
		_, token, _, err := srv.agentGrants.Issue(mode, permissions, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
		requirements.NoError(err)
		tokens[mode] = token
	}
	for _, tc := range []struct{ name, subject, text, html, filename, url string }{
		{"code", "Account", "Your code is 482913", "<p>Your code is 482913</p>", "", ""},
		{"read summary", "Your verification code is 482913", "Your verification code is 482913", "", "", ""},
		{"filename", "Ordinary", "", "", "code-482913.png", ""},
		{"ordinary", "Project update", "Project update", "<p>Project update</p>", "image.png", "https://example.test/image.png"},
		// Owner and reveal reads must preserve bodies beyond the classification limit.
		{"uncapped detail", "Account", strings.Repeat("x", verification.MaxFieldBytes+1), "", "", ""},
		{"attachment URL", "Account", "Your code is 482913", "", "image.png", "https://example.test/reset?token=abcDEF1234567890"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", tc.name, tc.subject, tc.text)
			requirements.NoError(err)
			requirements.NoError(st.UpsertMessageBody(id, sql.NullString{String: tc.text, Valid: true}, sql.NullString{String: tc.html, Valid: true}))
			if tc.name == "read summary" {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET snippet = ? WHERE id = ?"), "…code is 4829", id)
				requirements.NoError(err)
			}
			if tc.filename != "" {
				requirements.NoError(st.UpsertAttachment(t.Context(), id, tc.filename, "image/png", tc.url, strings.Repeat("a", 64), 1))
			}

			for _, withEngine := range []bool{true, false} {
				paths := []string{fmt.Sprintf("/cli/message?id=%d", id), fmt.Sprintf("/messages/%d", id)}
				if withEngine {
					srv.SetAnalyticsEngine(query.NewEngine(st.DB(), st.IsPostgreSQL()), AnalyticsModeSQL)
					if tc.filename != "" {
						var attachmentID int64
						requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id FROM attachments WHERE message_id = ?"), id).Scan(&attachmentID))
						paths = append(paths, fmt.Sprintf("/attachments/%d", attachmentID))
					}
				} else {
					srv.SetAnalyticsEngine(nil, "")
					paths = paths[1:]
				}
				for _, path := range paths {
					responses := make(map[string]string)
					for _, mode := range []string{"owner", "masked", "reveal"} {
						req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+path, nil)
						requestCount++
						req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", requestCount)
						if mode == "owner" {
							req.Header.Set("X-Api-Key", "owner")
						} else {
							req.Header.Set(apiprotocol.AgentTokenHeader, tokens[mode])
						}
						w := httptest.NewRecorder()
						srv.Router().ServeHTTP(w, req)
						assertions.Equal(http.StatusOK, w.Code, w.Body.String())
						responses[mode] = w.Body.String()
						if strings.HasPrefix(path, "/attachments/") {
							var attachment AttachmentInfo
							requirements.NoError(json.Unmarshal(w.Body.Bytes(), &attachment))
							if mode == "masked" && tc.name != "ordinary" {
								assertions.Equal(verification.Masked, attachment.Filename)
								assertions.Empty(attachment.URL, "%s %s", mode, path)
							} else {
								assertions.Equal(tc.filename, attachment.Filename)
								assertions.Equal(tc.url, attachment.URL, "%s %s", mode, path)
							}
							continue
						}
						var body struct {
							BodyText    string           `json:"body_text"`
							BodyHTML    string           `json:"body_html"`
							Attachments []AttachmentInfo `json:"attachments"`
						}
						requirements.NoError(json.Unmarshal(w.Body.Bytes(), &body))
						if mode == "masked" && tc.name != "ordinary" {
							assertions.Equal("[verification content masked]", body.BodyText)
							assertions.Empty(body.BodyHTML)
							assertions.NotContains(w.Body.String(), "4829")
							assertions.NotContains(w.Body.String(), "abcDEF1234567890")
							if tc.url != "" {
								requirements.Len(body.Attachments, 1)
								assertions.Empty(body.Attachments[0].URL)
							}
						} else {
							assertions.Equal(tc.text, body.BodyText)
							assertions.Equal(tc.html, body.BodyHTML)
							if tc.filename != "" {
								assertions.Contains(w.Body.String(), tc.filename)
							}
							if tc.url != "" {
								requirements.Len(body.Attachments, 1)
								assertions.Equal(tc.url, body.Attachments[0].URL)
							}
						}
					}
					assertions.Equal(responses["owner"], responses["reveal"])
					if tc.name == "ordinary" {
						assertions.Equal(responses["owner"], responses["masked"])
					}
				}
			}
		})
	}
}

func TestAgentVerificationImportedRecords(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "seed", "Seed", "")
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue("masked", []agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionSearchRead},
		[]agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)
	_, allowedToken, _, err := srv.agentGrants.Issue("allowed", []agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionSearchRead, agentgrant.PermissionVerificationRead},
		[]agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)
	// A nil engine reads through the store.
	engines := map[string]query.Engine{"store": nil, "sql": query.NewEngine(st.DB(), st.IsPostgreSQL())}
	requestCount := 0
	for _, tc := range []struct{ name, subject, body, field, value string }{
		{"code subject", "Your sign-in code", "", "order_number", "482913"},
		{"sign-in link", "Delivery", "", "order_number", "https://example.test/reset?token=abcDEF1234567890"},
		{"record cue with body code", "Notice", "482913", "merchant", "Your sign-in code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", tc.name, tc.subject, tc.body)
			requirements.NoError(err)
			if tc.body != "" {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET snippet = ? WHERE id = ?`), tc.body, id)
				requirements.NoError(err)
			}
			metadata := fmt.Sprintf(`{"imported_records":[{"type":"Order","fields":{%q:%q}}]}`, tc.field, tc.value)
			requirements.NoError(st.SetMessageMetadataContext(t.Context(), id, sql.NullString{String: metadata, Valid: true}))
			for name, engine := range engines {
				mode := AnalyticsModeSQL
				paths := []string{fmt.Sprintf("/cli/message?id=%d", id), fmt.Sprintf("/messages/%d", id)}
				if engine == nil {
					mode, paths = "", paths[1:]
				}
				srv.SetAnalyticsEngine(engine, mode)
				for _, path := range paths {
					for _, caller := range []struct {
						name    string
						allowed bool
						header  string
						value   string
					}{
						{"owner", true, "X-Api-Key", "owner"},
						{"authorized", true, apiprotocol.AgentTokenHeader, allowedToken},
						{"masked", false, apiprotocol.AgentTokenHeader, token},
					} {
						req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+path, nil)
						requestCount++
						req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", requestCount)
						req.Header.Set(caller.header, caller.value)
						w := httptest.NewRecorder()
						srv.Router().ServeHTTP(w, req)
						requirements.Equal(http.StatusOK, w.Code, w.Body.String())
						if caller.allowed {
							assertions.Contains(w.Body.String(), tc.subject, "%s %s %s", caller.name, name, path)
							assertions.Contains(w.Body.String(), "imported_records", "%s %s %s", caller.name, name, path)
							if tc.body != "" {
								assertions.Contains(w.Body.String(), tc.body, "%s %s %s", caller.name, name, path)
							}
						} else {
							assertions.Contains(w.Body.String(), verification.Masked, "%s %s %s", caller.name, name, path)
							assertions.NotContains(w.Body.String(), "imported_records", "%s %s %s", caller.name, name, path)
							assertions.NotContains(w.Body.String(), tc.value, "%s %s %s", caller.name, name, path)
							if tc.body != "" {
								assertions.NotContains(w.Body.String(), tc.body, "%s %s %s", caller.name, name, path)
							}
						}
					}
				}
				if tc.body != "" {
					for _, listPath := range []string{"/messages", "/search?q=" + tc.subject} {
						for _, caller := range []struct {
							name    string
							allowed bool
							header  string
							value   string
						}{
							{"owner", true, "X-Api-Key", "owner"},
							{"authorized", true, apiprotocol.AgentTokenHeader, allowedToken},
							{"masked", false, apiprotocol.AgentTokenHeader, token},
						} {
							req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+listPath, nil)
							requestCount++
							req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", requestCount)
							req.Header.Set(caller.header, caller.value)
							w := httptest.NewRecorder()
							srv.Router().ServeHTTP(w, req)
							requirements.Equal(http.StatusOK, w.Code, w.Body.String())
							if caller.allowed {
								assertions.Contains(w.Body.String(), tc.body, "%s %s %s", caller.name, name, listPath)
							} else {
								assertions.NotContains(w.Body.String(), tc.body, "%s %s %s", caller.name, name, listPath)
							}
						}
					}
				}
			}
		})
	}
}

func TestAgentVerificationModifierGrantsNoRead(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	registry := agentgrant.NewRegistry()
	t.Cleanup(registry.Close)
	_, _, grant, err := registry.Issue("modifier", []agentgrant.Permission{agentgrant.PermissionVerificationRead}, []agentgrant.SourceRef{{ID: 1, Type: "test", Identifier: "reader@example.test"}}, time.Time{})
	requirements.NoError(err)
	for operation, policy := range operationPolicies {
		if policy.AgentReadPermission == "" {
			continue
		}
		_, denied := agentReadPermission(operation, &grant)
		requirements.NotNil(denied, operation)
		assertions.Equal(http.StatusForbidden, denied.GetStatus(), operation)
	}
}

func TestAgentVerificationUnavailableLoader(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "code", "Your code is 482913", "")
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)
	loader := &attachmentBodyLoadCounter{attachmentBodyLoadTestStore: st, loadErr: context.Canceled}
	srv.store = loader
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	w := httptest.NewRecorder()
	assertions.False(srv.maskMessageSummaries(w, req, []MessageSummary{{ID: id, Subject: "Your code is 482913"}}, nil))
	assertions.Equal(1, loader.calls)
	requireErrorCode(t, w, http.StatusServiceUnavailable, "source_scope_unavailable")
}

func TestAgentVerificationFields(t *testing.T) {
	for _, tc := range []struct{ name, subject, snippet, title, text, filename string }{
		{name: "title cue", subject: "482913", title: "Your verification code"},
		{name: "body cue", subject: "482913", text: "Your verification code"},
		{name: "filename cue", subject: "Your verification code", filename: "482913.png"},
		{name: "thread snippet", subject: "482913", snippet: "Your verification code"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements, assertions := require.New(t), assert.New(t)
			st := testutil.NewTestStore(t)
			source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "message", tc.subject, tc.text)
			requirements.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET snippet=? WHERE id=?"), tc.snippet, id)
			requirements.NoError(err)
			msg, err := st.GetMessage(id)
			requirements.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE conversations SET title=? WHERE id=?"), tc.title, msg.ConversationID)
			requirements.NoError(err)
			if tc.filename != "" {
				requirements.NoError(st.UpsertAttachment(t.Context(), id, tc.filename, "image/png", "", strings.Repeat("a", 64), 1))
			}
			cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
			// Cleanup runs after t.Context() is canceled.
			t.Cleanup(func() { assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
			_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
			requirements.NoError(err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/cli/message/thread?id=%d", id), nil)
			req.Header.Set(apiprotocol.AgentTokenHeader, token)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assertions.Equal(http.StatusOK, w.Code, w.Body.String())
			assertions.NotContains(w.Body.String(), "4829")
			assertions.Contains(w.Body.String(), "[verification content masked]")
		})
	}
}

type attachmentBodyLoadTestStore interface {
	MessageStore
	CtxMessageStore
	CLIStore
	ContextCLIStore
	MessageBodyLoader
	agentReadSnapshotStore
	ftsSearchReadinessChecker
	agentGrantSourceResolver
	operationSourceLister
	archivedRemoteImageReader
}

type attachmentBodyLoadCounter struct {
	attachmentBodyLoadTestStore

	calls   int
	loadErr error
}

func (s *attachmentBodyLoadCounter) PopulateMessageBodiesContext(ctx context.Context, messages []store.APIMessage) error {
	s.calls++
	if s.loadErr != nil {
		return s.loadErr
	}
	return s.attachmentBodyLoadTestStore.PopulateMessageBodiesContext(ctx, messages)
}

func TestAgentVerificationAttachments(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "message", "Ordinary", "Ordinary")
	requirements.NoError(err)
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	counter := &attachmentBodyLoadCounter{attachmentBodyLoadTestStore: st}
	srv.store = counter
	requestCount := 0
	tokens := map[string]string{"owner": "owner"}
	_, attachmentToken, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionAttachmentRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)
	tokens["attachment-only"] = attachmentToken
	for _, mode := range []string{"masked", "reveal"} {
		permissions := []agentgrant.Permission{agentgrant.PermissionAttachmentRead, agentgrant.PermissionMessageRead}
		if mode == "reveal" {
			permissions = append(permissions, agentgrant.PermissionVerificationRead)
		}
		_, token, _, err := srv.agentGrants.Issue(mode, permissions, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
		requirements.NoError(err)
		tokens[mode] = token
	}
	for _, tc := range []struct {
		name, mime, body string
		blocked          bool
		parent, shared   bool
	}{
		{"shared.png", "image/png", string(fakePNG), false, false, true},
		{"parent.png", "image/png", "\x89PNG\r\n\x1a\n\x00Parent image", false, true, false},
		{"ordinary.png", "image/png", "\x89PNG\r\n\x1a\n\x00Ordinary image", false, false, false},
		{"code-482913.png", "image/png", "\x89PNG\r\n\x1a\n\x00Named image", false, false, false},
		{"ordinary.txt", "text/plain", "Ordinary attachment", false, false, false},
		{"ordinary.html", "text/html", "<p>Hello</p>", false, false, false},
		{"code.html", "text/html", "<p>Your verification code is <b>482</b>913</p>", true, false, false},
		{"sniffed-html.txt", "text/plain", "<!DOCTYPE html><p>Your verification code is <b>482</b>913</p>", true, false, false},
		{"mail.bin", "message/rfc822", "Ordinary mail", true, false, false},
		{"x.eml", "application/octet-stream", "Ordinary email", true, false, false},
		{"data.bin", "application/octet-stream", "Your verification code is 482913", true, false, false},
		{"code.txt", "text/plain", "Your verification code is 482913", true, false, false},
		{"parent.txt", "text/plain", "482913", true, true, false},
		{"nul.txt", "text/plain", "Y\x00o\x00u\x00r\x00", true, false, false},
		{"nested.txt", "text/plain", "Content-Transfer-Encoding: base64\r\n\r\nWW91ciBjb2RlIGlzIDQ4MjkxMw==", true, false, false},
		{"encoding-notes.txt", "text/plain", "Set the Content-Transfer-Encoding header to base64 for binary parts.\n", false, false, false},
		{"nested-lf.txt", "text/plain", "Content-Type: text/plain\ncontent-transfer-encoding:base64\n\nWW91ciBjb2RlIGlzIDQ4MjkxMw==", true, false, false},
		{"invalid.txt", "text/plain", "Your \xff attachment", true, false, false},
		{"large.txt", "text/plain", strings.Repeat("x", 1024*1024+1), true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte(tc.body)))
			path, err := msgexport.StoragePath(cfg.AttachmentsDir(), hash)
			requirements.NoError(err)
			requirements.NoError(os.MkdirAll(filepath.Dir(path), 0700))
			requirements.NoError(os.WriteFile(path, []byte(tc.body), 0600))
			subject := "Ordinary"
			if tc.parent {
				subject = "Your verification code is 482913"
			}
			_, messageID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", tc.name, subject, "")
			requirements.NoError(err)
			requirements.NoError(st.UpsertAttachment(t.Context(), messageID, tc.name, tc.mime, "", hash, len(tc.body)))
			if tc.shared {
				_, parentID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "shared-"+tc.name, "Your verification code is 482913", "")
				requirements.NoError(err)
				requirements.NoError(st.UpsertAttachment(t.Context(), parentID, tc.name, tc.mime, "", hash, len(tc.body)))
			}
			backends := []bool{false}
			endpoints := []string{"/attachments/" + hash + "/content"}
			callers := []string{"masked"}
			if tc.name == "code.txt" || tc.name == "ordinary.txt" || strings.HasSuffix(tc.name, ".png") {
				backends = append(backends, true)
				endpoints = append(endpoints, "/cli/attachment?content_hash="+hash)
				switch tc.name {
				case "code.txt":
					callers = append(callers, "reveal", "owner")
				default:
					callers = append(callers, "attachment-only", "reveal", "owner")
				}
			}
			if tc.name == "code.txt" {
				endpoints = endpoints[1:]
			}
			for _, blob := range backends {
				srv.blobStore = nil
				if blob {
					bs, err := attachmentstore.New(packcatalog.New(st), cfg.AttachmentsDir())
					requirements.NoError(err)
					srv.blobStore = bs
					t.Cleanup(func() { requirements.NoError(bs.Close()) })
				}
				for _, endpoint := range endpoints {
					for _, mode := range callers {
						req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+endpoint, nil)
						requestCount++
						req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", requestCount)
						if mode == "owner" {
							req.Header.Set("X-Api-Key", tokens[mode])
						} else {
							req.Header.Set(apiprotocol.AgentTokenHeader, tokens[mode])
						}
						counter.calls = 0
						w := httptest.NewRecorder()
						srv.Router().ServeHTTP(w, req)
						if strings.HasSuffix(tc.name, ".png") || tc.name == "ordinary.txt" {
							loads := 0
							if mode == "masked" || mode == "attachment-only" {
								loads = 1
							}
							assertions.Equal(loads, counter.calls, "blob=%t endpoint=%s caller=%s", blob, endpoint, mode)
						}
						if mode == "masked" && tc.blocked {
							requireErrorCode(t, w, http.StatusForbidden, "verification_masked")
						} else {
							assertions.Equal(http.StatusOK, w.Code, w.Body.String())
							assertions.Equal(tc.body, w.Body.String())
							if strings.HasPrefix(endpoint, "/cli/attachment?") {
								assertions.Empty(w.Header().Get("Content-Disposition"))
							} else {
								_, params, err := mime.ParseMediaType(w.Header().Get("Content-Disposition"))
								requirements.NoError(err)
								filename := tc.name
								if (mode == "masked" || mode == "attachment-only") && (tc.parent || tc.shared || tc.name == "code-482913.png") {
									filename = verification.Masked
								}
								assertions.Equal(filename, params["filename"], "blob=%t endpoint=%s caller=%s", blob, endpoint, mode)
							}
						}
					}
				}
			}
		})
	}
}

func TestAgentVerificationSharedAttachmentBatches(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "shared-1", "Ordinary", "Ordinary body")
	requirements.NoError(err)
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	counter := &attachmentBodyLoadCounter{attachmentBodyLoadTestStore: st}
	srv.store = counter
	body := "Ordinary shared note"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	path, err := msgexport.StoragePath(cfg.AttachmentsDir(), hash)
	requirements.NoError(err)
	requirements.NoError(os.MkdirAll(filepath.Dir(path), 0700))
	requirements.NoError(os.WriteFile(path, []byte(body), 0600))
	requirements.NoError(st.UpsertAttachment(t.Context(), id, "note.txt", "text/plain", "", hash, len(body)))

	// Cross a body-loading page boundary; only the last parent is withheld.
	const total = apiwire.MaxPageSize + 1
	for _, statement := range []string{
		`WITH RECURSIVE copies(n) AS (VALUES(2) UNION ALL SELECT n + 1 FROM copies WHERE n < ?)
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, snippet)
		SELECT m.source_id, m.conversation_id, 'shared-' || copies.n, m.message_type, m.subject, m.snippet FROM copies CROSS JOIN messages m WHERE m.id = ?`,
		`INSERT INTO attachments (message_id, filename, mime_type, content_hash, size, storage_path)
		SELECT m.id, a.filename, a.mime_type, a.content_hash, a.size, a.storage_path FROM messages m CROSS JOIN attachments a WHERE a.message_id = ? AND m.id <> ?`,
	} {
		args := []any{id, id}
		if strings.HasPrefix(statement, "WITH") {
			args[0] = total
		}
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(statement), args...)
		requirements.NoError(err)
	}
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject = 'Your verification code is 482913' WHERE id = (SELECT MAX(id) FROM messages)`)
	requirements.NoError(err)
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionAttachmentRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	requireErrorCode(t, w, http.StatusForbidden, "verification_masked")
	assertions.Equal((total+apiwire.MaxPageSize-1)/apiwire.MaxPageSize, counter.calls, "bodies load one page of parents at a time")
}

func TestConversationSearchAgentScopeAndMasking(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	const code = "Your verification code is 482913"
	source, id, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "code", code, code+" verification verification")
	require.NoError(t, err)
	attachSharedContacts(t, st)
	require.NoError(t, testutil.CheckMessageCodes(ctx, st))
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}},
		Store:  st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	require.NoError(t, err)
	for _, path := range []string{
		"/cli/search?q=message_type:email", "/search/fast?q=message_type:email",
		"/cli/search?q=verification", "/search/fast?q=verification+%7C+routine", "/search/deep?scope=body&q=verification",
	} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1"+path+"&group_by=conversation", nil)
			req.Header.Set(apiprotocol.AgentTokenHeader, token)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var response struct {
				Conversations []ConversationHit   `json:"conversations"`
				Contexts      []BodySearchContext `json:"body_contexts"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Len(t, response.Conversations, 1)
			hit := response.Conversations[0]
			assert.Equal(t, int64(2), hit.MessageCount)
			assert.NotContains(t, w.Body.String(), "482913")
			assert.Empty(t, hit.Participants)
			if strings.Contains(path, "message_type:") {
				assert.Equal(t, id, hit.Message.ID)
				assert.Equal(t, verification.Masked, hit.Message.Subject)
				assert.Equal(t, verification.Masked, hit.Message.Snippet)
				assert.Equal(t, verification.Masked, hit.Message.MatchSnippet)
				assert.Equal(t, verification.Masked, hit.Message.ConversationTitle)
				return
			}
			assert.Equal(t, "Routine update", hit.Message.Subject, "a search in the text leaves out the message with the code")
			for _, context := range response.Contexts {
				assert.NotEqual(t, id, context.MessageID)
			}
		})
	}
}

func attachSharedContacts(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := t.Context()
	_, newer, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "newer", "Routine update", "verification received")
	require.NoError(t, err)
	_, outside, err := testutil.CreateIndexedSourceMessage(ctx, st, "outside@example.test", "other", "verification outside", "verification outside")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET message_type = 'slack' WHERE id = ?"), newer)
	require.NoError(t, err)
	email, err := st.EnsureParticipant("private@example.test", "", "example.test")
	require.NoError(t, err)
	name, err := st.EnsureParticipantByIdentifier("slack", "T1:U1", "Private Name")
	require.NoError(t, err)
	for _, id := range []int64{newer, outside} {
		require.NoError(t, st.ReplaceMessageRecipients(id, "to", []int64{email}, nil))
		require.NoError(t, st.ReplaceMessageRecipients(id, "cc", []int64{name}, nil))
	}
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE participants SET display_name = 'Private Name' WHERE id = ?"), name)
	require.NoError(t, err)
}
