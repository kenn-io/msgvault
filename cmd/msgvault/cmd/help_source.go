package cmd

import "github.com/spf13/cobra"

// applySourceHelp supplies group-level help and aliases for source and account.
func applySourceHelp(root *cobra.Command) {
	if source := directCommand(root, "source"); source != nil {
		source.Long = `Add a provider source, then sync it to archive its messages or contacts.
Start by choosing the provider below. Gmail, IMAP and Microsoft mail use
'msgvault sync'; chat, calendar and meeting providers use their own sync action.

Local exports use 'msgvault import <format>'. List registered sources and
their IDs with 'msgvault account list --json'.`
		source.Example = `  msgvault source gmail add you@gmail.com
  msgvault sync-full you@gmail.com
  msgvault account list --json`
		if gmail := directCommand(source, "gmail"); gmail != nil {
			gmail.SuggestFor = append(gmail.SuggestFor, "google")
		}
		if microsoft := directCommand(source, "o365"); microsoft != nil {
			microsoft.SuggestFor = append(microsoft.SuggestFor, "outlook", "microsoft", "office365")
		}
	}
	if account := directCommand(root, cmdUseAccount); account != nil {
		account.Long = `Accounts are archive sources: email, chat, meetings and imported files.
Start with account list to find identifiers, types and numeric IDs. Commands
accept an identifier or alias, or --source-id for one exact row when supported.
Use update for display names and aliases; remove deletes an account's archive
data; merge moves a historical account into a compatible account.`
		account.Example = `  msgvault account list --json
  msgvault account update --source-id 3 --alias work`
		if list := directCommand(account, "list"); list != nil {
			list.Aliases = append(list.Aliases, "ls")
		}
		if remove := directCommand(account, "remove"); remove != nil {
			remove.Aliases = append(remove.Aliases, "rm", "delete")
		}
	}
}
