package cmd

import (
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/provenance"
	"go.kenn.io/msgvault/internal/update"
)

// unstamped is the value of a Commit or BuildDate the build did not set.
const unstamped = "unknown"

// Version information - set via ldflags at build time.
var (
	Version = "dev"
	// Commit is the full source commit hash.
	Commit = unstamped
	// BuildDate is when the binary was built, in RFC 3339.
	BuildDate = unstamped
	// Distribution names who distributes this binary. Source builds leave it
	// empty and official direct downloads set "kenn"; both replace themselves
	// with `msgvault update`. Any other value, such as "homebrew", names the
	// package manager that owns the binary.
	Distribution = ""
)

// sourceArchive holds "$Format:%H %cI$". The export-subst attribute in
// .gitattributes makes `git archive`, and so GitHub's tag tarballs, replace it
// with the full commit hash and its committer time. A build from such an
// archive has no .git directory, so this is how it learns its commit. A Git
// checkout keeps the placeholder. Only use placeholders that stay the same for
// a commit: one such as %d changes the tarball, and with it the checksum that
// package managers pin, whenever a new ref points at the commit.
//
//go:embed source_archive.txt
var sourceArchive string

// sourceTime is the committer time of Commit, known when the binary was built
// from a source archive of that commit. It is not the build time.
var sourceTime time.Time

func init() {
	commit, committed, ok := parseSourceArchive(sourceArchive)
	if !ok {
		return
	}
	if Commit == "" || Commit == unstamped {
		Commit = commit
	}
	if strings.EqualFold(Commit, commit) {
		sourceTime = committed
	}
}

// parseSourceArchive reads an expanded sourceArchive. It reports false for the
// unexpanded placeholder.
func parseSourceArchive(s string) (commit string, committed time.Time, ok bool) {
	fields := strings.Fields(s)
	if len(fields) != 2 || (len(fields[0]) != 40 && len(fields[0]) != 64) {
		return "", time.Time{}, false
	}
	if _, err := hex.DecodeString(fields[0]); err != nil {
		return "", time.Time{}, false
	}
	committed, err := time.Parse(time.RFC3339, fields[1])
	if err != nil {
		return "", time.Time{}, false
	}
	return fields[0], committed.UTC(), true
}

// provenanceRecord returns the stamps in the shared version --json record.
// Unknown stamps are omitted.
func provenanceRecord() (provenance.Info, error) {
	info := provenance.Info{
		SchemaVersion: provenance.SchemaVersion,
		Version:       Version,
		SourceTime:    sourceTime,
		Distribution:  Distribution,
	}
	if Commit != unstamped {
		info.Commit = Commit
	}
	if BuildDate != "" && BuildDate != unstamped {
		built, err := time.Parse(time.RFC3339, BuildDate)
		if err != nil {
			return provenance.Info{}, fmt.Errorf("build date stamp %q is not RFC 3339: %w", BuildDate, err)
		}
		info.BuildTime = built
	}
	return info, nil
}

func newVersionCommand() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Long: `Print version, commit, build date, and platform information.
With --json, print only the build provenance record: schema_version, version,
commit, build_time, source_time, and distribution. Unknown fields are omitted.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if jsonOutput {
				info, err := provenanceRecord()
				if err != nil {
					return err
				}
				record, err := json.Marshal(info)
				if err != nil {
					return fmt.Errorf("encode version record: %w", err)
				}
				if _, err := out.Write(append(record, '\n')); err != nil {
					return fmt.Errorf("print version record: %w", err)
				}
				return nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "msgvault %s\n", Version)
			fmt.Fprintf(&b, "  commit:  %s\n", Commit)
			fmt.Fprintf(&b, "  built:   %s\n", BuildDate)
			if !sourceTime.IsZero() {
				fmt.Fprintf(&b, "  source:  %s\n", sourceTime.Format(time.RFC3339))
			}
			fmt.Fprintf(&b, "  go:      %s\n", runtime.Version())
			fmt.Fprintf(&b, "  os/arch: %s/%s\n", runtime.GOOS, runtime.GOARCH)
			if !update.SelfUpdating(Distribution) {
				fmt.Fprintf(&b, "  package: %s\n", Distribution)
			}
			if _, err := fmt.Fprint(out, b.String()); err != nil {
				return fmt.Errorf("print version: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print the build provenance record as JSON")
	return cmd
}

func init() {
	rootCmd.AddCommand(newVersionCommand())
}
