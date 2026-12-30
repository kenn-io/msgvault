package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/store"
)

func newRepairIdentityCmd(st *store.Store) *cobra.Command {
	var repairIdentityType string
	cmd := &cobra.Command{
		Use:     "repair-identity [identifier]",
		PreRunE: refuseBlankSelector("identifier"),
		Short:   "Confirm account identities and recompute is_from_me",
		Long: `Confirm each account's own address as its identity and recompute the
is_from_me attribution on messages already in the archive.

Provider syncs (e.g. Gmail via a service account) can create a source without
confirming its own address as an account identity. When that happens, no
message is attributed to the account owner: is_from_me stays 0 for everything,
so "what did this person send" cannot be answered. This command adds the
account's own address as a confirmed identity, which in the same transaction
retro-attributes matching earlier messages (those the account sent) as
is_from_me = 1.

It is idempotent and safe: a source is skipped when its account address is
already confirmed, and only plain, valid email addresses are touched. Other
confirmed aliases do not suppress repair of the account address.
Other email account types with an unconfirmed account address are listed with
a --type repair hint. If you supplied an identifier, reuse it.
Activity and contacts update at the daemon's next refresh, or now with msgvault activity build.

Examples:
  msgvault repair-identity                       # all Gmail accounts missing an identity
  msgvault repair-identity you@example.com       # one account
  msgvault repair-identity --type imap`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if st == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			finish, err := preparePolicyWrite(cmd.Context(), st)
			if err != nil {
				return err
			}
			defer finish()
			only := ""
			if len(args) == 1 {
				only = strings.TrimSpace(args[0])
			}
			repaired, rerr := repaircmd.RepairIdentities(cmd.Context(), st, repairIdentityType, only, cmd.OutOrStdout())
			cacheErr := refreshMaintenanceCache(cmd.Context())
			if rerr != nil {
				return errors.Join(rerr, cacheErr)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Repaired %d source(s).\n", repaired)
			return cacheErr
		},
	}
	cmd.Flags().StringVar(&repairIdentityType, "type", "gmail", "source type to repair")
	return cmd
}

func init() {
	rootCmd.AddCommand(newRepairIdentityCmd(nil))
}
