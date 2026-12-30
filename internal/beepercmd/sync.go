package beepercmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func RunAccounts(ctx context.Context, out io.Writer, s *store.Store, accountIDs []string, explicitSelection bool,
	importAccount func(context.Context, string) (*beeper.ImportSummary, error),
) []error {
	var syncErrors []error
	for _, accountID := range accountIDs {
		if ctx.Err() != nil {
			break
		}
		_, _ = fmt.Fprintf(out, "Syncing Beeper account %s\n", textutil.SanitizeTerminal(accountID))
		sum, err := importAccount(ctx, accountID)
		if ctx.Err() != nil {
			break
		}
		if _, ok := errors.AsType[*beeper.ReanchorPausedError](err); ok {
			safeAccount := textutil.SanitizeTerminal(accountID)
			_, _ = fmt.Fprintf(out, "  %s paused: re-anchor required; run 'msgvault sync-beeper reanchor --account %s' to preview candidate anchors without deleting archived history (keep any --local, --remote, --home, or --config flags used above)\n",
				safeAccount, safeAccount)
			if explicitSelection {
				syncErrors = append(syncErrors, fmt.Errorf("%s: %w", accountID, err))
			}
			continue
		}
		var partial *beeper.PartialSyncError
		if sum != nil && (err == nil || errors.As(err, &partial)) {
			WriteSummary(out, accountID, sum)
		}
		WriteRunFailures(ctx, out, s, sum, accountID, "sync-beeper")
		if err != nil {
			syncErrors = append(syncErrors, fmt.Errorf("%s: %w", accountID, err))
		}
	}
	return syncErrors
}

func WriteRunFailures(ctx context.Context, out io.Writer, s *store.Store, sum *beeper.ImportSummary, accountID, fetchCmd string) {
	const mediaCmd = "backfill-beeper-media"
	if sum == nil || (sum.Errors == 0 && len(sum.SkippedRetiredMatches) == 0) {
		return
	}
	if sum.Errors > 0 {
		ids := make([]string, 0, len(sum.FailedChats))
		var total, fetch, media int64
		for id, cf := range sum.FailedChats {
			ids = append(ids, id)
			fetch += cf.FetchErrors
			media += cf.MediaErrors
		}
		total = fetch + media
		slices.SortFunc(ids, func(a, b string) int {
			ac, bc := sum.FailedChats[a], sum.FailedChats[b]
			if diff := ac.FetchErrors + ac.MediaErrors - bc.FetchErrors - bc.MediaErrors; diff != 0 {
				if diff > 0 {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		titles, _ := s.ConversationTitlesBatchContext(ctx, sum.SourceID, ids[:min(len(ids), 20)])
		if len(ids) > 0 {
			_, _ = fmt.Fprintf(out, "  Failed chats (%d errors in %d chats):\n", total, len(ids))
		}
		for i, id := range ids {
			if i == 20 {
				_, _ = fmt.Fprintf(out, "    ...and %d more chats\n", len(ids)-i)
				break
			}
			cf := sum.FailedChats[id]
			label := textutil.SanitizeTerminal(id)
			if title := textutil.SanitizeTerminal(titles[id]); title != "" {
				label = fmt.Sprintf("%s (%s)", title, label)
			}
			var phases []string
			if cf.MediaErrors > 0 {
				phases = append(phases, fmt.Sprintf("%d attachment", cf.MediaErrors))
			}
			if cf.FetchErrors > 0 {
				phases = append(phases, fmt.Sprintf("%d fetch", cf.FetchErrors))
			}
			_, _ = fmt.Fprintf(out, "    %s: %s %s; last: %s\n", label, strings.Join(phases, ", "), clioutput.Plural(cf.MediaErrors+cf.FetchErrors, "error", "errors"), textutil.TruncateRunes(textutil.SanitizeTerminal(cf.LastError), 160))
		}
		if remaining := sum.Errors - total; remaining > 0 {
			_, _ = fmt.Fprintf(out, "  %d other %s listed by chat; re-run to retry.\n", remaining, clioutput.Plural(remaining, "error isn't", "errors aren't"))
		}
		if total > 0 {
			_, _ = fmt.Fprintln(out, "  Retry with the same global options (such as --local):")
			if fetch > 0 && media > 0 && fetchCmd == mediaCmd {
				_, _ = fmt.Fprintf(out, "    msgvault %s --account %s\n", fetchCmd, textutil.SanitizeTerminal(accountID))
			} else {
				if fetch > 0 {
					_, _ = fmt.Fprintf(out, "    fetch errors: msgvault %s --account %s\n", fetchCmd, textutil.SanitizeTerminal(accountID))
				}
				if media > 0 {
					_, _ = fmt.Fprintf(out, "    attachment errors: msgvault %s --account %s\n", mediaCmd, textutil.SanitizeTerminal(accountID))
				}
			}
		}
	}
	if len(sum.SkippedRetiredMatches) > 0 {
		writeSkippedRetiredMatches(ctx, out, s, sum, accountID)
	}
}

func writeSkippedRetiredMatches(ctx context.Context, out io.Writer, s *store.Store, sum *beeper.ImportSummary, accountID string) {
	chatSet := make(map[string]struct{}, len(sum.SkippedRetiredMatches))
	var chatIDs []string
	for _, sk := range sum.SkippedRetiredMatches {
		if _, ok := chatSet[sk.ChatID]; !ok {
			chatSet[sk.ChatID] = struct{}{}
			chatIDs = append(chatIDs, sk.ChatID)
		}
	}
	slices.Sort(chatIDs)
	titles, _ := s.ConversationTitlesBatchContext(ctx, sum.SourceID, chatIDs[:min(len(chatIDs), 20)])
	_, _ = fmt.Fprintf(out, "  Warning: skipped %d live %s matching retired archived history ambiguously across %d %s:\n",
		len(sum.SkippedRetiredMatches),
		clioutput.Plural(int64(len(sum.SkippedRetiredMatches)), "message", "messages"),
		len(chatIDs),
		clioutput.Plural(int64(len(chatIDs)), "chat", "chats"))
	for i, sk := range sum.SkippedRetiredMatches {
		if i == 20 {
			_, _ = fmt.Fprintf(out, "    ...and %d more skipped messages\n", len(sum.SkippedRetiredMatches)-i)
			break
		}
		label := textutil.SanitizeTerminal(sk.ChatID)
		if title := textutil.SanitizeTerminal(titles[sk.ChatID]); title != "" {
			label = fmt.Sprintf("%s (%s)", title, label)
		}
		var archIDs []string
		for _, id := range sk.ArchivedMessageIDs {
			archIDs = append(archIDs, fmt.Sprintf("#%d", id))
		}
		if len(archIDs) > 0 {
			_, _ = fmt.Fprintf(out, "    %s: live %s matched retired archived %s\n",
				label, textutil.SanitizeTerminal(sk.LiveMessageID), strings.Join(archIDs, ", "))
		} else {
			_, _ = fmt.Fprintf(out, "    %s: live %s (overlap neighborhood scan truncated)\n",
				label, textutil.SanitizeTerminal(sk.LiveMessageID))
		}
	}
	_, _ = fmt.Fprintf(out, "    To preview and import skipped live messages alongside archived originals for a chat, run: msgvault sync-beeper reanchor --account %s --anchor '<chatID>=backfill' (add --yes to apply; keep any --local, --remote, --home, or --config flags used above)\n",
		textutil.SanitizeTerminal(accountID))
}

func WriteSummary(out io.Writer, accountID string, sum *beeper.ImportSummary) {
	_, _ = fmt.Fprintf(out, "  %s done in %s: %d chats, %d messages (%d added",
		textutil.SanitizeTerminal(accountID), sum.Duration.Round(time.Second), sum.ChatsProcessed, sum.MessagesProcessed, sum.MessagesAdded)
	if sum.MessagesUpdated > 0 {
		_, _ = fmt.Fprintf(out, ", %d updated", sum.MessagesUpdated)
	}
	_, _ = fmt.Fprint(out, ")")
	if sum.ReactionsRefreshed > 0 {
		_, _ = fmt.Fprintf(out, ", %d reactions refreshed", sum.ReactionsRefreshed)
	}
	if sum.ChatsReopened > 0 {
		_, _ = fmt.Fprintf(out, ", %d chats reopened for backfilled history", sum.ChatsReopened)
	}
	if sum.ObservationsRecorded > 0 {
		_, _ = fmt.Fprintf(out, ", %d address observations", sum.ObservationsRecorded)
	}
	if sum.IdentityAutoResolved > 0 {
		_, _ = fmt.Fprintf(out, ", %d identities resolved", sum.IdentityAutoResolved)
	}
	if sum.IdentityCandidates > 0 {
		_, _ = fmt.Fprintf(out, ", %d identity suggestions", sum.IdentityCandidates)
	}
	if sum.IdentityConflicts > 0 {
		_, _ = fmt.Fprintf(out, ", %d identity conflicts", sum.IdentityConflicts)
	}
	if sum.IdentityReplayErrors > 0 {
		_, _ = fmt.Fprintf(out, ", %d identity replay pending", sum.IdentityReplayErrors)
	}
	if sum.RosterRepairErrors > 0 {
		_, _ = fmt.Fprintf(out, ", %d membership repairs failed", sum.RosterRepairErrors)
	}
	if sum.AttachmentsDownloaded > 0 {
		_, _ = fmt.Fprintf(out, ", %d attachments", sum.AttachmentsDownloaded)
	}
	if sum.AttachmentsPending > 0 {
		_, _ = fmt.Fprintf(out, ", %d media pending (see backfill-beeper-media)", sum.AttachmentsPending)
	}
	writeMediaSkipSummary(out, sum)
	if sum.Errors > 0 {
		_, _ = fmt.Fprintf(out, ", %d errors", sum.Errors)
	}
	_, _ = fmt.Fprintln(out)
}

func writeMediaSkipSummary(out io.Writer, sum *beeper.ImportSummary) {
	if sum.AttachmentsOverCap > 0 {
		qualifier := ""
		if sum.AttachmentsOverCapUnknownSize > 0 {
			qualifier = "at least "
		}
		_, _ = fmt.Fprintf(out, ", %d media over size cap (%s%s total)",
			sum.AttachmentsOverCap, qualifier, clioutput.FormatSize(sum.AttachmentsOverCapBytes))
	}
	otherSkipped := max(int64(0), sum.AttachmentsSkipped-sum.AttachmentsOverCap)
	if otherSkipped > 0 {
		_, _ = fmt.Fprintf(out, ", %d media skipped by policy", otherSkipped)
	}
	if sum.AttachmentsUnavailable > 0 {
		_, _ = fmt.Fprintf(out, ", %d media no longer available at source", sum.AttachmentsUnavailable)
	}
}

func WriteBackfillSummary(out io.Writer, accountID string, sum *beeper.ImportSummary) {
	_, _ = fmt.Fprintf(out,
		"%s: %d messages checked, %d attachments downloaded, %d still pending",
		accountID, sum.MessagesProcessed, sum.AttachmentsDownloaded, sum.AttachmentsPending)
	writeMediaSkipSummary(out, sum)
	_, _ = fmt.Fprintf(out, " (%s)\n", sum.Duration.Round(time.Second))
}
