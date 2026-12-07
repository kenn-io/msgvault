package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
)

func runAggregateListCommand(
	cmd *cobra.Command,
	view query.ViewType,
	emptyMessage string,
	keyHeader string,
	errorLabel string,
) error {
	opts, err := parseCommonFlags()
	if err != nil {
		return err
	}

	return withDaemon(cmd.Context(), func(ctx context.Context, call daemonCall) error {
		results, err := daemonclient.NewEngineAdapter(call.client).Aggregate(ctx, view, opts)
		if err != nil {
			return query.HintRepairEncoding(fmt.Errorf("aggregate by %s: %w", errorLabel, err))
		}

		if len(results) > 0 && results[0].TotalUnique > int64(opts.Limit) {
			defer func() {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Hint: more %ss exist; raise -n\n", errorLabel)
			}()
		}
		// JSON mode must stay machine-parseable even with zero results:
		// emit an empty array, never prose.
		if aggJSON {
			return outputAggregateJSON(results)
		}
		if len(results) == 0 {
			fmt.Println(emptyMessage)
			return nil
		}
		outputAggregateTable(results, keyHeader)
		return nil
	}, openErrorf("open store: %w"))
}
