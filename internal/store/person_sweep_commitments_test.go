package store

import (
	"bytes"
	"cmp"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

func commitmentTestConfig() (peoplesweep.Config, peoplesweep.ProviderProfile) {
	cfg := peoplesweep.Config{}
	cfg.ApplyDefaults()
	cfg.Commitments.Enabled = true
	return cfg, peoplesweep.ProviderProfile{AllowSensitive: true, SourceSince: "2026-01-01", AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText}}
}

func TestCommitmentConversationPolicy(t *testing.T) {
	r, a, ctx := require.New(t), assert.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "commitment-policy", false)
	st := f.store
	sourceID, persist := newCommitmentTestConversation(t, f)
	const saved = "I will send the draft."
	persist("saved", saved, -3*time.Hour)
	cfg, profile := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)

	r.NoError(st.SetConversationPolicyOverride(ctx, sourceID, "direct", conversationpolicy.Cold))
	const cold = "I will send the cold report."
	persist("cold", cold, -2*time.Hour)
	_, persistFull := commitmentTestChat(t, st, "commitment-full", "full-direct")
	const full = "I will send the full report."
	persistFull("full", full, -time.Hour)
	window, err := st.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	var texts []string
	for _, source := range window.Sources {
		texts = append(texts, source.Text)
	}
	a.Equal([]string{full}, texts, "only Full chat text may be sent for extraction")
	items, err := st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	a.Empty(items, "a promise from a Cold chat must be hidden")

	r.NoError(st.SetConversationPolicyOverride(ctx, sourceID, "direct", conversationpolicy.Full))
	items, err = st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	r.Len(items, 1)
	a.Equal(saved, items[0].Quote)
}

func TestApplyCommitmentOnlySweepWritesClaims(t *testing.T) {
	r, a := require.New(t), assert.New(t)
	ctx := t.Context()
	f := newPersonSweepApplyFixture(t, "commitments", false)
	st := f.store
	_, persist := newCommitmentTestConversation(t, f)
	const first, second = "I will send the draft by August 31st.", "I will check the venue."
	text := first + " " + second
	id := persist("two-promises", text, -time.Hour)
	cfg, profile := commitmentTestConfig()
	window, err := st.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	r.Len(window.Sources, 1)
	start, end := int64(len(first)+1), int64(len(text))
	parsed, err := peoplesweep.ParseCommitments([]byte(fmt.Sprintf(`{"promises":[
		{"source_id":%q,"direction":"owed_to","quote":%q,"start":0,"end":%d,"summary":"Send the draft","due_on":"2026-08-31","due_phrase":"by August 31st"},
		{"source_id":%q,"direction":"owed_to","quote":%q,"start":%d,"end":%d,"summary":"Check the venue","due_on":null,"due_phrase":null}
	]}`, window.Sources[0].ID, first, len(first), window.Sources[0].ID, second, start, end)), window)
	r.NoError(err)
	request := commitmentApplyRequest(t, f, window, cfg.Commitments, parsed)
	result, err := st.ApplyPersonSweep(ctx, request)
	r.NoError(err)
	a.Zero(result.Mutations.CursorRowsAdvanced)
	items, err := st.ListPersonCommitmentsContext(ctx, f.personID, request.CompletedAt, 0, 5, false)
	r.NoError(err)
	r.Len(items, 2)
	a.Equal(first, items[0].Quote)
	a.Equal(second, items[1].Quote)
	a.Equal(id, items[0].AnchorMessageID)
	source := window.Sources[0]
	a.Equal(peoplesweep.CommitmentSourceKey(f.personID, items[0].TargetKey, source, first, source.ContentSHA256, 0, int64(len(first))), items[0].SourceKey)
	a.Equal(peoplesweep.CommitmentSourceKey(f.personID, items[1].TargetKey, source, second, source.ContentSHA256, start, end), items[1].SourceKey)
	r.NotNil(items[0].DueOn)
	a.Equal("2026-08-31", *items[0].DueOn)
	claims, err := st.ListPersonFactClaimsContext(ctx, f.personID, personfacts.ClaimFilter{Limit: 10})
	r.NoError(err)
	r.Len(claims, 2)
	for _, claim := range claims {
		a.Nil(claim.ValidUntil)
		var value personfacts.CommitmentValue
		r.NoError(json.Unmarshal(claim.Normalized.JSON, &value))
		a.Equal("owed_to", value.Direction)
		a.NotEmpty(value.Summary)
	}

	// Fact history follows the cited source the way Open Loops does: an edit
	// that removes the quote leaves the promise stale.
	for i := range claims {
		claims[i].Freshness.Status = personfacts.StatusFresh
	}
	r.NoError(st.staleUncitedCommitmentClaims(ctx, claims, personFactLedgerNow))
	for _, claim := range claims {
		a.Equal(personfacts.StatusFresh, claim.Freshness.Status)
	}
	_, err = st.db.ExecContext(ctx, st.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "Nothing to do here.", id)
	r.NoError(err)
	r.NoError(st.staleUncitedCommitmentClaims(ctx, claims, personFactLedgerNow))
	for _, claim := range claims {
		a.Equal(personfacts.StatusStale, claim.Freshness.Status)
	}
}

func TestCommitmentListKeepsUnknownEvidenceVersion(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "promise-unknown-version", false)
	_, persist := newCommitmentTestConversation(t, f)
	messageID := persist("promise", "I will send the draft.", -time.Hour)
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	result, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_fact_evidence SET source_version = 'commitment-body/v2:future' WHERE person_id = ? AND source_ref = ?`), f.personID, fmt.Sprintf("commitment-message:%d", messageID))
	r.NoError(err)
	changed, err := result.RowsAffected()
	r.NoError(err)
	r.EqualValues(1, changed)
	items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	r.Len(items, 1)
	r.Equal("I will send the draft.", items[0].Quote)
	r.Equal(personfacts.StatusStale, items[0].Freshness)
}

func TestCommitmentListPages(t *testing.T) {
	t.Run("decisions hide and reopen", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "promise-closed-history", false)
		_, persist := newCommitmentTestConversation(t, f)
		persist("closed", "I will send report 0.", -time.Hour)
		persist("open", "I will send report 1.", -time.Hour+time.Second)
		cfg, _ := commitmentTestConfig()
		applyCommitmentTestSources(t, f, cfg.Commitments, nil)
		items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 2, true)
		r.NoError(err)
		r.Len(items, 2)
		_, err = f.store.DecidePersonCommitmentContext(ctx, items[0].ID, LoopStateDone, nil, personFactLedgerNow)
		r.NoError(err)
		items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 1, false)
		r.NoError(err)
		r.Len(items, 1)
		r.Equal("I will send report 1.", items[0].Quote)
		until := personFactLedgerNow.Add(time.Hour)
		openID := items[0].ID
		_, err = f.store.DecidePersonCommitmentContext(ctx, openID, LoopStateSnoozed, &until, personFactLedgerNow)
		r.NoError(err)
		items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 1, false)
		r.NoError(err)
		r.Empty(items)
		reopened, err := f.store.DecidePersonCommitmentContext(ctx, openID, LoopStateOpen, nil, personFactLedgerNow)
		r.NoError(err)
		r.Nil(reopened.SnoozedUntil)
		items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 1, false)
		r.NoError(err)
		r.Len(items, 1)
		r.Equal(openID, items[0].ID)
		r.Equal(LoopStateOpen, items[0].State)
	})
	t.Run("fresh before limit", func(t *testing.T) {
		r, a, ctx := require.New(t), assert.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "promise-order", false)
		st := f.store
		_, persist := newCommitmentTestConversation(t, f)
		edited := persist("promise-edited", "I will call by 2026-06-01.", -2*time.Hour)
		persist("promise-0", "I will send the draft.", -time.Hour)
		persist("promise-1", "I will send the report.", -100*24*time.Hour)
		cfg, _ := commitmentTestConfig()
		cfg.Commitments.Window = 200 * 24 * time.Hour
		applyCommitmentTestSources(t, f, cfg.Commitments, map[string]string{"I will call by 2026-06-01.": "2026-06-01"})
		_, err := st.db.ExecContext(ctx, st.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "Plans changed.", edited)
		r.NoError(err)
		items, err := st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 1, false)
		r.NoError(err)
		r.Len(items, 1)
		a.Equal("I will send the draft.", items[0].Quote)
		items, err = st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 2, false)
		r.NoError(err)
		r.Len(items, 2)
		a.Equal("I will call by 2026-06-01.", items[1].Quote)
		items, err = st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
		r.NoError(err)
		r.Len(items, 3)
		a.Equal("I will send the draft.", items[0].Quote)
		a.Equal("I will call by 2026-06-01.", items[1].Quote)
		a.Equal("I will send the report.", items[2].Quote)
	})
	t.Run("overdue before older undated promises", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "promise-overdue-order", false)
		_, persist := newCommitmentTestConversation(t, f)
		for i := range 40 {
			persist(fmt.Sprintf("undated-%d", i), fmt.Sprintf("I will send report %d.", i), -48*time.Hour+time.Duration(i)*time.Minute)
		}
		const quote = "I will call by 2026-08-22."
		persist("overdue", quote, -24*time.Hour)
		cfg, _ := commitmentTestConfig()
		applyCommitmentTestSources(t, f, cfg.Commitments, map[string]string{quote: "2026-08-22"})
		items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 40, false)
		r.NoError(err)
		r.Len(items, 40)
		for _, item := range items {
			r.NotEqual(quote, item.Quote)
		}
		location, err := time.LoadLocation("Pacific/Kiritimati")
		r.NoError(err)
		items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow.In(location), 0, 40, false)
		r.NoError(err)
		r.Len(items, 40)
		r.Equal(quote, items[0].Quote)
		r.NotNil(items[0].DueOn)
		r.Equal("2026-08-22", *items[0].DueOn)
		seen := make(map[int64]bool)
		for _, item := range items {
			r.False(seen[item.ID])
			seen[item.ID] = true
		}
	})
	t.Run("submillisecond times", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "promise-page-times", false)
		_, persist := newCommitmentTestConversation(t, f)
		cfg, _ := commitmentTestConfig()
		for i := range 40 {
			persist(fmt.Sprintf("promise-%d", i), fmt.Sprintf("I will send report %d.", i), -time.Hour+time.Duration(i)*time.Microsecond)
		}
		applyCommitmentTestSources(t, f, cfg.Commitments, nil)
		items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 40, false)
		r.NoError(err)
		r.Len(items, 40)
		seen := make(map[int64]bool)
		for _, item := range items {
			r.False(seen[item.ID], "a commitment must occur only once")
			seen[item.ID] = true
		}
	})
}

// applyCommitmentTestSources records each source as one promise; due maps a
// source text to its stated date.
func applyCommitmentTestSources(t *testing.T, f personSweepApplyFixture, cfg peoplesweep.CommitmentConfig, due map[string]string) {
	t.Helper()
	r := require.New(t)
	_, profile := commitmentTestConfig()
	window, err := f.store.LoadPersonCommitmentWindow(t.Context(), f.personID, profile, cfg, personFactLedgerNow)
	r.NoError(err)
	r.NotEmpty(window.Sources)
	output := peoplesweep.ParsedCommitments{}
	for _, source := range window.Sources {
		promise := peoplesweep.CommitmentPromise{
			SourceID: source.ID, Direction: source.Direction, Quote: source.Text,
			Start: source.Start, End: source.Start + int64(len([]rune(source.Text))), Summary: "Keep the promise",
		}
		if date, ok := due[source.Text]; ok {
			promise.DueOn, promise.DuePhrase = new(date), new("by "+date)
		}
		output.Promises = append(output.Promises, promise)
	}
	_, err = f.store.ApplyPersonSweep(t.Context(), commitmentApplyRequest(t, f, window, cfg, output))
	r.NoError(err)
}

// applyCommitmentTestQuote is applyCommitmentTestSources for a model that
// quotes only quote, at each place it sits in each source.
func applyCommitmentTestQuote(t *testing.T, f personSweepApplyFixture, cfg peoplesweep.CommitmentConfig, quote string) {
	t.Helper()
	r := require.New(t)
	_, profile := commitmentTestConfig()
	window, err := f.store.LoadPersonCommitmentWindow(t.Context(), f.personID, profile, cfg, personFactLedgerNow)
	r.NoError(err)
	r.NotEmpty(window.Sources)
	output := peoplesweep.ParsedCommitments{}
	for _, source := range window.Sources {
		r.Contains(source.Text, quote)
		for at := 0; ; at += len(quote) {
			next := strings.Index(source.Text[at:], quote)
			if next < 0 {
				break
			}
			at += next
			start := source.Start + int64(len([]rune(source.Text[:at])))
			output.Promises = append(output.Promises, peoplesweep.CommitmentPromise{
				SourceID: source.ID, Direction: source.Direction, Quote: quote,
				Start: start, End: start + int64(len([]rune(quote))), Summary: "Keep the promise",
			})
		}
	}
	_, err = f.store.ApplyPersonSweep(t.Context(), commitmentApplyRequest(t, f, window, cfg, output))
	r.NoError(err)
}

func newCommitmentTestConversation(t *testing.T, f personSweepApplyFixture) (int64, func(string, string, time.Duration) int64) {
	t.Helper()
	r, ctx, st := require.New(t), t.Context(), f.store
	sourceID, persist := commitmentTestChat(t, st, "commitment-test", "direct")
	profile := f.request.Generation.Policy.ProviderPolicyFingerprint
	_, err := st.db.ExecContext(ctx, `UPDATE person_inference_profiles SET allow_sensitive = TRUE,
		allowed_sources = '["conversation_text"]', source_since = '2026-01-01' WHERE fingerprint = ?`, profile)
	r.NoError(err)
	_, _, err = st.GrantPersonCommitmentConsent(ctx, profile, "test")
	r.NoError(err)
	return sourceID, persist
}

// commitmentTestChat opens a direct chat between the owner and Alice in its
// own account and returns a function that archives a message from Alice.
func commitmentTestChat(t *testing.T, st *Store, identifier, chatID string) (int64, func(string, string, time.Duration) int64) {
	t.Helper()
	r, ctx := require.New(t), t.Context()
	source, err := st.GetOrCreateSource("whatsapp", identifier)
	r.NoError(err)
	owner, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	r.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	r.NoError(err)
	r.NoError(st.AddAccountIdentity(source.ID, "owner@example.test", "manual"))
	thread, err := st.EnsureConversationWithType(source.ID, chatID, "direct_chat", "Planning")
	r.NoError(err)
	r.NoError(st.EnsureConversationParticipant(thread, owner, "member"))
	r.NoError(st.EnsureConversationParticipant(thread, alice, "member"))
	return source.ID, func(key, text string, offset time.Duration) int64 {
		t.Helper()
		id, err := st.PersistMessageContext(ctx, &MessagePersistData{
			Message: &Message{
				SourceID: source.ID, ConversationID: thread, MessageType: "whatsapp", SourceMessageID: key,
				SenderID: sql.NullInt64{Int64: alice, Valid: true},
				SentAt:   sql.NullTime{Time: personFactLedgerNow.Add(offset), Valid: true},
			},
			BodyText: sql.NullString{String: text, Valid: true},
		})
		r.NoError(err)
		return id
	}
}

func nextCommitmentTestAttempt(t *testing.T, f personSweepApplyFixture, suffix string) personSweepApplyFixture {
	t.Helper()
	r, ctx, st := require.New(t), t.Context(), f.store
	_, err := st.EnsurePersonSweepWork(ctx, f.personID, true)
	r.NoError(err)
	lease, err := st.ClaimPersonSweep(ctx, peoplesweep.ClaimRequest{
		PersonID: f.personID, WorkerID: "commitment-page-worker", LeaseDuration: time.Hour,
	})
	r.NoError(err)
	r.NotNil(lease)
	f.lease, f.request.Lease = *lease, *lease
	f.attemptID += suffix
	f.request.AttemptID = f.attemptID
	envelopeHash, err := personSweepRawEnvelopeHash(f.request.CursorEnvelope)
	r.NoError(err)
	r.NoError(st.StartPersonSweepAttempt(ctx, peoplesweep.StartAttempt{
		ID: f.attemptID, RunID: f.runID, PersonID: f.personID, LeaseFence: lease.Fence,
		Mode: peoplesweep.RunIncremental, CursorEnvelope: f.request.CursorEnvelope,
		EnvelopeHash: envelopeHash, StartedAt: f.request.Generation.ResolvedAt,
	}))
	return f
}

func commitmentApplyRequest(t *testing.T, f personSweepApplyFixture, window peoplesweep.CommitmentWindow, cfg peoplesweep.CommitmentConfig, parsed peoplesweep.ParsedCommitments) peoplesweep.ApplyRequest {
	t.Helper()
	ctx, r := t.Context(), require.New(t)
	encoded, err := json.Marshal(parsed)
	r.NoError(err)
	parsed, err = peoplesweep.ParseCommitments(encoded, window)
	r.NoError(err)
	request := f.request
	request.CommitmentOnly = true
	request.Generation.Policy.AllowSensitive = true
	request.Budget = personSweepApplyBudget()
	request.Commitment = &peoplesweep.CommitmentResult{Window: window, Config: cfg, Output: parsed}
	if len(window.Sources) == 0 {
		return request
	}
	st := f.store
	profile := f.request.Generation.Policy.ProviderPolicyFingerprint
	reservation, err := st.ReservePersonSweepBudget(ctx, peoplesweep.BudgetReservationRequest{
		RunID: f.runID, AttemptID: f.attemptID, BatchOrdinal: 0, CallOrdinal: 0,
		Purpose: peoplesweep.ProviderCallPurposeCommitment, PersonID: f.personID,
		ProviderFingerprint: profile, UTCDate: personFactLedgerNow.Format(time.DateOnly), InputHash: strings.Repeat("c", 64),
		ItemCount: 1, EstimatedRequests: 1, EstimatedInputTokens: 3,
		EstimatedOutputTokens: 2, EstimatedCostMicroUSD: 5, Budget: request.Budget,
	})
	r.NoError(err)
	r.NoError(st.MarkPersonSweepBudgetStarted(ctx, reservation, f.lease))
	request.Generation.Provider, request.Generation.ProviderVersion = "fixture-provider", "provider-v1"
	request.Generation.Model, request.Generation.ModelVersion = "fixture-model", "model-v1"
	request.Batches = []peoplesweep.CompletedBatch{{
		Purpose: peoplesweep.ProviderCallPurposeCommitment, ReservationID: reservation.ID,
		InputHash: reservation.Request.InputHash, ProviderRequestID: f.attemptID,
		ProviderVersion: "provider-v1", ModelVersion: "model-v1",
		Usage: peoplesweep.TokenUsage{InputTokens: 2, OutputTokens: 1}, UsageKnown: true,
		ActualCostMicroUSD: 3, Latency: time.Second,
	}}
	request.Usage = peoplesweep.Usage{Requests: 1, InputTokens: 3, OutputTokens: 2, EstimatedCostMicroUSD: 5}
	return request
}

func TestCommitmentDiscoveryOversizedMessages(t *testing.T) {
	for _, journal := range []bool{false, true} {
		name := "backfill"
		if journal {
			name = "journal"
		}
		t.Run("ownership change preserves aged skip/"+name, func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "identity-aged-skip", false)
			source, persist := newCommitmentTestConversation(t, f)
			large := persist("large", strings.Repeat("x", 200)+" I will call.", -time.Hour)
			_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-time.Hour)), large)
			r.NoError(err)
			_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-time.Hour)), large)
			r.NoError(err)
			if !journal {
				_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`DELETE FROM person_sweep_changes WHERE person_id = ?`), f.personID)
				r.NoError(err)
			}
			cfg, profile := commitmentTestConfig()
			cfg.Commitments.MaxBytes = 30
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Contains(window.SkippedMessageIDs, large)
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
			r.NoError(err)
			r.NoError(f.store.AddAccountIdentity(source, "unrelated@example.test", "manual"))
			later := personFactLedgerNow.Add(31 * 24 * time.Hour)
			f = nextCommitmentTestAttempt(t, f, "-ownership")
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, later)
			r.NoError(err)
			request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
			request.Generation.ResolvedAt = later
			_, err = f.store.ApplyPersonSweep(ctx, request)
			r.NoError(err)
			_, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
			r.NoError(err)
			r.False(complete)
			cfg.Commitments.MaxBytes = 1000
			f = nextCommitmentTestAttempt(t, f, "-retry")
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, later)
			r.NoError(err)
			r.Len(window.Sources, 1)
			r.Equal(large, window.Sources[0].MessageID)
		})
	}
	t.Run("removed skipped message preserves ordinary results", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "removed-selected-skip", true)
		_, persist := newCommitmentTestConversation(t, f)
		id := persist("large", strings.Repeat("x", 200), -time.Hour)
		cfg, profile := commitmentTestConfig()
		cfg.Commitments.MaxBytes = 30
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Empty(window.Sources)
		r.Contains(window.SkippedMessageIDs, id)
		_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`DELETE FROM messages WHERE id = ?`), id)
		r.NoError(err)
		request := f.request
		request.Generation.Policy.AllowSensitive = true
		request.Commitment = &peoplesweep.CommitmentResult{Window: window, Config: cfg.Commitments}
		result, err := f.store.ApplyPersonSweep(ctx, request)
		r.NoError(err)
		r.Equal(1, result.Mutations.ClaimRowsInserted)
		var skipped, backfill int64
		r.NoError(f.store.db.QueryRowContext(ctx, f.store.Rebind(`SELECT COUNT(*) FROM person_commitment_skipped WHERE person_id = ?`), f.personID).Scan(&skipped))
		r.NoError(f.store.db.QueryRowContext(ctx, f.store.Rebind(`SELECT backfill_message_id FROM person_commitment_frontiers WHERE person_id = ?`), f.personID).Scan(&backfill))
		r.Zero(skipped)
		r.Equal(int64(-1), backfill)
	})
	for _, tc := range []struct {
		name    string
		journal bool
	}{{"backfill", false}, {"journal", true}} {
		t.Run(tc.name, func(t *testing.T) {
			r, a, ctx := require.New(t), assert.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "commitment-byte-boundary", false)
			_, persist := newCommitmentTestConversation(t, f)
			large := persist("large", strings.Repeat("\"", 30000)+" I will call.", -2*time.Hour)
			var secondLarge int64
			if tc.journal {
				secondLarge = persist("second-large", strings.Repeat("y", 90<<10), -90*time.Minute)
			}
			small := persist("small", "I will call.", -time.Hour)
			second := persist("second", "I will write.", -time.Hour)
			_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ? OR id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-2*time.Hour)), large, secondLarge)
			r.NoError(err)
			_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ? OR message_id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-2*time.Hour)), large, secondLarge)
			r.NoError(err)
			if !tc.journal {
				_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`DELETE FROM person_sweep_changes WHERE person_id = ?`), f.personID)
				r.NoError(err)
			}
			cfg, profile := commitmentTestConfig()
			cfg.Commitments.MaxBytes = 20
			cfg.Commitments.MaxItems = 1
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Len(window.Sources, 1)
			a.Equal(small, window.Sources[0].MessageID)
			parsed, err := peoplesweep.ParseCommitments([]byte(fmt.Sprintf(`{"promises":[{"source_id":%q,"direction":"owed_to","quote":"I will call.","start":0,"end":12,"summary":"Call","due_on":null,"due_phrase":null}]}`, window.Sources[0].ID)), window)
			r.NoError(err)
			request := commitmentApplyRequest(t, f, window, cfg.Commitments, parsed)
			_, err = f.store.ApplyPersonSweep(ctx, request)
			r.NoError(err)
			due, err := f.store.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt, cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.True(due, "an incomplete batch resumes before the minimum interval")
			items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, request.CompletedAt, 0, 5, false)
			r.NoError(err)
			r.Len(items, 1)
			a.Equal(small, items[0].AnchorMessageID)
			_, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.False(complete)
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Len(window.Sources, 1)
			a.Equal(second, window.Sources[0].MessageID)
			f = nextCommitmentTestAttempt(t, f, "-page")
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{Promises: []peoplesweep.CommitmentPromise{}}))
			r.NoError(err)
			later := persist("later", "I will reply.", 0)
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Len(window.Sources, 1)
			a.Equal(later, window.Sources[0].MessageID)
			f = nextCommitmentTestAttempt(t, f, "-later")
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
			r.NoError(err)
			_, complete, err = f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.False(complete)
			if !tc.journal {
				due, err := f.store.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt.Add(cfg.Commitments.MinInterval), cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
				r.NoError(err)
				a.False(due, "unchanged limits leave an oversized message pending")
			}
			cfg.Commitments.MaxBytes = 40 << 10
			f = nextCommitmentTestAttempt(t, f, "-still-too-large")
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Empty(window.Sources)
			request = commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
			_, err = f.store.ApplyPersonSweep(ctx, request)
			r.NoError(err)
			due, err = f.store.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt, cfg.Commitments.MinInterval, cfg.Commitments.Window, window.ScopeFingerprint)
			r.NoError(err)
			a.False(due, "a raised but insufficient byte limit leaves oversized messages unscheduled")
			cfg.Commitments.MaxBytes = 100 << 10
			due, err = f.store.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt, cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.True(due, "a raised byte limit schedules a retry immediately")
			laterNow := personFactLedgerNow.Add(31 * 24 * time.Hour)
			var foundLarge, foundSecond bool
			for i := range 10 {
				window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, laterNow)
				r.NoError(err)
				parsed := peoplesweep.ParsedCommitments{}
				for _, source := range window.Sources {
					a.True(source.MessageID == large || (tc.journal && source.MessageID == secondLarge), "already scanned message %d was sent again", source.MessageID)
					if source.MessageID == large {
						a.True(source.MatchesQuote("I will call.", 30001, 30013))
						parsed, err = peoplesweep.ParseCommitments([]byte(fmt.Sprintf(`{"promises":[{"source_id":%q,"direction":"owed_to","quote":"I will call.","start":30001,"end":30013,"summary":"Call","due_on":null,"due_phrase":null}]}`, source.ID)), window)
						r.NoError(err)
						foundLarge = true
					}
					if source.MessageID == secondLarge && tc.journal {
						foundSecond = true
					}
				}
				f = nextCommitmentTestAttempt(t, f, fmt.Sprintf("-larger-%d", i))
				request = commitmentApplyRequest(t, f, window, cfg.Commitments, parsed)
				request.Generation.ResolvedAt = laterNow
				_, err = f.store.ApplyPersonSweep(ctx, request)
				r.NoError(err)
				_, complete, err = f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
				r.NoError(err)
				if complete {
					break
				}
			}
			a.True(foundLarge)
			if tc.journal {
				a.True(foundSecond)
			}

			items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
			r.NoError(err)
			r.Len(items, 2)
			since, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			r.NotNil(since)
			a.Equal(laterNow.Add(-cfg.Commitments.Window), *since)
			a.True(complete)
			due, err = f.store.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt.Add(cfg.Commitments.MinInterval), cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.False(due, "a successful retry clears the scheduling trigger")
		})
	}

	t.Run("recent change to old oversized message", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "oversized-mutation", false)
		_, persist := newCommitmentTestConversation(t, f)
		age := -40 * 24 * time.Hour
		large := persist("large", strings.Repeat("x", 200)+" I will call.", age)
		_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(age)), large)
		r.NoError(err)
		_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-time.Hour)), large)
		r.NoError(err)
		cfg, profile := commitmentTestConfig()
		cfg.Commitments.MaxBytes, cfg.Commitments.MaxItems = 30, 1
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Empty(window.Sources)
		_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
		r.NoError(err)
		_, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
		r.NoError(err)
		r.False(complete)
	})

	for _, mutation := range []string{"edited", "deleted"} {
		t.Run(mutation+" skipped message clears gap", func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, mutation+"-skipped", false)
			_, persist := newCommitmentTestConversation(t, f)
			id := persist("large", strings.Repeat("x", 200), -time.Hour)
			cfg, profile := commitmentTestConfig()
			cfg.Commitments.MaxBytes = 30
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
			r.NoError(err)
			if mutation == "edited" {
				_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "I will call.", id)
			} else {
				_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET deleted_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow), id)
			}
			r.NoError(err)
			f = nextCommitmentTestAttempt(t, f, "-"+mutation)
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			if mutation == "edited" {
				r.Len(window.Sources, 1)
			} else {
				r.Empty(window.Sources)
			}
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
			r.NoError(err)
			_, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
			r.NoError(err)
			r.True(complete)
			if mutation == "edited" {
				cfg.Commitments.MaxBytes++
				window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
				r.NoError(err)
				r.Empty(window.Sources)
			}
		})
	}

	t.Run("retry preserves cutoff for pending changes", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "retry-cutoff", false)
		_, persist := newCommitmentTestConversation(t, f)
		large := persist("large", strings.Repeat("x", 200), -time.Hour)
		cfg, profile := commitmentTestConfig()
		cfg.Commitments.MaxBytes, cfg.Commitments.MaxItems = 30, 1
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
		r.NoError(err)
		waiting := persist("waiting", "I will call.", -time.Hour)
		_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-time.Hour)), waiting)
		r.NoError(err)
		_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-time.Hour)), waiting)
		r.NoError(err)
		cfg.Commitments.MaxBytes = 1000
		later := personFactLedgerNow.Add(31 * 24 * time.Hour)
		f = nextCommitmentTestAttempt(t, f, "-retry")
		window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, later)
		r.NoError(err)
		r.Len(window.Sources, 1)
		r.Equal(large, window.Sources[0].MessageID)
		request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
		request.Generation.ResolvedAt = later
		_, err = f.store.ApplyPersonSweep(ctx, request)
		r.NoError(err)
		window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, later)
		r.NoError(err)
		r.Len(window.Sources, 1)
		r.Equal(waiting, window.Sources[0].MessageID)
	})
}

// A paid optional result is discarded after revocation without losing its accounting.
func TestCommitmentApplyRevokedConsentRetainsPaidAccounting(t *testing.T) {
	r, a, ctx := require.New(t), assert.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "commitment-revoked", false)
	_, persist := newCommitmentTestConversation(t, f)
	const quote = "I will send the draft."
	persist("promise", quote, -time.Hour)
	cfg, profile := commitmentTestConfig()
	window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	r.Len(window.Sources, 1)
	parsed, err := peoplesweep.ParseCommitments([]byte(fmt.Sprintf(`{"promises":[{"source_id":%q,"direction":"owed_to","quote":%q,"start":0,"end":%d,"summary":"Send the draft","due_on":null,"due_phrase":null}]}`, window.Sources[0].ID, quote, len(quote))), window)
	r.NoError(err)
	request := commitmentApplyRequest(t, f, window, cfg.Commitments, parsed)
	revoked, err := f.store.RevokePersonCommitmentConsent(ctx, request.Generation.Policy.ProviderPolicyFingerprint, "test")
	r.NoError(err)
	r.True(revoked)
	result, err := f.store.ApplyPersonSweep(ctx, request)
	r.NoError(err)
	a.Equal(1, result.Mutations.BatchRowsReconciled)
	var commitments, frontiers, requests int
	r.NoError(f.store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM person_commitments").Scan(&commitments))
	r.NoError(f.store.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM person_commitment_frontiers").Scan(&frontiers))
	r.NoError(f.store.db.QueryRowContext(ctx, "SELECT actual_requests FROM person_sweep_batches WHERE attempt_id = ?", f.attemptID).Scan(&requests))
	a.Zero(commitments)
	a.Zero(frontiers)
	a.Equal(1, requests)
}

func TestCommitmentDiscoveryCoalescesBackfillAndJournal(t *testing.T) {
	t.Run("two pages", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "journal-repeat", false)
		_, persist := newCommitmentTestConversation(t, f)
		body := "I will call."
		first := persist("first", body, -2*time.Hour)
		cfg, profile := commitmentTestConfig()
		cfg.Commitments.MaxItems = 1
		second := persist("second", "I will write.", -time.Hour)
		_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), body+" tomorrow.", first)
		r.NoError(err)
		var got []int64
		for i := range 2 {
			if i > 0 {
				f = nextCommitmentTestAttempt(t, f, fmt.Sprintf("-next-%d", i))
			}
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Len(window.Sources, 1)
			got = append(got, window.Sources[0].MessageID)
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
			r.NoError(err)
			if i == 0 {
				_, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
				r.NoError(err)
				r.False(complete)
			}
		}
		r.Equal([]int64{second, first}, got)
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Empty(window.Sources)
	})
	t.Run("journal past one scan page", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "journal-many", false)
		_, persist := newCommitmentTestConversation(t, f)
		id := persist("repeated", "I will call.", -time.Hour)
		var last int64
		r.NoError(f.store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence), 0) FROM person_sweep_changes`).Scan(&last))
		_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
			INSERT INTO person_sweep_changes (sequence, person_id, source_lane, change_kind, message_id, recorded_at)
			SELECT ? + i, ?, 'conversation_text', 'upsert', ?, ? FROM n`),
			maxPersonSweepChangeScan+1, last, f.personID, id, f.store.dialect.TimestampParam(personFactLedgerNow))
		r.NoError(err)
		_, err = f.store.db.ExecContext(ctx, `UPDATE person_sweep_change_clock SET sequence = (SELECT MAX(sequence) FROM person_sweep_changes) WHERE singleton = TRUE`)
		r.NoError(err)
		cfg, profile := commitmentTestConfig()
		var ids []int64
		for i := range 2 {
			if i > 0 {
				f = nextCommitmentTestAttempt(t, f, "-next")
			}
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			for _, source := range window.Sources {
				ids = append(ids, source.MessageID)
			}
			request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
			_, err = f.store.ApplyPersonSweep(ctx, request)
			r.NoError(err)
		}
		r.Equal([]int64{id}, ids)
	})
}

func TestEditedCommitmentDecision(t *testing.T) {
	type promiseSpec struct {
		quote, summary string
		start          int64
	}
	type expectedPromise struct{ quote, state string }
	type rescanSpec struct {
		text          string
		promises      []promiseSpec
		want          []expectedPromise
		includeClosed bool
		mutation      string
		staleQuote    string
	}
	type testCase struct {
		name, initialText string
		initialPromises   []promiseSpec
		rescans           []rescanSpec
		initialStates     []string
		sqliteOnly        bool
	}
	const quote = "I will send it."
	const first, second = "I will send it.", "I will call."
	combined := first + " " + second
	cases := []testCase{
		{
			name: "overlap must not transfer a decision", initialText: combined,
			initialPromises: []promiseSpec{{quote: first, summary: "Send"}},
			rescans: []rescanSpec{
				{text: combined, promises: []promiseSpec{{quote: combined, summary: "Send and call"}}, want: []expectedPromise{{first, LoopStateDone}, {combined, LoopStateOpen}}, includeClosed: true},
				{text: combined, promises: []promiseSpec{{quote: second, summary: "Call", start: int64(len(first) + 1)}}, want: []expectedPromise{{first, LoopStateDone}, {combined, LoopStateOpen}, {second, LoopStateOpen}}, includeClosed: true},
			},
		},
		{
			name: "edited source retains stale open promise", initialText: first, initialStates: []string{LoopStateOpen},
			initialPromises: []promiseSpec{{quote: first, summary: "Send"}},
			rescans:         []rescanSpec{{text: second, promises: []promiseSpec{{quote: second, summary: "Call"}}, want: []expectedPromise{{first, LoopStateOpen}, {second, LoopStateOpen}}, staleQuote: first}},
		},
		{
			name: "deleted repetition", initialText: quote + " " + quote,
			initialPromises: []promiseSpec{{quote: quote, summary: "Send"}, {quote: quote, summary: "Send", start: int64(len(quote) + 1)}},
			rescans:         []rescanSpec{{text: quote, want: []expectedPromise{{quote, LoopStateDone}, {quote, LoopStateOpen}, {quote, LoopStateOpen}}, includeClosed: true, promises: []promiseSpec{{quote: quote, summary: "Send"}}}},
		},
		{
			name: "originally separate identical quotes keep decisions", initialText: quote + " " + quote,
			initialStates:   []string{LoopStateDone, LoopStateDone},
			initialPromises: []promiseSpec{{quote: quote, summary: "Send"}, {quote: quote, summary: "Send", start: int64(len(quote) + 1)}},
			rescans: []rescanSpec{{text: quote + " " + quote, includeClosed: true,
				promises: []promiseSpec{{quote: quote, summary: "Send"}, {quote: quote, summary: "Send", start: int64(len(quote) + 1)}},
				want:     []expectedPromise{{quote, LoopStateDone}, {quote, LoopStateDone}}}},
		},
		{
			name: "restored wording preserves decision", initialText: quote,
			initialPromises: []promiseSpec{{quote: quote, summary: "Send"}},
			rescans: []rescanSpec{
				{text: "Note. " + quote, want: []expectedPromise{{quote, LoopStateDone}}, includeClosed: true, promises: []promiseSpec{{quote: quote, summary: "Send", start: 6}}},
				{text: quote, want: []expectedPromise{{quote, LoopStateDone}}, includeClosed: true, promises: []promiseSpec{{quote: quote, summary: "Send"}}},
			},
		},
		{
			name: "ambiguous overlap retains decisions", initialText: combined, initialStates: []string{LoopStateDone, LoopStateSnoozed},
			initialPromises: []promiseSpec{{quote: first, summary: "Send"}, {quote: second, summary: "Call", start: int64(len(first) + 1)}},
			rescans:         []rescanSpec{{text: combined, want: []expectedPromise{{first, LoopStateDone}, {second, LoopStateSnoozed}, {combined, LoopStateOpen}}, includeClosed: true, promises: []promiseSpec{{quote: combined, summary: "Send and call"}}}},
		},
		{
			name: "new archive arrival", initialText: quote,
			initialPromises: []promiseSpec{{quote: quote, summary: "Send"}},
			rescans:         []rescanSpec{{text: quote, mutation: "new arrival", promises: []promiseSpec{{quote: quote, summary: "Send"}}, want: []expectedPromise{{quote, LoopStateOpen}}}},
		},
		{
			name: "reused ID archived later", initialText: quote, sqliteOnly: true,
			initialPromises: []promiseSpec{{quote: quote, summary: "Send"}},
			rescans: []rescanSpec{
				{text: quote, mutation: "correct sent time", includeClosed: true, promises: []promiseSpec{{quote: quote, summary: "Send"}}, want: []expectedPromise{{quote, LoopStateDone}}},
				{text: quote, mutation: "reuse ID", promises: []promiseSpec{{quote: quote, summary: "Send"}}, want: []expectedPromise{{quote, LoopStateOpen}}},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "edited-promise", false)
			if tc.sqliteOnly && f.store.IsPostgreSQL() {
				t.Skip("SQLite reuses the highest row ID")
			}
			_, persist := newCommitmentTestConversation(t, f)
			id := persist("promise", tc.initialText, -time.Hour)
			cfg, profile := commitmentTestConfig()
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Len(window.Sources, 1)
			initial := peoplesweep.ParsedCommitments{}
			for _, promise := range tc.initialPromises {
				initial.Promises = append(initial.Promises, peoplesweep.CommitmentPromise{
					SourceID: window.Sources[0].ID, Direction: peoplesweep.CommitmentOwedTo,
					Quote: promise.quote, Start: promise.start, End: promise.start + int64(len([]rune(promise.quote))), Summary: promise.summary,
				})
			}
			request := commitmentApplyRequest(t, f, window, cfg.Commitments, initial)
			_, err = f.store.ApplyPersonSweep(ctx, request)
			r.NoError(err)
			items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, request.CompletedAt, 0, 10, false)
			r.NoError(err)
			r.Len(items, len(initial.Promises))
			states := tc.initialStates
			if len(states) == 0 {
				states = []string{LoopStateDone}
			}
			for i, state := range states {
				if state == LoopStateOpen {
					continue
				}
				var until *time.Time
				if state == LoopStateSnoozed {
					value := request.CompletedAt.Add(24 * time.Hour)
					until = &value
				}
				_, err = f.store.DecidePersonCommitmentContext(ctx, items[i].ID, state, until, request.CompletedAt)
				r.NoError(err)
			}
			recorded := window.Sources[0].RecordedTime

			currentText := tc.initialText
			for i, rescan := range tc.rescans {
				switch rescan.mutation {
				case "correct sent time":
					_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET sent_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-2*time.Hour)), id)
					r.NoError(err)
				case "new arrival", "reuse ID":
					if rescan.mutation == "reuse ID" {
						_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`DELETE FROM messages WHERE id = ?`), id)
						r.NoError(err)
						r.Equal(id, persist("replacement", currentText, -time.Hour))
					}
					// A promise cites the row and its archive time, not a provider
					// ID, so a replacement row must be archived at another time.
					arrival := recorded.Add(time.Second)
					if rescan.mutation == "new arrival" {
						arrival = recorded.Add(time.Hour)
					}
					_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(arrival), id)
					r.NoError(err)
				}
				if rescan.text != currentText {
					_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), rescan.text, id)
					r.NoError(err)
					currentText = rescan.text
				}
				_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
				r.NoError(err)
				f = nextCommitmentTestAttempt(t, f, fmt.Sprintf("-rescan-%d", i))
				window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
				r.NoError(err)
				r.Len(window.Sources, 1)
				output := peoplesweep.ParsedCommitments{}
				for _, promise := range rescan.promises {
					output.Promises = append(output.Promises, peoplesweep.CommitmentPromise{
						SourceID: window.Sources[0].ID, Direction: peoplesweep.CommitmentOwedTo,
						Quote: promise.quote, Start: promise.start, End: promise.start + int64(len([]rune(promise.quote))), Summary: promise.summary,
					})
				}
				_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, output))
				r.NoError(err)
				items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, rescan.includeClosed)
				r.NoError(err)
				// Count each quote and state pair, so one row cannot satisfy
				// two expected promises.
				want, got := map[expectedPromise]int{}, map[expectedPromise]int{}
				for _, expected := range rescan.want {
					want[expected]++
				}
				for _, item := range items {
					got[expectedPromise{item.Quote, item.State}]++
					if item.Quote == rescan.staleQuote {
						r.Equal(personfacts.StatusStale, item.Freshness)
					}
				}
				r.Equal(want, got)
			}
		})
	}
}

func TestCommitmentScopeChanges(t *testing.T) {
	t.Run("narrow unfinished window", func(t *testing.T) {
		r, ctx := require.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "narrow-window", false)
		_, persist := newCommitmentTestConversation(t, f)
		persist("recent", "I will call.", -time.Hour)
		old := persist("old", "I will write.", -48*time.Hour)
		_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-48*time.Hour)), old)
		r.NoError(err)
		_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ?`), f.store.dialect.TimestampParam(personFactLedgerNow.Add(-48*time.Hour)), old)
		r.NoError(err)
		cfg, profile := commitmentTestConfig()
		cfg.Commitments.MaxItems = 1
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Len(window.Sources, 1)
		_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
		r.NoError(err)
		cfg.Commitments.Window = 24 * time.Hour
		cfg.Commitments.MaxItems = 60
		window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Len(window.Sources, 1)
		r.Equal("I will call.", window.Sources[0].Text)
	})
	t.Run("owner and window changes before one scan", func(t *testing.T) {
		r, a, ctx := require.New(t), assert.New(t), t.Context()
		f := newPersonSweepApplyFixture(t, "owner-and-window", false)
		source, persist := newCommitmentTestConversation(t, f)
		persist("large", strings.Repeat("x", 200)+" I will call.", -time.Hour)
		persist("recent", "I will write.", -2*time.Hour)
		persist("earlier", "I will visit.", -3*time.Hour)
		cfg, profile := commitmentTestConfig()
		cfg.Commitments.MaxBytes, cfg.Commitments.MaxItems = 30, 1
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{}))
		r.NoError(err)
		later := personFactLedgerNow.Add(cfg.Commitments.Window + 24*time.Hour)

		// The owner change alone keeps the unfinished window's cutoff and retries.
		r.NoError(f.store.AddAccountIdentity(source, "alias@example.test", "manual"))
		window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, later)
		r.NoError(err)
		a.False(window.ResetSkipped)
		a.True(window.SelectionAt.Before(later), "an owner change keeps the unfinished window's cutoff")

		// A search window change in the same gap drops both.
		cfg.Commitments.Window = 24 * time.Hour
		window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, later)
		r.NoError(err)
		a.True(window.ResetSkipped, "a new search window retries skipped messages")
		a.Equal(later, window.SelectionAt, "a new search window drops the old cutoff")
	})
	for _, expanded := range []string{"dates", "window", "batch"} {
		t.Run(expanded, func(t *testing.T) {
			r, a, ctx := require.New(t), assert.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "scope-"+expanded, false)
			st := f.store
			_, persist := newCommitmentTestConversation(t, f)
			id := persist("old-promise", "I will send the report.", -10*24*time.Hour)
			old := personFactLedgerNow.Add(-10 * 24 * time.Hour)
			_, err := st.db.ExecContext(ctx, st.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), st.dialect.TimestampParam(old), id)
			r.NoError(err)
			_, err = st.db.ExecContext(ctx, st.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ?`), st.dialect.TimestampParam(old), id)
			r.NoError(err)
			cfg, profile := commitmentTestConfig()
			profile.SourceSince = personFactLedgerNow.Add(-24 * time.Hour).Format(time.DateOnly)
			if expanded != "dates" {
				profile.SourceSince = "2026-01-01"
				cfg.Commitments.Window = 24 * time.Hour
			}
			window, err := st.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Empty(window.Sources)
			request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
			_, err = st.ApplyPersonSweep(ctx, request)
			r.NoError(err)
			_, complete, err := st.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
			r.NoError(err)
			a.True(complete)
			var through, observed int64
			err = st.db.QueryRowContext(ctx, `SELECT through_sequence, observed_sequence FROM person_commitment_frontiers WHERE person_id = ?`, f.personID).Scan(&through, &observed)
			r.NoError(err)
			a.Zero(through)
			a.Equal(window.ThroughSequence, observed)
			if expanded == "dates" {
				due, err := st.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt.Add(cfg.Commitments.MinInterval), cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
				r.NoError(err)
				a.False(due)
			}
			due, err := st.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt.Add(cfg.Commitments.Window), cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.True(due)
			switch expanded {
			case "dates":
				profile.SourceSince = "2026-01-01"
			case "window":
				cfg.Commitments.Window = 30 * 24 * time.Hour
			default:
				cfg.Commitments.MaxItems++
			}
			due, err = st.PersonCommitmentsDue(ctx, f.personID, request.CompletedAt, cfg.Commitments.MinInterval, cfg.Commitments.Window, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			if expanded == "batch" {
				a.False(due, "batch sizing does not invalidate discovery progress")
			} else {
				a.True(due, "scope changes do not wait out the old minimum interval")
			}
			_, complete, err = st.PersonCommitmentDiscoveryContext(ctx, f.personID, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
			r.NoError(err)
			a.Equal(expanded == "batch", complete)
			window, err = st.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			if expanded == "batch" {
				a.Empty(window.Sources, "batch sizing preserves progress without widening eligibility")
			} else {
				r.Len(window.Sources, 1)
				a.Equal(id, window.Sources[0].MessageID)
			}
		})
	}
}

func TestCommitmentScopeRetrack(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "restart-retrack", false)
	_, persist := newCommitmentTestConversation(t, f)

	cfg, profile := commitmentTestConfig()
	window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	r.Empty(window.Sources)
	request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})

	_, err = f.store.ApplyPersonSweep(ctx, request)
	r.NoError(err)

	_, err = f.store.SetPersonTrackingContext(ctx, f.personID, false)
	r.NoError(err)
	persist("promise", "I will call.", -time.Hour)
	_, err = f.store.SetPersonTrackingContext(ctx, f.personID, true)
	r.NoError(err)
	window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	r.Len(window.Sources, 1)
	r.Equal("I will call.", window.Sources[0].Text)
}

func TestCommitmentDiscoveryRestartsWhenOwnershipChangesDuringScan(t *testing.T) {
	for _, mutation := range []string{"add identity", "link alias", "merge alias", "create owner profile"} {
		t.Run(mutation, func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "identity-during-discovery", false)
			source, persist := newCommitmentTestConversation(t, f)
			owner, err := f.store.EnsureParticipant("owner@example.test", "Owner", "example.test")
			r.NoError(err)
			var ownerPerson *Person
			if mutation != "create owner profile" {
				ownerPerson, _, err = f.store.CreatePersonFromParticipant(owner)
				r.NoError(err)
			}
			alias, err := f.store.EnsureParticipant("alias@example.test", "Alias", "example.test")
			r.NoError(err)
			if mutation == "create owner profile" {
				// Both addresses are linked before either has a profile.
				_, err = f.store.LinkParticipants(owner, alias)
				r.NoError(err)
			}
			var aliasPerson *Person
			if mutation == "merge alias" {
				aliasPerson, _, err = f.store.CreatePersonFromParticipant(alias)
				r.NoError(err)
			}
			alice, err := f.store.EnsureParticipant("alice@example.com", "Alice", "example.com")
			r.NoError(err)
			thread, err := f.store.EnsureConversationWithType(source, "alias-chat", "direct_chat", "Alias chat")
			r.NoError(err)
			r.NoError(f.store.EnsureConversationParticipant(thread, alias, "member"))
			r.NoError(f.store.EnsureConversationParticipant(thread, alice, "member"))
			_, err = f.store.PersistMessageContext(ctx, &MessagePersistData{Message: &Message{
				SourceID: source, ConversationID: thread, MessageType: "whatsapp", SourceMessageID: "alias-promise",
				SenderID: sql.NullInt64{Int64: alice, Valid: true}, SentAt: sql.NullTime{Time: personFactLedgerNow.Add(-time.Hour), Valid: true},
			}, BodyText: sql.NullString{String: "I will write.", Valid: true}})
			r.NoError(err)
			if mutation == "add identity" {
				_, err = f.store.RemoveAccountIdentity(source, "owner@example.test")
				r.NoError(err)
			}
			persist("known-promise", "I will call.", -time.Hour)
			persist("inflight-promise", "I will return.", -time.Minute)
			cfg, profile := commitmentTestConfig()
			cfg.Commitments.MaxItems = 1
			scope := peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments)
			priorSince := personFactLedgerNow.Add(-60 * 24 * time.Hour)
			_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`INSERT INTO person_commitment_frontiers (person_id, through_sequence, processed_at, backfill_message_id, scope_fingerprint, discovery_since) VALUES (?, 0, ?, -1, ?, ?)`), f.personID, f.store.dialect.TimestampParam(personFactLedgerNow), scope, f.store.dialect.TimestampParam(priorSince))
			r.NoError(err)
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
			switch mutation {
			case "add identity":
				r.NoError(f.store.AddAccountIdentity(source, "owner@example.test", "manual"))
			case "link alias":
				_, err = f.store.LinkParticipants(owner, alias)
				r.NoError(err)
			case "create owner profile":
				_, _, err = f.store.CreatePersonFromParticipant(owner)
				r.NoError(err)
			default:
				survivor, err := f.store.GetPersonContext(ctx, ownerPerson.ID)
				r.NoError(err)
				absorbed, err := f.store.GetPersonContext(ctx, aliasPerson.ID)
				r.NoError(err)
				_, err = f.store.MergePersonsContext(ctx, PersonMergeRequest{SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
					ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision, Actor: "test", IdempotencyKey: "alias-merge"})
				r.NoError(err)
			}
			result, err := f.store.ApplyPersonSweep(ctx, request)
			r.NoError(err)
			r.Equal(peoplesweep.FailureArchiveGap, result.CommitmentFailureClass)
			var ownerChanged bool
			r.NoError(f.store.db.QueryRowContext(ctx, f.store.Rebind(`SELECT owner_scope_changed FROM person_commitment_frontiers WHERE person_id = ?`), f.personID).Scan(&ownerChanged))
			r.True(ownerChanged)
			since, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, window.ScopeFingerprint)
			r.NoError(err)
			r.NotNil(since)
			r.Equal(priorSince, *since)
			r.False(complete)
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Zero(window.BackfillMessageID)
			r.Equal(priorSince.Add(cfg.Commitments.Window), window.SelectionAt)
			cfg.Commitments.MaxItems = 60
			window, err = f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			if mutation == "add identity" {
				r.Len(window.Sources, 2)
			} else {
				r.Len(window.Sources, 3)
			}
			f = nextCommitmentTestAttempt(t, f, "-rescan")
			var promises []peoplesweep.CommitmentPromise
			for _, source := range window.Sources {
				promises = append(promises, peoplesweep.CommitmentPromise{SourceID: source.ID, Direction: peoplesweep.CommitmentOwedTo, Quote: source.Text, Start: 0, End: int64(len(source.Text)), Summary: source.Text})
			}
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{Promises: promises}))
			r.NoError(err)
			items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, request.CompletedAt, 0, 10, true)
			r.NoError(err)
			states := map[string]string{}
			for _, item := range items {
				states[item.Quote] = item.State
			}
			r.Equal(LoopStateOpen, states["I will return."])
			if mutation != "add identity" {
				r.Equal(LoopStateOpen, states["I will write."])
			}
		})
	}
}

func TestCommitmentApplyIdentityRevisionLock(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "identity-frontier-lock", false)
	if !f.store.IsPostgreSQL() {
		t.Skip("PostgreSQL row locks")
	}
	source, _ := newCommitmentTestConversation(t, f)
	cfg, profile := commitmentTestConfig()
	window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	request := commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{})
	tx, err := f.store.db.BeginTx(ctx, nil)
	r.NoError(err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var blocker int
	r.NoError(tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&blocker))
	_, err = tx.ExecContext(ctx, `UPDATE archive_metadata SET value = value WHERE key = 'identity_revision'`)
	r.NoError(err)
	applyDone := make(chan error, 1)
	go func() { _, err := f.store.ApplyPersonSweep(ctx, request); applyDone <- err }()
	var pid int
	r.Eventually(func() bool {
		return f.store.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(pid), 0) FROM pg_stat_activity WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))`, blocker).Scan(&pid) == nil && pid != 0
	}, 5*time.Second, 10*time.Millisecond)
	removeDone := make(chan error, 1)
	go func() { _, _, err := f.store.RemoveSourceSerialized(ctx, source); removeDone <- err }()
	r.Eventually(func() bool {
		var waiting int
		return f.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))`, blocker).Scan(&waiting) == nil && waiting >= 2
	}, 5*time.Second, 10*time.Millisecond)
	// Source removal locks sync_runs after the identity row, so a waiter
	// already holding sync_runs or people could deadlock with it.
	for _, table := range []string{"persons", "sync_runs"} {
		var holds bool
		r.NoError(f.store.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid WHERE a.datname = current_database() AND $1 = ANY(pg_blocking_pids(a.pid)) AND l.relation = $2::regclass AND l.granted)`, blocker, table).Scan(&holds))
		r.False(holds, "neither blocked operation may lock %s before identity", table)
	}
	r.NoError(tx.Commit())
	r.NoError(<-applyDone)
	r.NoError(<-removeDone)
}

func TestDeletedMessageErasesPromiseQuote(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "erase-promise", false)
	_, persist := newCommitmentTestConversation(t, f)
	kept := persist("kept", "I will send the deck.", -2*time.Hour)
	removed := persist("removed", "I will call Monday.", -time.Hour)
	cfg, profile := commitmentTestConfig()
	window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
	r.NoError(err)
	r.Len(window.Sources, 2)
	parsed := peoplesweep.ParsedCommitments{}
	for _, source := range window.Sources {
		parsed.Promises = append(parsed.Promises, peoplesweep.CommitmentPromise{
			SourceID: source.ID, Direction: peoplesweep.CommitmentOwedTo, Quote: source.Text,
			Start: source.Start, End: source.Start + int64(len([]rune(source.Text))), Summary: "Follow up",
		})
	}
	_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, parsed))
	r.NoError(err)

	_, err = f.store.MergeDuplicates(ctx, kept, []int64{removed}, "erase-promise")
	r.NoError(err)
	_, err = f.store.DeleteDedupedBatchContext(ctx, "erase-promise")
	r.NoError(err)

	excerpts := map[string]string{}
	rows, err := f.store.db.QueryContext(ctx, `SELECT source_ref, excerpt FROM person_fact_evidence WHERE source_class = 'archive'`)
	r.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ref, excerpt string
		r.NoError(rows.Scan(&ref, &excerpt))
		excerpts[ref] = excerpt
	}
	r.NoError(rows.Err())
	assert.Equal(t, map[string]string{
		personfacts.CommitmentMessageRefPrefix + strconv.FormatInt(kept, 10):    "I will send the deck.",
		personfacts.CommitmentMessageRefPrefix + strconv.FormatInt(removed, 10): "",
	}, excerpts)
}

func TestCommitmentDecisionSurvivesSourceMerge(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "source-merge-promise", false)
	from, persist := newCommitmentTestConversation(t, f)
	persist("promise", "I will call Monday.", -time.Hour)
	cfg, profile := commitmentTestConfig()
	apply := func() {
		t.Helper()
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Len(window.Sources, 1)
		source := window.Sources[0]
		_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{Promises: []peoplesweep.CommitmentPromise{{
			SourceID: source.ID, Direction: peoplesweep.CommitmentOwedTo, Quote: source.Text,
			Start: source.Start, End: source.Start + int64(len([]rune(source.Text))), Summary: "Call",
		}}}))
		r.NoError(err)
	}
	apply()
	items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, false)
	r.NoError(err)
	r.Len(items, 1)
	_, err = f.store.DecidePersonCommitmentContext(ctx, items[0].ID, LoopStateDone, nil, personFactLedgerNow)
	r.NoError(err)

	into, err := f.store.GetOrCreateSource("whatsapp", "commitment-merge-target")
	r.NoError(err)
	r.NoError(f.store.AddAccountIdentity(into.ID, "owner@example.test", "manual"))
	_, err = f.store.MergeSourcesContext(ctx, MergeSourcesRequest{FromSourceID: from, IntoSourceID: into.ID})
	r.NoError(err)

	assertDone := func() {
		t.Helper()
		got, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, true)
		r.NoError(err)
		r.Len(got, 1)
		assert.Equal(t, items[0].ID, got[0].ID)
		assert.Equal(t, LoopStateDone, got[0].State)
	}
	assertDone()
	// Rediscovery after the merge finds the same promise, not a new one.
	_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
	r.NoError(err)
	f = nextCommitmentTestAttempt(t, f, "-merged")
	apply()
	assertDone()
}

// An IMAP relocation, adoption or rekey changes a message's provider ID and
// keeps its row. The promise it cites keeps listing with the owner's decision,
// and rediscovery finds the same promise rather than a second open one.
func TestCommitmentDecisionSurvivesIMAPRekey(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state string
		until *time.Time
	}{
		{"done", LoopStateDone, nil},
		{"snoozed", LoopStateSnoozed, new(personFactLedgerNow.Add(24 * time.Hour))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "imap-rekey-"+tc.name, false)
			st := f.store
			profile := f.request.Generation.Policy.ProviderPolicyFingerprint
			_, err := st.db.ExecContext(ctx, `UPDATE person_inference_profiles SET allow_sensitive = TRUE,
				allowed_sources = '["conversation_text"]', source_since = '2026-01-01' WHERE fingerprint = ?`, profile)
			r.NoError(err)
			_, _, err = st.GrantPersonCommitmentConsent(ctx, profile, "test")
			r.NoError(err)
			source, err := st.GetOrCreateSource("imap", "owner@example.test")
			r.NoError(err)
			r.NoError(st.AddAccountIdentity(source.ID, "owner@example.test", "manual"))
			owner, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
			r.NoError(err)
			alice, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
			r.NoError(err)
			thread, err := st.EnsureConversationWithType(source.ID, "sent-thread", "email_thread", "Plan")
			r.NoError(err)
			id, err := st.PersistMessageContext(ctx, &MessagePersistData{
				Message: &Message{SourceID: source.ID, ConversationID: thread, MessageType: MessageTypeEmail, SourceMessageID: "uidvalidity-1/7",
					SenderID: sql.NullInt64{Int64: owner, Valid: true}, IsFromMe: true,
					SentAt: sql.NullTime{Time: personFactLedgerNow.Add(-time.Hour), Valid: true}},
				BodyText: sql.NullString{String: "I will call Monday.", Valid: true},
				Recipients: []RecipientSet{
					{Type: "from", ParticipantIDs: []int64{owner}, EmailAddresses: []string{"owner@example.test"}},
					{Type: "to", ParticipantIDs: []int64{alice}, EmailAddresses: []string{"alice@example.com"}},
				},
			})
			r.NoError(err)
			labels, err := st.EnsureLabelsBatch(ctx, source.ID, map[string]LabelInfo{"Sent": {Name: "Sent", Type: "system", SystemRole: LabelSystemRoleSent}})
			r.NoError(err)
			r.NoError(st.AddMessageLabels(ctx, id, []int64{labels["Sent"]}))

			cfg, cprofile := commitmentTestConfig()
			apply := func() {
				t.Helper()
				window, err := st.LoadPersonCommitmentWindow(ctx, f.personID, cprofile, cfg.Commitments, personFactLedgerNow)
				r.NoError(err)
				r.Len(window.Sources, 1)
				source := window.Sources[0]
				_, err = st.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{Promises: []peoplesweep.CommitmentPromise{{
					SourceID: source.ID, Direction: source.Direction, Quote: source.Text,
					Start: source.Start, End: source.Start + int64(len([]rune(source.Text))), Summary: "Call",
				}}}))
				r.NoError(err)
			}
			apply()
			items, err := st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, false)
			r.NoError(err)
			r.Len(items, 1)
			_, err = st.DecidePersonCommitmentContext(ctx, items[0].ID, tc.state, tc.until, personFactLedgerNow)
			r.NoError(err)

			rekeyed, err := st.RekeyMessageSourceID(ctx, id, "uidvalidity-1/7", "uidvalidity-2/3")
			r.NoError(err)
			r.True(rekeyed)

			assertDecision := func() {
				t.Helper()
				got, err := st.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, true)
				r.NoError(err)
				r.Len(got, 1)
				assert.Equal(t, items[0].ID, got[0].ID)
				assert.Equal(t, tc.state, got[0].State)
			}
			assertDecision()
			// Rediscovery after the rekey finds the same promise, not a new one.
			_, err = st.db.ExecContext(ctx, st.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
			r.NoError(err)
			f = nextCommitmentTestAttempt(t, f, "-rekeyed")
			apply()
			assertDecision()
		})
	}
}

// A source merge that hides a copy of a cited message keeps the promise that
// cites either copy, lists the copies' promises as one with the owner's
// decision, and keeps that decision when the visible copy is rediscovered.
func TestCommitmentDecisionSurvivesDuplicateSourceMerge(t *testing.T) {
	const quote, chat = "I will call Monday.", "!planning:example.test"
	setup := func(t *testing.T, name string) (personSweepApplyFixture, peoplesweep.CommitmentConfig) {
		t.Helper()
		f := newPersonSweepApplyFixture(t, name, false)
		newCommitmentTestConversation(t, f)
		cfg, _ := commitmentTestConfig()
		return f, cfg.Commitments
	}
	copyIn := func(t *testing.T, f personSweepApplyFixture, account string) (int64, int64) {
		t.Helper()
		source, persist := commitmentTestChat(t, f.store, account, chat)
		return source, persist(account+"-copy", quote, -time.Hour)
	}
	merge := func(t *testing.T, f personSweepApplyFixture, from, into int64) {
		t.Helper()
		_, err := f.store.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: from, IntoSourceID: into})
		require.NoError(t, err)
	}
	list := func(t *testing.T, f personSweepApplyFixture, includeClosed bool) []PersonCommitment {
		t.Helper()
		items, err := f.store.ListPersonCommitmentsContext(t.Context(), f.personID, personFactLedgerNow, 0, 10, includeClosed)
		require.NoError(t, err)
		return items
	}
	decide := func(t *testing.T, f personSweepApplyFixture, id int64, state string) {
		t.Helper()
		_, err := f.store.DecidePersonCommitmentContext(t.Context(), id, state, nil, personFactLedgerNow)
		require.NoError(t, err)
	}
	rediscover := func(t *testing.T, f personSweepApplyFixture, cfg peoplesweep.CommitmentConfig) personSweepApplyFixture {
		t.Helper()
		_, err := f.store.db.ExecContext(t.Context(), f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
		require.NoError(t, err)
		f = nextCommitmentTestAttempt(t, f, "-rediscovered")
		applyCommitmentTestSources(t, f, cfg, nil)
		return f
	}
	walkOpen := func(t *testing.T, f personSweepApplyFixture) []PersonCommitment {
		t.Helper()
		var open []PersonCommitment
		require.NoError(t, f.store.WalkOpenPersonCommitments(t.Context(), personFactLedgerNow, func(c PersonCommitment) error {
			open = append(open, c)
			return nil
		}))
		return open
	}
	assertOneDone := func(t *testing.T, f personSweepApplyFixture, visible int64) PersonCommitment {
		t.Helper()
		assert.Empty(t, list(t, f, false), "no copy of the done promise reopens")
		all := list(t, f, true)
		require.Len(t, all, 1, "the copies list as one promise")
		assert.Equal(t, LoopStateDone, all[0].State)
		assert.Equal(t, visible, all[0].AnchorMessageID, "the promise links the visible copy")
		return all[0]
	}

	t.Run("decided copy is hidden", func(t *testing.T) {
		f, cfg := setup(t, "merge-hidden-copy")
		from, _ := copyIn(t, f, "copy-from")
		applyCommitmentTestSources(t, f, cfg, nil)
		items := list(t, f, false)
		require.Len(t, items, 1)
		decide(t, f, items[0].ID, LoopStateDone)
		into, kept := copyIn(t, f, "copy-into")
		merge(t, f, from, into)

		assert.Equal(t, items[0].ID, assertOneDone(t, f, kept).ID)
		decide(t, f, items[0].ID, LoopStateDone)
		f = rediscover(t, f, cfg)
		assert.Equal(t, items[0].ID, assertOneDone(t, f, kept).ID)
	})

	t.Run("kept copy moves its quote", func(t *testing.T) {
		f, cfg := setup(t, "merge-moved-quote")
		from, _ := copyIn(t, f, "copy-from")
		applyCommitmentTestSources(t, f, cfg, nil)
		items := list(t, f, false)
		require.Len(t, items, 1)
		decide(t, f, items[0].ID, LoopStateDone)
		into, kept := copyIn(t, f, "copy-into")
		merge(t, f, from, into)
		// Text added before the quote moves it in the kept copy, so the copy
		// found again cites it elsewhere.
		_, err := f.store.db.ExecContext(t.Context(), f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "Note. "+quote, kept)
		require.NoError(t, err)
		_, err = f.store.db.ExecContext(t.Context(), f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
		require.NoError(t, err)
		f = nextCommitmentTestAttempt(t, f, "-rediscovered")
		applyCommitmentTestQuote(t, f, cfg, quote)
		all := list(t, f, true)
		require.Len(t, all, 1, "the copies list as one promise")
		assert.Equal(t, LoopStateDone, all[0].State)
		assert.Empty(t, walkOpen(t, f), "the decided copy keeps the moved one unfiled")
	})

	t.Run("a repeated quote keeps its place", func(t *testing.T) {
		f, cfg := setup(t, "merge-repeated-quote")
		twice := func(account string) int64 {
			source, persist := commitmentTestChat(t, f.store, account, chat)
			persist(account+"-copy", quote+" "+quote, -time.Hour)
			return source
		}
		from := twice("copy-from")
		applyCommitmentTestQuote(t, f, cfg, quote)
		into := twice("copy-into")
		merge(t, f, from, into)
		_, err := f.store.db.ExecContext(t.Context(), f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
		require.NoError(t, err)
		f = nextCommitmentTestAttempt(t, f, "-rediscovered")
		applyCommitmentTestQuote(t, f, cfg, quote)
		items := list(t, f, false)
		require.Len(t, items, 2, "each place the quote repeats is its own promise")
		// Deciding one place decides its copy, not the other place's.
		first := slices.MinFunc(items, func(a, b PersonCommitment) int { return cmp.Compare(a.Start, b.Start) })
		decide(t, f, first.ID, LoopStateDone)
		open := list(t, f, false)
		require.Len(t, open, 1, "deciding one place leaves the other open")
		assert.NotEqual(t, first.Start, open[0].Start)
	})

	t.Run("decided copy is kept", func(t *testing.T) {
		f, cfg := setup(t, "merge-kept-copy")
		from, _ := copyIn(t, f, "copy-from")
		into, kept := copyIn(t, f, "copy-into")
		applyCommitmentTestSources(t, f, cfg, nil)
		items := list(t, f, false)
		require.Len(t, items, 2, "each account's copy is its own promise before the merge")
		decided := items[slices.IndexFunc(items, func(c PersonCommitment) bool { return c.AnchorMessageID == kept })]
		decide(t, f, decided.ID, LoopStateDone)
		merge(t, f, from, into)

		assert.Equal(t, decided.ID, assertOneDone(t, f, kept).ID)
		other := items[slices.IndexFunc(items, func(c PersonCommitment) bool { return c.ID != decided.ID })]
		filing, keys, err := f.store.PersonCommitmentFilingContext(t.Context(), other.ID, personFactLedgerNow)
		require.NoError(t, err)
		assert.Equal(t, decided.ID, filing.ID, "filing either copy files the copy the list shows")
		assert.Equal(t, LoopStateDone, filing.State)
		hidden, err := f.store.GetPersonCommitmentContext(t.Context(), other.ID, personFactLedgerNow)
		require.NoError(t, err)
		assert.NotEqual(t, filing.SourceKey, hidden.SourceKey)
		assert.Equal(t, []string{filing.SourceKey, hidden.SourceKey}, keys, "an issue filed under either copy's key stands")
		_, err = f.store.db.ExecContext(t.Context(), f.store.Rebind(`UPDATE message_bodies SET body_text = '' WHERE message_id = ?`), kept)
		require.NoError(t, err)
		for _, copy := range []PersonCommitment{filing, hidden} {
			keys, err := f.store.PersonCommitmentSavedKeysContext(t.Context(), copy.ID)
			require.NoError(t, err)
			assert.ElementsMatch(t, []string{filing.SourceKey, hidden.SourceKey}, keys)
		}
		_, err = f.store.db.ExecContext(t.Context(), f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), quote, kept)
		require.NoError(t, err)
		f = rediscover(t, f, cfg)
		assertOneDone(t, f, kept)
		assert.Empty(t, walkOpen(t, f), "a decided copy keeps the other unfiled")
		decide(t, f, decided.ID, LoopStateOpen)
		reopened := list(t, f, false)
		assert.Len(t, reopened, 1, "reopening one copy reopens the promise once")
		walked := walkOpen(t, f)
		require.Len(t, walked, 1, "the copies file as one promise")
		assert.Equal(t, reopened[0].ID, walked[0].ID)
	})

	t.Run("successive merges", func(t *testing.T) {
		f, cfg := setup(t, "merge-chain")
		first, _ := copyIn(t, f, "copy-first")
		applyCommitmentTestSources(t, f, cfg, nil)
		items := list(t, f, false)
		require.Len(t, items, 1)
		decide(t, f, items[0].ID, LoopStateDone)
		second, _ := copyIn(t, f, "copy-second")
		third, last := copyIn(t, f, "copy-third")
		merge(t, f, first, second)
		merge(t, f, second, third)

		assert.Equal(t, items[0].ID, assertOneDone(t, f, last).ID)
		decide(t, f, items[0].ID, LoopStateOpen)
		assert.Len(t, list(t, f, false), 1, "the decision stays reachable after both merges")
	})
}

// Identical promises in unmerged copies stay separate, and resolving them as
// copies must not hydrate each one's source: only a copy hidden by a
// source merge can fold into the promise.
func TestCommitmentCopiesSkipUnmergedPromisesBeforeLoading(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "copies-unmerged", false)
	newCommitmentTestConversation(t, f)
	const quote, chat = "I will call Monday.", "!planning:example.test"
	for _, account := range []string{"copy-a", "copy-b", "copy-c", "copy-d"} {
		_, persist := commitmentTestChat(t, f.store, account, chat)
		persist(account+"-msg", quote, -time.Hour)
	}
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, false)
	r.NoError(err)
	r.Len(items, 4, "unmerged copies are separate promises")

	ConfigureSQLLogging(SQLLogOptions{FullTrace: true, MaxStmtChars: 10_000})
	var trace bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&trace, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		ConfigureSQLLogging(SQLLogOptions{})
	})
	copies, err := f.store.commitmentCopies(ctx, items[0], personFactLedgerNow)
	r.NoError(err)
	assert.Empty(t, copies)
	assert.Zero(t, strings.Count(trace.String(), "FROM message_bodies"),
		"unmerged candidates must not hydrate their source")
}

func TestCommitmentMergedCopiesPreferFreshEvidence(t *testing.T) {
	for _, state := range []string{LoopStateOpen, LoopStateDone, LoopStateSnoozed} {
		t.Run(state, func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "merge-fresh-"+state, false)
			newCommitmentTestConversation(t, f)
			const quote, chat = "I will call Monday.", "!planning:example.test"
			from, persistFrom := commitmentTestChat(t, f.store, "copy-from", chat)
			persistFrom("from-copy", quote, -time.Hour)
			into, persistInto := commitmentTestChat(t, f.store, "copy-into", chat)
			kept := persistInto("into-copy", quote, -time.Hour)
			cfg, _ := commitmentTestConfig()
			applyCommitmentTestSources(t, f, cfg.Commitments, nil)
			items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, true)
			r.NoError(err)
			r.Len(items, 2)
			_, err = f.store.MergeSourcesContext(ctx, MergeSourcesRequest{FromSourceID: from, IntoSourceID: into})
			r.NoError(err)
			if state != LoopStateOpen {
				var until *time.Time
				if state == LoopStateSnoozed {
					u := personFactLedgerNow.Add(time.Hour)
					until = &u
				}
				_, err = f.store.DecidePersonCommitmentContext(ctx, items[0].ID, state, until, personFactLedgerNow)
				r.NoError(err)
			}
			_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), quote+" More text.", kept)
			r.NoError(err)
			_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
			r.NoError(err)
			f = nextCommitmentTestAttempt(t, f, "-rediscovered")
			_, profile := commitmentTestConfig()
			window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
			r.NoError(err)
			r.Len(window.Sources, 1)
			_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{Promises: []peoplesweep.CommitmentPromise{{
				SourceID: window.Sources[0].ID, Direction: peoplesweep.CommitmentOwedTo, Quote: quote,
				Start: 0, End: int64(len(quote)), Summary: "Call",
			}}}))
			r.NoError(err)
			items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, true)
			r.NoError(err)
			r.Len(items, 1)
			assert.Equal(t, state, items[0].State)
			assert.Equal(t, personfacts.StatusFresh, items[0].Freshness)
			assert.Equal(t, kept, items[0].AnchorMessageID)
		})
	}
}

// Fact history checks each recorded promise against its own citation. After an
// edit shifts an unchanged quote, the older record no longer matches the
// source while the rediscovered one does.
func TestCommitmentHistoryChecksEachRecordCitation(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "history-shift", false)
	_, persist := newCommitmentTestConversation(t, f)
	const quote = "I will call."
	id := persist("shifted", quote, -time.Hour)
	cfg, profile := commitmentTestConfig()
	apply := func(start int64) {
		t.Helper()
		window, err := f.store.LoadPersonCommitmentWindow(ctx, f.personID, profile, cfg.Commitments, personFactLedgerNow)
		r.NoError(err)
		r.Len(window.Sources, 1)
		_, err = f.store.ApplyPersonSweep(ctx, commitmentApplyRequest(t, f, window, cfg.Commitments, peoplesweep.ParsedCommitments{Promises: []peoplesweep.CommitmentPromise{{
			SourceID: window.Sources[0].ID, Direction: peoplesweep.CommitmentOwedTo, Quote: quote,
			Start: start, End: start + int64(len([]rune(quote))), Summary: "Call",
		}}}))
		r.NoError(err)
	}
	apply(0)
	_, err := f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "Note. "+quote, id)
	r.NoError(err)
	_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE person_commitment_frontiers SET scope_fingerprint = '' WHERE person_id = ?`), f.personID)
	r.NoError(err)
	f = nextCommitmentTestAttempt(t, f, "-shifted")
	apply(6)

	claims, err := f.store.ListPersonFactClaimsContext(ctx, f.personID, personfacts.ClaimFilter{Limit: 10})
	r.NoError(err)
	r.Len(claims, 2)
	slices.SortFunc(claims, func(a, b personfacts.Claim) int { return cmp.Compare(a.ID, b.ID) })
	for i := range claims {
		claims[i].Freshness.Status = personfacts.StatusFresh
	}
	r.NoError(f.store.staleUncitedCommitmentClaims(ctx, claims, personFactLedgerNow))
	assert.Equal(t, personfacts.StatusStale, claims[0].Freshness.Status, "the original record cites text that moved")
	assert.Equal(t, personfacts.StatusFresh, claims[1].Freshness.Status, "the rediscovered record matches the source")
}

func TestCommitmentCardDAVOwnerAliasRestartsCompletedDiscovery(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "carddav-owner-alias", false)
	source, persist := newCommitmentTestConversation(t, f)
	owner, err := f.store.EnsureParticipant("owner@example.test", "Owner", "example.test")
	r.NoError(err)
	ownerPerson, _, err := f.store.CreatePersonFromParticipant(owner)
	r.NoError(err)
	alias, err := f.store.EnsureParticipant("alias@example.test", "Alias", "example.test")
	r.NoError(err)
	alice, err := f.store.EnsureParticipant("alice@example.com", "Alice", "example.com")
	r.NoError(err)
	thread, err := f.store.EnsureConversationWithType(source, "alias-chat", "direct_chat", "Alias chat")
	r.NoError(err)
	r.NoError(f.store.EnsureConversationParticipant(thread, alias, "member"))
	r.NoError(f.store.EnsureConversationParticipant(thread, alice, "member"))
	_, err = f.store.PersistMessageContext(ctx, &MessagePersistData{Message: &Message{SourceID: source, ConversationID: thread, MessageType: "whatsapp", SourceMessageID: "alias-promise", SenderID: sql.NullInt64{Int64: alice, Valid: true}, SentAt: sql.NullTime{Time: personFactLedgerNow.Add(-time.Hour), Valid: true}}, BodyText: sql.NullString{String: "I will write.", Valid: true}})
	r.NoError(err)
	persist("known-promise", "I will call.", -time.Hour)
	cfg, profile := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, true)
	r.NoError(err)
	r.Len(items, 1)
	_, err = f.store.DecidePersonCommitmentContext(ctx, items[0].ID, LoopStateDone, nil, personFactLedgerNow)
	r.NoError(err)
	_, complete, err := f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
	r.NoError(err)
	r.True(complete)
	allowed := true
	account, books, err := f.store.ReplaceCardDAVDiscoveryContext(ctx, CardDAVDiscoveryInput{BaseURL: "https://contacts.example.test/dav", Username: "synthetic", PrincipalURL: "https://contacts.example.test/principal/", HomeURL: "https://contacts.example.test/books/", Books: []CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example.test/books/personal/", DisplayName: "Personal", CanCreate: &allowed}}})
	r.NoError(err)
	r.Len(books, 1)
	body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + ownerPerson.VCardUID + "\r\nFN:Owner\r\nEMAIL:owner@example.test\r\nEMAIL:alias@example.test\r\nEND:VCARD\r\n")
	_, err = f.store.ApplyCardDAVSyncPlanContext(ctx, CardDAVSyncPlan{AddressBookID: books[0].ID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: books[0].SyncRevision, Upserts: []CardDAVRemoteResource{{Href: books[0].CanonicalURL + "owner.vcf", RemoteUID: ownerPerson.VCardUID, RemoteETag: "one", RemoteBody: body, SemanticHash: "owner-card", DisplayName: "Owner", Emails: []string{"owner@example.test", "alias@example.test"}}}})
	r.NoError(err)
	_, err = f.store.ReconcileCardDAVParticipantBindingsContext(ctx, CardDAVParticipantBindingOptions{})
	r.NoError(err)
	_, complete, err = f.store.PersonCommitmentDiscoveryContext(ctx, f.personID, peoplesweep.CommitmentScopeFingerprint(profile, cfg.Commitments))
	r.NoError(err)
	r.False(complete)
	f = nextCommitmentTestAttempt(t, f, "-carddav")
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	items, err = f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 10, true)
	r.NoError(err)
	states := map[string]string{}
	for _, item := range items {
		states[item.Quote] = item.State
	}
	r.Equal(LoopStateDone, states["I will call."])
	r.Equal(LoopStateOpen, states["I will write."])
}

// A promise's saved key matches the key it lists under and outlives the text
// that made it a promise, so an issue filed for it stays findable.
func TestCommitmentSavedKeyOutlivesItsText(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "saved-key", false)
	_, persist := newCommitmentTestConversation(t, f)
	id := persist("saved-promise", "I will send the deck.", -time.Hour)
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	r.Len(items, 1)
	saved, err := f.store.PersonCommitmentSavedKeysContext(ctx, items[0].ID)
	r.NoError(err)
	assert.Equal(t, []string{items[0].SourceKey}, saved)
	_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "  ", id)
	r.NoError(err)
	after, err := f.store.PersonCommitmentSavedKeysContext(ctx, items[0].ID)
	r.NoError(err)
	assert.Equal(t, saved, after)
	_, err = f.store.PersonCommitmentSavedKeysContext(ctx, items[0].ID+100)
	r.ErrorIs(err, sql.ErrNoRows)
}

// A sync that rekeys a message, as an IMAP move does, keeps the message's
// identity, its promise and the promise's key.
func TestCommitmentSurvivesMessageRekey(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "rekey-source-key", false)
	_, persist := newCommitmentTestConversation(t, f)
	const quote = "I will send the deck."
	id := persist("rekey-promise", quote, -time.Hour)
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	before, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	r.Len(before, 1)
	identity, err := f.store.MessageIdentityContext(ctx, id)
	r.NoError(err)
	for _, key := range []string{"Archive|2", "Trash|3"} {
		_, err = f.store.UpdateMessageOnDedup(ctx, id, key, nil)
		r.NoError(err)
	}
	moved, err := f.store.MessageIdentityContext(ctx, id)
	r.NoError(err)
	assert.Equal(t, identity, moved)
	after, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	r.Len(after, 1)
	assert.Equal(t, before[0].SourceKey, after[0].SourceKey)
}

// A promise saved for a contact that is merged into another is found again
// for the surviving contact with the same source key, so its filed Kata issue
// is reused rather than filed twice. When an account merge first hid the cited
// copy, the copy rediscovered has its own key, and filing still finds the
// hidden copy's.
func TestCommitmentSourceKeySurvivesPersonMerge(t *testing.T) {
	for _, duplicate := range []bool{false, true} {
		t.Run("duplicate="+strconv.FormatBool(duplicate), func(t *testing.T) {
			r, ctx := require.New(t), t.Context()
			f := newPersonSweepApplyFixture(t, "merge-source-key", false)
			source, persist := newCommitmentTestConversation(t, f)
			if duplicate {
				// A merge matches chat copies only by a stable chat ID.
				source, persist = commitmentTestChat(t, f.store, "commitment-merge", "!deck:example.test")
			}
			const quote = "I will send the deck."
			persist("merge-promise", quote, -time.Hour)
			cfg, _ := commitmentTestConfig()
			applyCommitmentTestSources(t, f, cfg.Commitments, nil)
			before, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
			r.NoError(err)
			r.Len(before, 1)
			r.NotEmpty(before[0].SourceKey)
			if duplicate {
				// The promise's account merges into one that holds a copy of its
				// message, which hides the cited copy.
				into, persistCopy := commitmentTestChat(t, f.store, "commitment-copy", "!deck:example.test")
				persistCopy("merge-promise", quote, -time.Hour)
				merged, err := f.store.MergeSourcesContext(ctx, MergeSourcesRequest{FromSourceID: source, IntoSourceID: into})
				r.NoError(err)
				r.Equal(int64(1), merged.DuplicatesHidden)
			}

			sam, err := f.store.EnsureParticipant("sam@example.test", "Sam", "example.test")
			r.NoError(err)
			created, _, err := f.store.CreatePersonFromParticipant(sam)
			r.NoError(err)
			survivor, err := f.store.GetPersonContext(ctx, created.ID)
			r.NoError(err)
			absorbed, err := f.store.GetPersonContext(ctx, f.personID)
			r.NoError(err)
			_, err = f.store.MergePersonsContext(ctx, PersonMergeRequest{SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
				ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision, Actor: "test", IdempotencyKey: "source-key-merge"})
			r.NoError(err)
			gone, err := f.store.ListPersonCommitmentsContext(ctx, absorbed.ID, personFactLedgerNow, 0, 5, true)
			r.NoError(err)
			r.Empty(gone)

			_, err = f.store.SetPersonTrackingContext(ctx, survivor.ID, true)
			r.NoError(err)
			f.personID, f.request.Generation.PersonID = survivor.ID, survivor.ID
			// The survivor sweeps under its own cursor.
			key := f.request.CursorEnvelope[0].Key
			key.PersonID = survivor.ID
			_, err = f.store.EnsurePersonSweepCursors(ctx, []peoplesweep.CursorKey{key})
			r.NoError(err)
			f.request.CursorEnvelope = []peoplesweep.GenerationCursor{{Key: key, Mode: peoplesweep.GenerationCursorOptimistic, CursorFrom: 0, CursorThrough: 1}}
			var sourceHash string
			f.request.Generation.SourceCursors, sourceHash, err = peoplesweep.PersonFactSourceCursors(f.request.CursorEnvelope)
			r.NoError(err)
			f.request.CursorAdvances = []peoplesweep.CursorAdvance{{Key: key, Mode: peoplesweep.GenerationCursorOptimistic,
				ExpectedSequence: 0, NextSequence: 1, EnvelopeHash: sourceHash}}
			f = nextCommitmentTestAttempt(t, f, "-survivor")
			applyCommitmentTestSources(t, f, cfg.Commitments, nil)
			after, err := f.store.ListPersonCommitmentsContext(ctx, survivor.ID, personFactLedgerNow, 0, 5, false)
			r.NoError(err)
			r.Len(after, 1)
			r.Equal(quote, after[0].Quote)
			r.NotEqual(before[0].TargetKey, after[0].TargetKey)
			_, keys, err := f.store.PersonCommitmentFilingContext(ctx, after[0].ID, personFactLedgerNow)
			r.NoError(err)
			if !duplicate {
				r.Equal(before[0].SourceKey, after[0].SourceKey)
				r.Equal([]string{after[0].SourceKey}, keys)
				return
			}
			// The kept copy is a different message, so it has its own key; filing
			// it still finds the issue filed under the hidden copy's key.
			r.NotEqual(before[0].SourceKey, after[0].SourceKey)
			r.Equal([]string{after[0].SourceKey, before[0].SourceKey}, keys)
		})
	}
}

// The message identity stays stable when its account is renamed or merged.
func TestMessageIdentitySurvivesSourceRenameAndMerge(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "identity-merge", false)
	source, persist := newCommitmentTestConversation(t, f)
	id := persist("message", "I will send the deck.", -time.Hour)
	before, err := f.store.MessageIdentityContext(ctx, id)
	r.NoError(err)
	r.NoError(f.store.UpdateSourceIdentifier(ctx, source, "renamed@example.test"))
	renamed, err := f.store.MessageIdentityContext(ctx, id)
	r.NoError(err)
	r.Equal(before, renamed)
	original, err := f.store.GetSourceByID(source)
	r.NoError(err)
	into, err := f.store.GetOrCreateSource(original.SourceType, "merged@example.test")
	r.NoError(err)
	_, err = f.store.MergeSourcesContext(ctx, MergeSourcesRequest{FromSourceID: source, IntoSourceID: into.ID})
	r.NoError(err)
	after, err := f.store.MessageIdentityContext(ctx, id)
	r.NoError(err)
	r.Equal(before.Message, after.Message)
	r.Equal(before.Conversation, after.Conversation)
	r.Equal(into.ID, after.SourceID)
}

func TestGetPersonCommitment(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "get-promise", false)
	_, persist := newCommitmentTestConversation(t, f)
	id := persist("promise", "I will send the deck.", -time.Hour)
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	items, err := f.store.ListPersonCommitmentsContext(ctx, f.personID, personFactLedgerNow, 0, 5, false)
	r.NoError(err)
	r.Len(items, 1)
	item := items[0]
	got, err := f.store.GetPersonCommitmentContext(ctx, item.ID, personFactLedgerNow)
	r.NoError(err)
	r.Equal(item, got)
	_, err = f.store.GetPersonCommitmentContext(ctx, item.ID+10000, personFactLedgerNow)
	r.ErrorIs(err, sql.ErrNoRows)
	_, err = f.store.DecidePersonCommitmentContext(ctx, item.ID, LoopStateDone, nil, personFactLedgerNow)
	r.NoError(err)
	got, err = f.store.GetPersonCommitmentContext(ctx, item.ID, personFactLedgerNow)
	r.NoError(err)
	r.Equal(LoopStateDone, got.State)
	r.Equal(item.SourceKey, got.SourceKey)
	until := personFactLedgerNow.Add(time.Hour)
	_, err = f.store.DecidePersonCommitmentContext(ctx, item.ID, LoopStateSnoozed, &until, personFactLedgerNow)
	r.NoError(err)
	got, err = f.store.GetPersonCommitmentContext(ctx, item.ID, personFactLedgerNow)
	r.NoError(err)
	r.Equal(LoopStateSnoozed, got.State)
	got, err = f.store.GetPersonCommitmentContext(ctx, item.ID, until)
	r.NoError(err)
	r.Equal(LoopStateOpen, got.State)
	_, err = f.store.db.ExecContext(ctx, f.store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), "  ", id)
	r.NoError(err)
	_, err = f.store.GetPersonCommitmentContext(ctx, item.ID, personFactLedgerNow)
	r.ErrorIs(err, sql.ErrNoRows)
}

func TestWalkOpenPersonCommitments(t *testing.T) {
	r, ctx := require.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "walk-promises", false)
	_, persist := newCommitmentTestConversation(t, f)
	for i := range 41 {
		persist(fmt.Sprintf("promise-%d", i), fmt.Sprintf("I will send report %d.", i), -time.Hour+time.Duration(i)*time.Minute)
	}
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)
	var walked []PersonCommitment
	err := f.store.WalkOpenPersonCommitments(ctx, personFactLedgerNow, func(c PersonCommitment) error { walked = append(walked, c); return nil })
	r.NoError(err)
	r.Len(walked, 41)
}
