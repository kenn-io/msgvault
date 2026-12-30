package cmd

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
)

// aggregateList is one page of ranked rows. hint receives a note, after the
// rows, when more exist beyond the limit. It is nil otherwise.
type aggregateList struct {
	rows []query.AggregateRow
	hint io.Writer
}

// bindAggregateList adds the shared list flags and prints one aggregate view.
func bindAggregateList(cmd *cobra.Command, view query.ViewType, emptyMessage, keyHeader, label string) {
	addCommonAggregateFlags(cmd)
	withHint := func(list aggregateList, err error) error {
		if list.hint != nil {
			_, _ = fmt.Fprintf(list.hint, "Hint: more %ss exist; raise -n\n", label)
		}
		return err
	}
	clioutput.BindResult(cmd, func(cmd *cobra.Command, _ []string) (aggregateList, error) {
		return loadAggregateList(cmd, view, label)
	}, func(w io.Writer, list aggregateList) error {
		// An empty result is an empty array, never prose.
		return withHint(list, outputAggregateJSON(w, list.rows))
	}, func(w io.Writer, list aggregateList) error {
		if len(list.rows) == 0 {
			_, err := fmt.Fprintln(w, emptyMessage)
			return withHint(list, err)
		}
		outputAggregateTable(w, list.rows, keyHeader)
		return withHint(list, nil)
	})
}

func loadAggregateList(cmd *cobra.Command, view query.ViewType, label string) (aggregateList, error) {
	opts, err := parseCommonFlags(cmd)
	if err != nil {
		return aggregateList{}, err
	}

	engine, cleanup, err := openAggregateQueryEngine(cmd)
	if err != nil {
		return aggregateList{}, fmt.Errorf("open store: %w", err)
	}
	defer cleanup()

	rows, err := engine.Aggregate(cmd.Context(), view, opts)
	if err != nil {
		return aggregateList{}, query.HintRepairEncoding(fmt.Errorf("aggregate by %s: %w", label, err))
	}
	list := aggregateList{rows: rows}
	if len(rows) > 0 && rows[0].TotalUnique > int64(opts.Limit) {
		list.hint = cmd.ErrOrStderr()
	}
	return list, nil
}

func openAggregateQueryEngine(cmd *cobra.Command) (query.Engine, func(), error) {
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, func() {}, err
	}
	engine := daemonclient.NewEngineAdapter(st)
	return engine, func() { _ = engine.Close() }, nil
}
