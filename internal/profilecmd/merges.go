package profilecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (r Runtime) Merge() *cobra.Command {
	var survivorRevision, absorbedRevision int64
	var idempotencyKey string
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "merge <survivor-id> <absorbed-id>",
		Short: "Merge one durable person profile into another",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			survivorID, err := r.PositiveID(cmd, args[0], "survivor person")
			if err != nil {
				return err
			}
			absorbedID, err := r.PositiveID(cmd, args[1], "absorbed person")
			if err != nil {
				return err
			}
			if survivorID == absorbedID {
				return r.UsageError(cmd, errors.New("survivor and absorbed person must differ"))
			}
			if err := r.positivePersonCLIRevision(cmd, survivorRevision, "survivor"); err != nil {
				return err
			}
			if err := r.positivePersonCLIRevision(cmd, absorbedRevision, "absorbed"); err != nil {
				return err
			}
			idempotencyKey, err = r.personCLIIdempotencyKey(cmd, idempotencyKey)
			if err != nil {
				return err
			}
			client, err := r.Open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			body := generated.MergePersonsBody{AbsorbedPersonID: absorbedID}
			resp, err := daemonclient.APIResponse(client,
				func(api *apiclient.Client) (*generated.MergePersonsResp, error) {
					return api.MergePersonsWithResponse(cmd.Context(),
						&generated.MergePersonsRequestOptions{
							PathParams: &generated.MergePersonsPath{ID: survivorID},
							Header: &generated.MergePersonsHeaders{
								IfMatch: personMergeCLIIfMatch(
									survivorID, survivorRevision, absorbedID, absorbedRevision),
								IdempotencyKey: idempotencyKey,
							},
							Body: &body,
						})
				})
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
			}
			writePersonMergeResult(cmd, resp.JSON200)
			return nil
		},
	}
	command.Flags().Int64Var(&survivorRevision, "survivor-revision", 0,
		"Expected survivor person revision")
	command.Flags().Int64Var(&absorbedRevision, "absorbed-revision", 0,
		"Expected absorbed person revision")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "",
		"Opaque retry key for this merge")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output as JSON")
	return command
}

func (r Runtime) Split() *cobra.Command {
	var mergeID, revision int64
	var participantIDs []int64
	var idempotencyKey string
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "split <source-person-id>",
		Short: "Reverse merged profile lineage into a new person",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sourceID, err := r.PositiveID(cmd, args[0], "source person")
			if err != nil {
				return err
			}
			if mergeID <= 0 {
				return r.UsageError(cmd, errors.New("merge ID must be a positive integer"))
			}
			if err := r.positivePersonCLIRevision(cmd, revision, "source"); err != nil {
				return err
			}
			if err := r.validatePersonCLIParticipants(cmd, participantIDs); err != nil {
				return err
			}
			idempotencyKey, err = r.personCLIIdempotencyKey(cmd, idempotencyKey)
			if err != nil {
				return err
			}
			client, err := r.Open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			body := generated.SplitPersonMergeBody{
				MergeID: mergeID, ParticipantIds: participantIDs,
			}
			resp, err := daemonclient.APIResponse(client,
				func(api *apiclient.Client) (*generated.SplitPersonMergeResp, error) {
					return api.SplitPersonMergeWithResponse(cmd.Context(),
						&generated.SplitPersonMergeRequestOptions{
							PathParams: &generated.SplitPersonMergePath{ID: sourceID},
							Header: &generated.SplitPersonMergeHeaders{
								IfMatch: personCLIETag(sourceID, revision), IdempotencyKey: idempotencyKey,
							},
							Body: &body,
						})
				})
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
			}
			writePersonSplitResult(cmd, resp.JSON200)
			return nil
		},
	}
	command.Flags().Int64Var(&mergeID, "merge-id", 0, "Merge record to split")
	command.Flags().Int64SliceVar(&participantIDs, "participant", nil,
		"Participant lineage to move; omit for a root-only split")
	command.Flags().Int64Var(&revision, "revision", 0, "Expected source person revision")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "",
		"Opaque retry key for this split")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output as JSON")
	return command
}

func (r Runtime) MergeHistory() *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "merge-history <person-id>",
		Short: "List merge and split history for a durable person",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			personID, err := r.PositiveID(cmd, args[0], "person")
			if err != nil {
				return err
			}
			client, err := r.Open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			resp, err := daemonclient.APIResponse(client,
				func(api *apiclient.Client) (*generated.ListPersonMergesResp, error) {
					return api.ListPersonMergesWithResponse(cmd.Context(),
						&generated.ListPersonMergesRequestOptions{
							PathParams: &generated.ListPersonMergesPath{ID: personID},
						})
				})
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200.Merges, json.Deterministic(true))
			}
			return writePersonMergeHistory(cmd, resp.JSON200.Merges)
		},
	}
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output as JSON")
	return command
}

func (r Runtime) MergeShow() *cobra.Command {
	var snapshot, jsonOutput bool
	command := &cobra.Command{
		Use:   "merge-show <merge-id>",
		Short: "Inspect a durable person merge",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mergeID, err := r.PositiveID(cmd, args[0], "merge")
			if err != nil {
				return err
			}
			client, err := r.Open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			if snapshot {
				resp, loadErr := daemonclient.APIResponse(client,
					func(api *apiclient.Client) (*generated.GetPersonMergeSnapshotResp, error) {
						return api.GetPersonMergeSnapshotWithResponse(cmd.Context(),
							&generated.GetPersonMergeSnapshotRequestOptions{
								PathParams: &generated.GetPersonMergeSnapshotPath{MergeID: mergeID},
							})
					})
				if loadErr != nil {
					return loadErr
				}
				if jsonOutput {
					return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
				}
				_, _ = fmt.Fprintf(cmd.OutOrStdout(),
					"Merge snapshot: %d\nVersion: %d\nSHA-256: %s\nSnapshot: %s\n",
					mergeID, resp.JSON200.Version, resp.JSON200.Sha256, resp.JSON200.Snapshot)
				return nil
			}
			resp, loadErr := daemonclient.APIResponse(client,
				func(api *apiclient.Client) (*generated.GetPersonMergeResp, error) {
					return api.GetPersonMergeWithResponse(cmd.Context(),
						&generated.GetPersonMergeRequestOptions{
							PathParams: &generated.GetPersonMergePath{MergeID: mergeID},
						})
				})
			if loadErr != nil {
				return loadErr
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
			}
			return writePersonMergeDetail(cmd, resp.JSON200)
		},
	}
	command.Flags().BoolVar(&snapshot, "snapshot", false, "Show the verified merge snapshot")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output as JSON")
	return command
}

func (r Runtime) MergeCandidate() *cobra.Command {
	var personID, revision int64
	var decision string
	var jsonOutput bool
	command := &cobra.Command{
		Use:   "merge-candidate <candidate-id>",
		Short: "Accept or reject a person merge review candidate",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			candidateID, err := r.PositiveID(cmd, args[0], "candidate")
			if err != nil {
				return err
			}
			if personID <= 0 {
				return r.UsageError(cmd, errors.New("person ID must be a positive integer"))
			}
			if err := r.positivePersonCLIRevision(cmd, revision, "person"); err != nil {
				return err
			}
			mappedDecision, err := r.personCLICandidateDecision(cmd, decision)
			if err != nil {
				return err
			}
			client, err := r.Open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			body := generated.DecidePersonMergeCandidateBody{
				PersonID: personID, Decision: mappedDecision,
			}
			resp, err := daemonclient.APIResponse(client,
				func(api *apiclient.Client) (*generated.DecidePersonMergeCandidateResp, error) {
					return api.DecidePersonMergeCandidateWithResponse(cmd.Context(),
						&generated.DecidePersonMergeCandidateRequestOptions{
							PathParams: &generated.DecidePersonMergeCandidatePath{CandidateID: candidateID},
							Header: &generated.DecidePersonMergeCandidateHeaders{
								IfMatch: personCLIETag(personID, revision),
							},
							Body: &body,
						})
				})
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
			}
			personETag := ""
			if resp.Headers200 != nil {
				personETag = resp.Headers200.ETag
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"Candidate: %d\nMerge: %d\nPerson: %d\nState: %s\nPerson ETag: %s\n",
				resp.JSON200.ID, resp.JSON200.MergeID, resp.JSON200.PersonID,
				resp.JSON200.State, personETag)
			return nil
		},
	}
	command.Flags().Int64Var(&personID, "person-id", 0,
		"Person profile that owns the candidate")
	command.Flags().StringVar(&decision, "decision", "",
		"Decision: accepted or rejected")
	command.Flags().Int64Var(&revision, "revision", 0, "Expected person revision")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output as JSON")
	return command
}

func writePersonMergeResult(cmd *cobra.Command, result *generated.PersonMergeResult) {
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Merge: %d\nSurvivor: %d\nSurvivor UID: %s\nAbsorbed: %d\nAbsorbed UID: %s\n"+
			"Survivor revision: %d -> %d\nAbsorbed revision: %d\n"+
			"Absorbed UID alias: %s -> %s\nReview candidates: %d\n"+
			"Identity revision: %d\nCache state: %s\n",
		result.Merge.ID, result.Person.ID, result.Person.VcardUID,
		result.Merge.AbsorbedPersonID, result.Merge.AbsorbedVcardUID,
		result.Merge.SurvivorRevisionBefore, result.Merge.SurvivorRevisionAfter,
		result.Merge.AbsorbedRevisionBefore, result.Merge.AbsorbedVcardUID,
		result.Person.VcardUID, len(result.ReviewCandidates),
		result.IdentityRevision, result.CacheState)
	if result.CarddavPublishOptOut != nil && *result.CarddavPublishOptOut {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "CardDAV sync won't add or update the merged person. To publish them, run msgvault person publish %d\n", result.Person.ID)
	}
}

func writePersonSplitResult(cmd *cobra.Command, result *generated.PersonSplitResult) {
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Split: %d\nMerge: %d\nSource person: %d\nSource UID: %s\n"+
			"New person: %d\nNew UID: %s\nSource revision: %d -> %d\n"+
			"Exact reversal: %t\nUID alias disposition: %s\nAmbiguous rows: %d\n"+
			"Identity revision: %d\nCache state: %s\n",
		result.Split.ID, result.Split.MergeID, result.SourcePerson.ID,
		result.SourcePerson.VcardUID, result.NewPerson.ID, result.NewPerson.VcardUID,
		result.Split.SourceRevisionBefore, result.Split.SourceRevisionAfter,
		result.ExactReversal, result.UIDAliasDisposition, len(result.AmbiguousRows),
		result.IdentityRevision, result.CacheState)
}

func writePersonMergeHistory(cmd *cobra.Command, history []generated.PersonMergeSummary) error {
	w := textutil.NewTableWriter(cmd.OutOrStdout())
	_, _ = fmt.Fprintln(w, "MERGE\tSURVIVOR\tABSORBED\tCURRENT\tSPLITS\tPENDING\tROWS")
	for _, summary := range history {
		current := "-"
		if summary.Merge.CurrentPersonID != nil {
			current = strconv.FormatInt(*summary.Merge.CurrentPersonID, 10)
		}
		_, _ = fmt.Fprintf(w, "%d\t%d\t%d\t%s\t%d\t%d\t%d\n",
			summary.Merge.ID, summary.Merge.SurvivorPersonID,
			summary.Merge.AbsorbedPersonID, current, summary.SplitCount,
			summary.PendingCandidateCount, summary.RowCount)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush person merge history: %w", err)
	}
	return nil
}

func writePersonMergeDetail(
	cmd *cobra.Command, detail *generated.PersonMergeDetail,
) error {
	current := "-"
	if detail.Merge.CurrentPersonID != nil {
		current = strconv.FormatInt(*detail.Merge.CurrentPersonID, 10)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Merge: %d\nSurvivor: %d (%s)\nAbsorbed: %d (%s)\nCurrent person: %s\n"+
			"Participants: %d\nRows: %d\nSplits: %d\nReview candidates: %d\nSnapshot SHA-256: %s\n",
		detail.Merge.ID, detail.Merge.SurvivorPersonID, detail.Merge.SurvivorVcardUID,
		detail.Merge.AbsorbedPersonID, detail.Merge.AbsorbedVcardUID, current,
		len(detail.Participants), len(detail.Rows), len(detail.Splits),
		len(detail.ReviewCandidates), detail.Merge.SnapshotSha256)
	return writePersonMergeCandidates(cmd, detail)
}

// writePersonMergeCandidates lists the values each review candidate chooses
// between, one per line so long values don't widen the other columns.
func writePersonMergeCandidates(
	cmd *cobra.Command, detail *generated.PersonMergeDetail,
) error {
	if len(detail.ReviewCandidates) == 0 {
		return nil
	}
	oneCell := func(text string) string {
		return strings.ReplaceAll(textutil.SanitizeTerminal(text), "\t", " ")
	}
	w := textutil.NewTableWriter(cmd.OutOrStdout())
	_, _ = fmt.Fprintln(w, "\nCANDIDATE\tFIELD\tSTATE\tSIDE\tVALUE")
	for _, candidate := range detail.ReviewCandidates {
		for _, side := range []struct {
			name  string
			value *string
		}{{"survivor", candidate.SurvivorValue}, {"absorbed", candidate.AbsorbedValue}} {
			value := "(unavailable)"
			if side.value != nil {
				value = strconv.Quote(*side.value)
			}
			_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", candidate.ID,
				oneCell(clioutput.StringValue(candidate.FieldLabel)), candidate.State, side.name, value)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush person merge candidates: %w", err)
	}
	return nil
}

func (r Runtime) positivePersonCLIRevision(cmd *cobra.Command, revision int64, kind string) error {
	if revision <= 0 {
		return r.UsageError(cmd, fmt.Errorf("%s revision must be a positive integer", kind))
	}
	return nil
}

func (r Runtime) personCLIIdempotencyKey(cmd *cobra.Command, value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", r.UsageError(cmd, errors.New("idempotency key is required"))
	}
	if len(value) > 128 {
		return "", r.UsageError(cmd, errors.New("idempotency key must be at most 128 bytes"))
	}
	return value, nil
}

func (r Runtime) validatePersonCLIParticipants(cmd *cobra.Command, participantIDs []int64) error {
	seen := make(map[int64]struct{}, len(participantIDs))
	for _, participantID := range participantIDs {
		if participantID <= 0 {
			return r.UsageError(cmd, errors.New("participant IDs must be positive integers"))
		}
		if _, duplicate := seen[participantID]; duplicate {
			return r.UsageError(cmd, fmt.Errorf("duplicate participant ID %d", participantID))
		}
		seen[participantID] = struct{}{}
	}
	return nil
}

func (r Runtime) personCLICandidateDecision(
	cmd *cobra.Command, value string,
) (generated.DecidePersonMergeCandidateRequestDecision, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "accepted", "accept":
		return generated.Accept, nil
	case "rejected", "reject":
		return generated.Reject, nil
	default:
		return "", r.UsageError(cmd, errors.New("decision must be accepted or rejected"))
	}
}

func personCLIETag(personID, revision int64) string {
	return fmt.Sprintf(`"person-%d-r%d"`, personID, revision)
}

func personMergeCLIIfMatch(
	survivorID, survivorRevision, absorbedID, absorbedRevision int64,
) string {
	return personCLIETag(survivorID, survivorRevision) + ", " +
		personCLIETag(absorbedID, absorbedRevision)
}
