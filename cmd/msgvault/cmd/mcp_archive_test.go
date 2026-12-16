package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/timeline"
)

func TestMCPDelegatedArchive(t *testing.T) {
	requirements := require.New(t)
	_, source, allowed, _, serverURL, owner, provider := newArchiveDaemon(t)
	grant, err := owner.IssueAgentToken(t.Context(), "code reader", []string{"message.archive"}, []int64{source.ID}, nil, nil, time.Time{})
	requirements.NoError(err)
	client, err := daemonclient.New(daemonclient.Config{URL: serverURL, AgentToken: grant.Secret, AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	opts, err := delegatedMCPServeOptions(t.Context(), client)
	requirements.NoError(err)
	session, closeSession := archiveMCPSession(t, opts)
	defer closeSession()
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "archive_message", Arguments: map[string]any{"message_id": allowed, "archived": true}})
	requirements.NoError(err)
	requirements.False(result.IsError, "%v", result.Content)
	assert.Contains(t, mcpDraftResultText(t, result), fmt.Sprintf(`"message_id":%d`, allowed))
	assert.EqualValues(t, 1, provider.connects.Load())
}

func archiveMCPSession(t *testing.T, opts mcpserver.ServeOptions) (*sdkmcp.ClientSession, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- mcpserver.ServeTransport(ctx, opts, serverTransport) }()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "archive-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			assert.Fail(t, "MCP server did not stop")
		}
		require.NoError(t, err)
	}
	return session, func() {
		closeErr := session.Close()
		cancel()
		select {
		case err := <-done:
			require.NoError(t, closeErr)
			if err != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
		case <-time.After(5 * time.Second):
			assert.Fail(t, "MCP server did not stop")
		}
	}
}

func archiveMCPCatalog(t *testing.T, opts mcpserver.ServeOptions) *sdkmcp.ListToolsResult {
	t.Helper()
	session, closeSession := archiveMCPSession(t, opts)
	defer closeSession()
	listed, err := session.ListTools(t.Context(), nil)
	require.NoError(t, err)
	return listed
}

func TestMCPArchiveFamilies(t *testing.T) {
	for _, tc := range []struct {
		source, tool string
		noDrafts     bool
	}{
		{"gcal", "list_calendar_events", false}, {"ics", "list_calendar_events", false},
		{"mbox", "get_meeting_record", false}, {"ics", "get_meeting_record", false}, {"gcal", "get_meeting_record", false},
		{"gmail", "get_meeting_record", false}, {"imap", "get_meeting_record", false}, {"eml", "get_meeting_record", false}, {"emlx", "get_meeting_record", false}, {"maildir", "get_meeting_record", false}, {"pst", "get_meeting_record", false}, {"o365", "get_meeting_record", false}, {"msmail", "get_meeting_record", false}, {"hey", "get_meeting_record", false}, {"apple-mail", "get_meeting_record", false}, {"google-groups", "get_meeting_record", false},
		{"mbox", "link_meeting", false}, {"ics", "link_meeting", false}, {"gcal", "link_meeting", false},
		{"granola", "get_meeting_context", false}, {"chatwoot", "get_meeting_context", false},
		{"circleback", "get_meeting_context", false}, {"pocket", "get_meeting_context", false},
		{"muesli", "get_meeting_context", false}, {"hex", "get_meeting_context", false}, {"notion_meetings", "get_meeting_context", false},
		{"meeting_import", "get_meeting_context", false}, {"omi", "get_meeting_context", false},
		{"plaud", "get_meeting_context", false}, {"twilio", "get_meeting_context", false},
		{"bland", "get_meeting_context", false},
		{"twenty", "get_meeting_context", false}, {"beeper", "find_chat", false},
		{"slack", "get_slack_sync_policy", false},
		{"imap", "draft_reply", false},
		{"teams", "draft_compose", false}, {"discord", "draft_compose", false},
		{"whatsapp", "find_chat", false}, {"signal", "find_chat", true}, {"signal_export", "find_chat", false}, {"telegram", "find_chat", false}, {"google_chat", "find_chat", false}, {"reddit", "find_chat", false}, {"matrix", "find_chat", false},
		{"apple_messages", "find_chat", false}, {"synctech_sms", "find_chat", false}, {"imazing_csv", "find_chat", false},
		{"facebook_messenger", "find_chat", false}, {"instagram_export", "find_chat", false}, {"discord_package", "find_chat", true},
		{"tiktok_export", "find_chat", true},
		{"linkedin_export", "find_chat", true},
		{"weechat", "find_chat", true},
		{"inline", "find_chat", false}, {"google_voice", "find_chat", false}, {"gmail", "find_chat", false},
	} {
		t.Run(tc.source, func(t *testing.T) {
			assert := assert.New(t)
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = io.WriteString(w, `{"status":"ok","api_schema_version":"`+api.APISchemaVersion+`"}`)
				case "/api/v1/sources/status":
					_, _ = io.WriteString(w, `{"sources":[{"source_type":"`+tc.source+`"}]}`)
				case "/api/v1/carddav/connections":
					_, _ = io.WriteString(w, `{"connections":[]}`)
				case "/api/v1/settings":
					_, _ = io.WriteString(w, `{"settings":[]}`)
				default:
					http.NotFound(w, r)
				}
			})
			opts := daemonMCPServeOptions(t.Context(), client, nil)
			// Route availability is independent of source inventory.
			opts.Operations = newDaemonMCPOperations(client, nil)
			opts.OperationCapabilities = []string{"get_slack_sync_policy"}
			listed := archiveMCPCatalog(t, opts)
			var names []string
			for _, tool := range listed.Tools {
				names = append(names, tool.Name)
			}
			if tc.tool != "" {
				assert.Contains(names, tc.tool)
			}
			if tc.source == "hex" {
				assert.Contains(names, "list_meeting_action_items")
				assert.Contains(names, "get_meeting_metrics")
			}
			if tc.noDrafts {
				assert.NotContains(names, "draft_compose")
			}
			if tc.source == "gcal" {
				assert.NotContains(names, "get_meeting_context")
				assert.NotContains(names, "list_meeting_action_items")
				assert.NotContains(names, "get_meeting_metrics")
			}
			if tc.tool == "get_meeting_record" && tc.source != "gcal" {
				assert.NotContains(names, "calendar_freebusy")
			}
			if tc.source == "mbox" {
				assert.Contains(names, "get_stats")
				assert.Contains(names, "list_saved_views")
				assert.Contains(names, "get_person_merge_context")
				for _, name := range names {
					assert.False(strings.HasPrefix(name, "calendar_") || strings.HasPrefix(name, "draft_") || strings.Contains(name, "_kata_") || strings.Contains(name, "carddav") || (strings.Contains(name, "meeting") && name != "get_meeting_record" && name != "suggest_meeting_links" && name != "link_meeting" && name != "unlink_meeting" && name != "reset_meeting_link") || strings.Contains(name, "slack") || name == "find_chat" || name == "get_person_agenda", "%s", name)
				}
			}
		})
	}
}

func TestMCPArchiveIntegrationProbes(t *testing.T) {
	kataSettings := `[{"key":"integrations.kata.enabled","value":{"boolean":true}},{"key":"integrations.kata.endpoint","value":{"string":"https://kata.example"}}]`
	for _, tc := range []struct {
		name, connections, settings, failed string
		carddav, kata                       bool
	}{
		{"named CardDAV", `[{"connection":"work"}]`, `[]`, "", true, false},
		{"orphaned CardDAV", `[{"connection":"old","orphaned":true}]`, `[]`, "", false, false},
		{"Kata empty endpoint", `[]`, `[{"key":"integrations.kata.enabled","value":{"boolean":true}},{"key":"integrations.kata.endpoint","value":{"string":""}}]`, "", false, true},
		{"source timeout", `[{"connection":"default"}]`, kataSettings, "/api/v1/sources/status", true, true},
		{"CardDAV timeout", `[{"connection":"default"}]`, kataSettings, "/api/v1/carddav/connections", false, true},
		{"settings timeout", `[{"connection":"default"}]`, kataSettings, "/api/v1/settings", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				client, err := daemonclient.New(daemonclient.Config{URL: "http://daemon.example", AllowInsecure: true, HTTPClient: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == tc.failed {
						<-r.Context().Done()
					}
					if err := r.Context().Err(); err != nil {
						return nil, err
					}
					body := ""
					switch r.URL.Path {
					case "/api/v1/sources/status":
						body = `{"sources":[{"source_type":"gcal"}]}`
					case "/api/v1/carddav/connections":
						body = `{"connections":` + tc.connections + `}`
					case "/api/v1/settings":
						body = `{"settings":` + tc.settings + `}`
					default:
						assert.Fail("unexpected discovery path", r.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}})
				require.NoError(err)
				defer func() { require.NoError(client.Close()) }()
				started := time.Now()
				families := discoverMCPFamilies(t.Context(), client, slog.New(slog.DiscardHandler))
				if tc.failed != "" {
					assert.Equal(10*time.Second, time.Since(started))
				}
				listed := archiveMCPCatalog(t, mcpserver.ServeOptions{Calendar: client, PersonCardDAV: client, Kata: client, KataLookup: true, PersonAgendaBackend: client, Families: families, Operations: &daemonMCPOperations{client: client, supported: []string{"list_carddav_connections"}}, OperationCapabilities: []string{"list_carddav_connections"}})
				assert.Equal(tc.failed != "/api/v1/sources/status", slices.ContainsFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "calendar_freebusy" }))
				for _, name := range []string{"get_carddav_publication", "get_carddav_sync_status"} {
					assert.Equal(tc.carddav, slices.ContainsFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == name }), name)
				}
				assert.Equal(tc.carddav || tc.name == "orphaned CardDAV", slices.ContainsFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "list_carddav_connections" }))
				assert.Equal(tc.kata, slices.ContainsFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "get_person_agenda" }))
				assert.Equal(tc.kata, slices.ContainsFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "find_kata_issues" }))
			})
		})
	}
}

func TestMCPArchiveRefresh(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("mbox", "mail@example.com")
	require.NoError(err)
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}}
	server := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: &storeAPIAdapter{store: st}, Engine: &querytest.MockEngine{}, Logger: slog.New(slog.DiscardHandler)})
	defer func() { require.NoError(server.Shutdown(t.Context())) }()
	daemon := httptest.NewServer(server.Router())
	defer daemon.Close()
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, APIKey: "key", AllowInsecure: true})
	require.NoError(err)
	defer func() { require.NoError(client.Close()) }()
	opts := daemonMCPServeOptions(t.Context(), client, &invocation{cfg: cfg})
	cmd := &cobra.Command{Use: "serve"}
	addServeConfigFlags(cmd)
	require.NoError(installServeMCP(t.Context(), cmd, server, &invocation{cfg: cfg}))
	for _, added := range []bool{false, true} {
		if added {
			_, err = st.GetOrCreateSource("gcal", "calendar@example.com")
			require.NoError(err)
		}
		listed := archiveMCPCatalog(t, opts)
		assert.Equal(added, slices.ContainsFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return tool.Name == "calendar_freebusy" }))
		for _, protocol := range []string{"2025-11-25", "2026-07-28"} {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"`+protocol+`","io.modelcontextprotocol/clientCapabilities":{}}}}`))
			request.Header.Set("Authorization", "Bearer key")
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept", "application/json, text/event-stream")
			request.Header.Set("Mcp-Protocol-Version", protocol)
			if protocol == "2026-07-28" {
				request.Header.Set("Mcp-Method", "tools/list")
			}
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, request)
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			assert.Equal(added, strings.Contains(response.Body.String(), `"calendar_freebusy"`))
		}
	}
}

func TestMCPArchiveDelegatedScope(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	mail, err := st.GetOrCreateSource("mbox", "mail@example.com")
	require.NoError(err)
	calendar, err := st.GetOrCreateSource("gcal", "calendar@example.com")
	require.NoError(err)
	server := mcpDraftTestDaemon(t, &storeAPIAdapter{store: st}, nil)
	for _, tc := range []struct {
		name     string
		id       int64
		calendar bool
	}{
		{"mail grant", mail.ID, false}, {"calendar grant", calendar.ID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			session := mcpDraftTestSession(mcpDraftAgentContext(t, server, tc.id, []string{"search.read"}), t)
			names := mcpDraftToolNames(t, session)
			assert.Contains(names, "search_metadata")
			assert.Equal(tc.calendar, slices.Contains(names, "calendar_freebusy"))
		})
	}
}

func TestMCPMeetingRecordDelegated(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("granola", "notes@example.test")
	requirements.NoError(err)
	for _, tc := range []struct {
		name, version string
		permissions   []string
		available     bool
	}{
		{"current", api.APISchemaVersion, []string{"message.read"}, true},
		{"without message access", api.APISchemaVersion, []string{"search.read"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			server := mcpDraftTestDaemon(t, &storeAPIAdapter{store: st}, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/health" {
						w.Header().Set("Content-Type", "application/json")
						_, _ = fmt.Fprintf(w, `{"status":"ok","api_schema_version":%q}`, tc.version)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			session := mcpDraftTestSession(mcpDraftAgentContext(t, server, source.ID, tc.permissions), t)
			names := mcpDraftToolNames(t, session)
			assert.Equal(tc.available, slices.Contains(names, "get_meeting_record"))
		})
	}
}

func TestMCPArchiveCatalogBudgets(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kinds  []string
		budget int
	}{
		{"mail only", []string{"mbox"}, 333_866},
		{"every source", []string{"gcal", "granola", "circleback", "pocket", "muesli", "notion_meetings", "meeting_import", "omi", "plaud", "twilio", "twenty", "chatwoot", "gmail", "imap", "beeper", "slack", "slackdump", "teams", "discord", "whatsapp", "telegram", "matrix", "apple_messages", "synctech_sms", "imazing_csv", "facebook_messenger", "google_voice", "inline", "mbox"}, 398_269},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			routes := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler)})
			defer func() { require.NoError(routes.Shutdown(t.Context())) }()
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/health":
					_, _ = io.WriteString(w, `{"status":"ok","api_schema_version":"`+api.APISchemaVersion+`","vector":{"text_enabled":true,"visual_enabled":true}}`)
				case "/api/v1/sources/status":
					var sources []map[string]string
					for _, kind := range tc.kinds {
						sources = append(sources, map[string]string{"source_type": kind})
					}
					assert.NoError(json.NewEncoder(w).Encode(map[string]any{"sources": sources}))
				case "/api/v1/carddav/connections":
					connections := `[]`
					if tc.name == "every source" {
						connections = `[{"connection":"default"}]`
					}
					_, _ = io.WriteString(w, `{"connections":`+connections+`}`)
				case "/api/v1/settings":
					if tc.name == "mail only" {
						_, _ = io.WriteString(w, `{"settings":[]}`)
						return
					}
					_, _ = io.WriteString(w, `{"settings":[{"key":"integrations.kata.enabled","value":{"boolean":true}},{"key":"integrations.kata.endpoint","value":{"string":"https://kata.example.com"}}]}`)
				case "/api/v1/media/search/status":
					_, _ = io.WriteString(w, `{"configured":true}`)
				default:
					routes.Router().ServeHTTP(w, r)
				}
			})
			opts := daemonMCPServeOptions(t.Context(), client, nil)
			listed := archiveMCPCatalog(t, opts)
			encoded, err := json.Marshal(listed)
			require.NoError(err)
			t.Logf("%s: %d bytes, %d tools", tc.name, len(encoded), len(listed.Tools))
			if !assert.LessOrEqual(len(encoded), tc.budget) {
				for _, tool := range listed.Tools {
					data, err := json.Marshal(tool)
					require.NoError(err)
					t.Logf("%s: %d bytes", tool.Name, len(data))
				}
			}
		})
	}
}

func TestMCPArchiveLocalChatDrafts(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slackdump", "chat-archive")
	requirements.NoError(err)
	conversation, err := st.EnsureConversationWithType(source.ID, "C1", "channel", "General")
	requirements.NoError(err)
	server := mcpDraftTestDaemon(t, &storeAPIAdapter{store: st}, nil)
	for _, delegated := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner", true: "delegated"}[delegated], func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			ctx := withStoreResolverConfig(t, &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Remote: config.RemoteConfig{URL: server.URL, APIKey: "owner-test-key", AllowInsecure: true}})
			if delegated {
				ctx = mcpDraftAgentContext(t, server, source.ID, []string{"draft.create", "draft.edit"})
			}
			session := mcpDraftTestSession(ctx, t)
			names := mcpDraftToolNames(t, session)
			assert.Contains(names, "draft_compose")
			assert.Contains(names, "draft_get")
			created, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "draft_compose", Arguments: map[string]any{"conversation": conversation, "body": "local chat draft"}})
			require.NoError(err)
			require.False(created.IsError, "%v", created.Content)
			output, ok := created.StructuredContent.(map[string]any)
			require.True(ok)
			assert.Equal("slackdump", output["source_type"])
			assert.Equal("msgvault", output["location"])
			read, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "draft_get", Arguments: map[string]any{"draft_id": output["draft_id"]}})
			require.NoError(err)
			require.False(read.IsError, "%v", read.Content)
			result, ok := read.StructuredContent.(map[string]any)
			require.True(ok)
			assert.Equal("local chat draft", result["body"])
			assert.Equal(output["draft_id"], result["draft_id"])
		})
	}
}

func TestMCPArchivedCalendarImportedRead(t *testing.T) {
	st := testutil.NewTestStore(t)
	var allowed int64
	for i, name := range []string{"shared", "private"} {
		source, err := st.GetOrCreateSource("ics", name)
		require.NoError(t, err)
		if i == 0 {
			allowed = source.ID
		}
		for j, subject := range []string{"Your verification code is 482913", "Weekly sync"} {
			_, err = st.PersistMessage(&store.MessagePersistData{
				Message:      &store.Message{SourceID: source.ID, SourceMessageID: strconv.Itoa(j), MessageType: "calendar_event", Subject: sql.NullString{String: subject, Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: strconv.Itoa(j), ConversationType: "calendar", Title: name},
				RawFormat:    "ics", Metadata: &sql.NullString{String: `{}`, Valid: true},
				RawMIME: []byte(fmt.Sprintf("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:event-%d@example.test\r\nSUMMARY:%s\r\nDTSTART:20270302T170000Z\r\nDTEND:20270302T180000Z\r\nATTENDEE;CN=Your verification code is 482913:mailto:guest@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", j, subject)),
			})
			require.NoError(t, err)
		}
	}
	server := mcpDraftTestDaemon(t, &storeAPIAdapter{store: st}, nil)
	for _, reveal := range []bool{false, true} {
		t.Run(strconv.FormatBool(reveal), func(t *testing.T) {
			permissions := []string{"calendar.event.read"}
			if reveal {
				permissions = append(permissions, "verification.read")
			}
			session := mcpDraftTestSession(mcpDraftAgentContext(t, server, allowed, permissions), t)
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_calendar_events", Arguments: map[string]any{"from": "2027-03-02T00:00:00Z", "to": "2027-03-03T00:00:00Z"}})
			require.NoError(t, err)
			require.False(t, result.IsError, "%v", result.Content)
			encoded, err := json.Marshal(result.StructuredContent)
			require.NoError(t, err)
			var page store.CalendarOccurrencePage
			require.NoError(t, json.Unmarshal(encoded, &page))
			require.Len(t, page.Occurrences, 2)
			want := "[verification content masked]"
			if reveal {
				want = "Your verification code is 482913"
			}
			var subjects []string
			for _, occurrence := range page.Occurrences {
				assert.Equal(t, allowed, occurrence.SourceID)
				subjects = append(subjects, occurrence.Subject)
				require.Len(t, occurrence.Attendees, 1)
				assert.Equal(t, want, occurrence.Attendees[0].DisplayName)
				assert.Equal(t, "guest@example.test", occurrence.Attendees[0].Email)
			}
			assert.ElementsMatch(t, []string{want, "Weekly sync"}, subjects)
		})
	}
}

func TestMCPArchiveReplyContext(t *testing.T) {
	f := storetest.New(t)
	at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	const peer = "peer@example.com"
	f.PersistEmail(storetest.EmailSpec{From: peer, To: []string{storetest.OwnerAddress}, Body: "current", SentAt: at})
	f.PersistEmail(storetest.EmailSpec{Thread: "earlier", From: peer, To: []string{storetest.OwnerAddress}, Body: "question", SentAt: at.Add(-2 * time.Hour)})
	f.PersistEmail(storetest.EmailSpec{Thread: "earlier", From: storetest.OwnerAddress, To: []string{peer}, Body: "Sounds good.\n> question", SentAt: at.Add(-time.Hour)})
	p, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = p.RunOnce(t.Context())
	require.NoError(t, err)

	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}}
	server := mcpDraftTestDaemon(t, &storeAPIAdapter{store: f.Store, config: cfg}, nil)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, APIKey: "owner-test-key", AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	session, closeSession := archiveMCPSession(t, daemonMCPServeOptions(t.Context(), client, &invocation{cfg: cfg}))
	t.Cleanup(closeSession)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_reply_context", Arguments: map[string]any{"conversation_id": f.ConvID}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	var got struct {
		Format   string            `json:"format"`
		Timeline timeline.Timeline `json:"timeline"`
	}
	data, err := json.Marshal(result.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, &got))
	assert.Equal(t, "json", got.Format)
	assert.Equal(t, timeline.ModeReply, got.Timeline.Mode)
	require.NotNil(t, got.Timeline.Reply)
	assert.Equal(t, f.ConvID, got.Timeline.Reply.ConversationID)
	require.Len(t, got.Timeline.Reply.Examples, 1)
	assert.Equal(t, "Sounds good.", got.Timeline.Reply.Examples[0].Text.Text)
	require.Len(t, got.Timeline.History, 1)
	assert.Equal(t, "Sounds good.", got.Timeline.History[0].Message.Snippet.Text)
	assert.NotContains(t, string(data), "question")
	assert.NotContains(t, string(data), "current")
}
