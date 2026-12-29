package beepercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBeeperSyncAccountsListsPartialFailuresAndContinues(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	var out bytes.Buffer
	var attempted []string
	errs := RunAccounts(t.Context(), &out, st, []string{"signal", "fatal", "clean"}, false,
		func(_ context.Context, account string) (*beeper.ImportSummary, error) {
			attempted = append(attempted, account)
			switch account {
			case "signal":
				return &beeper.ImportSummary{SourceID: src.ID, ChatsProcessed: 2, Errors: 6, FailedChats: map[string]*beeper.ChatFailure{
					"!club:example.test": {FetchErrors: 5, MediaErrors: 1},
				}}, &beeper.PartialSyncError{}
			case "fatal":
				return nil, errors.New("account unavailable")
			default:
				return &beeper.ImportSummary{}, nil
			}
		})
	assert.Equal([]string{"signal", "fatal", "clean"}, attempted)
	require.Len(errs, 2)
	require.ErrorContains(errs[0], "signal: partial Beeper sync")
	require.EqualError(errs[1], "fatal: account unavailable")
	text := out.String()
	assert.Contains(text, "signal done in 0s: 2 chats, 0 messages (0 added), 6 errors\n")
	assert.Contains(text, "Failed chats (")
	assert.Contains(text, "Retry with the same global options (such as --local):")
	assert.Contains(text, "fetch errors: msgvault sync-beeper --account signal")
	assert.Contains(text, "attachment errors: msgvault backfill-beeper-media --account signal")
	assert.Contains(text, "clean done in")
}

func TestWriteBeeperRunFailures(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	_, err = st.EnsureConversation(t.Context(), src.ID, "!top\n:example.test", "Club\x1b[31m\nTitle")
	require.NoError(err)
	sum := &beeper.ImportSummary{SourceID: src.ID, Errors: 25, FailedChats: map[string]*beeper.ChatFailure{
		"!top\n:example.test": {MediaErrors: 3, LastError: "bad\r\n" + strings.Repeat("界", 170)},
	}}
	for i := range 21 {
		sum.FailedChats[fmt.Sprintf("!%02d:example.test", i)] = &beeper.ChatFailure{MediaErrors: 1, LastError: "failed"}
	}
	sqltrace.Configure(sqltrace.Options{FullTrace: true})
	t.Cleanup(func() { sqltrace.Configure(sqltrace.Options{}) })
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	var out bytes.Buffer
	WriteRunFailures(t.Context(), &out, st, sum, "signal\n\x1b[0m", "backfill-beeper-media")
	var query struct {
		NArgs int `json:"nargs"`
	}
	require.NoError(json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &query))
	assert.Equal(21, query.NArgs, "look up only the 20 displayed chats, plus the source ID")
	text := out.String()
	assert.Contains(text, "Failed chats (24 errors in 22 chats):")
	assert.Contains(text, "Club Title (!top :example.test): 3 attachment errors; last: bad  "+strings.Repeat("界", 152)+"...")
	assert.NotContains(text, strings.Repeat("界", 153))
	assert.NotContains(text, "\x1b")
	assert.Contains(text, "    !18:example.test: 1 attachment error; last: failed\n")
	assert.NotContains(text, "!19:example.test:")
	assert.Contains(text, "...and 2 more chats")
	assert.Contains(text, "  1 other error isn't listed by chat; re-run to retry.\n")
	assert.NotContains(text, "fetch errors:")
	assert.Contains(text, "attachment errors: msgvault backfill-beeper-media --account signal \n")

	out.Reset()
	WriteRunFailures(t.Context(), &out, st, &beeper.ImportSummary{Errors: 4}, "signal", "sync-beeper")
	assert.Equal("  4 other errors aren't listed by chat; re-run to retry.\n", out.String())
	out.Reset()
	WriteRunFailures(t.Context(), &out, st, &beeper.ImportSummary{}, "signal", "sync-beeper")
	assert.Empty(out.String())

	// A canceled lookup falls back to IDs while retaining counts and retry advice.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	out.Reset()
	WriteRunFailures(ctx, &out, st, sum, "signal", "backfill-beeper-media")
	assert.Contains(out.String(), "!top :example.test: 3 attachment errors")
	assert.NotContains(out.String(), "Club Title")

	sum.FailedChats["!top\n:example.test"].FetchErrors = 2
	sum.Errors += 2
	sum.FailedChats["!mixed:example.test"] = &beeper.ChatFailure{MediaErrors: 1, FetchErrors: 1, LastError: "failed"}
	sum.Errors += 2
	out.Reset()
	WriteRunFailures(t.Context(), &out, st, sum, "signal", "backfill-beeper-media")
	assert.Contains(out.String(), "    !mixed:example.test: 1 attachment, 1 fetch errors; last: failed\n")
	_, retry, found := strings.Cut(out.String(), "  Retry with the same global options (such as --local):\n")
	require.True(found)
	assert.Equal("    msgvault backfill-beeper-media --account signal\n", retry)
}

func TestRunBeeperSyncAccountsReportsPausedReanchorState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	var allOut bytes.Buffer
	allErrs := RunAccounts(t.Context(), &allOut, st, []string{"signal", "telegram"}, false,
		func(_ context.Context, account string) (*beeper.ImportSummary, error) {
			if account == "signal" {
				return &beeper.ImportSummary{ReanchorRequired: true}, &beeper.ReanchorPausedError{AccountID: "signal"}
			}
			return &beeper.ImportSummary{ChatsProcessed: 1}, nil
		})
	assert.Empty(allErrs, "all-accounts sync reports paused accounts without failing healthy ones")
	assert.Contains(allOut.String(), "signal paused: re-anchor required; run 'msgvault sync-beeper reanchor --account signal'")
	assert.Contains(allOut.String(), "--local, --remote, --home, or --config")
	assert.Contains(allOut.String(), "telegram done in")

	var explicitOut bytes.Buffer
	explicitErrs := RunAccounts(t.Context(), &explicitOut, st, []string{"signal"}, true,
		func(_ context.Context, _ string) (*beeper.ImportSummary, error) {
			return &beeper.ImportSummary{ReanchorRequired: true}, &beeper.ReanchorPausedError{AccountID: "signal"}
		})
	require.Len(explicitErrs, 1, "explicit --account targeting a paused source returns an actionable error")
	assert.Contains(explicitOut.String(), "signal paused: re-anchor required")
	assert.ErrorContains(explicitErrs[0], "reanchor --account signal")
}

func TestWriteBeeperRunFailuresReportsSkippedRetiredMatchesWithoutErrors(t *testing.T) {
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	var out bytes.Buffer
	WriteRunFailures(t.Context(), &out, st, &beeper.ImportSummary{
		Errors: 0,
		SkippedRetiredMatches: []beeper.SkippedRetiredMatch{{
			ChatID:             "!chat:beeper.local",
			LiveMessageID:      "live-99",
			ArchivedMessageIDs: []int64{41, 42},
		}},
	}, "signal", "sync-beeper")

	got := out.String()
	assert.Contains(got, "Warning: skipped 1 live message matching retired archived history ambiguously across 1 chat")
	assert.Contains(got, "!chat:beeper.local: live live-99 matched retired archived #41, #42")
	assert.Contains(got, "msgvault sync-beeper reanchor --account signal --anchor '<chatID>=backfill'")
	assert.Contains(got, "add --yes to apply; keep any --local, --remote, --home, or --config flags")
}

func TestBeeperSummariesReportUnavailableMedia(t *testing.T) {
	sum := &beeper.ImportSummary{AttachmentsUnavailable: 3}
	var syncOut bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&syncOut)
	WriteSummary(cmd.OutOrStdout(), "account", sum)
	assert.Contains(t, syncOut.String(), ", 3 media no longer available at source")

	var backfillOut bytes.Buffer
	WriteBackfillSummary(&backfillOut, "account", sum)
	assert.Contains(t, backfillOut.String(), ", 3 media no longer available at source")
}

func TestBeeperSummariesReportOverCapBytesSeparately(t *testing.T) {
	tests := []struct {
		name  string
		sum   beeper.ImportSummary
		print func(*bytes.Buffer, *beeper.ImportSummary)
		want  string
	}{
		{
			name: "sync exact size",
			sum: beeper.ImportSummary{
				AttachmentsSkipped:      3,
				AttachmentsOverCap:      2,
				AttachmentsOverCapBytes: 15 << 20,
			},
			print: func(out *bytes.Buffer, sum *beeper.ImportSummary) {
				cmd := &cobra.Command{}
				cmd.SetOut(out)
				WriteSummary(cmd.OutOrStdout(), "account", sum)
			},
			want: "2 media over size cap (15.0M total), 1 media skipped by policy",
		},
		{
			name: "backfill lower bound",
			sum: beeper.ImportSummary{
				AttachmentsSkipped:            1,
				AttachmentsOverCap:            1,
				AttachmentsOverCapBytes:       (5 << 20) + 1,
				AttachmentsOverCapUnknownSize: 1,
			},
			print: func(out *bytes.Buffer, sum *beeper.ImportSummary) {
				WriteBackfillSummary(out, "account", sum)
			},
			want: "1 media over size cap (at least 5.0M total)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			tt.print(&output, &tt.sum)
			assert.Contains(t, output.String(), tt.want)
		})
	}
}
