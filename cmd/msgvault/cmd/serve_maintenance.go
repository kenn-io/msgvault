package cmd

import (
	"context"
	"errors"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/dedupcmd"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/mediapurge"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
)

// The wire format is still argv. Bind it once to fresh options, without
// executing the process root, its startup hooks or its shared flag values.
func (a *storeAPIAdapter) maintenanceCommand(req api.CLIRunRequest, emit func(string, string) error) *cobra.Command {
	if len(req.Args) == 0 {
		return nil
	}
	repairs := repaircmd.Commands{
		Now:             time.Now,
		CheckIdentifier: refuseBlankSelector("identifier"),
		Local: func(cmd *cobra.Command) (repaircmd.Runtime, error) {
			return repaircmd.Runtime{Store: a.store, Config: invocationFromCommand(cmd).cfg, Logger: loggerFromContext(cmd.Context()), Refresh: refreshRequestCache, RebuildLocked: rebuildLockedCache}, nil
		},
	}
	manifests := deletioncmd.Runtime{ManifestConfig: deletionRuntime.ManifestConfig, UsageError: usageErr}
	switch req.Args[0] {
	case "repair-dates":
		return repairs.Dates()
	case "gc":
		return a.wrapRemoval(newGCCmd(a.store), emit)
	case removeAccountCommandName:
		cmd := newRemoveAccountCmd()
		cmd.RunE = removeAccountOperation{store: a.store, rebuild: rebuildLockedCache}.run
		return a.wrapRemoval(cmd, emit)
	case "deduplicate":
		var opts dedupcmd.Options
		cmd := newDeduplicateCmd(&opts)
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			if err := opts.ValidateChatFlags(); err != nil {
				return err
			}
			state := invocationFromCommand(cmd)
			return opts.RunLocal(cmd, a.store, state.cfg, state.logger)
		}
		return cmd
	case "deletion":
		parent := &cobra.Command{Use: "deletion"}
		parent.AddCommand(newDeletionMarkCommand(a.store), newMarkMissingCmd(a.store, req.Cwd))
		return parent
	case "delete-staged":
		return newDeleteStagedCommand(a, req.Env[deletioncmd.RemoteDeleteEnvVar] == "1")
	case "list-deletions":
		return manifests.List()
	case "show-deletion":
		return manifests.Show()
	case "cancel-deletion":
		return manifests.Cancel()
	case "policy":
		return newPolicyCmd(a.store)
	case mediapurge.CommandName:
		return a.wrapRemoval(mediapurge.Runtime{Open: func(ctx context.Context) (*store.Store, *config.Config, func(), error) {
			return a.store, invocationFromContext(ctx).cfg, func() {}, nil
		}}.Command(), emit)
	case "pack-attachments":
		return &cobra.Command{Use: "pack-attachments", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if a.attachmentMaintenance == nil {
				return errors.New("attachment maintenance is unavailable")
			}
			stats, err := a.attachmentMaintenance.Pack(cmd.Context(), 0)
			if err != nil {
				return err
			}
			writePackAttachmentsStats(cmd.OutOrStdout(), stats)
			return nil
		}}
	case "repair-attachment-roles":
		return repairs.AttachmentRoles()
	case "repair-labels":
		return repairs.Labels()
	case "repair-list-ids":
		return repairs.ListIDs()
	case "repair-senders":
		return repairs.Senders()
	case "repair-derived":
		return newRepairDerivedCmd(a)
	case "repair-identity":
		return newRepairIdentityCmd(a.store)
	case syncBeeperCommandName:
		flags := clirun.NewFlagSet()
		flags.SetInterspersed(false)
		if err := flags.Parse(req.Args[1:]); err == nil && flags.Arg(0) == "repair-merged" {
			parent := &cobra.Command{Use: syncBeeperCommandName}
			parent.AddCommand(newSyncBeeperRepairMergedCmd(a.store))
			return parent
		}
	}
	return nil
}

// Take the mutation lease only after Cobra has resolved confirmation and
// dry-run flags.
func (a *storeAPIAdapter) wrapRemoval(cmd *cobra.Command, emit func(string, string) error) *cobra.Command {
	remove := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Name() == mediapurge.CommandName || cmd.Name() == removeAccountCommandName {
			flags := cmd.Flags()
			dry, _ := flags.GetBool("dry-run")
			yes, _ := flags.GetBool("yes")
			confirmedFlag := mediapurge.ConfirmedFlag
			if cmd.Name() == removeAccountCommandName {
				confirmedFlag = removeAccountConfirmedFlag
			}
			confirmed, _ := flags.GetBool(confirmedFlag)
			if dry || (!yes && !confirmed) {
				return remove(cmd, args)
			}
		}
		return attachmentjobs.Remove(cmd.Context(), a.attachmentMaintenance, func(ctx context.Context) error {
			cmd.SetContext(ctx)
			return remove(cmd, args)
		}, func(message string) error {
			// A warning after the commit must not fail the removal.
			return emit(cliStreamStderr, message)
		})
	}
	return cmd
}
