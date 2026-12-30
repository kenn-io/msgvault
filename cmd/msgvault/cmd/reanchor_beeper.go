package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beepercmd"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/textutil"
)

func newSyncBeeperReanchorCmd() *cobra.Command {
	var account string
	var apply bool
	var anchors []string
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "reanchor",
		Short: "Preview and apply safe Beeper anchor recovery",
		Long: `Recover a Beeper source whose message IDs were reassigned without deleting archived history.

By default, this command previews candidate anchors for each archived chat using
stable provider identifiers and a bounded overlap window without modifying the
archive. Re-run with --yes to commit the verified anchors and clear the
re-anchor marker.

When evidence is ambiguous or no overlap matches, resolve each affected chat
explicitly with --anchor:
  --anchor <chatID>=<liveMessageID>
  --anchor <chatID>=<archivedMessageID>:<liveMessageID>
      Resume normal sync after the chosen live message. Older unarchived
      messages before it stay missing; use backfill instead to import those gaps.
  --anchor <chatID>=keep-history
      Preserve archived history and anchor at the current live head; skips
      existing unarchived live messages in normal syncs.
  --anchor <chatID>=backfill
      Preserve archived history and import live history; may duplicate unmatched
      archived messages.

Examples:
  msgvault sync-beeper reanchor --account signal
  msgvault sync-beeper reanchor --account signal --yes
  msgvault sync-beeper reanchor --account signal --anchor '!chat:beeper.local=502' --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			account = strings.TrimSpace(account)
			if account == "" {
				return usageErr(cmd, errors.New("--account is required"))
			}
			resolutions, err := parseBeeperAnchorFlags(anchors)
			if err != nil {
				return usageErr(cmd, err)
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}

			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			imp, accountIDs, cleanup, err := openBeeperImporter(cmd.Context(), account, state, apply)
			if err != nil {
				return err
			}
			defer cleanup()

			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Stopping...")
			defer stop()

			report, reanchorErr := imp.Reanchor(ctx, beeper.ReanchorOptions{
				AccountID:   accountIDs[0],
				Apply:       apply,
				Resolutions: resolutions,
			})
			if report != nil {
				if writeErr := writeBeeperReanchorReport(cmd.OutOrStdout(), report, anchors, jsonOutput); writeErr != nil {
					return errors.Join(reanchorErr, writeErr)
				}
			}
			return reanchorErr
		},
	}

	cmd.Flags().StringVar(&account, "account", "", "Beeper accountID or alias to re-anchor (required)")
	cmd.Flags().BoolVar(&apply, "yes", false, "Apply the verified re-anchor plan (omit to preview without changing the archive)")
	cmd.Flags().StringArrayVar(&anchors, "anchor", nil, "Explicit resolution for a chat (repeatable: <chatID>=<liveID> or <chatID>=<archivedID>:<liveID> [resumes after chosen message; older unarchived gaps stay missing—use backfill to import them], <chatID>=keep-history [skips existing unarchived live messages], or <chatID>=backfill [imports live history; may duplicate unmatched archived messages])")
	cmd.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output the re-anchor report as JSON")
	return cmd
}

// openBeeperImporter opens the archive, loads the token and resolves account,
// which may be history-only. cleanup closes the store.
func openBeeperImporter(ctx context.Context, account string, state *invocation, writable bool) (imp *beeper.Importer, accountIDs []string, cleanup func(), err error) {
	cfg := state.cfg
	open := openInitializedStoreForInvocation
	if writable {
		open = openWritableStoreAndInitForIngestInvocation
	}
	s, cleanup, err := open(ctx, state)
	if err != nil {
		return nil, nil, nil, err
	}
	token, err := desktop.LoadToken(cfg.TokensDir())
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	accountIDs, err = beepercmd.ResolveAccounts(ctx, s, []string{account}, cfg, true)
	if err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	return beeper.NewImporter(s, beeperClient(cfg, token)), accountIDs, cleanup, nil
}

func parseBeeperAnchorFlags(specs []string) (map[string]beeper.AnchorResolution, error) {
	resolutions := make(map[string]beeper.AnchorResolution, len(specs))
	for _, spec := range specs {
		chatID, res, err := beeper.ParseAnchorResolution(spec)
		if err != nil {
			return nil, err
		}
		if _, dup := resolutions[chatID]; dup {
			return nil, fmt.Errorf("duplicate --anchor resolution for chat %q", chatID)
		}
		resolutions[chatID] = res
	}
	return resolutions, nil
}

func writeBeeperReanchorReport(out io.Writer, report *beeper.ReanchorReport, anchors []string, asJSON bool) error {
	if asJSON {
		enc := jsontext.NewEncoder(out, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))
		return json.MarshalEncode(enc, report, json.Deterministic(true))
	}

	mode := "Preview"
	if report.Applied {
		mode = "Applied"
	}
	_, _ = fmt.Fprintf(out, "%s Beeper re-anchor for %s (source %d): %d chat(s), %d archived messages\n",
		mode, textutil.SanitizeTerminal(report.AccountID), report.SourceID, report.ChatsChecked, report.TotalArchivedMessages)
	_, _ = fmt.Fprintf(out, "  matched: %d, resolved: %d, ambiguous: %d, unresolved: %d, newer-only: %d, empty: %d, gone: %d\n",
		report.MatchedChats, report.ResolvedChats, report.AmbiguousChats, report.UnresolvedChats,
		report.NewerOnlyChats, report.EmptyLiveChats, report.GoneChats)

	for i := range report.Chats {
		ch := &report.Chats[i]
		chatID := textutil.SanitizeTerminal(ch.ChatID)
		switch ch.Status {
		case beeper.ReanchorChatMatched, beeper.ReanchorChatResolved:
			if ch.Anchor != nil {
				_, _ = fmt.Fprintf(out, "  %s: %s -> archived #%d (%s) = live %s (%s, %d overlap %s)\n",
					chatID, ch.Status, ch.Anchor.ArchivedMessageID,
					textutil.SanitizeTerminal(ch.Anchor.ArchivedSourceMessageID),
					textutil.SanitizeTerminal(ch.Anchor.LiveMessageID),
					ch.Anchor.Timestamp.UTC().Format(time.RFC3339),
					ch.OverlapMatched, clioutput.Plural(int64(ch.OverlapMatched), "match", "matches"))
				if ch.Status == beeper.ReanchorChatResolved {
					warning := ch.Reason
					if warning == "" {
						warning = fmt.Sprintf("normal sync resumes after this message; older unarchived gaps stay missing (use --anchor %s=backfill to import them)", chatID)
					}
					_, _ = fmt.Fprintf(out, "    warning: %s\n", textutil.SanitizeTerminal(warning))
				}
			} else if ch.Reason != "" {
				_, _ = fmt.Fprintf(out, "  %s: %s (%s: %s)\n", chatID, ch.Status, ch.Action, ch.Reason)
			} else {
				_, _ = fmt.Fprintf(out, "  %s: %s (%s)\n", chatID, ch.Status, ch.Action)
			}
		case beeper.ReanchorChatAmbiguous:
			_, _ = fmt.Fprintf(out, "  %s: ambiguous (%s)\n", chatID, ch.Reason)
			for _, cand := range ch.Candidates {
				_, _ = fmt.Fprintf(out, "    candidate: archived #%d (%s) <-> live %s | %s | sender %s | %q\n",
					cand.ArchivedMessageID,
					textutil.SanitizeTerminal(cand.ArchivedSourceMessageID),
					textutil.SanitizeTerminal(cand.LiveMessageID),
					cand.Timestamp.UTC().Format(time.RFC3339),
					textutil.SanitizeTerminal(cand.SenderID),
					cand.Preview)
			}
			if ch.ResolutionHint != "" {
				_, _ = fmt.Fprintf(out, "    resolve with: %s\n", textutil.SanitizeTerminal(ch.ResolutionHint))
			}
		case beeper.ReanchorChatUnresolved:
			_, _ = fmt.Fprintf(out, "  %s: unresolved (%s)\n", chatID, ch.Reason)
			if ch.ResolutionHint != "" {
				_, _ = fmt.Fprintf(out, "    resolve with: %s\n", textutil.SanitizeTerminal(ch.ResolutionHint))
			}
		default:
			_, _ = fmt.Fprintf(out, "  %s: %s (%s)\n", chatID, ch.Status, ch.Reason)
		}
	}

	switch {
	case report.Applied:
		_, _ = fmt.Fprintf(out, "Applied: %d message IDs retired, %d overlap messages rekeyed, %d anchor(s) armed, re-anchor marker cleared.\n",
			report.MessagesRetired, report.MessagesRekeyed, report.AnchorsArmed)
		_, _ = fmt.Fprintf(out, "Next: run 'msgvault sync-beeper --account %s' to resume syncing (keep any --local, --remote, --home, or --config flags used above).\n",
			textutil.SanitizeTerminal(report.AccountID))
	case !report.CanApply:
		_, _ = fmt.Fprintf(out, "Blocked: %s\n", report.BlockedReason)
	default:
		_, _ = fmt.Fprintf(out, "Dry run — no changes written (%d overlap messages to rekey, %d anchor(s) to arm).\n",
			report.MessagesRekeyed, report.AnchorsArmed)
		_, _ = fmt.Fprintf(out, "Apply with: %s (keep any --local, --remote, --home, or --config flags used above)\n", formatBeeperReanchorApplyCommand(report.AccountID, anchors))
	}
	return nil
}

func formatBeeperReanchorApplyCommand(accountID string, anchors []string) string {
	var b strings.Builder
	b.WriteString("msgvault sync-beeper reanchor --account ")
	b.WriteString(shellQuoteBeeperArg(textutil.SanitizeTerminal(accountID)))
	for _, spec := range anchors {
		b.WriteString(" --anchor ")
		b.WriteString(shellQuoteBeeperArg(textutil.SanitizeTerminal(spec)))
	}
	b.WriteString(" --yes")
	return b.String()
}

func shellQuoteBeeperArg(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '_' || r == '.' || r == '/' || r == ':' {
			continue
		}
		safe = false
		break
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
