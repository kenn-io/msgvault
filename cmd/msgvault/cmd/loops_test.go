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
	assert := assert.New(t)
	require := require.New(t)
	ctx, anchor, _ := loopsDaemon(t)

	output, err := runLoops(ctx, t, "snooze", strconv.FormatInt(anchor, 10), "--until", "48h")
	require.NoError(err)
	assert.Regexp(fmt.Sprintf(`^Snoozed %d until \w{3} \w{3} \d{1,2} \d{1,2}:\d{2} [AP]M \S+\.\n$`, anchor), output)

	missing := anchor + 10000
	_, err = runLoops(ctx, t, "done", strconv.FormatInt(missing, 10))
	require.EqualError(err, fmt.Sprintf("%d isn't an open loop.", missing))

	ctx, anchor, _ = loopsDaemon(t)
	_, err = runLoops(ctx, t, "done", strconv.FormatInt(anchor, 10), "--questions", fmt.Sprintf("%d,%d", anchor, missing))
	require.EqualError(err, fmt.Sprintf("%d isn't an open loop.", anchor), "a listed question outside the loop refuses the action")
	output, err = runLoops(ctx, t, "done", strconv.FormatInt(anchor, 10), "--questions", strconv.FormatInt(anchor, 10))
	require.NoError(err)
	assert.Equal(fmt.Sprintf("Marked %d done.\n", anchor), output)

	_, err = runLoops(ctx, t, "done", "abc")
	require.Error(err)
}

func TestLoopsListEmptyPromisePage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}))
			return
		}
		assert.Equal(t, "5", r.URL.Query().Get("commitment_offset"))
		_, err := w.Write([]byte(`{"items":[],"commitments":[],"commitments_complete":true,"commitments_since":"2026-10-19T12:00:00Z","skipped_unparseable":1,"coverage_incomplete":true}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
	output, err := runLoops(ctx, t, "list", "--promise-offset", "5")
	require.NoError(t, err)
	assert.Equal(t, "No promises at offset 5.\nPromises checked since 2026-10-19.\n1 stored message could not be read, so a reply in it may have settled a loop.\nMore history remains. Run the list again to continue checking.\n", output)
}

func TestLoopsAgendaCommand(t *testing.T) {
	for _, tc := range []struct {
		name, path, response, output string
		args                         []string
		conflict                     bool
	}{
		{name: "agenda", path: "/api/v1/loops/commitments/c12/agenda", response: `{"issue":{"uid":"u","ref":"a","qualified_ref":"example#a","project":"example","title":"Reply","status":"open","revision":"1","web_url":"https://kata.example/a"},"replayed":true}`, output: "example#a https://kata.example/a (already filed)\n", args: []string{"agenda", "c12"}},
		{name: "agenda_person_required", path: "/api/v1/loops/42/agenda", response: `{"error":"person_required","message":"link the contact to a person first"}`, args: []string{"agenda", "42"}, conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if req.URL.Path == "/api/v1/health" {
					assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"status": "ok", "api_schema_version": api.APISchemaVersion}))
					return
				}
				requests++
				assert.Equal(t, tc.path, req.URL.Path)
				assert.Equal(t, http.MethodPost, req.Method)
				if tc.conflict {
					w.WriteHeader(http.StatusConflict)
				}
				_, err := w.Write([]byte(tc.response))
				assert.NoError(t, err)
			}))
			t.Cleanup(server.Close)
			ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: server.URL, AllowInsecure: true}})
			command := newLoopsCommand()
			var stdout, stderr bytes.Buffer
			command.SetOut(&stdout)
			command.SetErr(&stderr)
			command.SetArgs(tc.args)
			command.SetContext(ctx)
			err := command.Execute()
			assert.Equal(t, 1, requests)
			if tc.conflict {
				require.ErrorContains(t, err, "link the contact to a person first")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.output, stdout.String())
			assert.Empty(t, stderr.String())
		})
	}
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
	}}, 50, 0, now))
	assert.Equal(`Waiting on you
  3d   Alex Example <alex@example.test>   Contract draft   4521
Waiting on them
  5d   Sam Rivera                         Lunch Friday?    4380

Showing up to 50 reply loops and 50 cited promises. Use --limit up to 200 to see more.
`, out.String(), "a truncated page does not claim totals")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{Truncated: true, Items: []generated.LoopItem{
		item("awaiting_reply", "email", "Lunch Friday?", 120*time.Hour, "Sam Rivera", "", 4380),
	}}, loops.MaxLimit, 0, now))
	assert.Contains(out.String(), "Showing up to 200 reply loops and 200 cited promises; more remain. Use --promise-offset to see later promises.\n")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{SkippedUnparseable: 2, Items: []generated.LoopItem{
		item("reply_owed", "email", "Contract draft", 72*time.Hour, "Alex Example", "alex@example.test", 4521),
	}}, 50, 0, now))
	assert.Equal(`Waiting on you
  3d   Alex Example <alex@example.test>   Contract draft   4521

2 stored messages could not be read, so a reply in one may have settled a loop.
`, out.String())

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{Items: []generated.LoopItem{
		item("reply_owed", "chat", strings.Repeat("x", 80), 5*time.Hour, "", "+15550100", 4600),
	}}, 50, 0, now))
	assert.Contains(out.String(), "  5h   +15550100   "+strings.Repeat("x", 57)+"...   4600\n", "a chat snippet is cut to 60 runes")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{}, 50, 0, now))
	assert.Equal("No open loops.\n", out.String(), "no line about unreadable messages when there are none")

	out.Reset()
	incomplete := false
	require.NoError(writeLoops(&out, generated.LoopListResponse{CommitmentsComplete: &incomplete}, 50, 0, now))
	assert.Equal("No open reply loops.\nPromise discovery has not started.\n", out.String())

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{CommitmentsSince: &now, CommitmentsComplete: &incomplete}, 50, 0, now))
	assert.Contains(out.String(), "Promise discovery since 2026-10-19 is incomplete.")

	out.Reset()
	paused, oversized := true, int64(2)
	require.NoError(writeLoops(&out, generated.LoopListResponse{CommitmentsSince: &now, CommitmentsComplete: &incomplete, CommitmentsPaused: &paused}, 50, 0, now))
	assert.Contains(out.String(), "Promise discovery is paused until commitment consent is restored; check msgvault person provider status.")
	assert.NotContains(out.String(), "incomplete", "paused discovery is not reported as progress")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{CommitmentsSince: &now, CommitmentsComplete: &incomplete, CommitmentsOversized: &oversized}, 50, 0, now))
	assert.Contains(out.String(), "2 messages exceed people.sweep.commitments.max_bytes; raise it to check them.")

	out.Reset()
	until := now.AddDate(0, 0, -1)
	require.NoError(writeLoops(&out, generated.LoopListResponse{CommitmentsSince: &now, CommitmentsUntil: &until, CommitmentsComplete: &incomplete}, 50, 0, now))
	assert.Contains(out.String(), "Promise discovery since 2026-10-19 (messages sent through 2026-10-18) is incomplete.", "a provider sent-date limit before the window does not empty it")

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{SkippedUnparseable: 1}, 50, 0, now))
	assert.Equal("No open loops.\n1 stored message could not be read, so a reply in it may have settled a loop.\n", out.String())

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{CoverageIncomplete: true}, 50, 0, now))
	assert.Equal("No open loops.\nMore history remains. Run the list again to continue checking.\n", out.String())

	out.Reset()
	require.NoError(writeLoops(&out, generated.LoopListResponse{Items: []generated.LoopItem{
		item("awaiting_reply", "email", "", 80*time.Hour, "", "", 1),
	}}, 50, 0, now))
	assert.Contains(out.String(), "(unknown)   (no subject)")
	assert.NotContains(out.String(), "Waiting on you")

	out.Reset()
	const promise = "I will send the draft."
	require.NoError(writeLoops(&out, generated.LoopListResponse{Commitments: []generated.LoopCommitment{{
		ID: "c12", PersonID: 7, Direction: "owed_to", Freshness: "fresh", State: "done", Summary: "Send the draft",
		Promise: generated.CommitmentQuote{MessageID: 19, Text: promise, Start: 0, End: int64(len(promise))},
	}}}, 50, 0, now))
	assert.Contains(out.String(), "c12   person 7 (done)")
	assert.Contains(out.String(), "message 19: "+promise)
	assert.NotContains(out.String(), "Send the draft")
	assert.Equal(1, strings.Count(out.String(), promise), "the exact quote appears once")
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
