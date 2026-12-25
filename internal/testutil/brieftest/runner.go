// Package brieftest exercises the person sweep worker with a scripted provider.
package brieftest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

// Runner answers the extraction call with an empty claim set and
// the brief call with a brief built from the packet the worker actually sent,
// exactly as a provider would: it reads the seed IDs and the catalog target out
// of the request rather than being handed them by the test. Everything else on
// the path — window, packet, parser, renderer, apply — is production code.
type Runner struct {
	BriefErr      error
	AfterBrief    func()
	BeforePrepare func()
	T             *testing.T
	BriefRequests int
	BriefPackets  []map[string]any

	ExtractionRequests int
	ExtractionInput    string
	Candidate          func(map[string]any) jsontext.Value
}

func (r *Runner) PrepareStructured(
	_ context.Context, request peoplesweep.StructuredRequest,
) (peoplesweep.PreparedStructuredRequest, error) {
	if r.BeforePrepare != nil {
		f := r.BeforePrepare
		r.BeforePrepare = nil
		f()
	}
	// Keep the original JSON escaping and nil sources in the prepared wire digest.
	wire, err := json.Marshal(request, json.FormatNilSliceAsNull(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return peoplesweep.PreparedStructuredRequest{}, err
	}
	return peoplesweep.NewPreparedStructuredRequest(request, wire)
}

func (r *Runner) PrepareRepair(
	peoplesweep.StructuredRequest, peoplesweep.ValidationFailure,
) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.PreparedStructuredRequest{},
		errors.New("scripted brief runner must not need a repair")
}

func (r *Runner) BeginStructuredExecution(
	_ context.Context, primary peoplesweep.PreparedStructuredRequest,
) (peoplesweep.StructuredExecutionSession, error) {
	return scriptedBriefSession{runner: r}, nil
}

func (r *Runner) RunPreparedStructured(
	_ context.Context, prepared peoplesweep.PreparedStructuredRequest,
) (peoplesweep.StructuredResponse, error) {
	request := prepared.Request()
	response := peoplesweep.StructuredResponse{
		ProviderRequestID: "request-" + request.ProgramID,
		ProviderVersion:   "provider-v1", ModelVersion: "model-v1",
		Usage:      peoplesweep.TokenUsage{InputTokens: 11, OutputTokens: 4},
		UsageKnown: true,
	}
	if request.ProgramID != peoplesweep.BriefProgramID {
		r.ExtractionRequests++
		r.ExtractionInput = request.InputText
		response.Output = jsontext.Value(`{"claims":[]}`)
		return response, nil
	}
	r.BriefRequests++
	if r.BriefErr != nil {
		return peoplesweep.StructuredResponse{}, r.BriefErr
	}
	packet := decodeBriefPacket(r.T, request.InputText)
	r.BriefPackets = append(r.BriefPackets, packet)
	response.Output = CandidateForPacket(r.T, packet)
	if r.Candidate != nil {
		response.Output = r.Candidate(packet)
	}
	if r.AfterBrief != nil {
		r.AfterBrief()
	}
	return response, nil
}

func (r *Runner) RunStructured(
	context.Context, peoplesweep.StructuredRequest,
) (peoplesweep.StructuredResponse, error) {
	return peoplesweep.StructuredResponse{},
		errors.New("scripted brief runner requires the prepared path")
}

type scriptedBriefSession struct{ runner *Runner }

func (s scriptedBriefSession) PrimaryCall(
	prepared peoplesweep.PreparedStructuredRequest,
) (peoplesweep.PreparedStructuredCall, error) {
	return scriptedBriefCall{runner: s.runner, prepared: prepared}, nil
}

func (scriptedBriefSession) SemanticValidationFailure(
	peoplesweep.StructuredResponse,
) (peoplesweep.ValidationFailure, error) {
	return peoplesweep.ValidationFailure{},
		errors.New("scripted brief runner must not fail semantic validation")
}

func (scriptedBriefSession) PrepareRepair(
	peoplesweep.ValidationFailure,
) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.PreparedStructuredRequest{},
		errors.New("scripted brief runner must not need a repair")
}

func (scriptedBriefSession) RepairCall(
	peoplesweep.PreparedStructuredRequest,
) (peoplesweep.PreparedStructuredCall, error) {
	return nil, errors.New("scripted brief runner must not need a repair call")
}

type scriptedBriefCall struct {
	runner   *Runner
	prepared peoplesweep.PreparedStructuredRequest
}

func (c scriptedBriefCall) Execute(
	ctx context.Context, markStarted func(context.Context) error,
) (peoplesweep.StructuredResponse, error) {
	if err := markStarted(ctx); err != nil {
		return peoplesweep.StructuredResponse{}, err
	}
	return c.runner.RunPreparedStructured(ctx, c.prepared)
}

// decodeBriefPacket pulls the evidence packet back out of the request text the
// worker sent, which is the only place a provider learns the evidence IDs.
func decodeBriefPacket(t *testing.T, inputText string) map[string]any {
	t.Helper()
	const marker = "Evidence packet JSON:\n"
	index := len(inputText) - 1
	for ; index >= 0; index-- {
		if len(inputText[index:]) >= len(marker) && inputText[index:index+len(marker)] == marker {
			break
		}
	}
	require.GreaterOrEqual(t, index, 0, "brief request must carry its evidence packet")
	var packet map[string]any
	require.NoError(t, json.Unmarshal([]byte(inputText[index+len(marker):]), &packet))
	return packet
}

func PacketSeedIDs(t *testing.T, packet map[string]any) []string {
	t.Helper()
	seeds, ok := packet["seeds"].([]any)
	require.True(t, ok, "brief packet must carry seed evidence")
	ids := make([]string, 0, len(seeds))
	for _, seed := range seeds {
		entry, entryOK := seed.(map[string]any)
		require.True(t, entryOK)
		id, idOK := entry["id"].(string)
		require.True(t, idOK)
		ids = append(ids, id)
	}
	return ids
}

func briefPacketTargetKey(t *testing.T, packet map[string]any) string {
	t.Helper()
	catalog, ok := packet["catalog"].(map[string]any)
	require.True(t, ok)
	targets, ok := catalog["targets"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, targets, "brief packet must carry a catalog to propose against")
	first, ok := targets[0].(map[string]any)
	require.True(t, ok)
	key, ok := first["key"].(string)
	require.True(t, ok)
	return key
}

// CandidateForPacket is a well-evidenced brief over the packet's own
// seeds, including one proposed attribute so the brief-origin claim path is
// exercised end to end.
func CandidateForPacket(t *testing.T, packet map[string]any) jsontext.Value {
	t.Helper()
	ids := PacketSeedIDs(t, packet)
	require.NotEmpty(t, ids)
	newest := ids[0]
	target := briefPacketTargetKey(t, packet)
	return jsontext.Value(fmt.Sprintf(`{
		"last_meaningful_interaction":{"evidence_id":%q,"summary":"they start a new role in September"},
		"highlights":[{"text":"they start a new role in September","speaker":"person",
			"evidence_ids":[%q],"observed_at":null,"confidence_basis_points":800,"life_event":null}],
		"follow_ups":[{"question":"how the first week went","why":"they were about to start",
			"highlight_index":0,"evidence_ids":[%q]}],
		"appreciations":[],
		"uncertainties":[{"text":"the new role may already have started","kind":"stale",
			"evidence_ids":[%q]}],
		"possible_attributes":[{"target_key":%q,"relation":"support","value":"Riverton",
			"evidence_ids":[%q],"valid_from":null,"valid_until":null,
			"confidence_basis_points":900}]}`,
		newest, newest, newest, newest, target, newest))
}
