package cmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newPersonDeliveryPolicyCommand(operation string) *cobra.Command {
	var endpoint, reason string
	var revision int64
	var jsonOutput, allRoutes bool
	use := operation + "-delivery-policy <person-uid>"
	if operation == "set" {
		use += " <policy>"
	}
	command := &cobra.Command{
		Use: use,
		Short: map[string]string{
			"read":  "Read a person's delivery policy",
			"set":   "Set a person's delivery policy",
			"clear": "Clear a person's delivery policy override",
		}[operation],
		Long: "Use the canonical vcard_uid from 'person get' or 'person list --json'.\nOnly the owner can manage policies.\n",
		Args: cobra.ExactArgs(map[string]int{"read": 1, "set": 2, "clear": 1}[operation]),
		RunE: func(cmd *cobra.Command, args []string) error {
			client, _, err := OpenHTTPStore(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			var result any
			var state *store.DeliveryPolicyState
			if operation == "read" {
				state, err = client.GetDeliveryPolicy(cmd.Context(), store.DeliveryPolicyQuery{PersonUID: args[0], Endpoint: endpoint})
				result = state
			} else {
				write := store.DeliveryPolicyWrite{PersonUID: args[0], Endpoint: endpoint, ExpectedRevision: revision, Reason: reason}
				if allRoutes {
					write.ScopeAcknowledgement = store.DeliveryPersonAllRoutes
				}
				var receipt *store.DeliveryPolicyReceipt
				if operation == "set" {
					write.Policy = store.DeliveryPolicy(args[1])
					receipt, err = client.SetDeliveryPolicy(cmd.Context(), write)
				} else {
					receipt, err = client.ClearDeliveryPolicy(cmd.Context(), write)
				}
				if err == nil {
					state, result = &receipt.After, receipt
				}
			}
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), result, json.Deterministic(true))
			}
			stored := "-"
			if state.StoredPolicy != nil {
				stored = string(*state.StoredPolicy)
			}
			source := map[string]string{
				"system_default": "Default",
				"person_default": "Person",
				"contact_method": "Address",
			}[state.InheritanceSource]
			if source == "" {
				source = state.InheritanceSource
			}
			writer := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			header := "PERSON UID\tENDPOINT\tREVISION\tSTORED POLICY\tEFFECTIVE POLICY\tSOURCE"
			row := fmt.Sprintf("%s\t%s\t%d\t%s\t%s\t%s",
				textutil.SanitizeTerminal(state.PersonUID), textutil.SanitizeTerminal(state.Endpoint),
				state.Revision, textutil.SanitizeTerminal(stored),
				textutil.SanitizeTerminal(string(state.EffectivePolicy)), textutil.SanitizeTerminal(source))
			reasonText := map[string]string{
				"detached_endpoint":         "Address no longer saved",
				"ambiguous_endpoint":        "Address shared by multiple people",
				"binding_changed":           "Address changed; approve again",
				"approval_predates_address": "Address added after approval",
			}[state.Reason]
			if reasonText == "" && state.Reason != "" && state.Reason != "draft_required" && state.Reason != "explicit_approval" && state.Reason != "explicit_person_default" {
				reasonText = state.Reason
			}
			if reasonText != "" {
				header += "\tREASON"
				row += "\t" + textutil.SanitizeTerminal(reasonText)
			}
			_, _ = fmt.Fprintln(writer, header)
			_, _ = fmt.Fprintln(writer, row)
			return writer.Flush()
		},
	}
	command.Flags().StringVar(&endpoint, "endpoint", "", "Saved email address; omit for the person default")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output as JSON")
	if operation != "read" {
		command.Long += "Writes return before/after states."
		command.Flags().Int64Var(&revision, "expected-revision", 0, "Revision from read-delivery-policy")
		command.Flags().StringVar(&reason, "reason", "", "Owner's reason for the change")
		command.Flags().BoolVar(&allRoutes, "person-all-routes", false, "Acknowledge approval of the person default across routes")
		_ = command.MarkFlagRequired("expected-revision")
		_ = command.MarkFlagRequired("reason")
	} else {
		command.Long += "Writes use the revision from read-delivery-policy."
	}
	return command
}
