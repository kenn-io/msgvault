package cmd

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

// A script with an unset variable passes a blank filter. Run as if the filter
// were off, the command would change or upload everything.
func TestBlankFiltersAreRefused(t *testing.T) {
	home := t.TempDir()
	// "_" is a blank selector argument, refused under the name in blank.
	tests := []struct{ command, blank string }{
		{"deduplicate", "--account,--collection,--prefer"}, {"delete-staged", "--account"}, {"delete-staged _", "batch ID"},
		{"export-messages --start=2026-07-20T00:00:00Z --end=2026-07-21T00:00:00Z", "--source,--message-type"},
		{"backup restore _ --target=out", "snapshot ID"},
		{"sync", "--skip-folder"}, {"sync _", "account"}, {"sync-full _", "account"},
		{"sync-full", "--query,--after,--before,--skip-folder"},
		{"add-discord", "--guild"}, {"sync-discord", "--after"}, {"sync-discord _", "guild"}, {"backfill-discord-media _", "guild"},
		{"sync-slack _", "team ID"}, {"backfill-slack-media _", "team ID"},
		{"sync-telegram", "--account,--after"}, {"sync-matrix", "--account"},
		{"sync-calendar you@example.com", "--calendar,--after,--before,--min-access-role"},
		{"add-calendar you@example.com", "--calendars,--min-access-role"},
		{"sync-bland", "--after"}, {"sync-circleback", "--after"}, {"sync-granola", "--after"},
		{"sync-hex", "--after"}, {"sync-muesli", "--after"}, {"sync-notion-meetings", "--after"},
		{"sync-omi", "--after"}, {"sync-plaud", "--after"}, {"sync-pocket", "--after"},
		{"sync-twenty", "--after"}, {"sync-twilio", "--after"},
		{"import-gvoice dir", "--after,--before"}, {"import-imessage", "--after,--before"},
		{"import-whatsapp file --phone=+15550100", "--after,--before"},
		{"import-emlx", "--account,--identifier"}, {"import-emlx _ mail-dir", "identifier"},
		{"import-pst you@example.com file", "--skip-folder"},
		{"repair-identity _", "identifier"}, {"repair-labels _", "identifier"},
		{"agent setup", "--agent"}, {"skills install", "--agent,--dir"}, {"skills uninstall", "--agent,--dir"},
		{"person provider revoke name", "--fingerprint,--if-fingerprint"},
		{"person provider add name", "--source-until"}, {"person provider enroll-codex name", "--source-until"},
	}
	for _, test := range tests {
		for blank := range strings.SplitSeq(test.blank, ",") {
			t.Run(test.command+" "+blank, func(t *testing.T) {
				args := append([]string{"--home", home}, strings.Fields(test.command)...)
				if i := slices.Index(args, "_"); i >= 0 {
					args[i] = " "
				} else {
					args = append(args, blank+"=")
				}
				// Other tests can leave a shared command's flags marked as set.
				command, _, err := rootCmd.Find(args[2:])
				require.NoError(t, err)
				command.Flags().VisitAll(func(flag *pflag.Flag) { flag.Changed = false })
				err = executeRootForTest(t.Context(), strings.NewReader(""), io.Discard, io.Discard, args...)
				require.ErrorContains(t, err, "invalid "+blank+": blank value")
			})
		}
	}
}
