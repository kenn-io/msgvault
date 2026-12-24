package cmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func newLinkBeeperCommand() *cobra.Command {
	var dryRun, undo, jsonOutput bool
	var batch int64
	var token string
	cmd := &cobra.Command{
		Use: "link-beeper", Short: "Review and link Beeper participants by network and stable provider ID", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			options := generated.BeeperGhostLinkOptions{DryRun: &dryRun, Undo: &undo}
			switch {
			case undo && batch <= 0:
				return usageErr(cmd, errors.New("--undo requires a positive --batch"))
			case !undo && cmd.Flags().Changed("batch"):
				return usageErr(cmd, errors.New("--batch requires --undo"))
			case (undo || dryRun) && cmd.Flags().Changed("review-token"):
				return usageErr(cmd, errors.New("--review-token applies only to a new batch"))
			case undo:
				options.BatchID = &batch
			case !dryRun && strings.TrimSpace(token) == "":
				return usageErr(cmd, errors.New("preview with --dry-run, then apply with --review-token"))
			case !dryRun:
				options.ReviewToken = &token
			}
			client, _, err := OpenHTTPStore(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			result, err := client.LinkBeeperGhostParticipants(cmd.Context(), options)
			if err != nil {
				return err
			}
			if jsonOutput {
				return writeIdentityMatchesJSON(cmd.OutOrStdout(), result)
			}
			return writeBeeperGhostLinks(cmd.OutOrStdout(), dryRun, undo, result)
		},
	}
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview changes without writing")
	cmd.Flags().StringVar(&token, "review-token", "", "Apply the batch shown by this preview")
	cmd.Flags().BoolVar(&undo, "undo", false, "Withdraw links and memberships still owned by a batch, and record a rejection for each withdrawn match. Later link-beeper runs won't re-propose those matches or reconnect the same participants through others. To restore one, review and accept it explicitly.")
	cmd.Flags().Int64Var(&batch, "batch", 0, "Batch ID to undo")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print the complete API response")
	return cmd
}

func writeBeeperGhostLinks(w io.Writer, dryRun, undo bool, r *generated.BeeperGhostLinkResult) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	clean := textutil.SanitizeTerminal
	if dryRun {
		if _, err := fmt.Fprintln(tw, "Dry run. No changes written."); err != nil {
			return fmt.Errorf("write Beeper dry run header: %w", err)
		}
	}
	for _, cluster := range r.Clusters {
		status := ""
		if cluster.Conflict != nil {
			status = " (skipped, " + clean(*cluster.Conflict) + ")"
		}
		if _, err := fmt.Fprintf(tw, "%s · %d participants%s\nPARTICIPANT\tNAME\tMESSAGES SENT\tSOURCES\tPERSON\tCOMPONENT\n",
			clean(cluster.Network), len(cluster.Participants), status); err != nil {
			return fmt.Errorf("write Beeper cluster header: %w", err)
		}
		for _, p := range cluster.Participants {
			person := "–"
			if p.PersonID > 0 {
				person = strconv.FormatInt(p.PersonID, 10)
			}
			name := "–"
			if p.Name != nil {
				name = strings.ReplaceAll(clean(*p.Name), "\t", " ")
			}
			if _, err := fmt.Fprintf(tw, "%d\t%s\t%d\t%v\t%s\t%d\n", p.ParticipantID, name, p.MessagesSent, p.SourceIds, person, p.ComponentID); err != nil {
				return fmt.Errorf("write Beeper participant row: %w", err)
			}
		}
	}
	for _, item := range r.Skipped {
		if _, err := fmt.Fprintf(tw, "Skipped %d %s\n", item.Count, strings.TrimSpace(clean(stringOrEmpty(item.Network))+" "+clean(item.Reason))); err != nil {
			return fmt.Errorf("write Beeper skip count: %w", err)
		}
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("flush Beeper link table: %w", err)
	}
	var err error
	switch {
	case undo && dryRun:
		_, err = fmt.Fprintf(w, "Batch %d · would remove %d links and %d memberships, leave %d links unchanged. Applying the undo would also record rejections for the withdrawn matches, so link-beeper would not re-propose them. Restoring one requires reviewing and accepting it explicitly.\n", r.BatchID, r.Links, r.Memberships, r.Kept)
	case undo:
		_, err = fmt.Fprintf(w, "Undid batch %d · removed %d links and %d memberships, left %d links unchanged. Recorded rejections for the withdrawn matches. link-beeper won't re-propose them. To restore one, review and accept it explicitly.\n", r.BatchID, r.Links, r.Memberships, r.Kept)
	case r.Links == 0:
		_, err = fmt.Fprintln(w, "No new links.")
	case dryRun:
		_, err = fmt.Fprintf(w, "Proposed %d links and %d memberships. Apply with --review-token %s\n", r.Links, r.Memberships, clean(stringOrEmpty(r.ReviewToken)))
	default:
		_, err = fmt.Fprintf(w, "Applied batch %d · %d links and %d memberships. Undo with --undo --batch %d\n", r.BatchID, r.Links, r.Memberships, r.BatchID)
	}
	if err == nil && !dryRun && r.IdentityRevision != nil && r.CacheState != nil {
		_, err = fmt.Fprintf(w, "Identity revision %d · cache %s\n", *r.IdentityRevision, clean(string(*r.CacheState)))
	}
	if err != nil {
		return fmt.Errorf("write Beeper link summary: %w", err)
	}
	return nil
}
