package cmd

import (
	"strings"

	"github.com/spf13/cobra"
)

// These descriptions supplement original constructors after the canonical
// command tree exists. Each path has its own concept and a usable invocation.
func applyReadHelp(root *cobra.Command) {
	for _, help := range readCommandHelp {
		command := root
		for name := range strings.FieldsSeq(help.path) {
			command = directCommand(command, name)
			if command == nil {
				break
			}
		}
		if command == nil {
			continue
		}
		if help.concept != "" && !strings.Contains(command.Long, help.concept) {
			if command.Long != "" {
				command.Long += "\n\n"
			}
			command.Long += help.concept
		}
		if command.Example == "" && help.example != "" {
			command.Example = "  msgvault " + help.example
		}
	}
}

var readCommandHelp = []struct{ path, concept, example string }{
	{"chat", "Chats are archived conversations from message sources. Find a candidate by participant or title, then pass its message_id to 'msgvault show' or 'msgvault thread show'.", "chat find \"Alice Example\" --json"},
	{"domain", "Domains group email senders by their address domain. List their archived message counts, then use from: in search to read matching messages.", "domain list --limit 20 --json"},
	{"label", "Labels are source email labels such as INBOX. List their archived counts, then use label: in search to select messages.", "label list --json"},
	{"sender", "Senders group archived email by sender address. List counts to identify an address, then use from: in search to read its messages.", "sender list --limit 20 --json"},
	{"thread", "A thread is an archived conversation. Give thread show any message ID in that conversation; IDs come from 'msgvault search <query> --json'.", "thread show 123 --json"},
	{"thread show", "Use the id returned by message search, rather than conversation_id. Advance --offset by the returned page length while has_more is true in the JSON page.", "thread show 123 --json --limit 50"},
	{"show", "The message reference is the numeric id from 'msgvault search <query> --json', or a provider message ID.", "show 123 --json\n  msgvault show 123 --body-only --strip-quoted"},
	{"search", "JSON results include id, the message ID accepted by show and thread show. Page with --limit (default 50) and --offset; semantic search requires an available embedding index, visible in 'msgvault embeddings status'.", "search 'from:alice@example.com newer_than:30d' --json"},
	{"query", "Discover views with SHOW TABLES and rebuild the analytics cache with 'msgvault cache build'.", "query \"SHOW TABLES\""},
	{"stats", "Use 'msgvault account list' for account details, or --collection to restrict totals to a named account collection.", "stats --collection work"},
	{"export", "Export archived messages, raw .eml files, attachments, or a smaller database subset. Message IDs come from 'msgvault search <query> --json'.", "export eml 123 -o msg.eml\n  msgvault export attachments 123 -o ./files"},
}
