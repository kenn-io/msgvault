package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/subsetcopy"
)

func newCreateSubsetCmd() *cobra.Command {
	var (
		subsetOutput                string
		subsetRows                  int
		subsetIncludeIdentity       bool
		subsetIncludeAttributes     bool
		subsetIncludeProfiles       bool
		subsetIncludeVCardResources bool
	)

	createSubsetCmd := &cobra.Command{
		Use:   "create-subset",
		Short: "Create a smaller database from the archive",
		Long: `Create a new msgvault database containing a subset of the
most recent messages. Useful for testing, demos, or sharing.

The destination directory will contain a database-only msgvault.db with
the copied records and attachment metadata. Referenced attachment and
thumbnail files remain in the source home; the command reports how many
distinct files were omitted.
Use a full backup or the original home when the recipient needs the
attachment bytes.
The database can be used directly:

  MSGVAULT_HOME=/path/to/subset msgvault tui`,
	}

	createSubsetCmd.Flags().StringVarP(
		&subsetOutput, "output", "o", "",
		"destination directory (msgvault.db created inside)",
	)
	createSubsetCmd.Flags().IntVar(
		&subsetRows, "rows", 0,
		"number of most recent messages to copy",
	)
	createSubsetCmd.Flags().BoolVar(
		&subsetIncludeIdentity, "include-identity", false,
		"copy full identity clusters for included participants; exposes "+
			"identifiers (emails, phone numbers) of "+
			"linked identities that have no messages in the subset",
	)
	createSubsetCmd.Flags().BoolVar(
		&subsetIncludeAttributes, "include-attributes", false,
		"copy person and organization attribute definitions and all current/history values; may expose sensitive values and provenance metadata",
	)
	createSubsetCmd.Flags().BoolVar(
		&subsetIncludeProfiles, "include-profiles", false,
		"copy profile details, history, media, contacts, relationships, jobs, linked organizations and their profiles, contacts, and media, and where each value came from; may expose sensitive personal data",
	)
	createSubsetCmd.Flags().BoolVar(
		&subsetIncludeVCardResources, "include-vcard-resources", false,
		"copy included people's complete native vCard bodies and retired-UID aliases; requires --include-profiles; a body is opaque and may carry custom properties and RELATED entries naming people outside the subset",
	)
	_ = createSubsetCmd.MarkFlagRequired("output")
	_ = createSubsetCmd.MarkFlagRequired("rows")

	createSubsetCmd.RunE = func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		if sourceRequestFrom(cmd) == nil {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}

		if subsetRows <= 0 {
			return usageErr(cmd, errors.New("--rows must be a positive integer"))
		}
		if subsetIncludeVCardResources && !subsetIncludeProfiles {
			return usageErr(cmd, errors.New(
				"--include-vcard-resources requires --include-profiles"))
		}

		// store.CopySubset uses ATTACH DATABASE + SQLite-only file-stat
		// semantics; refuse early on a PG DSN to mirror the equivalent
		// guard in backupDatabase (cmd/msgvault/cmd/deduplicate.go).
		if store.IsPostgresURL(cfg.DatabaseDSN()) {
			return errors.New("create-subset is SQLite-only (uses ATTACH DATABASE); not supported with PostgreSQL stores")
		}
		srcDBPath, err := cfg.DatabasePath()
		if err != nil {
			return err
		}
		if _, err := os.Stat(srcDBPath); os.IsNotExist(err) {
			return fmt.Errorf(
				"source database not found: %s\n"+
					"Run 'msgvault init-db' and sync first",
				srcDBPath,
			)
		}

		dstDir, err := filepath.Abs(importcmd.CallerPath(sourceRequestFrom(cmd).cwd, subsetOutput))
		if err != nil {
			return fmt.Errorf("resolve output path: %w", err)
		}

		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"Copying %d messages from %s...\n", subsetRows, srcDBPath,
		)
		if subsetIncludeAttributes {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
				"WARNING: --include-attributes copies every included person's and referenced organization's current and historical attribute values, including sensitive content, provenance references, and actor metadata.")
		}
		if subsetIncludeProfiles {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
				"WARNING: --include-profiles copies each person's profile details, history, media, contacts, relationships, jobs, and linked organizations' profiles, contacts, and media. It also copies where values came from.")
		}
		if subsetIncludeVCardResources {
			warning := "WARNING: --include-vcard-resources copies every included person's complete native vCard bodies and retired-UID aliases. A body is copied whole and stays opaque, so it may carry custom properties and RELATED entries naming people outside the subset."
			if subsetIncludeAttributes {
				warning += " Complete merge packets are also copied when their dependency closure is present; packets retain immutable merge-time values even after later redaction."
			} else {
				warning += " Merge packets require --include-attributes and will be reported as omitted."
			}
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), warning)
		}

		result, err := store.CopySubsetWithOptions(cmd.Context(), srcDBPath, dstDir, subsetRows,
			subsetcopy.Options{
				IncludeIdentity:       subsetIncludeIdentity,
				IncludeAttributes:     subsetIncludeAttributes,
				IncludeProfiles:       subsetIncludeProfiles,
				IncludeVCardResources: subsetIncludeVCardResources,
			})
		if err != nil {
			return fmt.Errorf("create subset: %w", err)
		}

		if result.FTSError != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "warning: FTS index population failed: %v\n", result.FTSError)
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"Created subset (%s)\n", result.Elapsed.Round(time.Millisecond),
		)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Sources:       %d\n", result.Sources)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Messages:      %d\n", result.Messages)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Conversations: %d\n", result.Conversations)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Participants:  %d\n", result.Participants)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Labels:        %d\n", result.Labels)
		if subsetIncludeProfiles {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Organizations: %d\n", result.Organizations)
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Employments:   %d\n", result.Employments)
		}
		if result.PersonMergePackets > 0 || result.OmittedPersonMergePackets > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Merge packets: %d copied, %d omitted\n",
				result.PersonMergePackets, result.OmittedPersonMergePackets)
		}
		writeAttachmentOmissionSummary(cmd.OutOrStdout(), cmd.ErrOrStderr(), result.OmittedAttachmentFiles)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Database size: %s\n", clioutput.FormatSize(result.DBSize))

		if int64(subsetRows) > result.Messages {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Note: requested %d messages but source only had %d\n",
				subsetRows, result.Messages,
			)
		}

		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"\nTo use: MSGVAULT_HOME=%s msgvault tui\n", dstDir,
		)

		return nil
	}

	return createSubsetCmd
}
func init() { rootCmd.AddCommand(newCreateSubsetCmd()) }
func writeAttachmentOmissionSummary(stdout, stderr io.Writer, count int64) {
	if count <= 0 {
		return
	}
	_, _ = fmt.Fprintf(stdout, "Attachment files omitted: %d\n", count)
	_, _ = fmt.Fprintf(stderr,
		"WARNING: %d attachment file(s), including thumbnails, referenced by the subset were not copied. The attachment rows were copied, but `msgvault export attachments` may fail for missing files until they are supplied.\n",
		count,
	)
}
