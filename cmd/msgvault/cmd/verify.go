package cmd

import "github.com/spf13/cobra"

var (
	verifySampleSize  int
	verifySkipDBCheck bool
	verifyJSON        bool
)

var verifyCmd = &cobra.Command{
	Use:   "verify <email>",
	Short: "Verify archive integrity against Gmail",
	Long: `Verify the local archive by comparing message counts with Gmail
and sampling messages to ensure raw MIME data is intact.

This command:
1. On SQLite: runs PRAGMA integrity_check on the database (unless --skip-db-check).
   On PostgreSQL: prints a notice that the in-engine check is skipped — use
   pg_amcheck out-of-band to validate the cluster.
2. Compares local message count with Gmail's reported total
3. Checks how many messages have raw MIME data stored
4. Samples random messages and verifies their raw MIME is nonempty and parses as MIME

Exits 1 if a sampled copy is missing, empty, or unreadable. Malformed MIME
alone does not change the exit status.

Examples:
  msgvault verify you@gmail.com
  msgvault verify you@gmail.com --sample 200
  msgvault verify you@gmail.com --skip-db-check
  msgvault verify you@gmail.com --json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runVerifyHTTP(cmd, args[0])
	},
}

func init() {
	verifyCmd.Flags().IntVar(&verifySampleSize, "sample", 100, "Number of messages to sample for MIME verification")
	verifyCmd.Flags().BoolVar(&verifySkipDBCheck, "skip-db-check", false, "Skip SQLite integrity check")
	verifyCmd.Flags().BoolVar(&verifyJSON, flagJSON, false, "Output as JSON")
	rootCmd.AddCommand(verifyCmd)
}
