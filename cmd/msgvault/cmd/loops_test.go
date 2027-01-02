package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func runLoops(ctx context.Context, t *testing.T, args ...string) (string, error) {
	t.Helper()
	command := newLoopsCommand()
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&output)
	command.SetArgs(args)
	command.SetContext(ctx)
	err := command.Execute()
	return output.String(), err
}

func loopsDaemon(t *testing.T) (context.Context, int64, int64) {
	t.Helper()
	f := storetest.New(t)
	now := time.Now().UTC()
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: "Hi", SentAt: now.Add(-10 * 24 * time.Hour)})
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Contract draft", Body: "Can you send the contract?", SentAt: now.Add(-3 * 24 * time.Hour)})
	anchor := f.PersistEmail(storetest.EmailSpec{Thread: "waiting", From: storetest.OwnerAddress, To: []string{"sam@example.test"}, Subject: "Lunch Friday?", Body: "Are you free?", SentAt: now.Add(-5 * 24 * time.Hour)})
	participant := f.EnsureParticipant("alex@example.test", "", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: &storeAPIAdapter{store: f.Store}, Logger: slog.New(slog.DiscardHandler),
	}).Router())
	t.Cleanup(server.Close)
	return withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}}), anchor, person.ID
}

func TestLoopsListReadsTheDaemonAndPassesLimit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx, _, personID := loopsDaemon(t)
	output, err := runLoops(ctx, t, "list")
	require.NoError(err)
	assert.Contains(output, "alex@example.test")
	assert.Contains(output, "Contract draft")

	output, err = runLoops(ctx, t, "list", "--limit", "1", "--json")
	require.NoError(err)
	var decoded generated.LoopListResponse
	require.NoError(json.Unmarshal([]byte(output), &decoded))
	require.Len(decoded.Items, 1)
	assert.True(decoded.Truncated, "--limit reached the daemon")
	output, err = runLoops(ctx, t, "list", "--person", strconv.FormatInt(personID, 10), "--json")
	require.NoError(err)
	var filtered generated.LoopListResponse
	require.NoError(json.Unmarshal([]byte(output), &filtered))
	require.Len(filtered.Items, 1)
	require.NotNil(filtered.Items[0].Counterparty.PersonID)
	assert.Equal(personID, *filtered.Items[0].Counterparty.PersonID)
}

func TestLoopsListRejectsBadFlags(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	for _, args := range [][]string{
		{"list", "--limit", "201"}, {"list", "--limit", "0"},
		{"list", "--person", "0"}, {"list", "--person", "-1"},
		{"done", "7", "--questions", "7,0"}, {"snooze", "7", "--until", "48h", "--questions", "-1"},
		{"done", "c12", "--questions", "99"}, {"done", "c0"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			require := require.New(t)
			_, err := runLoops(ctx, t, args...)
			require.Error(err)
			assert.Zero(t, requests, "invalid flags are rejected before contacting the daemon")
		})
	}
}

func TestLoopsDoneAndSnooze(t *testing.T) {
	if runInTimezoneProcess(t, "UTC") {
		return
	}
	assert := assert.New(t)
	require := require.New(t)
	ctx, anchor, _ := loopsDaemon(t)
	reopen := func() {
		t.Helper()
		_, err := runLoops(ctx, t, "reopen", strconv.FormatInt(anchor, 10))
		require.NoError(err)
	}

	output, err := runLoops(ctx, t, "snooze", strconv.FormatInt(anchor, 10), "--until", "48h")
	require.NoError(err)
	assert.Regexp(fmt.Sprintf(`^Snoozed %d until \w{3} \w{3} \d{1,2} \d{1,2}:\d{2} [AP]M \S+\.\n$`, anchor), output)

	reopen()
	date := time.Now().UTC().AddDate(0, 0, 3).Format(time.DateOnly)
	start, err := time.Parse(time.DateOnly, date)
	require.NoError(err)
	output, err = runLoops(ctx, t, "snooze", strconv.FormatInt(anchor, 10), "--until", date)
	require.NoError(err)
	assert.Equal(fmt.Sprintf("Snoozed %d until %s.\n", anchor, start.Format("Mon Jan 2 3:04 PM MST")), output)

	missing := anchor + 10000
	_, err = runLoops(ctx, t, "done", strconv.FormatInt(missing, 10))
	require.EqualError(err, fmt.Sprintf("%d isn't an open loop.", missing))

	reopen()
	_, err = runLoops(ctx, t, "done", strconv.FormatInt(anchor, 10), "--questions", fmt.Sprintf("%d,%d", anchor, missing))
	require.EqualError(err, fmt.Sprintf("%d isn't an open loop.", anchor), "a listed question outside the loop refuses the action")
	output, err = runLoops(ctx, t, "done", strconv.FormatInt(anchor, 10), "--questions", strconv.FormatInt(anchor, 10))
	require.NoError(err)
	assert.Equal(fmt.Sprintf("Marked %d done.\n", anchor), output)

	_, err = runLoops(ctx, t, "done", "abc")
	require.Error(err)
}

func TestWriteLoopsLayout(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	item := func(kind, channel, summary string, ago time.Duration, name, address string, id int64) generated.LoopItem {
		return generated.LoopItem{
			Kind: generated.LoopItemKind(kind), Channel: generated.LoopItemChannel(channel), Summary: summary,
			OwedSinceAt: now.Add(-ago), AnchorMessageID: id,
			Counterparty: generated.LoopCounterparty{DisplayName: name, Address: address},
		}
	}
	var out strings.Builder
	require.NoError(writeLoops(&out, generated.LoopListResponse{Truncated: true, Items: []generated.LoopItem{
		item("awaiting_reply", "email", "Lunch Friday?", 120*time.Hour, "Sam Rivera", "", 4380),
		item("reply_owed", "email", "Contract draft", 72*time.Hour, "Alex Example", "alex@example.test", 4521),
	}}, 50, now))
	assert.Equal(`Waiting on you
  3d   Alex Example <alex@example.test>   Contract draft   4521
Waiting on them
  5d   Sam Rivera                         Lunch Friday?    4380

Showing the oldest 50. Use --limit up to 200 to see more.
`, out.String(), "a truncated page does not claim totals")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{Truncated: true, Items: []generated.LoopItem{
		item("awaiting_reply", "email", "Lunch Friday?", 120*time.Hour, "Sam Rivera", "", 4380),
	}}, loops.MaxLimit, now))
	assert.Contains(out.String(), "Showing the oldest 200; more loops remain.\n")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{SkippedUnparseable: 2, Items: []generated.LoopItem{
		item("reply_owed", "email", "Contract draft", 72*time.Hour, "Alex Example", "alex@example.test", 4521),
	}}, 50, now))
	assert.Equal(`Waiting on you
  3d   Alex Example <alex@example.test>   Contract draft   4521

2 stored messages could not be read, so a reply in one may have settled a loop.
`, out.String())

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{Items: []generated.LoopItem{
		item("reply_owed", "chat", strings.Repeat("x", 80), 5*time.Hour, "", "+15550100", 4600),
	}}, 50, now))
	assert.Contains(out.String(), "  5h   +15550100   "+strings.Repeat("x", 57)+"...   4600\n", "a chat snippet is cut to 60 runes")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{}, 50, now))
	assert.Equal("No open loops.\n", out.String(), "no line about unreadable messages when there are none")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{SkippedUnparseable: 1}, 50, now))
	assert.Equal("No open loops.\n1 stored message could not be read, so a reply in it may have settled a loop.\n", out.String())

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{CoverageIncomplete: true, BehindSources: []generated.LoopBehindSource{{}}}, 50, now))
	assert.Contains(out.String(), "No open loops.\nMore history remains. Run the list again to continue checking.\nNewer messages may be missing from 1 account:\n")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{Items: []generated.LoopItem{
		item("awaiting_reply", "email", "", 80*time.Hour, "", "", 1),
	}}, 50, now))
	assert.Contains(out.String(), "(unknown)   (no subject)")
	assert.NotContains(out.String(), "Waiting on you")
}

func TestLoopsReopenClearsDecision(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx, anchor, _ := loopsDaemon(t)
	id := strconv.FormatInt(anchor, 10)
	_, err := runLoops(ctx, t, "done", id)
	require.NoError(err)

	output, err := runLoops(ctx, t, "reopen", id)
	require.NoError(err)
	assert.Equal(fmt.Sprintf("Reopened %d.\n", anchor), output)
	output, err = runLoops(ctx, t, "list", "--json")
	require.NoError(err)
	var listed generated.LoopListResponse
	require.NoError(json.Unmarshal([]byte(output), &listed))
	var anchors []int64
	for _, item := range listed.Items {
		anchors = append(anchors, item.AnchorMessageID)
	}
	assert.Contains(anchors, anchor)
}

func TestLoopsListsPromises(t *testing.T) {
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.Local)
	due, truncated := "2026-10-23", true
	var out bytes.Buffer
	require.NoError(t, writeLoops(&out, generated.LoopListResponse{
		Commitments: []generated.LoopCommitment{
			{
				ID: "c99", MessageID: 99, Direction: generated.OwedTo, PromisedAt: now.Add(-3 * 24 * time.Hour),
				Counterparty: generated.LoopCounterparty{DisplayName: "Alex"},
				Promises:     []generated.CommitmentPromise{{Quote: "I'll review it."}},
			},
			{
				ID: "c100", MessageID: 100, Direction: generated.OwedBy, PromisedAt: now.Add(-14 * 24 * time.Hour),
				Counterparty: generated.LoopCounterparty{DisplayName: "Sam"},
				Promises: []generated.CommitmentPromise{
					{Quote: "I'll send the\ndeck by 2026-10-23.", DueOn: &due}, {Quote: "I'll book a room tomorrow."},
				},
			},
		},
		CommitmentsTruncated: &truncated,
	}, 50, now))
	assert.Equal(t, `Promises you made
  c100   Sam   2026-10-06 (14d)
    "I'll send the deck by 2026-10-23."   due 2026-10-23
    "I'll book a room tomorrow."
Promises to you
  c99   Alex   2026-10-17 (3d)
    "I'll review it."

Showing up to 50 messages with promises. Use --limit up to 200 to see more.
`, out.String())
}

func TestLoopActionNotFoundExits4(t *testing.T) {
	notOpen := loopActionError(999999, &daemonclient.APIError{Status: http.StatusNotFound, Code: daemonclient.LoopNotFoundCode, Message: "not found"})
	require.EqualError(t, notOpen, "999999 isn't an open loop.")
	assert.Equal(t, 4, ExitCode(notOpen))

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/loops/999999/done", "/api/v1/loops/999999/snooze":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"loop_not_found","message":"not open"}`))
		case "/api/v1/loops/999999/reopen":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"loop_decision_not_found","message":"no decision"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "done", args: []string{"done", "999999"}, wantErr: "999999 isn't an open loop."},
		{name: "snooze", args: []string{"snooze", "999999", "--until", "2h"}, wantErr: "999999 isn't an open loop."},
		{name: "reopen", args: []string{"reopen", "999999"}, wantErr: "999999 has no done or snooze decision."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newLoopsCommand()
			cmd.SetContext(configureRemoteSyncTest(t, server.URL))
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			require.EqualError(t, err, tc.wantErr)
			assert.Equal(t, 4, ExitCode(err))
		})
	}
}
