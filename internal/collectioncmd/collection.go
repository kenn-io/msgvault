// Package collectioncmd manages named groups of archive sources through the daemon.
package collectioncmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/collectionops"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
)

// Runtime supplies the selected daemon and the CLI usage error handler.
type Runtime struct {
	Open       func(context.Context) (*daemonclient.Client, error)
	UsageError func(*cobra.Command, error) error
}

// New builds the collection command with fresh flags for each invocation.
func New(r Runtime) *cobra.Command {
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
		RunE:  r.create,
	}
	list := &cobra.Command{
		Use:   "list",
		Short: "List all collections",
		Args:  cobra.NoArgs,
		RunE:  r.list,
	}
	show := &cobra.Command{
		Use:   "show <name>",
		Short: "Show collection details",
		Args:  cobra.ExactArgs(1),
		RunE:  r.show,
	}
	add := &cobra.Command{
		Use:   "add <name> --accounts <email1,email2,...>",
		Short: "Add accounts to a collection",
		Args:  cobra.ExactArgs(1),
		RunE:  r.add,
	}
	remove := &cobra.Command{
		Use:   "remove <name> --accounts <email1,email2,...>",
		Short: "Remove accounts from a collection",
		Args:  cobra.ExactArgs(1),
		RunE:  r.remove,
	}
	rename := &cobra.Command{
		Use:   "rename <name> <new-name>",
		Short: "Rename a collection without changing its members",
		Args:  cobra.ExactArgs(2),
		RunE:  r.rename,
	}
	removeCollection := &cobra.Command{
		Use:   "delete <name>",
		Short: "Delete a collection (sources and messages are untouched)",
		Args:  cobra.ExactArgs(1),
		RunE:  r.delete,
	}
	for _, cmd := range []*cobra.Command{create, add, remove} {
		cmd.Flags().String("accounts", "", "Comma-separated account emails or source IDs")
	}
	for _, cmd := range []*cobra.Command{list, show} {
		cmd.Flags().Bool("json", false, "Output as JSON")
	}
	root.AddCommand(create, list, show, add, remove, rename, removeCollection)
	return root
}

func (r Runtime) create(cmd *cobra.Command, args []string) error {
	accounts, err := r.accounts(cmd)
	if err != nil {
		return err
	}

	st, err := r.Open(cmd.Context())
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

func (r Runtime) list(cmd *cobra.Command, _ []string) error {
	st, err := r.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	collections, err := st.GetCLICollections(cmd.Context())
	if err != nil {
		return err
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return clioutput.WriteIndentedJSON(cmd.OutOrStdout(), collections)
	}
	renderCollectionList(cmd.OutOrStdout(), collections)
	return nil
}

func renderCollectionList(out io.Writer, collections []daemonclient.CLICollection) {
	if len(collections) == 0 {
		_, _ = fmt.Fprintln(out, "No collections.")
		return
	}

	w := textutil.NewTableWriter(out)
	_, _ = fmt.Fprintln(w, "NAME\tSOURCES\tMESSAGES")
	for _, c := range collections {
		_, _ = fmt.Fprintf(w, "%s\t%d\t%s\n",
			c.Name, len(c.SourceIDs),
			clioutput.FormatCount(c.MessageCount))
	}
	_ = w.Flush()
}

func (r Runtime) show(cmd *cobra.Command, args []string) error {
	st, err := r.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	coll, err := st.GetCLICollection(cmd.Context(), args[0])
	if err != nil {
		return err
	}
	if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
		return clioutput.WriteIndentedJSON(cmd.OutOrStdout(), coll)
	}
	renderCollectionShow(cmd.OutOrStdout(), *coll)
	return nil
}

func renderCollectionShow(out io.Writer, coll daemonclient.CLICollection) {
	_, _ = fmt.Fprintf(out, "Collection: %s\n", coll.Name)
	if coll.Description != "" {
		_, _ = fmt.Fprintf(out, "Description: %s\n", coll.Description)
	}
	_, _ = fmt.Fprintf(out, "Sources: %d\n", len(coll.SourceIDs))
	if coll.SourceDeletedCount > 0 {
		_, _ = fmt.Fprintf(out, "Messages: %s active (+%s deleted from source)\n",
			clioutput.FormatCount(coll.MessageCount), clioutput.FormatCount(coll.SourceDeletedCount))
	} else {
		_, _ = fmt.Fprintf(out, "Messages: %s\n", clioutput.FormatCount(coll.MessageCount))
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
}

func (r Runtime) add(cmd *cobra.Command, args []string) error {
	accounts, err := r.accounts(cmd)
	if err != nil {
		return err
	}

	st, err := r.Open(cmd.Context())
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

func (r Runtime) remove(cmd *cobra.Command, args []string) error {
	accounts, err := r.accounts(cmd)
	if err != nil {
		return err
	}

	st, err := r.Open(cmd.Context())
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

func (r Runtime) rename(cmd *cobra.Command, args []string) error {
	st, err := r.Open(cmd.Context())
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

func (r Runtime) delete(cmd *cobra.Command, args []string) error {
	st, err := r.Open(cmd.Context())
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

func (r Runtime) accounts(cmd *cobra.Command) ([]string, error) {
	accounts, _ := cmd.Flags().GetString("accounts")
	parsed, err := collectionops.ParseAccountsFlag(accounts)
	if err != nil {
		if errors.Is(err, collectionops.ErrAccountsRequired) {
			return nil, r.UsageError(cmd, err)
		}
		return nil, err
	}
	return parsed, nil
}
