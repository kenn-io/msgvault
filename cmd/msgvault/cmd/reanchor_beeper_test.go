package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSyncBeeperReanchorCommandUsesDaemonRunner(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			"sync-beeper",
			"reanchor",
			"--account=signal",
			"--anchor=!chat:beeper.local=502",
			"--json",
			"--yes",
		}, req.Args, "args")
	}, `{"type":"stdout","data":"{\"applied\":true}\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)

	var stdout bytes.Buffer
	root := &cobra.Command{Use: "msgvault"}
	root.AddCommand(newSyncBeeperCmd())
	root.SetContext(testCtx)
	root.SetOut(&stdout)
	root.SetErr(&stdout)
	root.SetArgs([]string{
		"sync-beeper",
		"reanchor",
		"--account", "signal",
		"--anchor", "!chat:beeper.local=502",
		"--yes",
		"--json",
	})

	require.NoError(root.Execute(), "sync-beeper reanchor")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), `"applied":true`)
}

func TestSyncBeeperReanchorDoesNotTriggerSyncCacheOrAttachmentMaintenance(t *testing.T) {
	assert := assert.New(t)
	assert.False(manualSyncCLICommand([]string{"sync-beeper", "reanchor", "--account=signal"}))
	assert.False(attachmentProducingCommand([]string{"sync-beeper", "reanchor", "--account=signal"}))
	assert.True(manualSyncCLICommand([]string{"sync-beeper", "--account=signal"}))
	assert.True(attachmentProducingCommand([]string{"sync-beeper", "--account=signal"}))
	assert.True(attachmentProducingCommand([]string{"import-telegram", "reanchor"}))
	assert.True(attachmentProducingCommand([]string{"import-whatsapp", "reanchor"}))
}

func TestRunBeeperSyncAccountsReportsPausedReanchorState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	var allOut bytes.Buffer
	allErrs := runBeeperSyncAccounts(t.Context(), &allOut, st, []string{"signal", "telegram"}, false,
		func(_ context.Context, account string) (*beeper.ImportSummary, error) {
			if account == "signal" {
				return &beeper.ImportSummary{ReanchorRequired: true}, &beeper.ReanchorPausedError{AccountID: "signal"}
			}
			return &beeper.ImportSummary{ChatsProcessed: 1}, nil
		})
	assert.Empty(allErrs, "all-accounts sync reports paused accounts without failing healthy ones")
	assert.Contains(allOut.String(), "signal paused: re-anchor required; run 'msgvault sync-beeper reanchor --account signal'")
	assert.Contains(allOut.String(), "--local, --remote, --home, or --config")
	assert.Contains(allOut.String(), "telegram done in")

	var explicitOut bytes.Buffer
	explicitErrs := runBeeperSyncAccounts(t.Context(), &explicitOut, st, []string{"signal"}, true,
		func(_ context.Context, _ string) (*beeper.ImportSummary, error) {
			return &beeper.ImportSummary{ReanchorRequired: true}, &beeper.ReanchorPausedError{AccountID: "signal"}
		})
	require.Len(explicitErrs, 1, "explicit --account targeting a paused source returns an actionable error")
	assert.Contains(explicitOut.String(), "signal paused: re-anchor required")
	assert.ErrorContains(explicitErrs[0], "reanchor --account signal")
}

func TestSyncBeeperReanchorSubprocessPreviewAndApply(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	ts := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	var liveMsgs []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chats/search":
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{
					"id":           "!chat:beeper.local",
					"accountID":    "signal",
					"network":      "Signal",
					"title":        "Peer",
					"type":         "single",
					"lastActivity": ts.Format(time.RFC3339),
					"participants": map[string]any{
						"items": []map[string]any{
							{"id": "@me:beeper.local", "isSelf": true},
							{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
						},
						"hasMore": false,
						"total":   2,
					},
				}},
				"hasMore": false,
			}))
		case "/v1/chats/!chat:beeper.local/messages":
			if r.URL.Query().Get("cursor") != "" {
				assert.NoError(json.NewEncoder(w).Encode(map[string]any{"items": []any{}, "hasMore": false}))
				return
			}
			newest := ""
			oldest := ""
			if len(liveMsgs) > 0 {
				oldest, _ = liveMsgs[0]["sortKey"].(string)
				newest, _ = liveMsgs[len(liveMsgs)-1]["sortKey"].(string)
			}
			assert.NoError(json.NewEncoder(w).Encode(map[string]any{
				"items":        liveMsgs,
				"hasMore":      false,
				"oldestCursor": oldest,
				"newestCursor": newest,
			}))
		case "/v1/chats/!chat:beeper.local/messages/old-1":
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		default:
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Beeper.URL = server.URL
	require.NoError(desktop.SaveToken(cfg.TokensDir(), "synthetic-token"))

	// Seed an initial archive with old-1, then reassign its live ID to live-1.
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	liveMsgs = []map[string]any{{
		"id": "old-1", "chatID": "!chat:beeper.local", "accountID": "signal",
		"senderID": "@signal_peer:beeper.local", "senderName": "Peer",
		"timestamp": ts.Format(time.RFC3339), "sortKey": "1", "type": "TEXT", "text": "hello",
	}}
	imp := beeper.NewImporter(st, beeperClient(cfg, "synthetic-token"))
	_, err := imp.Import(t.Context(), beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeBeeper, "signal")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(src.ID), "reassigned"))
	require.NoError(st.Close())

	liveMsgs = []map[string]any{{
		"id": "live-1", "chatID": "!chat:beeper.local", "accountID": "signal",
		"senderID": "@signal_peer:beeper.local", "senderName": "Peer",
		"timestamp": ts.Format(time.RFC3339), "sortKey": "100", "type": "TEXT", "text": "hello",
	}}

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	runReanchor := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newSyncBeeperCmd()
		cmd.SetContext(withInvocation(t.Context(), testInvocationWithConfig(cfg)))
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"reanchor"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	// Configure a pending lower retention override so activating a policy
	// writer demotes the seeded chat from 'full' to 'cold'.
	cfg.ConversationPolicy.Overrides = []conversationpolicy.Override{{
		SourceType:       sourceTypeBeeper,
		SourceIdentifier: "signal",
		ConversationID:   "!chat:beeper.local",
		Tier:             conversationpolicy.Cold,
	}}

	previewOut, err := runReanchor("--account", "signal", "--json")
	require.NoError(err)
	var preview beeper.ReanchorReport
	require.NoError(json.Unmarshal([]byte(previewOut), &preview))
	assert.False(preview.Applied)
	assert.True(preview.CanApply)
	assert.Equal(1, preview.MatchedChats)

	// Preview must stay read-only and must not activate conversation policy
	// writers or rewrite effective_tier when settings changed.
	verifySt, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	var tierAfterPreview string
	require.NoError(verifySt.DB().QueryRowContext(t.Context(), `SELECT effective_tier FROM conversation_policy`).Scan(&tierAfterPreview))
	assert.Equal("full", tierAfterPreview, "re-anchor preview must not activate conversation policy mutations")
	require.NoError(verifySt.Close())

	applyOut, err := runReanchor("--account", "signal", "--yes")
	require.NoError(err)
	assert.Contains(applyOut, "Applied Beeper re-anchor for signal")
	assert.Contains(applyOut, "re-anchor marker cleared")

	// Applying recovery opens the writable ingest store and activates the
	// pending lower retention override, proving the preview check above was
	// not vacuous.
	verifyAfterApply, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	var tierAfterApply string
	require.NoError(verifyAfterApply.DB().QueryRowContext(t.Context(), `SELECT effective_tier FROM conversation_policy`).Scan(&tierAfterApply))
	assert.Equal("cold", tierAfterApply, "applying recovery must activate the pending cold retention override")
	require.NoError(verifyAfterApply.Close())
}

func TestWriteBeeperReanchorReportPreservesAnchorFlagsAndShowsTradeoffs(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	report := &beeper.ReanchorReport{
		SourceID:              7,
		AccountID:             "signal",
		CanApply:              true,
		TotalArchivedMessages: 12,
		ChatsChecked:          1,
		ResolvedChats:         1,
		AnchorsArmed:          1,
		Chats: []beeper.ReanchorChatReport{{
			ChatID: "!chat:beeper.local",
			Status: beeper.ReanchorChatResolved,
			Action: "keep-history",
			Reason: "operator anchored at current live head while preserving archived history (existing unarchived live messages will be skipped by normal syncs)",
		}},
	}
	var out bytes.Buffer
	require.NoError(writeBeeperReanchorReport(&out, report, []string{"!chat:beeper.local=keep-history"}, false))
	got := out.String()
	assert.Contains(got, "existing unarchived live messages will be skipped")
	assert.Contains(got, "Apply with: msgvault sync-beeper reanchor --account signal --anchor '!chat:beeper.local=keep-history' --yes")
}

func TestSyncBeeperReanchorHelpAndPreviewWarnOnExplicitAnchorGaps(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	cmd := newSyncBeeperReanchorCmd()
	assert.Contains(cmd.Long, "Older unarchived\n      messages before it stay missing; use backfill instead to import those gaps.")
	assert.Contains(cmd.Long, "skips\n      existing unarchived live messages in normal syncs.")
	anchorFlag := cmd.Flags().Lookup("anchor")
	require.NotNil(anchorFlag)
	assert.Contains(anchorFlag.Usage, "older unarchived gaps stay missing—use backfill to import them")
	assert.Contains(anchorFlag.Usage, "skips existing unarchived live messages")

	ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	report := &beeper.ReanchorReport{
		SourceID:              7,
		AccountID:             "signal",
		CanApply:              true,
		TotalArchivedMessages: 10,
		ChatsChecked:          2,
		MatchedChats:          1,
		ResolvedChats:         1,
		AnchorsArmed:          2,
		Chats: []beeper.ReanchorChatReport{
			{
				ChatID:         "!matched:beeper.local",
				Status:         beeper.ReanchorChatMatched,
				Action:         "reanchor",
				OverlapMatched: 3,
				Anchor: &beeper.CandidateAnchor{
					ArchivedMessageID:       10,
					ArchivedSourceMessageID: "old-10",
					LiveMessageID:           "new-10",
					Timestamp:               ts,
				},
			},
			{
				ChatID:         "!gap:beeper.local",
				Status:         beeper.ReanchorChatResolved,
				Action:         "reanchor",
				Reason:         "resolved by operator --anchor (normal sync resumes after this message; older unarchived gaps stay missing—use backfill to import them)",
				OverlapMatched: 1,
				Anchor: &beeper.CandidateAnchor{
					ArchivedMessageID:       20,
					ArchivedSourceMessageID: "old-20",
					LiveMessageID:           "new-20",
					Timestamp:               ts,
				},
			},
		},
	}

	var out bytes.Buffer
	require.NoError(writeBeeperReanchorReport(&out, report, []string{"!gap:beeper.local=new-20"}, false))
	got := out.String()
	assert.Contains(got, "!gap:beeper.local: resolved -> archived #20 (old-20) = live new-20")
	assert.Contains(got, "warning: resolved by operator --anchor (normal sync resumes after this message; older unarchived gaps stay missing—use backfill to import them)")
	assert.NotContains(got, "!matched:beeper.local: matched -> archived #10 (old-10) = live new-10 (2026-05-01T12:00:00Z, 3 overlap matches)\n    warning:")
}

func TestWriteBeeperRunFailuresReportsSkippedRetiredMatchesWithoutErrors(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	var out bytes.Buffer
	writeBeeperRunFailures(t.Context(), &out, st, &beeper.ImportSummary{
		Errors: 0,
		SkippedRetiredMatches: []beeper.SkippedRetiredMatch{{
			ChatID:             "!chat:beeper.local",
			LiveMessageID:      "live-99",
			ArchivedMessageIDs: []int64{41, 42},
		}},
	}, "signal", "sync-beeper")

	got := out.String()
	assert.Contains(got, "Warning: skipped 1 live message matching retired archived history ambiguously across 1 chat")
	assert.Contains(got, "!chat:beeper.local: live live-99 matched retired archived #41, #42")
	assert.Contains(got, "msgvault sync-beeper reanchor --account signal --anchor '<chatID>=backfill'")
	assert.Contains(got, "add --yes to apply; keep any --local, --remote, --home, or --config flags")
}
