package cmd

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"net/http"
	"slices"

	"go.kenn.io/msgvault/internal/apiprotocol"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func mergeRecoveryCapabilities(hasRoute mcpRouteCheck, caps *apiprotocol.MCPCapabilities) []string {
	var names []string
	if hasRoute("listPersonMerges", http.MethodGet, "/api/v1/people/{id}/merges", "limit", "offset") {
		names = append(names, "list_person_merges")
	}
	if !hasRoute("getPersonMerge", http.MethodGet, "/api/v1/person-merges/{merge_id}") {
		return names
	}
	names = append(names, "get_person_merge")
	// The decision approval shows the candidate's values from the attribute routes.
	if hasRoute("decidePersonMergeCandidate", http.MethodPost, "/api/v1/person-merge-candidates/{candidate_id}/decision") && mcpRequestPropertiesPresent(caps, "decidePersonMergeCandidate", "person_id", "decision") &&
		hasRoute("getAttributeDefinition", http.MethodGet, "/api/v1/attribute-definitions/{id}") && hasRoute("listPersonAttributes", http.MethodGet, "/api/v1/people/{id}/attributes", "history", "slug") {
		names = append(names, "decide_person_merge_candidate")
	}
	if hasRoute("splitPersonMerge", http.MethodPost, "/api/v1/people/{id}/split") && mcpRequestPropertiesPresent(caps, "splitPersonMerge", "merge_id", "participant_ids") {
		names = append(names, "split_person_merge")
	}
	return names
}

type mergeListArgs struct {
	PersonID int64  `json:"person_id"`
	Limit    *int64 `json:"limit,omitempty"`
	Offset   *int64 `json:"offset,omitempty"`
}
type mergeDetailArgs struct {
	MergeID   int64 `json:"merge_id"`
	RowOffset int   `json:"row_offset,omitempty"`
}
type mergeDecisionArgs struct {
	PersonID    int64  `json:"person_id"`
	MergeID     int64  `json:"merge_id"`
	CandidateID int64  `json:"candidate_id"`
	Decision    string `json:"decision"`
	ETag        string `json:"etag"`
}
type mergeSplitArgs struct {
	PersonID       int64   `json:"person_id"`
	MergeID        int64   `json:"merge_id"`
	ParticipantIDs []int64 `json:"participant_ids"`
	ETag           string  `json:"etag"`
	Key            string  `json:"idempotency_key"`
}

func mergeRecoveryRefusal(code string) bool {
	switch code {
	case "person_merge_not_found", "person_merge_invalid", "person_merge_revision_conflict", "person_merge_already_split", "person_merge_candidate_not_found", "person_merge_candidate_state_changed", "person_split_idempotency_conflict", "person_split_reviewed_candidates", "person_split_merge_not_owned", "person_split_invalid_participants", "person_carddav_published", "invalid_merge_id", "invalid_candidate_id", "invalid_limit", "invalid_offset", "invalid_if_match", "idempotency_key_required", "invalid_idempotency_key", serverBusyCode:
		return true
	}
	return false
}

// readPersonMerge reads the whole detail, bounded like downloads, so callers can page its rows.
func (b *daemonMCPOperations) readPersonMerge(ctx context.Context, mergeID int64) (*generated.PersonMergeDetail, *mcpserver.OperationResult, error) {
	data, _, failure, err := readMCPOperationBytes(ctx, b.client, http.MethodGet, "/api/v1/person-merges/{merge_id}", &generated.GetPersonMergeRequestOptions{PathParams: &generated.GetPersonMergePath{MergeID: mergeID}}, mergeRecoveryRefusal, http.StatusOK)
	if failure != nil {
		return nil, failure, err
	}
	var detail generated.PersonMergeDetail
	if err := json.Unmarshal(data, &detail); err != nil {
		return nil, invalidOperationResponse(false), err
	}
	return &detail, nil, nil
}

func (b *daemonMCPOperations) executeMergeRecovery(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, bool, error) {
	invalid := func() (*mcpserver.OperationResult, bool, error) {
		return operationFailure(invalidArguments, false), true, nil
	}
	switch name {
	case "list_person_merges":
		in, err := decodeMCPOperationArguments[mergeListArgs](args)
		if err != nil || in.PersonID <= 0 {
			return invalid()
		}
		result, err := readMCPOperationJSONWithClassifier[generated.PersonMergesResponse](ctx, b.client, http.MethodGet, "/api/v1/people/{id}/merges", &generated.ListPersonMergesRequestOptions{PathParams: &generated.ListPersonMergesPath{ID: in.PersonID}, Query: &generated.ListPersonMergesQuery{Limit: in.Limit, Offset: in.Offset}}, mergeRecoveryRefusal, http.StatusOK)
		return result, true, err
	case "get_person_merge":
		in, err := decodeMCPOperationArguments[mergeDetailArgs](args)
		if err != nil || in.MergeID <= 0 || in.RowOffset < 0 {
			return invalid()
		}
		detail, failure, err := b.readPersonMerge(ctx, in.MergeID)
		if failure != nil {
			return failure, true, err
		}
		output := mcpserver.MergeDetail{PersonMergeDetail: *detail, RowCount: len(detail.Rows)}
		start := min(in.RowOffset, len(detail.Rows))
		end := min(start+cmp.Or(b.mergeRowPageSize, mcpserver.MergeDetailPageRows), len(detail.Rows))
		output.Rows = detail.Rows[start:end]
		if end < len(detail.Rows) {
			output.NextRowOffset = &end
		}
		return &mcpserver.OperationResult{Output: output}, true, nil
	case "decide_person_merge_candidate":
		in, err := decodeMCPOperationArguments[mergeDecisionArgs](args)
		if err != nil || in.PersonID <= 0 || in.CandidateID <= 0 || in.ETag == "" {
			return invalid()
		}
		result, err := readMCPOperationJSONWithClassifier[generated.PersonMergeReviewCandidate](ctx, b.client, http.MethodPost, "/api/v1/person-merge-candidates/{candidate_id}/decision", &generated.DecidePersonMergeCandidateRequestOptions{PathParams: &generated.DecidePersonMergeCandidatePath{CandidateID: in.CandidateID}, Header: &generated.DecidePersonMergeCandidateHeaders{IfMatch: in.ETag}, Body: &generated.DecidePersonMergeCandidateBody{PersonID: in.PersonID, Decision: generated.DecidePersonMergeCandidateRequestDecision(in.Decision)}}, mergeRecoveryRefusal, http.StatusOK)
		if candidate, ok := result.Output.(generated.PersonMergeReviewCandidate); ok {
			if result.ETag == "" {
				return invalidOperationResponse(true), true, nil
			}
			result.Output = mcpserver.MergeCandidateReceipt{Candidate: candidate, ETag: result.ETag}
		}
		return result, true, err
	case "split_person_merge":
		in, err := decodeMCPOperationArguments[mergeSplitArgs](args)
		if err != nil || in.PersonID <= 0 || in.MergeID <= 0 || in.ETag == "" || in.Key == "" {
			return invalid()
		}
		result, err := readMCPOperationJSONWithClassifier[generated.PersonSplitResult](ctx, b.client, http.MethodPost, "/api/v1/people/{id}/split", &generated.SplitPersonMergeRequestOptions{PathParams: &generated.SplitPersonMergePath{ID: in.PersonID}, Header: &generated.SplitPersonMergeHeaders{IfMatch: in.ETag, IdempotencyKey: in.Key}, Body: &generated.SplitPersonMergeBody{MergeID: in.MergeID, ParticipantIds: in.ParticipantIDs}}, mergeRecoveryRefusal, http.StatusOK)
		if split, ok := result.Output.(generated.PersonSplitResult); ok {
			if result.ETag == "" {
				return invalidOperationResponse(true), true, nil
			}
			result.Output = mcpserver.MergeSplitReceipt{PersonSplitResult: split, ETag: result.ETag}
		}
		return result, true, err
	default:
		return nil, false, nil
	}
}

type mergeDecisionDisclosure struct {
	Operation     string                               `json:"operation"`
	Decision      string                               `json:"decision"`
	Candidate     generated.PersonMergeReviewCandidate `json:"candidate"`
	Attribute     string                               `json:"attribute,omitempty"`
	CurrentValue  *generated.AttributeValue            `json:"current_value"`
	SurvivorValue *generated.AttributeValue            `json:"survivor_value,omitempty"`
	AbsorbedValue *generated.AttributeValue            `json:"absorbed_value,omitempty"`
	Effect        string                               `json:"effect"`
}

func (b *daemonMCPOperations) mergeRecoveryDisclosure(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	var shown any
	switch name {
	case "decide_person_merge_candidate":
		in, err := decodeMCPOperationArguments[mergeDecisionArgs](args)
		if err != nil || in.MergeID <= 0 {
			return "", true, &mcpserver.OperationRefusalError{Code: invalidArguments}
		}
		detail, failure, _ := b.readPersonMerge(ctx, in.MergeID)
		if failure != nil {
			return "", true, attributeContextRefusal(failure)
		}
		i := slices.IndexFunc(detail.ReviewCandidates, func(c generated.PersonMergeReviewCandidate) bool { return c.ID == in.CandidateID })
		if i < 0 {
			return "", true, &mcpserver.OperationRefusalError{Code: "person_merge_candidate_not_found"}
		}
		decision, refusal := b.mergeDecisionValues(ctx, in, detail.ReviewCandidates[i])
		if refusal != nil {
			return "", true, refusal
		}
		shown = decision
	case "split_person_merge":
		in, err := decodeMCPOperationArguments[mergeSplitArgs](args)
		if err != nil || in.MergeID <= 0 {
			return "", true, &mcpserver.OperationRefusalError{Code: invalidArguments}
		}
		detail, failure, _ := b.readPersonMerge(ctx, in.MergeID)
		if failure != nil {
			return "", true, attributeContextRefusal(failure)
		}
		detail.Rows = nil
		effect := "Move the absorbed profile and its merged records into a new person. Labels are historical. Retrying the same idempotency key returns the saved result."
		if partialSplit(detail.Participants, in.ParticipantIDs) {
			effect = "Partial split: move only the records linked to the selected absorbed participants into a new person. Records shared with other participants, or whose owner is ambiguous, may stay with this person; check ambiguous_rows and unrestored_rows in the result. Labels are historical. Retrying the same idempotency key returns the saved result."
		}
		shown = struct {
			Operation      string                      `json:"operation"`
			PersonID       int64                       `json:"person_id"`
			ParticipantIDs []int64                     `json:"participant_ids"`
			Merge          generated.PersonMergeDetail `json:"merge"`
			Effect         string                      `json:"effect"`
		}{name, in.PersonID, in.ParticipantIDs, *detail, effect}
	default:
		return "", false, nil
	}
	data, err := json.Marshal(shown, json.Deterministic(true))
	return string(data), true, err
}

// partialSplit reports whether the selection restores less than the whole
// absorbed profile: it leaves absorbed participants with the source person, or
// an earlier split already took some of them. The daemon validates the selection.
func partialSplit(participants []generated.PersonMergeParticipant, selected []int64) bool {
	for _, p := range participants {
		if p.OriginSide == "absorbed" && (p.SplitID != nil || !slices.Contains(selected, p.ParticipantID)) {
			return true
		}
	}
	return false
}

// mergeDecisionValues shows the attribute values a pending decision chooses between.
func (b *daemonMCPOperations) mergeDecisionValues(ctx context.Context, in mergeDecisionArgs, candidate generated.PersonMergeReviewCandidate) (*mergeDecisionDisclosure, *mcpserver.OperationRefusalError) {
	shown := &mergeDecisionDisclosure{Operation: "decide_person_merge_candidate", Decision: in.Decision, Candidate: candidate, Effect: "Keep the current value."}
	wanted := "rejected"
	if in.Decision == "accept" {
		wanted, shown.Effect = "accepted", "Replace the current value with the absorbed value; an exact split becomes unavailable."
	}
	if candidate.State == wanted {
		shown.Effect = "This decision is already recorded; the daemon replays it without changes."
		return shown, nil
	}
	if candidate.State != "pending" {
		return nil, &mcpserver.OperationRefusalError{Code: "person_merge_candidate_state_changed"}
	}
	result, _, _ := b.executeRecordAttributeOperation(ctx, "get_attribute_definition", map[string]any{"definition_id": candidate.DefinitionID})
	definition, ok := result.Output.(mcpserver.AttributeDefinitionReceipt)
	if !ok {
		return nil, attributeContextRefusal(result)
	}
	result, _, _ = b.executeRecordAttributeOperation(ctx, "list_person_attributes", map[string]any{"person_id": in.PersonID, "history": true, "slug": definition.Definition.Slug})
	attributes, ok := result.Output.(generated.PersonAttributesResponse)
	if !ok {
		return nil, attributeContextRefusal(result)
	}
	shown.Attribute = definition.Definition.Label
	for _, group := range attributes.Attributes {
		if group.Definition.ID != candidate.DefinitionID {
			continue
		}
		if len(group.Current) > 0 {
			shown.CurrentValue = &group.Current[0].Value
		}
		for _, value := range slices.Concat(group.Current, group.History) {
			switch value.ID {
			case candidate.SurvivorValueID:
				shown.SurvivorValue = &value.Value
			case candidate.AbsorbedValueID:
				shown.AbsorbedValue = &value.Value
			}
		}
	}
	if shown.SurvivorValue == nil || shown.AbsorbedValue == nil {
		return nil, &mcpserver.OperationRefusalError{Code: "person_merge_candidate_state_changed"}
	}
	return shown, nil
}
