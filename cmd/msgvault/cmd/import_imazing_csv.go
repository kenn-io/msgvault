package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

var resolveLocalTimezone = ResolveLocalTimezone

// ResolveLocalTimezone returns a concrete IANA timezone for offset-free CSV
// timestamps on Unix hosts, where TZ, /etc/localtime, or /etc/timezone name
// the local zone. Go's opaque "Local" label is not stable enough to persist.
// Windows exposes no dependable IANA name for the system timezone, so it
// refuses there and callers must require an explicit --timezone instead.
func ResolveLocalTimezone() (string, error) {
	if runtime.GOOS == "windows" {
		return "", errors.New("the Windows system timezone has no dependable IANA name")
	}
	candidates := []string{strings.TrimPrefix(strings.TrimSpace(os.Getenv("TZ")), ":")}
	if time.Local != nil {
		candidates = append(candidates, time.Local.String())
	}
	if target, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if _, zone, ok := strings.Cut(filepath.ToSlash(target), "/zoneinfo/"); ok {
			candidates = append(candidates, zone)
		}
	}
	if data, err := os.ReadFile("/etc/timezone"); err == nil {
		candidates = append(candidates, strings.TrimSpace(string(data)))
	}
	for _, candidate := range candidates {
		if candidate == "" || candidate == "Local" || filepath.IsAbs(candidate) {
			continue
		}
		if _, err := time.LoadLocation(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("local timezone has no concrete IANA name")
}

func newImportIMazingCSVCmd(run importRunner) *cobra.Command {
	var opts importcmd.IMazingCSVOptions
	command := &cobra.Command{
		Use:   "import-imazing-csv <export-dir>",
		Short: "Import Messages CSV exports created by iMazing",
		Long: `Import iMessage and SMS history from an iMazing Messages CSV export.

The input can be the export root containing csv/ and attachments/, the csv/
directory itself, or one chat folder that holds a CSV file with its attachments
beside it. Run the command once per chat folder. --me identifies your phone
number or email address. Offset-free message dates use --timezone. On Unix, an
omitted --timezone resolves the local IANA zone; Windows has no dependable local
IANA zone, so --timezone is required there.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Import.Timezone == "" {
				zone, err := resolveLocalTimezone()
				if err != nil {
					return fmt.Errorf("resolve local timezone; pass --timezone with an IANA name: %w", err)
				}
				opts.Import.Timezone = zone
				if err := cmd.Flags().Set("timezone", zone); err != nil {
					return fmt.Errorf("forward resolved timezone: %w", err)
				}
			}
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.IMazingCSV(ctx, opts) })
		},
	}
	command.Flags().BoolVar(&opts.Import.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	command.Flags().StringVar(&opts.Import.Owner, "me", "", "your phone number or email address")
	command.Flags().StringVar(&opts.Import.ContactsPath, "contacts", "", "vCard file used to fill empty participant names")
	command.Flags().StringVar(&opts.Import.Timezone, "timezone", "",
		"IANA timezone for dates without an offset (required on Windows)")
	_ = command.MarkFlagRequired("me")
	return command
}

func init() {
	rootCmd.AddCommand(newImportIMazingCSVCmd(forwardImport))
}
