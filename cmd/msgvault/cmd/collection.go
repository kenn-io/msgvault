package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/collectionops"
	"go.kenn.io/msgvault/internal/daemonclient"
)

// newCollectionCmd builds the collection commands. Each call has its own flag
// values, so one invocation cannot see another's --accounts.
func newCollectionCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "collection",
		Short: "Manage named groups of accounts",
		Long: `Collections are named groupings of accounts that let you view and
deduplicate across multiple sources as one unified archive.

A default "All" collection is created automatically and includes
every account.`,
	}
	create := &cobra.Command{
		Use:   "create <name> --accounts <email1,email2,...>",
		Short: "Create a new collection",
		Args:  cobra.ExactArgs(1),
		RunE:  runCollectionCreate,
	}
	list := &cobra.Command{
		Use:   cmdUseList,
		Short: "List all collections",
		Args:  cobra.NoArgs,
	}
	show := &cobra.Command{
		Use:   "show <name>",
		Short: "Show collection details",
		Args:  cobra.ExactArgs(1),
	}
	add := &cobra.Command{
		Use:   "add <name> --accounts <email1,email2,...>",
		Short: "Add accounts to a collection",
		Args:  cobra.ExactArgs(1),
		RunE:  runCollectionAdd,
	}
	remove := &cobra.Command{
		Use:   "remove <name> --accounts <email1,email2,...>",
		Short: "Remove accounts from a collection",
		Args:  cobra.ExactArgs(1),
		RunE:  runCollectionRemove,
	}
	rename := &cobra.Command{
		Use:   "rename <name> <new-name>",
		Short: "Rename a collection without changing its members",
		Args:  cobra.ExactArgs(2),
		RunE:  runCollectionRename,
	}
	deleteCmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a collection (sources and messages are untouched)",
		Args:  cobra.ExactArgs(1),
		RunE:  runCollectionDelete,
	}
	for _, cmd := range []*cobra.Command{create, add, remove} {
		cmd.Flags().String("accounts", "", "Comma-separated account emails or source IDs")
	}
	clioutput.BindResult(list, runCollectionList, clioutput.WriteIndentedJSON, renderCollectionList)
	clioutput.BindResult(show, runCollectionShow, clioutput.WriteIndentedJSON, renderCollectionShow)
	root.AddCommand(create, list, show, add, remove, rename, deleteCmd)
	return root
}

func runCollectionCreate(cmd *cobra.Command, args []string) error {
	accounts, err := collectionAccountsFromFlag(cmd)
	if err != nil {
		return err
	}

	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	result, err := st.CreateCLICollection(cmd.Context(), daemonclient.CLICollectionCreateRequest{
		Name:     args[0],
		Accounts: accounts,
	})
	if err != nil {
		return err
	}
	renderCollectionCreateResult(cmd.OutOrStdout(), *result)
	return nil
}

func renderCollectionCreateResult(out io.Writer, result collectionops.MutationResult) {
	_, _ = fmt.Fprintf(out, "Created collection %q with %d source(s).\n",
		result.Name, result.SourceCount)
}

func runCollectionList(cmd *cobra.Command, _ []string) ([]daemonclient.CLICollection, error) {
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	return st.GetCLICollections(cmd.Context())
}

func renderCollectionList(out io.Writer, collections []daemonclient.CLICollection) error {
	if len(collections) == 0 {
		if _, err := fmt.Fprintln(out, "No collections."); err != nil {
			return fmt.Errorf("write collections: %w", err)
		}
		return nil
	}

	w := newTableWriter(out)
	_, _ = fmt.Fprintln(w, "NAME\tSOURCES\tMESSAGES")
	for _, c := range collections {
		_, _ = fmt.Fprintf(w, "%s\t%d\t%s\n",
			c.Name, len(c.SourceIDs),
			formatCount(c.MessageCount))
	}
	return w.Flush()
}

func runCollectionShow(cmd *cobra.Command, args []string) (*daemonclient.CLICollection, error) {
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()

	return st.GetCLICollection(cmd.Context(), args[0])
}

func renderCollectionShow(out io.Writer, coll *daemonclient.CLICollection) error {
	_, _ = fmt.Fprintf(out, "Collection: %s\n", coll.Name)
	if coll.Description != "" {
		_, _ = fmt.Fprintf(out, "Description: %s\n", coll.Description)
	}
	_, _ = fmt.Fprintf(out, "Sources: %d\n", len(coll.SourceIDs))
	if coll.SourceDeletedCount > 0 {
		_, _ = fmt.Fprintf(out, "Messages: %s active (+%s deleted from source)\n",
			formatCount(coll.MessageCount), formatCount(coll.SourceDeletedCount))
	} else {
		_, _ = fmt.Fprintf(out, "Messages: %s\n", formatCount(coll.MessageCount))
	}
	_, _ = fmt.Fprintf(out, "Created: %s\n", coll.CreatedAt.Format("2006-01-02 15:04"))

	if len(coll.SourceIDs) > 0 {
		_, _ = fmt.Fprintln(out, "\nMember sources:")
		for _, src := range coll.Sources {
			label := src.Identifier
			if src.DisplayName != "" {
				label = src.DisplayName
			}
			_, _ = fmt.Fprintf(out, "- %s (id %d)\n", label, src.ID)
		}
	}
	return nil
}

func runCollectionAdd(cmd *cobra.Command, args []string) error {
	accounts, err := collectionAccountsFromFlag(cmd)
	if err != nil {
		return err
	}

	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	result, err := st.AddCLICollectionSources(cmd.Context(), args[0], daemonclient.CLICollectionSourcesRequest{
		Accounts: accounts,
	})
	if err != nil {
		return err
	}
	renderCollectionAddResult(cmd.OutOrStdout(), *result)
	return nil
}

func renderCollectionAddResult(out io.Writer, result collectionops.MutationResult) {
	_, _ = fmt.Fprintf(out, "Added %d source(s) to %q.\n",
		result.SourceCount, result.Name)
}

func runCollectionRemove(cmd *cobra.Command, args []string) error {
	accounts, err := collectionAccountsFromFlag(cmd)
	if err != nil {
		return err
	}

	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	result, err := st.RemoveCLICollectionSources(cmd.Context(), args[0], daemonclient.CLICollectionSourcesRequest{
		Accounts: accounts,
	})
	if err != nil {
		return err
	}
	renderCollectionRemoveResult(cmd.OutOrStdout(), *result)
	return nil
}

func renderCollectionRemoveResult(out io.Writer, result collectionops.MutationResult) {
	_, _ = fmt.Fprintf(out, "Removed %d source(s) from %q.\n",
		result.SourceCount, result.Name)
}

func runCollectionRename(cmd *cobra.Command, args []string) error {
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	result, err := st.RenameCLICollection(cmd.Context(), daemonclient.CLICollectionRenameRequest{
		Name: args[0], NewName: args[1],
	})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Renamed collection %q to %q.\n",
		strings.TrimSpace(args[0]), result.Name)
	if err != nil {
		return fmt.Errorf("collection renamed to %q, but writing confirmation failed: %w", result.Name, err)
	}
	return nil
}

func runCollectionDelete(cmd *cobra.Command, args []string) error {
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	result, err := st.DeleteCLICollection(cmd.Context(), args[0])
	if err != nil {
		return err
	}
	renderCollectionDeleteResult(cmd.OutOrStdout(), *result)
	return nil
}

func renderCollectionDeleteResult(out io.Writer, result collectionops.MutationResult) {
	_, _ = fmt.Fprintf(out, "Deleted collection %q.\n", result.Name)
}

func collectionAccountsFromFlag(cmd *cobra.Command) ([]string, error) {
	accounts, err := cmd.Flags().GetString("accounts")
	if err != nil {
		return nil, fmt.Errorf("read --accounts: %w", err)
	}
	parsed, err := collectionops.ParseAccountsFlag(accounts)
	if err != nil {
		if errors.Is(err, collectionops.ErrAccountsRequired) {
			return nil, usageErr(cmd, err)
		}
		return nil, err
	}
	return parsed, nil
}

func init() {
	rootCmd.AddCommand(newCollectionCmd())
}
