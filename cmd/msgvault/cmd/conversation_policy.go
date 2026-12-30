package cmd

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func newPolicyCmd(st *store.Store) *cobra.Command {
	cmd := &cobra.Command{Use: "policy", Short: "Show room tiers and overrides"}
	cmd.AddCommand(&cobra.Command{
		Use: "list", Short: "List rooms, effective tiers and overrides as JSON", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if st == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, nil)
			}
			return cliarchive.ListPolicies(cmd.Context(), st, cmd.OutOrStdout())
		},
	})
	for _, operation := range []string{"set", "reset"} {
		argCount := 2
		use := operation + " SOURCE_ID CONVERSATION_ID"
		if operation == "set" {
			argCount = 3
			use += " TIER"
		}
		cmd.AddCommand(&cobra.Command{Use: use, Short: operation + " an enforced override (full, cold, stub or skip)", Args: cobra.ExactArgs(argCount),
			RunE: func(cmd *cobra.Command, args []string) error {
				if st == nil {
					return runDaemonCLICommandHTTPFromCobra(cmd, args)
				}
				sourceID, err := strconv.ParseInt(args[0], 10, 64)
				if err != nil || sourceID <= 0 {
					return errors.New("SOURCE_ID must be a positive integer from policy list")
				}
				var tier conversationpolicy.Tier
				if operation == "set" {
					tier, err = conversationpolicy.ParseTier(args[2])
					if err != nil {
						return err
					}
				}
				finish, err := preparePolicyWrite(cmd.Context(), st)
				if err != nil {
					return err
				}
				defer finish()
				if err := st.SetConversationPolicyOverride(cmd.Context(), sourceID, args[1], tier); err != nil {
					return err
				}
				status := "Conversation override enforced; analytics rebuild scheduled when enabled."
				if cleanupErr := cleanupConversationPolicyRuntime(cmd.Context(), st); cleanupErr != nil {
					status += " Derived cleanup pending; the daemon retries each minute."
					loggerFromContext(cmd.Context()).Warn("conversation policy derived cleanup pending", "error", cleanupErr)
				}
				if _, err = fmt.Fprintln(cmd.OutOrStdout(), status); err != nil {
					return fmt.Errorf("write conversation policy result: %w", err)
				}
				return nil
			},
		})
	}
	return cmd
}

func init() { rootCmd.AddCommand(newPolicyCmd(nil)) }
