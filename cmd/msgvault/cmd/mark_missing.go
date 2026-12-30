package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

func newMarkMissingCmd(st *store.Store, cwd string) *cobra.Command {
	var sourceID int64
	var dryRun, notmuch bool
	var maxFraction float64
	cmd := &cobra.Command{
		Use:   "mark-missing <message-ids-file>",
		Short: "Mark imported mail deleted when its Message-ID is no longer at the source",
		Long: `Compare a file-imported mail source (Maildir, mbox, EML, or Apple Mail) with a
complete listing of the Message-IDs the source still holds, one per line (angle
brackets and a notmuch "id:" prefix are accepted). Messages whose Message-ID is
absent are marked deleted at the source: search stops showing them, and
'msgvault gc' purges them later. A marked message whose Message-ID is listed
again is unmarked.

Messages without a usable Message-ID are skipped rather than marked. For a
listing from 'notmuch search', pass --notmuch to mark them too: notmuch lists
such a Maildir message under a hash, which this command works out as well.
Messages without a From, To, and Subject are always skipped, because notmuch
does not list them.

The listing must cover every folder and file ever imported into the source.
Import first, then make the listing, then run this command, so mail that
arrives in between is not marked.

The run refuses to mark more than --max-fraction of the source's live messages,
so a truncated listing cannot mark everything; a refused run changes nothing.
--max-fraction is above 0 and at most 1 (no limit). Use --dry-run to list every
message that would be marked. To clear a wrong mark before 'msgvault gc', use
'msgvault deletion mark --undo' or run again with a complete listing.`,
		Example: `  notmuch new
  notmuch search --exclude=false --output=messages '*' > present.txt
  msgvault deletion mark-missing present.txt --source-id 1 --notmuch --dry-run`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if st == nil {
				return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
			}
			if sourceID <= 0 {
				return errors.New("--source-id is required")
			}
			path := args[0]
			if !filepath.IsAbs(path) && cwd != "" {
				path = filepath.Join(cwd, path)
			}
			f, err := os.Open(path)
			if err != nil {
				// Report the caller's path, as opening from their working directory did.
				if pathErr, ok := errors.AsType[*os.PathError](err); ok {
					pathErr.Path = args[0]
				}
				return err
			}
			listed, err := importer.ReadMessageIDs(f, notmuch)
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("read %s: %w", args[0], err)
			}
			if len(listed.IDs) == 0 {
				return fmt.Errorf("%s lists no Message-IDs", args[0])
			}
			finish, err := preparePolicyWrite(cmd.Context(), st)
			if err != nil {
				return err
			}
			defer finish()
			changed, err := deletioncmd.MarkMissing(cmd.Context(), cmd.OutOrStdout(), st, sourceID, listed, maxFraction, dryRun)
			if changed {
				err = errors.Join(err, refreshMaintenanceCache(cmd.Context()))
			}
			return err
		},
	}
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "source to compare (see account list)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "list every message that would be marked, without changing anything")
	cmd.Flags().BoolVar(&notmuch, "notmuch", false, "the listing is from notmuch search; also mark messages without a usable Message-ID")
	cmd.Flags().Float64Var(&maxFraction, "max-fraction", 0.02, "refuse to mark more than this share of live messages (above 0, at most 1)")
	return cmd
}
