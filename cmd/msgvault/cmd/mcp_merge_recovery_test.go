package cmd

import (
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// mergeRecoveryFixture merges a person whose primary channel is "email" with
// one whose primary channel is "chat", leaving one review candidate.
func mergeRecoveryFixture(t *testing.T, st *store.Store) (int64, *store.PersonMergeResult) {
	t.Helper()
	require := require.New(t)
	people := make([]*store.Person, 2)
	var participant int64
	for i, value := range []string{"email", "chat"} {
		var err error
		participant, err = st.EnsureParticipant(value+"@example.test", value, "example.test")
		require.NoError(err)
		person, _, err := st.CreatePersonFromParticipant(participant)
		require.NoError(err)
		_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person.ID, DefinitionSlug: store.AttributeSlugPrimaryChannel, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &value}, Source: store.ProvenanceUser})
		require.NoError(err)
		people[i], err = st.GetPersonContext(t.Context(), person.ID)
		require.NoError(err)
	}
	merged, err := st.MergePersonsContext(t.Context(), store.PersonMergeRequest{SurvivorID: people[0].ID, AbsorbedID: people[1].ID, ExpectedSurvivorRevision: people[0].Revision, ExpectedAbsorbedRevision: people[1].Revision, IdempotencyKey: "synthetic-merge", Actor: "test"})
	require.NoError(err)
	require.Len(merged.ReviewCandidates, 1)
	return participant, merged
}

func TestMCPMergeRecoveryAgainstDaemon(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	absorbedParticipant, merged := mergeRecoveryFixture(t, st)
	survivor := merged.Person.ID
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler)}))
	require.Subset(backend.capabilities(), []string{"list_person_merges", "get_person_merge", "decide_person_merge_candidate", "split_person_merge"})
	editETag := func(id int64) string {
		r, err := backend.ExecuteOperation(ctx, "get_person_edit_context", map[string]any{"person_id": id})
		require.NoError(err)
		require.False(r.IsError)
		require.NotEmpty(r.ETag)
		return r.ETag
	}

	result, err := backend.ExecuteOperation(ctx, "list_person_merges", map[string]any{"person_id": survivor})
	require.NoError(err)
	list := operationOutput[generated.PersonMergesResponse](t, result)
	require.Len(list.Merges, 1)
	assert.Equal(merged.Merge.ID, list.Merges[0].Merge.ID)

	var refusal *mcpserver.OperationRefusalError
	_, err = backend.OperationDisclosure(ctx, "decide_person_merge_candidate", map[string]any{"person_id": survivor, "merge_id": merged.Merge.ID, "candidate_id": int64(999999), "decision": "reject", "etag": "x"})
	require.ErrorAs(err, &refusal)
	assert.Equal("person_merge_candidate_not_found", refusal.Code)
	_, err = backend.OperationDisclosure(ctx, "split_person_merge", map[string]any{"person_id": survivor, "merge_id": int64(999999), "participant_ids": []int64{absorbedParticipant}, "etag": "x", "idempotency_key": "missing"})
	require.ErrorAs(err, &refusal)
	assert.Equal("person_merge_not_found", refusal.Code)

	// The approval shows the current value even after it moved past the survivor's.
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{PersonID: survivor, DefinitionSlug: store.AttributeSlugPrimaryChannel, Value: store.AttributeValue{Type: store.AttributeValueText, Text: new("phone")}, Source: store.ProvenanceUser})
	require.NoError(err)
	reject := map[string]any{"person_id": survivor, "merge_id": merged.Merge.ID, "candidate_id": merged.ReviewCandidates[0].ID, "decision": "reject", "etag": editETag(survivor)}
	disclosed, err := backend.OperationDisclosure(ctx, "decide_person_merge_candidate", reject)
	require.NoError(err)
	var values mergeDecisionDisclosure
	require.NoError(json.Unmarshal([]byte(disclosed), &values))
	assert.Equal("Primary channel", values.Attribute)
	assert.Equal("Keep the current value.", values.Effect)
	require.NotNil(values.CurrentValue)
	require.NotNil(values.SurvivorValue)
	require.NotNil(values.AbsorbedValue)
	assert.Equal(new("phone"), values.CurrentValue.Text)
	assert.Equal(new("email"), values.SurvivorValue.Text)
	assert.Equal(new("chat"), values.AbsorbedValue.Text)

	var shown []string
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyPersonMerges}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		shown = append(shown, request.Params.Message)
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	call := func(name string, args map[string]any) *sdkmcp.CallToolResult {
		result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(err)
		require.False(result.IsError, name)
		return result
	}
	detail := loopToolOutput[mcpserver.MergeDetail](t, call("get_person_merge", map[string]any{"merge_id": merged.Merge.ID}))
	assert.Equal(merged.Merge.ID, detail.Merge.ID)
	assert.Equal(len(detail.Rows), detail.RowCount)
	assert.Nil(detail.NextRowOffset)

	receipt := loopToolOutput[mcpserver.MergeCandidateReceipt](t, call("decide_person_merge_candidate", reject))
	require.Len(shown, 1)
	assert.Equal(disclosed, shown[0])
	assert.Equal("rejected", receipt.Candidate.State)
	assert.Equal(editETag(survivor), receipt.ETag)

	// A repeated decision replays; the opposite one is refused before approval.
	replay, err := backend.OperationDisclosure(ctx, "decide_person_merge_candidate", reject)
	require.NoError(err)
	assert.Contains(replay, "already recorded")
	accept := map[string]any{"person_id": survivor, "merge_id": merged.Merge.ID, "candidate_id": merged.ReviewCandidates[0].ID, "decision": "accept", "etag": receipt.ETag}
	_, err = backend.OperationDisclosure(ctx, "decide_person_merge_candidate", accept)
	require.ErrorAs(err, &refusal)
	assert.Equal("person_merge_candidate_state_changed", refusal.Code)

	split := loopToolOutput[mcpserver.MergeSplitReceipt](t, call("split_person_merge", map[string]any{"person_id": survivor, "merge_id": merged.Merge.ID, "participant_ids": []int64{absorbedParticipant}, "etag": receipt.ETag, "idempotency_key": "synthetic-split"}))
	require.Len(shown, 2)
	assert.Contains(shown[1], "Retrying the same idempotency key")
	assert.Equal(merged.Merge.ID, split.Split.MergeID)
	assert.Equal(editETag(survivor), split.ETag)
	assert.NotEqual(survivor, split.NewPerson.ID)
}

func TestMCPMergeRecoveryPagesMergeRows(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	rows := strings.Repeat(`{"original_row_key":"row"},`, mcpserver.MergeDetailPageRows) + `{"original_row_key":"last"}`
	client := newMCPDaemonClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rows":[` + rows + `]}`))
	})
	backend := &daemonMCPOperations{client: client, supported: []string{"get_person_merge"}}
	result, err := backend.ExecuteOperation(t.Context(), "get_person_merge", map[string]any{"merge_id": 1})
	require.NoError(err)
	first := operationOutput[mcpserver.MergeDetail](t, result)
	assert.Equal(mcpserver.MergeDetailPageRows+1, first.RowCount)
	assert.Len(first.Rows, mcpserver.MergeDetailPageRows)
	require.NotNil(first.NextRowOffset)
	result, err = backend.ExecuteOperation(t.Context(), "get_person_merge", map[string]any{"merge_id": 1, "row_offset": *first.NextRowOffset})
	require.NoError(err)
	last := operationOutput[mcpserver.MergeDetail](t, result)
	require.Len(last.Rows, 1)
	assert.Equal("last", last.Rows[0].OriginalRowKey)
	assert.Nil(last.NextRowOffset)
}

// A write the daemon accepted but whose receipt cannot be read may have completed.
func TestMCPMergeRecoveryWriteReceipts(t *testing.T) {
	person := `{"id":9,"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","participant_ids":[],"vcard_uid":"u"}`
	valid := map[string]string{
		"/api/v1/person-merge-candidates/2/decision": `{"id":2,"person_id":7,"state":"rejected","created_at":"2026-01-01T00:00:00Z"}`,
		"/api/v1/people/7/split":                     `{"ambiguous_rows":[],"unrestored_rows":[],"cache_state":"ready","uid_alias_disposition":"none","new_person":` + person + `,"source_person":` + person + `,"split":{"actor":"t","created_at":"2026-01-01T00:00:00Z","new_person_uid":"u"}}`,
	}
	for _, tc := range []struct {
		name, etag string
		malformed  bool
		refusal    string
	}{
		{name: "readable", etag: `"p7-r3"`},
		{name: "missing ETag", refusal: "operation_receipt_unavailable"},
		{name: "malformed body", etag: `"p7-r3"`, malformed: true, refusal: "operation_receipt_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.etag != "" {
					w.Header().Set("ETag", tc.etag)
				}
				body := valid[r.URL.Path]
				if tc.malformed {
					body = body[:len(body)/2]
				}
				_, _ = w.Write([]byte(body))
			})
			backend := &daemonMCPOperations{client: client, supported: []string{"decide_person_merge_candidate", "split_person_merge"}}
			for name, args := range map[string]map[string]any{
				"decide_person_merge_candidate": {"person_id": 7, "merge_id": 1, "candidate_id": 2, "decision": "reject", "etag": "x"},
				"split_person_merge":            {"person_id": 7, "merge_id": 1, "participant_ids": []int64{8}, "etag": "x", "idempotency_key": "k"},
			} {
				result, _ := backend.ExecuteOperation(t.Context(), name, args)
				if tc.refusal == "" {
					assert.Equal(t, tc.etag, operationOutput[struct {
						ETag string `json:"etag"`
					}](t, result).ETag, name)
					continue
				}
				assertLoopRefusal(t, result, tc.refusal, true)
			}
		})
	}
}
