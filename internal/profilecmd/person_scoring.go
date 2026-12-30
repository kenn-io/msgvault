package profilecmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (r Runtime) Scoring() *cobra.Command {
	command := &cobra.Command{Use: "scoring", Short: "Inspect and run optional identity scoring"}
	command.AddCommand(r.newPersonScoringStatusCommand(),
		r.newPersonScoringConsentCommand("consent"), r.newPersonScoringConsentCommand("revoke"),
		r.newPersonScoringRunCommand(), r.newPersonScoringHistoryCommand())
	return command
}

func (r Runtime) newPersonScoringStatusCommand() *cobra.Command {
	command := &cobra.Command{Use: "status", Short: "Show scoring readiness and exact disclosure", Args: cobra.NoArgs}
	clioutput.BindResult(command, func(cmd *cobra.Command, _ []string) (*generated.PersonMatchScoringStatus, error) {
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
		}
		defer func() { _ = client.Close() }()
		return client.GetIdentityScoringStatus(cmd.Context())
	}, clioutput.WriteCompactJSON, writePersonScoringStatus)
	command.Flags().Lookup(flagJSON).Usage = "Print complete status JSON"
	return command
}

func (r Runtime) newPersonScoringConsentCommand(action string) *cobra.Command {
	short := "Consent to the exact current disclosure"
	if action == "revoke" {
		short = "Revoke consent for the exact current disclosure"
	}
	command := &cobra.Command{Use: action + " <disclosure-fingerprint>",
		Short: short,
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*generated.PersonMatchConsentDecisionResponse, error) {
		fingerprint := strings.TrimSpace(args[0])
		if fingerprint == "" {
			return nil, r.UsageError(cmd, errors.New("disclosure fingerprint is required; run status first"))
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
		}
		defer func() { _ = client.Close() }()
		if action == "consent" {
			return client.GrantIdentityScoringConsent(cmd.Context(), fingerprint)
		}
		return client.RevokeIdentityScoringConsent(cmd.Context(), fingerprint)
	}, clioutput.WriteCompactJSON, writePersonScoringConsent)
	command.Flags().Lookup(flagJSON).Usage = "Print complete decision JSON"
	return command
}

// run is not bound: it prints a batch's partial results and then returns the
// batch's error, so it has both a result and a failure.
func (r Runtime) newPersonScoringRunCommand() *cobra.Command {
	var jsonOutput bool
	var limit int64
	command := &cobra.Command{Use: "run", Short: "Create review suggestions and journal one bounded scoring batch", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if limit < 0 {
				return r.UsageError(cmd, errors.New("--limit must be positive"))
			}
			var limitValue *int64
			if limit > 0 {
				limitValue = &limit
			}
			client, err := r.Open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			response, err := client.ScoreIdentityMatches(cmd.Context(), limitValue)
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := clioutput.WriteCompactJSON(cmd.OutOrStdout(), response); err != nil {
					return err
				}
			} else {
				var text strings.Builder
				_, _ = fmt.Fprintf(&text, "Processed: %d\n", response.Processed)
				for _, row := range response.Results {
					score := "n/a"
					if row.Probability != nil {
						score = fmt.Sprintf("%.3f", *row.Probability)
					}
					_, _ = fmt.Fprintf(&text, "Candidate %d: score=%s action=%s status=%s blockers=%s\n",
						row.CandidateID, score, row.ProposedAction, row.Status, strings.Join(row.Blockers, ","))
					_, _ = fmt.Fprintf(&text, "  Review token: %s\n", row.ReviewToken)
				}
				if _, err := io.WriteString(cmd.OutOrStdout(), text.String()); err != nil {
					return err
				}
			}
			if response.ErrorData != nil {
				return fmt.Errorf("%s: %s", response.ErrorData.Code, response.ErrorData.Message)
			}
			return nil
		}}
	command.Flags().Int64Var(&limit, "limit", 0, "Maximum candidates (defaults to configured batch size)")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Print complete scoring JSON")
	return command
}

func (r Runtime) newPersonScoringHistoryCommand() *cobra.Command {
	var candidateID, limit, beforeID int64
	command := &cobra.Command{Use: "history", Short: "List redacted scoring judgments", Args: cobra.NoArgs}
	clioutput.BindResult(command, func(cmd *cobra.Command, _ []string) (*generated.PersonMatchJudgmentHistoryResponse, error) {
		if candidateID < 0 || beforeID < 0 || limit < 1 || limit > 100 {
			return nil, r.UsageError(cmd, errors.New("--candidate-id and --before-id must be nonnegative; --limit must be 1–100"))
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return nil, err
		}
		defer func() { _ = client.Close() }()
		return client.ListIdentityJudgments(cmd.Context(), candidateID, limit, beforeID)
	}, clioutput.WriteCompactJSON, writePersonScoringHistory)
	command.Flags().Int64Var(&candidateID, "candidate-id", 0, "Filter by candidate ID (default all)")
	command.Flags().Int64Var(&limit, "limit", 100, "Maximum judgments (1–100)")
	command.Flags().Int64Var(&beforeID, "before-id", 0, "Return older judgments below this ID")
	command.Flags().Lookup(flagJSON).Usage = "Print complete journal JSON"
	return command
}

func writePersonScoringStatus(w io.Writer, status *generated.PersonMatchScoringStatus) error {
	_, _ = fmt.Fprintf(w, "Enabled: %t\nReady: %t\nConsent active: %t\nCredential available: %t\n",
		status.Enabled, status.Ready, status.ConsentActive, status.CredentialAvailable)
	if status.DisclosureFingerprint != nil {
		_, _ = fmt.Fprintf(w, "Disclosure fingerprint: %s\n", *status.DisclosureFingerprint)
	}
	if status.Disclosure != nil {
		_, _ = fmt.Fprintf(w, "Provider: %s\nModel: %s\nPacket: %s\nRetention: %s\nPolicy: %s\n",
			status.Disclosure.Endpoint, status.Disclosure.ModelID, status.Disclosure.PacketSchema,
			status.Disclosure.RetentionDeclaration, status.Disclosure.PolicyVersion)
	}
	if status.Blocker != nil {
		_, _ = fmt.Fprintf(w, "Scoring blocker: %s\n", *status.Blocker)
	}
	_, _ = fmt.Fprintf(w, "Data sent: %s\n", status.DataFields)
	return nil
}

func writePersonScoringConsent(w io.Writer, result *generated.PersonMatchConsentDecisionResponse) error {
	_, _ = fmt.Fprintf(w, "Consent active: %t\nChanged: %t\nDisclosure fingerprint: %s\n",
		result.ConsentActive, result.Changed, result.DisclosureFingerprint)
	return nil
}

func writePersonScoringHistory(w io.Writer, response *generated.PersonMatchJudgmentHistoryResponse) error {
	for _, row := range response.Judgments {
		score := "n/a"
		if row.Probability != nil {
			score = fmt.Sprintf("%.3f", *row.Probability)
		}
		_, _ = fmt.Fprintf(w, "%d candidate=%d score=%s outcome=%s status=%s\n",
			row.ID, row.CandidateID, score, row.Outcome, row.Status)
	}
	if response.NextBeforeID != nil {
		_, _ = fmt.Fprintf(w, "Next before ID: %d\n", *response.NextBeforeID)
	}
	return nil
}
