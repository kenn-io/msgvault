package cmd

import (
	"io"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A script with an unset variable passes a blank filter. Run as if the filter
// were off, the command would read or change everything.
func TestBlankFiltersAreRefused(t *testing.T) {
	home := t.TempDir()
	tests := []struct {
		args  []string
		blank []string
	}{
		{[]string{"deduplicate"}, []string{"account", "collection"}},
		{[]string{"delete-staged"}, []string{"account"}},
		{[]string{"search", "term"}, []string{"account", "collection", "message-type", "sort"}},
		{[]string{"stats"}, []string{"account", "collection"}},
		{[]string{"identity", "list"}, []string{"account", "collection"}},
		{[]string{"list-senders"}, []string{"after", "before"}},
		{[]string{"list-domains"}, []string{"after", "before"}},
		{[]string{"list-labels"}, []string{"after", "before"}},
		{[]string{"logs"}, []string{"run-id", "level", "grep"}},
		{[]string{"meetings", "actions"}, []string{"after", "before", "domain", "assignee", "status", "query", "cursor"}},
		{[]string{"meetings", "metrics"}, []string{"after", "before", "domain"}},
		{[]string{"multimodal", "search", "term"}, []string{"after", "before", "direction", "filename", "mime-prefix", "cursor"}},
		{[]string{"media", "search", "term"}, []string{"direction"}},
		{[]string{"person", "files", "1"}, []string{"after", "before", "direction", "filename", "mime-family", "query", "cursor"}},
		{[]string{"person", "directory"}, []string{"address", "cadence", "category", "contact-state", "last-contact-after", "last-contact-before", "organization", "query", "sort", "cursor"}},
		{[]string{"organization", "list"}, []string{"query"}},
		{[]string{"organization", "attribute", "list", "1"}, []string{"definition"}},
		{[]string{"attribute-definition", "list"}, []string{"object-type"}},
		{[]string{"person", "attributes", "list", "1"}, []string{"slug"}},
		{[]string{"person", "relationship", "reviews"}, []string{"status"}},
		{[]string{"person", "facts", "evidence", "1"}, []string{"target"}},
		{[]string{"person", "facts", "claims", "1"}, []string{"target"}},
		{[]string{"person", "facts", "decisions", "1"}, []string{"target"}},
		{[]string{"person", "facts", "evidence-status", "1"}, []string{"evidence-key"}},
		{[]string{"timeline"}, []string{"date", "from", "to", "with", "around"}},
		{[]string{"export-eml", "1"}, []string{"account"}},
		{[]string{"export-messages", "--start=2026-07-20T00:00:00Z", "--end=2026-07-21T00:00:00Z"}, []string{"source", "message-type"}},
		{[]string{"doctor", "fts"}, []string{"cursor"}},
		{[]string{"repair-identity"}, []string{"type"}},
		{[]string{"sync"}, []string{"folder", "skip-folder"}},
		{[]string{"sync-full"}, []string{"query", "after", "before", "folder", "skip-folder"}},
		{[]string{"sync-discord"}, []string{"after"}},
		{[]string{"sync-calendar", "you@example.com"}, []string{"calendar", "after", "before", "min-access-role"}},
		{[]string{"add-calendar", "you@example.com"}, []string{"calendars", "min-access-role"}},
		{[]string{"add-discord"}, []string{"guild"}},
		{[]string{"sync-chatwoot"}, []string{"inbox"}},
		{[]string{"sync-matrix"}, []string{"account"}},
		{[]string{"sync-telegram"}, []string{"account", "after"}},
		{[]string{"sync-bland"}, []string{"after"}},
		{[]string{"sync-circleback"}, []string{"after"}},
		{[]string{"sync-granola"}, []string{"after"}},
		{[]string{"sync-hex"}, []string{"after"}},
		{[]string{"sync-muesli"}, []string{"after"}},
		{[]string{"sync-notion-meetings"}, []string{"after"}},
		{[]string{"sync-omi"}, []string{"after"}},
		{[]string{"sync-plaud"}, []string{"after"}},
		{[]string{"sync-pocket"}, []string{"after"}},
		{[]string{"sync-twenty"}, []string{"after"}},
		{[]string{"sync-twilio"}, []string{"after"}},
		{[]string{"import-gvoice", "dir"}, []string{"after", "before"}},
		{[]string{"import-imessage"}, []string{"after", "before"}},
		{[]string{"import-whatsapp", "file", "--phone=+15550100"}, []string{"after", "before"}},
		{[]string{"import-emlx"}, []string{"account", "identifier"}},
		{[]string{"import-pst", "you@example.com", "file"}, []string{"skip-folder"}},
		{[]string{"remove-account", "you@example.com"}, []string{"type"}},
		{[]string{"skills", "install"}, []string{"agent", "dir"}},
		{[]string{"skills", "uninstall"}, []string{"agent", "dir"}},
		{[]string{"agent", "setup"}, []string{"agent"}},
		{[]string{"agent-token", "issue", "--label=bot"}, []string{"source-ids", "expires"}},
		{[]string{"person", "provider", "add", "name"}, []string{"source-until"}},
		{[]string{"person", "provider", "enroll-codex", "name"}, []string{"source-until"}},
		{[]string{"person", "provider", "revoke", "name"}, []string{"fingerprint", "if-fingerprint"}},
		{[]string{"person", "provider", "check"}, []string{"if-fingerprint"}},
		{[]string{"person", "sweep", "run"}, []string{"if-fingerprint"}},
	}
	for _, test := range tests {
		// Other tests can leave a shared command's flags marked as set.
		command, _, err := rootCmd.Find(test.args)
		require.NoError(t, err)
		command.Flags().VisitAll(func(flag *pflag.Flag) { flag.Changed = false })
		for _, flag := range test.blank {
			values := [][]string{{"--" + flag + "="}}
			list, isList := command.Flag(flag).Value.(pflag.SliceValue)
			if isList {
				values = append(values, []string{"--" + flag + "=x", "--" + flag + "="})
			}
			for _, value := range values {
				args := append(append([]string{"--home", home}, test.args...), value...)
				t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
					if isList {
						// pflag appends to what an earlier run left behind.
						require.NoError(t, list.Replace([]string{}))
						t.Cleanup(func() { require.NoError(t, list.Replace([]string{})) })
					}
					err := executeRootForTest(t.Context(), strings.NewReader(""), io.Discard, io.Discard, args...)
					require.Error(t, err)
					assert.ErrorContains(t, err, "invalid --"+flag+": blank value")
				})
			}
		}
	}
}

func TestBlankSelectorArgumentsAreRefused(t *testing.T) {
	home := t.TempDir()
	tests := []struct {
		args []string
		name string
	}{
		{[]string{"remove-account", "--source-id=42", "--yes"}, "account"},
		{[]string{"update-account", "--source-id=42", "--display-name=W"}, "account"},
		{[]string{"import-emlx", "--no-attachments"}, "identifier"},
		{[]string{"sync-bland"}, "identifier"},
		{[]string{"sync-chatwoot"}, "identifier"},
		{[]string{"sync-circleback"}, "identifier"},
		{[]string{"sync-granola"}, "identifier"},
		{[]string{"sync-hex"}, "identifier"},
		{[]string{"sync-muesli"}, "identifier"},
		{[]string{"sync-notion-meetings"}, "identifier"},
		{[]string{"sync-omi"}, "identifier"},
		{[]string{"sync-plaud"}, "identifier"},
		{[]string{"sync-pocket"}, "identifier"},
		{[]string{"sync-twenty"}, "identifier"},
		{[]string{"sync-twilio"}, "identifier"},
		{[]string{"source", "facebook-comments", "sync"}, "identifier"},
		{[]string{"source", "facebook-messages", "sync"}, "identifier"},
		{[]string{"source", "instagram-comments", "sync"}, "identifier"},
		{[]string{"source", "instagram-mentions", "sync"}, "identifier"},
		{[]string{"source", "instagram-messages", "sync"}, "identifier"},
		{[]string{"sync"}, "account"},
		{[]string{"sync-full"}, "account"},
		{[]string{"sync-discord"}, "guild"},
		{[]string{"backfill-discord-media"}, "guild"},
		{[]string{"sync-slack"}, "team ID"},
		{[]string{"backfill-slack-media"}, "team ID"},
		{[]string{"repair-identity"}, "identifier"},
		{[]string{"repair-labels"}, "identifier"},
		{[]string{"delete-staged"}, "batch ID"},
		{[]string{"identity", "show"}, "account"},
		{[]string{"list-telegram-chats"}, "account"},
		{[]string{"list-folders"}, "account"},
		{[]string{"backup", "verify"}, "snapshot ID"},
		{[]string{"backup", "restore", "--target=restored"}, "snapshot ID"},
	}
	for _, test := range tests {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			args := append(append([]string{"--home", home}, test.args...), " ")
			if test.args[0] == "import-emlx" {
				args = append(args, "mail-dir")
			}
			err := executeRootForTest(t.Context(), strings.NewReader(""), io.Discard, io.Discard, args...)
			require.Error(t, err)
			assert.ErrorContains(t, err, "invalid "+test.name+": blank value")
		})
	}
}
