package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/meetingcmd"
	"go.kenn.io/msgvault/internal/personcard"
)

type personCardCommandClient interface {
	GetPersonCard(ctx context.Context, ref string, opts personcard.Options) (personcard.PersonCardResult, error)
}

type personCardCommandDeps struct {
	open func(context.Context) (personCardCommandClient, func(), error)
}

func defaultPersonCardCommandDeps() personCardCommandDeps {
	return personCardCommandDeps{
		open: func(ctx context.Context) (personCardCommandClient, func(), error) {
			client, _, err := OpenHTTPStore(ctx)
			if err != nil {
				return nil, nil, fmt.Errorf("open daemon: %w", err)
			}
			return client, func() { _ = client.Close() }, nil
		},
	}
}

func newPersonCardCommand(deps personCardCommandDeps) *cobra.Command {
	var asOf, format string
	var maxItems, maxBytes int
	var jsonOutput bool

	command := &cobra.Command{
		Use:   "card <person-ref>",
		Short: "Prepare for a meeting or reply with a cited person card",
		Long: "Read an owner-only person card with last interaction, ranked cited follow-ups, " +
			"recent meetings, and explicit gaps. Private notes and sensitive attributes are excluded. " +
			"as_of evaluates current snapshots; it does not reconstruct a historical profile.",
		Example: "  msgvault person card person:42\n" +
			"  msgvault person card email:alex@example.com --json",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts := personcard.Options{
				MaxItems: maxItems,
				MaxBytes: maxBytes,
				Format:   personcard.Format(format),
			}
			if jsonOutput {
				opts.Format = personcard.FormatJSON
			}
			if asOf != "" {
				parsed, err := time.Parse(time.RFC3339, asOf)
				if err != nil {
					return usageErr(cmd, errors.New("--as-of must be an RFC3339 timestamp"))
				}
				opts.AsOf = parsed.UTC()
			}
			if deps.open == nil {
				return errors.New("person card daemon client is unavailable")
			}
			client, cleanup, err := deps.open(cmd.Context())
			if err != nil {
				return err
			}
			if cleanup != nil {
				defer cleanup()
			}
			if client == nil {
				return errors.New("person card daemon client is unavailable")
			}
			result, err := client.GetPersonCard(cmd.Context(), args[0], opts)
			if err != nil {
				return err
			}
			if opts.Format == personcard.FormatMarkdown && result.Content != nil {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), *result.Content); err != nil {
					return fmt.Errorf("write person card: %w", err)
				}
				if result.Truncated {
					var omitted []string
					if result.Omitted.Brief {
						omitted = append(omitted, "brief")
					}
					if result.Omitted.Items > 0 {
						omitted = append(omitted, fmt.Sprintf("%d follow-up(s)", result.Omitted.Items))
					}
					if result.Omitted.Meetings > 0 {
						omitted = append(omitted, fmt.Sprintf("%d meeting(s)", result.Omitted.Meetings))
					}
					if len(omitted) > 0 {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: omitted %s to fit --max-bytes=%d; increase --max-bytes to see more.\n", strings.Join(omitted, ", "), opts.MaxBytes)
					}
				}
				return nil
			}
			return meetingcmd.WriteJSON(cmd, result)
		},
	}

	command.Flags().StringVar(&asOf, "as-of", "", "RFC3339 evaluation time (default collection time)")
	command.Flags().IntVar(&maxItems, "max-items", personcard.DefaultMaxItems, "Maximum ranked follow-up items (1-10)")
	command.Flags().IntVar(&maxBytes, "max-bytes", personcard.DefaultMaxBytes, "Rendered payload byte budget (2048-65536)")
	command.Flags().StringVar(&format, "format", string(personcard.FormatMarkdown), "Card format: json or markdown")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Print the result envelope as JSON (overrides --format)")
	return command
}

func init() {
	personCmd.AddCommand(newPersonCardCommand(defaultPersonCardCommandDeps()))
}
