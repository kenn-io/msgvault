package profilecmd

import (
	"errors"
	"fmt"
	"io"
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
	command := &cobra.Command{
		Use:   "merge <survivor-id> <absorbed-id>",
		Short: "Merge one durable person profile into another",
		Args:  cobra.ExactArgs(2),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*generated.PersonMergeResult, error) {
		survivorID, err := r.PositiveID(cmd, args[0], "survivor person")
		if err != nil {
			return nil, err
		}
		absorbedID, err := r.PositiveID(cmd, args[1], "absorbed person")
		if err != nil {
			return nil, err
		}
		if survivorID == absorbedID {
			return nil, r.UsageError(cmd, errors.New("survivor and absorbed person must differ"))
		}
		if err := r.positivePersonCLIRevision(cmd, survivorRevision, "survivor"); err != nil {
			return nil, err
		}
		if err := r.positivePersonCLIRevision(cmd, absorbedRevision, "absorbed"); err != nil {
			return nil, err
		}
		idempotencyKey, err = r.personCLIIdempotencyKey(cmd, idempotencyKey)
		if err != nil {
			return nil, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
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
			return nil, err
		}
		return resp.JSON200, nil
	}, clioutput.WriteCompactJSON, writePersonMergeResult)
	command.Flags().Int64Var(&survivorRevision, "survivor-revision", 0,
		"Expected survivor person revision")
	command.Flags().Int64Var(&absorbedRevision, "absorbed-revision", 0,
		"Expected absorbed person revision")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "",
		"Opaque retry key for this merge")
	return command
}

func (r Runtime) Split() *cobra.Command {
	var mergeID, revision int64
	var participantIDs []int64
	var idempotencyKey string
	command := &cobra.Command{
		Use:   "split <source-person-id>",
		Short: "Reverse merged profile lineage into a new person",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*generated.PersonSplitResult, error) {
		sourceID, err := r.PositiveID(cmd, args[0], "source person")
		if err != nil {
			return nil, err
		}
		if mergeID <= 0 {
			return nil, r.UsageError(cmd, errors.New("merge ID must be a positive integer"))
		}
		if err := r.positivePersonCLIRevision(cmd, revision, "source"); err != nil {
			return nil, err
		}
		if err := r.validatePersonCLIParticipants(cmd, participantIDs); err != nil {
			return nil, err
		}
		idempotencyKey, err = r.personCLIIdempotencyKey(cmd, idempotencyKey)
		if err != nil {
			return nil, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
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
			return nil, err
		}
		return resp.JSON200, nil
	}, clioutput.WriteCompactJSON, writePersonSplitResult)
	command.Flags().Int64Var(&mergeID, "merge-id", 0, "Merge record to split")
	command.Flags().Int64SliceVar(&participantIDs, "participant", nil,
		"Participant lineage to move; omit for a root-only split")
	command.Flags().Int64Var(&revision, "revision", 0, "Expected source person revision")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "",
		"Opaque retry key for this split")
	return command
}

func (r Runtime) MergeHistory() *cobra.Command {
	command := &cobra.Command{
		Use:   "merge-history <person-id>",
		Short: "List merge and split history for a durable person",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) ([]generated.PersonMergeSummary, error) {
		personID, err := r.PositiveID(cmd, args[0], "person")
		if err != nil {
			return nil, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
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
			return nil, err
		}
		return resp.JSON200.Merges, nil
	}, clioutput.WriteCompactJSON, writePersonMergeHistory)
	return command
}

func (r Runtime) MergeShow() *cobra.Command {
	var snapshot bool
	command := &cobra.Command{
		Use:   "merge-show <merge-id>",
		Short: "Inspect a durable person merge",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (personMergeView, error) {
		mergeID, err := r.PositiveID(cmd, args[0], "merge")
		if err != nil {
			return personMergeView{}, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return personMergeView{}, err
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
				return personMergeView{}, loadErr
			}
			return personMergeView{mergeID: mergeID, snapshot: resp.JSON200}, nil
		}
		resp, loadErr := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.GetPersonMergeResp, error) {
				return api.GetPersonMergeWithResponse(cmd.Context(),
					&generated.GetPersonMergeRequestOptions{
						PathParams: &generated.GetPersonMergePath{MergeID: mergeID},
					})
			})
		if loadErr != nil {
			return personMergeView{}, loadErr
		}
		return personMergeView{mergeID: mergeID, detail: resp.JSON200}, nil
	}, writePersonMergeViewJSON, writePersonMergeView)
	command.Flags().BoolVar(&snapshot, "snapshot", false, "Show the verified merge snapshot")
	return command
}

func (r Runtime) MergeCandidate() *cobra.Command {
	var personID, revision int64
	var decision string
	command := &cobra.Command{
		Use:   "merge-candidate <candidate-id>",
		Short: "Accept or reject a person merge review candidate",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*generated.DecidePersonMergeCandidateResp, error) {
		candidateID, err := r.PositiveID(cmd, args[0], "candidate")
		if err != nil {
			return nil, err
		}
		if personID <= 0 {
			return nil, r.UsageError(cmd, errors.New("person ID must be a positive integer"))
		}
		if err := r.positivePersonCLIRevision(cmd, revision, "person"); err != nil {
			return nil, err
		}
		mappedDecision, err := r.personCLICandidateDecision(cmd, decision)
		if err != nil {
			return nil, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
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
			return nil, err
		}
		return resp, nil
	}, writePersonMergeCandidateDecisionJSON, writePersonMergeCandidateDecision)
	command.Flags().Int64Var(&personID, "person-id", 0,
		"Person profile that owns the candidate")
	command.Flags().StringVar(&decision, "decision", "",
		"Decision: accepted or rejected")
	command.Flags().Int64Var(&revision, "revision", 0, "Expected person revision")
	return command
}

// personMergeView is what merge-show prints: a merge, or its snapshot with --snapshot.
type personMergeView struct {
	mergeID  int64
	detail   *generated.PersonMergeDetail
	snapshot *generated.PersonMergeSnapshotResponse
}

func writePersonMergeViewJSON(w io.Writer, v personMergeView) error {
	if v.snapshot != nil {
		return clioutput.WriteCompactJSON(w, v.snapshot)
	}
	return clioutput.WriteCompactJSON(w, v.detail)
}

func writePersonMergeView(w io.Writer, v personMergeView) error {
	if v.snapshot == nil {
		return writePersonMergeDetail(w, v.detail)
	}
	_, _ = fmt.Fprintf(w,
		"Merge snapshot: %d\nVersion: %d\nSHA-256: %s\nSnapshot: %s\n",
		v.mergeID, v.snapshot.Version, v.snapshot.Sha256, v.snapshot.Snapshot)
	return nil
}

func writePersonMergeCandidateDecisionJSON(w io.Writer, resp *generated.DecidePersonMergeCandidateResp) error {
	return clioutput.WriteCompactJSON(w, resp.JSON200)
}

// writePersonMergeCandidateDecision adds the ETag header, which the JSON body lacks.
func writePersonMergeCandidateDecision(w io.Writer, resp *generated.DecidePersonMergeCandidateResp) error {
	personETag := ""
	if resp.Headers200 != nil {
		personETag = resp.Headers200.ETag
	}
	_, _ = fmt.Fprintf(w,
		"Candidate: %d\nMerge: %d\nPerson: %d\nState: %s\nPerson ETag: %s\n",
		resp.JSON200.ID, resp.JSON200.MergeID, resp.JSON200.PersonID,
		resp.JSON200.State, personETag)
	return nil
}

func writePersonMergeResult(w io.Writer, result *generated.PersonMergeResult) error {
	_, _ = fmt.Fprintf(w,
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
		_, _ = fmt.Fprintf(w, "CardDAV sync won't add or update the merged person. To publish them, run msgvault person publish %d\n", result.Person.ID)
	}
	return nil
}

func writePersonSplitResult(w io.Writer, result *generated.PersonSplitResult) error {
	_, _ = fmt.Fprintf(w,
		"Split: %d\nMerge: %d\nSource person: %d\nSource UID: %s\n"+
			"New person: %d\nNew UID: %s\nSource revision: %d -> %d\n"+
			"Exact reversal: %t\nUID alias disposition: %s\nAmbiguous rows: %d\n"+
			"Identity revision: %d\nCache state: %s\n",
		result.Split.ID, result.Split.MergeID, result.SourcePerson.ID,
		result.SourcePerson.VcardUID, result.NewPerson.ID, result.NewPerson.VcardUID,
		result.Split.SourceRevisionBefore, result.Split.SourceRevisionAfter,
		result.ExactReversal, result.UIDAliasDisposition, len(result.AmbiguousRows),
		result.IdentityRevision, result.CacheState)
	if len(result.UnrestoredRows) > 0 {
		_, _ = fmt.Fprintf(w, "Unrestored rows: %d\n", len(result.UnrestoredRows))
		for _, row := range result.UnrestoredRows {
			if row.Link == nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "  Left as is: %s\n", formatPersonSplitLinkRef(*row.Link))
		}
	}
	return nil
}

func formatPersonSplitLinkRef(link generated.PersonSplitLinkRef) string {
	ownerKind := string(link.OwnerKind)
	owner := fmt.Sprintf("%s #%d", ownerKind, link.OwnerID)
	if link.OwnerLabel != nil && strings.TrimSpace(*link.OwnerLabel) != "" {
		owner = fmt.Sprintf("%s (%s #%d)", strings.TrimSpace(*link.OwnerLabel), ownerKind, link.OwnerID)
	}
	field := "link"
	switch {
	case link.FieldLabel != nil && strings.TrimSpace(*link.FieldLabel) != "":
		field = strings.TrimSpace(*link.FieldLabel)
	case link.FieldSlug != nil && strings.TrimSpace(*link.FieldSlug) != "":
		field = strings.TrimSpace(*link.FieldSlug)
	}
	target := fmt.Sprintf("person #%d", link.TargetPersonID)
	if link.TargetLabel != nil && strings.TrimSpace(*link.TargetLabel) != "" {
		target = fmt.Sprintf("%s (person #%d)", strings.TrimSpace(*link.TargetLabel), link.TargetPersonID)
	}
	state := "inactive"
	if link.Active {
		state = "active"
	}
	return fmt.Sprintf("%s — %s -> %s (%s)", owner, field, target, state)
}

func writePersonMergeHistory(w io.Writer, history []generated.PersonMergeSummary) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "MERGE\tSURVIVOR\tABSORBED\tCURRENT\tSPLITS\tPENDING\tROWS")
	for _, summary := range history {
		current := "-"
		if summary.Merge.CurrentPersonID != nil {
			current = strconv.FormatInt(*summary.Merge.CurrentPersonID, 10)
		}
		_, _ = fmt.Fprintf(table, "%d\t%d\t%d\t%s\t%d\t%d\t%d\n",
			summary.Merge.ID, summary.Merge.SurvivorPersonID,
			summary.Merge.AbsorbedPersonID, current, summary.SplitCount,
			summary.PendingCandidateCount, summary.RowCount)
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("flush person merge history: %w", err)
	}
	return nil
}

func writePersonMergeDetail(w io.Writer, detail *generated.PersonMergeDetail) error {
	current := "-"
	if detail.Merge.CurrentPersonID != nil {
		current = strconv.FormatInt(*detail.Merge.CurrentPersonID, 10)
	}
	_, _ = fmt.Fprintf(w,
		"Merge: %d\nSurvivor: %d (%s)\nAbsorbed: %d (%s)\nCurrent person: %s\n"+
			"Participants: %d\nRows: %d\nSplits: %d\nReview candidates: %d\nSnapshot SHA-256: %s\n",
		detail.Merge.ID, detail.Merge.SurvivorPersonID, detail.Merge.SurvivorVcardUID,
		detail.Merge.AbsorbedPersonID, detail.Merge.AbsorbedVcardUID, current,
		len(detail.Participants), len(detail.Rows), len(detail.Splits),
		len(detail.ReviewCandidates), detail.Merge.SnapshotSha256)
	return writePersonMergeCandidates(w, detail)
}

// writePersonMergeCandidates lists the values each review candidate chooses
// between, one per line so long values don't widen the other columns.
func writePersonMergeCandidates(w io.Writer, detail *generated.PersonMergeDetail) error {
	if len(detail.ReviewCandidates) == 0 {
		return nil
	}
	oneCell := func(text string) string {
		return strings.ReplaceAll(textutil.SanitizeTerminal(text), "\t", " ")
	}
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "\nCANDIDATE\tFIELD\tSTATE\tSIDE\tVALUE")
	for _, candidate := range detail.ReviewCandidates {
		for _, side := range []struct {
			name  string
			value *string
		}{{"survivor", candidate.SurvivorValue}, {"absorbed", candidate.AbsorbedValue}} {
			value := "(unavailable)"
			if side.value != nil {
				value = strconv.Quote(*side.value)
			}
			_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\n", candidate.ID,
				oneCell(clioutput.StringValue(candidate.FieldLabel)), candidate.State, side.name, value)
		}
	}
	if err := table.Flush(); err != nil {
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
