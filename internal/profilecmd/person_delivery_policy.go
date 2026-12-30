package profilecmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func deliveryEndpointFlag(endpoint *string) func(string) error {
	return func(value string) error {
		if value == "" {
			return errors.New("give a saved email address or omit --endpoint for the person default")
		}
		*endpoint = value
		return nil
	}
}

func (r Runtime) DeliveryPolicy(operation string) *cobra.Command {
	var endpoint, reason string
	var revision int64
	var domain string
	var sourceID int64
	var allRoutes bool
	use := operation + "-delivery-policy (<person-uid> | --source-id N | --domain D)"
	if operation == "set" {
		use += " <policy>"
	}
	command := &cobra.Command{
		Use: use,
		Short: map[string]string{
			"read":  "Read a delivery policy",
			"set":   "Set a delivery policy",
			"clear": "Clear a delivery policy override",
		}[operation],
		Long: "Choose a canonical vcard_uid from 'person get', a source ID or an exact email domain.\nSaved addresses inherit domain rules. Read the source separately for account rules.\nOnly the owner can manage policies. Policies are draft_only, send_allowed and (for sources only) off.\n",
		Args: func(cmd *cobra.Command, args []string) error {
			n := 1
			if operation == "set" {
				n++
			}
			if sourceID != 0 || domain != "" {
				if cmd.Flags().Changed("endpoint") || cmd.Flags().Changed("person-all-routes") {
					return errors.New("--endpoint and --person-all-routes require a person UID")
				}
				n--
			}
			return cobra.ExactArgs(n)(cmd, args)
		},
	}
	personUID := func(args []string) string {
		if sourceID != 0 || domain != "" {
			return ""
		}
		return args[0]
	}
	if operation == "read" {
		clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*store.DeliveryPolicyState, error) {
			client, err := r.Open(cmd.Context())
			if err != nil {
				return nil, err
			}
			defer func() { _ = client.Close() }()
			return client.GetDeliveryPolicy(cmd.Context(), store.DeliveryPolicyQuery{PersonUID: personUID(args), Endpoint: endpoint, SourceID: sourceID, Domain: domain})
		}, clioutput.WriteCompactJSON, writeDeliveryPolicyState)
	} else {
		clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*store.DeliveryPolicyReceipt, error) {
			client, err := r.Open(cmd.Context())
			if err != nil {
				return nil, err
			}
			defer func() { _ = client.Close() }()
			write := store.DeliveryPolicyWrite{PersonUID: personUID(args), Endpoint: endpoint, SourceID: sourceID, Domain: domain, ExpectedRevision: revision, Reason: reason}
			if allRoutes {
				write.ScopeAcknowledgement = store.DeliveryPersonAllRoutes
			}
			if operation == "set" {
				write.Policy = store.DeliveryPolicy(args[len(args)-1])
				return client.SetDeliveryPolicy(cmd.Context(), write)
			}
			return client.ClearDeliveryPolicy(cmd.Context(), write)
		}, clioutput.WriteCompactJSON, func(w io.Writer, receipt *store.DeliveryPolicyReceipt) error {
			return writeDeliveryPolicyState(w, &receipt.After)
		})
	}
	command.Flags().Func("source-id", "One source account ID", func(value string) error {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 || sourceID != 0 || domain != "" {
			return errors.New("give one positive decimal source ID and no domain")
		}
		sourceID = id
		return nil
	})
	command.Flags().Func("domain", "Exact lowercase ASCII domain for saved email addresses (list each subdomain separately). msgvault has no email sender.", func(value string) error {
		if value == "" || domain != "" || sourceID != 0 {
			return errors.New("give one nonempty domain and no source ID")
		}
		domain = value
		return nil
	})
	command.Flags().Func("endpoint", "Saved email address; omit for the person default", deliveryEndpointFlag(&endpoint))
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

func writeDeliveryPolicyState(w io.Writer, state *store.DeliveryPolicyState) error {
	stored := "-"
	if state.StoredPolicy != nil {
		stored = string(*state.StoredPolicy)
	}
	source := map[string]string{
		"system_default":          "Default",
		"person_default":          "Person",
		"contact_method":          "Address",
		store.DeliveryScopeSource: "Account",
		"domain":                  "Domain",
	}[state.InheritanceSource]
	if source == "" {
		source = state.InheritanceSource
	}
	writer := textutil.NewTableWriter(w)
	targetHeader, target := "PERSON UID\tENDPOINT", textutil.SanitizeTerminal(state.PersonUID)+"\t"+textutil.SanitizeTerminal(state.Endpoint)
	switch {
	case state.SourceID != 0:
		targetHeader, target = "SOURCE", strconv.FormatInt(state.SourceID, 10)
	case state.PersonUID == "" && state.Domain != "":
		targetHeader, target = "DOMAIN", textutil.SanitizeTerminal(state.Domain)
	}
	header := targetHeader + "\tREVISION\tSTORED POLICY\tEFFECTIVE POLICY\tSOURCE"
	row := fmt.Sprintf("%s\t%d\t%s\t%s\t%s", target,
		state.Revision, textutil.SanitizeTerminal(stored),
		textutil.SanitizeTerminal(string(state.EffectivePolicy)), textutil.SanitizeTerminal(source))
	reasonText := map[string]string{
		"detached_endpoint":         "Address no longer saved",
		"ambiguous_endpoint":        "Address shared by multiple people",
		"binding_changed":           "Address changed; approve again",
		"approval_predates_address": "Address added after approval",
		"source_off":                "Account sending is off",
		"source_retired":            "Account was merged into another",
	}[state.Reason]
	if reasonText == "" && state.Reason != "" && state.Reason != "draft_required" && state.Reason != "explicit_approval" && state.Reason != "explicit_person_default" &&
		state.Reason != "explicit_domain_default" && state.Reason != "explicit_source_default" {
		reasonText = state.Reason
	}
	if reasonText == "" && state.SourceID != 0 && state.StoredPolicy == nil {
		reasonText = "No account rule, so comment replies and calendar guest notifications aren't blocked here"
	}
	if reasonText != "" {
		header += "\tREASON"
		row += "\t" + textutil.SanitizeTerminal(reasonText)
	}
	_, _ = fmt.Fprintln(writer, header)
	_, _ = fmt.Fprintln(writer, row)
	return writer.Flush()
}
