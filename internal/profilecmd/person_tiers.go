package profilecmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// TierStore reads tier projections and the counts behind them.
type TierStore interface {
	PreviewPersonTiersContext(ctx context.Context, options store.PersonTierOptions) (*store.PersonTierPreview, error)
	ExplainPersonTierContext(ctx context.Context, personID int64, options store.PersonTierOptions) (*store.PersonTierExplanation, error)
}

// TierRuntime connects tier reads to the current CLI invocation and daemon.
type TierRuntime struct {
	Runtime

	Options            func(context.Context) (store.PersonTierOptions, error)
	OpenStore          func(context.Context) (TierStore, func(), error)
	IsDaemonSubprocess func() bool
	CommandArgs        func(*cobra.Command, []string) ([]string, error)
	Proxy              func(*cobra.Command, []string) error
}

func (r TierRuntime) Tiers() *cobra.Command {
	command := &cobra.Command{Use: "tiers", Short: "Find saved people worth tracking from their archived contact"}
	command.AddCommand(r.tiersPreview(), r.tiersExplain())
	return command
}

func (r TierRuntime) tiersPreview() *cobra.Command {
	command := &cobra.Command{
		Use:   "preview",
		Short: "List saved people in tier 1 or 2",
		Long: `List saved people in tier 1 (sustained two-way contact in the short window,
90 days by default) or tier 2 (two-way contact or meetings in the long window,
a year by default), with the rule that put each there, whether they are
tracked, and the latest day that counted toward the tier. Windows and
thresholds come from [people.tiers]. Counts follow the timezone and direct
limit the activity projection was built under. Nothing is written; pass the
IDs you choose to "person track", which accepts several.`,
		Args: cobra.NoArgs,
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) (*store.PersonTierPreview, error) {
		st, options, cleanup, err := r.openTiers(command.Context())
		if err != nil {
			return nil, err
		}
		defer cleanup()
		preview, err := st.PreviewPersonTiersContext(command.Context(), options)
		if err != nil {
			return nil, err
		}
		writePersonTiersWarning(command.ErrOrStderr(), preview.Readiness)
		return preview, nil
	}, writeTierJSON, writePersonTiersPreview)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	command.RunE = r.forwardToDaemon(command.RunE)
	return command
}

func (r TierRuntime) tiersExplain() *cobra.Command {
	command := &cobra.Command{
		Use:   "explain <person-id>",
		Short: "Show every count behind one person's tier",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(command *cobra.Command, args []string) (*store.PersonTierExplanation, error) {
		personID, err := r.PositiveID(command, args[0], personValue)
		if err != nil {
			return nil, err
		}
		st, options, cleanup, err := r.openTiers(command.Context())
		if err != nil {
			return nil, err
		}
		defer cleanup()
		explanation, err := st.ExplainPersonTierContext(command.Context(), personID, options)
		if err != nil {
			return nil, err
		}
		writePersonTiersWarning(command.ErrOrStderr(), explanation.Readiness)
		return explanation, nil
	}, writeTierJSON, writePersonTierExplanation)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	run := r.forwardToDaemon(command.RunE)
	command.RunE = func(command *cobra.Command, args []string) error {
		// Reject a bad ID before contacting the daemon.
		if _, err := r.PositiveID(command, args[0], personValue); err != nil {
			return err
		}
		return run(command, args)
	}
	return command
}

// forwardToDaemon sends the command to the daemon from the CLI. In the daemon
// it runs the command itself.
func (r TierRuntime) forwardToDaemon(run func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(command *cobra.Command, args []string) error {
		if r.IsDaemonSubprocess() {
			return run(command, args)
		}
		runArgs, err := r.CommandArgs(command, args)
		if err != nil {
			return err
		}
		return r.Proxy(command, runArgs)
	}
}

func (r TierRuntime) openTiers(ctx context.Context) (TierStore, store.PersonTierOptions, func(), error) {
	options, err := r.Options(ctx)
	if err != nil {
		return nil, options, nil, err
	}
	st, cleanup, err := r.OpenStore(ctx)
	return st, options, cleanup, err
}

func writePersonTiersWarning(w io.Writer, readiness store.PersonTierReadiness) {
	if !readiness.Ready {
		_, _ = fmt.Fprintf(w, "Warning: counts may be low or use older settings (%s). Run \"msgvault activity build\" to refresh them.\n",
			strings.Join(readiness.Reasons, ", "))
	}
}

func personTiersProjectionLine(p store.PersonTierProjection) string {
	return fmt.Sprintf("counts built with timezone %s, direct limit %d", p.Timezone, p.MaxDirect)
}

func writePersonTiersPreview(w io.Writer, preview *store.PersonTierPreview) error {
	if _, err := fmt.Fprintln(w, personTiersProjectionLine(preview.Projection)); err != nil {
		return fmt.Errorf("write person tiers preview: %w", err)
	}
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "TIER\tPERSON\tNAME\tRULE\tTRACKED\tLAST COUNTED")
	for _, row := range preview.People {
		_, _ = fmt.Fprintf(table, "%d\t%d\t%s\t%s\t%t\t%s\n", row.Tier, row.PersonID,
			DisplayName(row.DisplayName), row.Rule, row.Tracked, clioutput.StringOrDash(row.LastContactDate))
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write person tiers preview: %w", err)
	}
	return nil
}

func writePersonTierExplanation(w io.Writer, e *store.PersonTierExplanation) error {
	_, err := fmt.Fprintf(w, "Person: %d\nName: %s\nTier: %d\nRule: %s\nExclusion: %s\nTracked: %t\nLast counted: %s\nAs of: %s\nProjection: timezone %s, direct limit %d\n"+
		"Answered calls: %d short window, %d long window\nExcluded list messages: %d\nLarge-audience inbound messages: %d\n",
		e.PersonID, DisplayName(e.DisplayName), e.Tier, e.Rule, clioutput.StringOrDash(e.Exclusion), e.Tracked,
		clioutput.StringOrDash(e.LastContactDate), e.AsOf, e.Projection.Timezone, e.Projection.MaxDirect,
		e.Signals.CallsShort, e.Signals.CallsLong, e.Signals.ExcludedListEvents, e.Signals.LargeAudienceInboundEvents)
	if err != nil {
		return fmt.Errorf("write person tier explanation: %w", err)
	}
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "THRESHOLD\tCOUNT\tREQUIRED\tMET")
	for _, check := range e.Thresholds {
		required := strconv.Itoa(check.Required)
		if !check.Enabled {
			required = "off"
		}
		_, _ = fmt.Fprintf(table, "%s\t%d\t%s\t%t\n", check.Name, check.Observed, required, check.Met)
	}
	if err = table.Flush(); err != nil {
		return fmt.Errorf("write person tier thresholds: %w", err)
	}
	return nil
}

func writeTierJSON[T any](w io.Writer, value T) error {
	enc := jsontext.NewEncoder(w, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))
	return json.MarshalEncode(enc, value, json.Deterministic(true))
}
