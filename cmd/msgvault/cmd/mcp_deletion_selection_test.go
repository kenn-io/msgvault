package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/cachebuild"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	queryanalytics "go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// saturatedDeletionSearch reports one more lexical candidate than it returns,
// so the daemon sees a saturated candidate pool for real search results.
type saturatedDeletionSearch struct {
	*storeAPIAdapter
}

func (s *saturatedDeletionSearch) SearchMessageIDsQueryContext(ctx context.Context, q *search.Query, limit int) ([]int64, int64, error) {
	ids, _, err := s.storeAPIAdapter.SearchMessageIDsQueryContext(ctx, q, limit)
	return ids, int64(len(ids)) + 1, err
}

// partialDeletionSaver writes a truncated manifest and then fails, as an
// interrupted save would.
type partialDeletionSaver struct {
	*storeAPIAdapter

	path string
}

func (s *partialDeletionSaver) SaveCLIDeletionManifest(_ context.Context, manifest *deletion.Manifest) error {
	s.path = filepath.Join(s.config.Data.DataDir, "deletions", "pending", manifest.ID+".json")
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(s.path, []byte(`{"id":`), 0o600); err != nil {
		return err
	}
	return errors.New("injected partial manifest save")
}

type exploredSelection struct {
	generated.ExploreHTTPResponse

	Predicate map[string]any `json:"predicate"`
}

func (e exploredSelection) selection(mode string, extra map[string]any) map[string]any {
	selection := map[string]any{"mode": mode, "predicate": e.Predicate, "cache_revision": e.CacheRevision, "search_provenance": e.SearchProvenance}
	maps.Copy(selection, extra)
	return selection
}

func TestMCPStageDeletionSelectionConfirmsReviewedSelection(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "archive.db")
	analytics := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Synthetic")
	require.NoError(t, err)
	subject := strings.Repeat("a", 42) + "é"
	addMessage := func(id, snippet string) {
		t.Helper()
		_, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: id, MessageType: "email", Subject: sql.NullString{String: subject, Valid: true}, Snippet: sql.NullString{String: snippet, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, err)
	}
	// An attachment-only message has no text preview; a page with it must
	// still be explorable.
	addMessage("first", "")
	addMessage("second", "synthetic preview")
	_, err = st.BackfillFTSContext(t.Context(), nil)
	require.NoError(t, err)
	_, err = cachebuild.Build(t.Context(), dbPath, analytics, false)
	require.NoError(t, err)
	engine, err := queryanalytics.Open(t.Context(), analytics, "", st.DB())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = dir
	adapter := &storeAPIAdapter{store: st, config: cfg, analyticsDir: analytics}
	daemon := func(storeAdapter api.MessageStore) *daemonMCPOperations {
		return sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: storeAdapter, Engine: engine, Logger: slog.New(slog.DiscardHandler)}))
	}
	backend := daemon(adapter)
	assert.Subset(t, backend.capabilities(), []string{"explore_deletion_selection", "preflight_deletion_selection", "stage_deletion_selection"})

	approved := false
	var disclosure string
	session := loopOperationMCPSession(t, backend, nil, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		disclosure = request.Params.Message
		if !approved {
			return &sdkmcp.ElicitResult{Action: "decline"}, nil
		}
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	call := func(session *sdkmcp.ClientSession, name string, args map[string]any) *sdkmcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(t, err)
		return result
	}
	manifests := func() []*deletion.Manifest {
		t.Helper()
		listed, err := adapter.ListDeletionManifests(t.Context(), "")
		require.NoError(t, err)
		return listed
	}
	sourceFilter := map[string]any{"filters": []any{map[string]any{"dimension": "source", "values": []string{strconv.FormatInt(source.ID, 10)}}}}

	// The owner sees the selection itself, then declines: nothing is staged.
	explored := loopToolOutput[exploredSelection](t, call(session, "explore_deletion_selection", sourceFilter))
	firstPage := loopToolOutput[exploredSelection](t, call(session, "explore_deletion_selection", map[string]any{"filters": sourceFilter["filters"], "limit": 1}))
	require.NotNil(t, firstPage.NextCursor)
	nextPage := loopToolOutput[exploredSelection](t, call(session, "explore_deletion_selection", map[string]any{"filters": sourceFilter["filters"], "limit": 1, "cursor": *firstPage.NextCursor}))
	assert.Equal(t, firstPage.Predicate, nextPage.Predicate)
	firstKey := fmt.Sprintf("source:%d:message:first", source.ID)
	firstIndex := slices.IndexFunc(explored.Rows, func(row generated.EntryRow) bool { return row.Key == firstKey })
	require.NotEqual(t, -1, firstIndex)
	assert.Empty(t, explored.Rows[firstIndex].Preview)
	selection := explored.selection("all_matching", map[string]any{"exclusions": []string{firstKey}})
	assert.True(t, call(session, "stage_deletion", map[string]any{"selection": selection}).IsError)
	assert.Empty(t, manifests())
	for _, want := range []string{"owner@example.test", "Mode: all_matching", "Query: none", fmt.Sprintf(`Filters: source ["%d"]`, source.ID), "Exclusions: " + firstKey, "Matched: 1; staged: 1; skipped: 0", "Sample message IDs: second"} {
		assert.Contains(t, disclosure, want)
	}

	approved = true
	staged := loopToolOutput[struct {
		BatchID  string `json:"batch_id"`
		NextStep string `json:"next_step"`
	}](t, call(session, "stage_deletion", map[string]any{"selection": selection}))
	// Each suggested command names this batch, so executing it cannot pick up
	// another pending batch for the same account.
	for _, command := range []string{"'msgvault deletion execute " + staged.BatchID + "'", "'MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault deletion execute " + staged.BatchID + "'", "'msgvault deletion cancel " + staged.BatchID + "'"} {
		assert.Contains(t, staged.NextStep, command)
	}
	listed := manifests()
	require.Len(t, listed, 1)
	assert.Equal(t, staged.BatchID, listed[0].ID)
	assert.Equal(t, []string{"second"}, listed[0].GmailIDs)
	assert.Equal(t, "selection: all_matching", listed[0].Description)

	// An explicit selection discloses its query and rows; the manifest is
	// named after the query, cut on a rune boundary.
	searched := loopToolOutput[exploredSelection](t, call(session, "explore_deletion_selection", map[string]any{"filters": sourceFilter["filters"], "query": subject, "search_mode": "full_text"}))
	require.NotEmpty(t, searched.Rows)
	explicit := searched.selection("explicit", map[string]any{"row_keys": []string{searched.Rows[0].Key}})
	staged = loopToolOutput[struct {
		BatchID  string `json:"batch_id"`
		NextStep string `json:"next_step"`
	}](t, call(session, "stage_deletion", map[string]any{"selection": explicit}))
	assert.Contains(t, disclosure, fmt.Sprintf("Query: %q (full_text)", subject))
	assert.Contains(t, disclosure, "Selected rows: "+searched.Rows[0].Key)
	listed = manifests()
	require.Len(t, listed, 2)
	explicitIndex := slices.IndexFunc(listed, func(manifest *deletion.Manifest) bool { return manifest.ID == staged.BatchID })
	require.NotEqual(t, -1, explicitIndex, "no saved deletion plan for batch %q", staged.BatchID)
	assert.Equal(t, "query: "+strings.Repeat("a", 42), listed[explicitIndex].Description)
	assert.Equal(t, []string{strings.TrimPrefix(searched.Rows[0].Key, fmt.Sprintf("source:%d:message:", source.ID))}, listed[explicitIndex].GmailIDs)

	// A selection explored before the archive changed is refused unchanged.
	addMessage("third", "synthetic preview")
	_, err = cachebuild.Build(t.Context(), dbPath, analytics, false)
	require.NoError(t, err)
	failure := loopToolFailure(t, call(session, "stage_deletion", map[string]any{"selection": selection}))
	assert.Equal(t, map[string]any{"error": "archive_revision_changed", "operation_may_have_completed": false}, failure)
	assert.Len(t, manifests(), 2)
	invalid := loopToolFailure(t, call(session, "explore_deletion_selection", map[string]any{"filters": []any{map[string]any{"dimension": "source", "values": []string{"bad"}}}}))
	assert.Equal(t, "invalid_filter", invalid["error"])

	saturatedSession := loopOperationMCPSession(t, daemon(&saturatedDeletionSearch{storeAPIAdapter: adapter}), nil, nil)
	saturated := loopToolOutput[exploredSelection](t, call(saturatedSession, "explore_deletion_selection", map[string]any{"query": subject, "search_mode": "full_text"}))
	require.NotNil(t, saturated.CandidatePoolSaturated)
	assert.True(t, *saturated.CandidatePoolSaturated)
	failure = loopToolFailure(t, call(saturatedSession, "stage_deletion", map[string]any{"selection": saturated.selection("all_matching", nil)}))
	assert.Equal(t, "candidate_pool_saturated", failure["error"])

	partial := &partialDeletionSaver{storeAPIAdapter: adapter}
	partialSession := loopOperationMCPSession(t, daemon(partial), nil, &sdkmcp.ClientOptions{ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	current := loopToolOutput[exploredSelection](t, call(partialSession, "explore_deletion_selection", sourceFilter))
	failure = loopToolFailure(t, call(partialSession, "stage_deletion", map[string]any{"selection": current.selection("all_matching", nil)}))
	assert.FileExists(t, partial.path)
	assert.Equal(t, map[string]any{"error": "stage_deletion_failed", "operation_may_have_completed": true}, failure)
}

// The daemon's public interface cannot force every refusal, so a transport
// fixture supplies them to show which codes pass through.
func TestMCPDeletionSelectionRefusalAllowlist(t *testing.T) {
	code := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := http.StatusConflict
		if code == "stage_deletion_failed" || code == "internal_error" {
			status = http.StatusInternalServerError
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":%q,"message":"synthetic detail"}`, code)
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	backend := &daemonMCPOperations{client: client, supported: []string{"preflight_deletion_selection", "stage_deletion_selection"}}
	selection := map[string]any{"mode": "all_matching", "predicate": map[string]any{}, "cache_revision": "revision", "search_provenance": map[string]any{}}
	for _, tc := range []struct {
		operation, native, want string
		uncertain               bool
	}{
		{"preflight_deletion_selection", "search_revision_changed", "search_revision_changed", false},
		{"preflight_deletion_selection", "candidate_snapshot_expired", "candidate_snapshot_expired", false},
		{"preflight_deletion_selection", "internal_error", "operation_refused", false},
		{"stage_deletion_selection", "operation_token_invalid", "operation_token_invalid", false},
		{"stage_deletion_selection", "search_index_incomplete", "search_index_incomplete", false},
		{"stage_deletion_selection", "selection_not_deletable", "selection_not_deletable", false},
		{"stage_deletion_selection", "stage_deletion_failed", "stage_deletion_failed", true},
		{"stage_deletion_selection", "unexpected_native_code", "operation_refused", true},
	} {
		code = tc.native
		args := map[string]any{"selection": selection}
		if tc.operation == "stage_deletion_selection" {
			args["operation_token"] = "token"
		}
		result, err := backend.ExecuteOperation(t.Context(), tc.operation, args)
		require.NoError(t, err)
		assertLoopRefusal(t, result, tc.want, tc.uncertain)
	}
}
