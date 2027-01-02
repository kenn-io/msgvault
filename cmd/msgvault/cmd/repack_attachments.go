package cmd

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"

	"go.kenn.io/kit/packstore"
)

var repackAttachmentsCmd = &cobra.Command{
	Use:   "repack-attachments",
	Short: "Reclaim dead bytes from sparse attachment packs",
	Long: `Reclaim dead bytes from sparse immutable attachment pack files.

This command always runs in the msgvault daemon so it can atomically swap live
blob mappings and retire the daemon's shared pack readers before deleting old
files. It is safe to retry after interruption or a Windows file-sharing error.`,
	Args: cobra.NoArgs,
	RunE: runDaemonCLICommandHTTPFromCobra,
}

func writeRepackAttachmentsStats(out io.Writer, stats packstore.RepackStats, remaining attachmentjobs.DeadPackSummary) {
	_, _ = fmt.Fprintf(out,
		"Repacked %d blob(s) (%s) from %d pack(s) into %d pack(s); removed %d old pack(s).\n",
		stats.BlobsRepacked, clioutput.FormatSize(stats.BytesRepacked), stats.PacksRewritten,
		stats.PacksSealed, stats.PacksRemoved)
	if stats.MappingsPruned > 0 {
		_, _ = fmt.Fprintf(out, "Pruned %d stale packed blob mapping(s).\n", stats.MappingsPruned)
	}
	if stats.PacksDeferredOversized > 0 {
		_, _ = fmt.Fprintf(out,
			"Deferred %d oversized pack(s); they remain authoritative for a future maintenance run.\n",
			stats.PacksDeferredOversized)
	}
	if stats.BudgetExhausted {
		_, _ = fmt.Fprintln(out, "Repack byte budget reached; another run will continue with remaining sparse packs.")
	}
	if remaining.MajorityLivePacks > 0 {
		_, _ = fmt.Fprintf(out,
			"Left %d shared pack(s) with %d dead blob(s) (%s) because at least half of their entries are still live; stop the daemon and run `msgvault unpack-attachments` followed by `msgvault pack-attachments` to purge dead bytes from shared packs.\n",
			remaining.MajorityLivePacks, remaining.MajorityLiveDeadEntries, clioutput.FormatSize(remaining.MajorityLiveDeadBytes))
	}
	if remaining.EmptyPacks+remaining.SparsePacks > 0 && stats.PacksDeferredOversized == 0 && !stats.BudgetExhausted {
		_, _ = fmt.Fprintf(out,
			"Left %d sparse pack(s) with %d dead blob(s) (%s) awaiting another repack pass.\n",
			remaining.EmptyPacks+remaining.SparsePacks,
			remaining.EmptyDeadEntries+remaining.SparseDeadEntries,
			clioutput.FormatSize(remaining.EmptyDeadBytes+remaining.SparseDeadBytes))
	}
}

func init() {
	rootCmd.AddCommand(repackAttachmentsCmd)
}
