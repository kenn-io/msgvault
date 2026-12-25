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
		{[]string{"search", "term"}, []string{"account", "collection", "message-type"}},
		{[]string{"stats"}, []string{"account", "collection"}},
		{[]string{"identity", "list"}, []string{"account", "collection"}},
		{[]string{"list-senders"}, []string{"after", "before"}},
		{[]string{"list-domains"}, []string{"after", "before"}},
		{[]string{"list-labels"}, []string{"after", "before"}},
		{[]string{"logs"}, []string{"run-id", "level", "grep"}},
		{[]string{"meetings", "actions"}, []string{"after", "before", "domain", "assignee", "status", "query"}},
		{[]string{"meetings", "metrics"}, []string{"after", "before", "domain"}},
		{[]string{"multimodal", "search", "term"}, []string{"after", "before", "direction", "filename", "mime-prefix"}},
		{[]string{"media", "search", "term"}, []string{"direction"}},
		{[]string{"person", "files", "1"}, []string{"after", "before", "direction", "filename", "mime-family", "query"}},
		{[]string{"person", "directory"}, []string{"address", "cadence", "category", "contact-state", "last-contact-after", "last-contact-before", "organization", "query"}},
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
			args := append(append([]string{"--home", home}, test.args...), "--"+flag+"=")
			t.Run(strings.Join(args[2:], " "), func(t *testing.T) {
				err := executeRootForTest(t.Context(), strings.NewReader(""), io.Discard, io.Discard, args...)
				require.Error(t, err)
				assert.ErrorContains(t, err, "invalid --"+flag+": blank value")
			})
		}
	}
}

func TestBlankSelectorArgumentsAreRefused(t *testing.T) {
	home := t.TempDir()
	tests := []struct {
		args []string
		name string
	}{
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
	}
	for _, test := range tests {
		t.Run(strings.Join(test.args, " "), func(t *testing.T) {
			args := append(append([]string{"--home", home}, test.args...), " ")
			err := executeRootForTest(t.Context(), strings.NewReader(""), io.Discard, io.Discard, args...)
			require.Error(t, err)
			assert.ErrorContains(t, err, "invalid "+test.name+": blank value")
		})
	}
}

// Separators alone name no source, which would grant the token every source.
func TestAgentTokenIssueRefusesSeparatorOnlySourceIDs(t *testing.T) {
	err := executeRootForTest(t.Context(), strings.NewReader(""), io.Discard, io.Discard,
		"--home", t.TempDir(), "agent-token", "issue", "--label=bot", "--source-ids=,")
	assert.ErrorContains(t, err, "invalid --source-ids: blank value")
}
