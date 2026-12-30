package deletioncmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/textutil"
)

// Runtime connects the deletion commands to the CLI's configuration and daemon runner.
type Runtime struct {
	Open           func(context.Context, daemonanalytics.Intent) (*daemonclient.Client, error)
	ManifestConfig func(*cobra.Command) (string, *slog.Logger, error)
	RunDaemon      func(*cobra.Command, []string) error
	UsageError     func(*cobra.Command, error) error
}

func openManager(dataDir string, logger *slog.Logger) (*deletion.Manager, error) {
	manager, err := deletion.NewManagerWithLogger(filepath.Join(dataDir, "deletions"), logger)
	if err != nil {
		return nil, fmt.Errorf("create manager: %w", err)
	}
	return manager, nil
}

func (r Runtime) List() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list-deletions",
		Short: "List pending and recent deletion batches",
		Long: `List all deletion batches across all statuses.

Shows pending, in-progress, completed, and failed deletion batches
with their ID, status, message count, and creation date. Use --json for
full, untruncated batch IDs suitable for show-deletion and delete-staged.`,
		Args: cobra.NoArgs,
	}
	clioutput.BindResult(cmd, func(cmd *cobra.Command, _ []string) (deletionBatches, error) {
		dataDir, logger, err := r.ManifestConfig(cmd)
		if err != nil {
			return deletionBatches{}, err
		}
		manager, err := openManager(dataDir, logger)
		if err != nil {
			return deletionBatches{}, err
		}
		return listBatches(manager)
	}, writeDeletionsJSON, writeDeletionsTable)
	cmd.Flags().Lookup("json").Usage = "Output as JSON with full batch IDs"
	if r.RunDaemon != nil {
		clioutput.RunFirst(cmd, func(cmd *cobra.Command, args []string) (bool, error) {
			if _, _, err := r.ManifestConfig(cmd); err != nil {
				return false, err
			}
			return true, r.RunDaemon(cmd, args)
		})
	}
	return cmd
}

// deletionBatches holds every deletion batch, grouped by status.
type deletionBatches struct {
	pending, inProgress, completed, failed, cancelled []*deletion.Manifest
}

func listBatches(mgr *deletion.Manager) (deletionBatches, error) {
	pending, err := mgr.ListPending()
	if err != nil {
		return deletionBatches{}, fmt.Errorf("list pending deletions: %w", err)
	}
	inProgress, err := mgr.ListInProgress()
	if err != nil {
		return deletionBatches{}, fmt.Errorf("list in-progress deletions: %w", err)
	}
	completed, err := mgr.ListCompleted()
	if err != nil {
		return deletionBatches{}, fmt.Errorf("list completed deletions: %w", err)
	}
	failed, err := mgr.ListFailed()
	if err != nil {
		return deletionBatches{}, fmt.Errorf("list failed deletions: %w", err)
	}
	cancelled, err := mgr.ListCancelled()
	if err != nil {
		return deletionBatches{}, fmt.Errorf("list cancelled deletions: %w", err)
	}

	return deletionBatches{pending: pending, inProgress: inProgress, completed: completed, failed: failed, cancelled: cancelled}, nil
}

func writeDeletionsTable(w io.Writer, batches deletionBatches) error {
	if len(batches.pending) == 0 && len(batches.inProgress) == 0 && len(batches.completed) == 0 && len(batches.failed) == 0 && len(batches.cancelled) == 0 {
		_, _ = fmt.Fprintln(w, "No deletion batches found.")
		_, _ = fmt.Fprintln(w, "\nTo stage messages for deletion, use the TUI or create a manifest manually.")
		return nil
	}

	printManifestTable := func(status string, manifests []*deletion.Manifest) {
		if len(manifests) == 0 {
			return
		}
		_, _ = fmt.Fprintf(w, "\n%s:\n", status)
		// Batch IDs are the key users feed to show-deletion/delete-staged,
		// so never truncate them; the table writer keeps the columns aligned even
		// when IDs vary in length.
		tw := textutil.NewTableWriter(w)
		_, _ = fmt.Fprintln(tw, "  ID\tStatus\tMessages\tCreated")
		_, _ = fmt.Fprintln(tw, "  --\t------\t--------\t-------")
		for _, m := range manifests {
			_, _ = fmt.Fprintf(tw, "  %s\t%s\t%d\t%s\n",
				m.ID,
				m.StatusLabel(),
				len(m.GmailIDs),
				m.CreatedAt.Format("2006-01-02 15:04"),
			)
		}
		_ = tw.Flush()
	}

	printManifestTable("Pending", batches.pending)
	printManifestTable("In Progress", batches.inProgress)
	printManifestTable("Completed (recent)", limitManifests(batches.completed, 10))
	printManifestTable("Failed", batches.failed)
	printManifestTable("Cancelled (recent)", limitManifests(batches.cancelled, 10))

	return nil
}

// writeDeletionsJSON emits every deletion batch as a JSON array with full
// (untruncated) IDs so the output can be fed directly to show-deletion or
// delete-staged. Unlike the table view it is not limited to recent batches.
func writeDeletionsJSON(w io.Writer, batches deletionBatches) error {
	groups := [][]*deletion.Manifest{batches.pending, batches.inProgress, batches.completed, batches.failed, batches.cancelled}
	out := make([]map[string]any, 0)
	for _, manifests := range groups {
		for _, m := range manifests {
			row := map[string]any{
				"id":            m.ID,
				"status":        m.Status,
				"message_count": len(m.GmailIDs),
				"description":   m.Description,
				"account":       m.Filters.Account,
				"created_at":    m.CreatedAt.Format(time.RFC3339),
			}
			if m.Retryable() {
				row["succeeded"] = m.Execution.Succeeded
				row["failed"] = m.Execution.Failed
			}
			out = append(out, row)
		}
	}
	return clioutput.WriteIndentedJSON(w, out)
}

func (r Runtime) Show() *cobra.Command {
	return &cobra.Command{
		Use:   "show-deletion <batch-id>",
		Short: "Show details of a deletion batch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dataDir, logger, err := r.ManifestConfig(cmd)
			if err != nil {
				return err
			}
			batchID := strings.TrimSpace(args[0])
			if batchID == "" {
				return errors.New("batch ID is required")
			}
			if r.RunDaemon != nil {
				return r.RunDaemon(cmd, args)
			}

			manager, err := openManager(dataDir, logger)
			if err != nil {
				return err
			}

			manifest, _, err := manager.GetManifest(batchID)
			if err != nil {
				return fmt.Errorf("get manifest: %w", err)
			}

			_, _ = fmt.Fprint(cmd.OutOrStdout(), manifest.FormatSummary())
			return nil
		},
	}
}

func (r Runtime) Cancel() *cobra.Command {
	var cancelAll bool
	cmd := &cobra.Command{
		Use:   "cancel-deletion [batch-id]",
		Short: "Cancel pending, in-progress, or failed deletion batches",
		Long: `Cancel deletion batches by ID, or use --all to cancel all pending, in-progress, and failed batches.
Messages already deleted at the source stay deleted.

Examples:
  msgvault cancel-deletion 20260202-195132-Senders-wingide-user
  msgvault cancel-deletion --all`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dataDir, logger, err := r.ManifestConfig(cmd)
			if err != nil {
				return err
			}
			if cancelAll && len(args) > 0 {
				return r.UsageError(cmd, errors.New("cannot use --all with a batch ID argument"))
			}
			if r.RunDaemon != nil {
				return r.RunDaemon(cmd, args)
			}

			manager, err := openManager(dataDir, logger)
			if err != nil {
				return err
			}

			return r.cancelBatches(cmd, manager, args, cancelAll)
		},
	}
	cmd.Flags().BoolVar(&cancelAll, "all", false, "Cancel all pending, in-progress, and failed batches")
	return cmd
}

func (r Runtime) cancelBatches(cmd *cobra.Command, manager *deletion.Manager, args []string, cancelAll bool) error {
	if cancelAll {
		count := 0
		var listErrors []error
		for _, listFn := range []func() ([]*deletion.Manifest, error){
			manager.ListPending, manager.ListInProgress, manager.ListFailed,
		} {
			manifests, err := listFn()
			if err != nil {
				listErrors = append(listErrors, err)
				continue
			}
			for _, m := range manifests {
				if err := manager.CancelManifest(m.ID); err != nil {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Failed to cancel %s: %v\n", m.ID, err)
				} else {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Cancelled: %s\n", m.ID)
					count++
				}
			}
		}
		if len(listErrors) > 0 {
			for _, e := range listErrors {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: failed to list batches: %v\n", e)
			}
		}
		if count == 0 {
			if len(listErrors) > 0 {
				return errors.New("could not list batches to cancel")
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No pending, in-progress, or failed batches to cancel.")
		} else {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Cancelled %d batch(es).\n", count)
		}
		return nil
	}

	if len(args) == 0 {
		// List available batches to help the user
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No batch ID specified. Available batches:")
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		found := false
		for _, item := range []struct {
			label  string
			listFn func() ([]*deletion.Manifest, error)
		}{
			{"Pending", manager.ListPending},
			{"In Progress", manager.ListInProgress},
			{"Failed", manager.ListFailed},
		} {
			manifests, err := item.listFn()
			if err != nil || len(manifests) == 0 {
				continue
			}
			for _, m := range manifests {
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  [%s] %s (%d messages)\n", item.label, m.ID, len(m.GmailIDs))
				found = true
			}
		}
		if !found {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "  (none)")
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		return r.UsageError(cmd, errors.New("provide a batch ID or use --all"))
	}

	batchID := args[0]
	if err := manager.CancelManifest(batchID); err != nil {
		return fmt.Errorf("cancel manifest: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Cancelled deletion batch: %s\n", batchID)
	return nil
}

func limitManifests(manifests []*deletion.Manifest, maxN int) []*deletion.Manifest {
	if len(manifests) <= maxN {
		return manifests
	}
	return manifests[:maxN]
}
