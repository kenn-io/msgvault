package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func commitmentSweepConfig(t *testing.T) (peoplesweep.Config, peoplesweep.ProviderProfile) {
	t.Helper()
	cfg := peoplesweep.Config{
		Enabled:  true,
		Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol:            peoplesweep.ProtocolOpenAIChat,
			Endpoint:            "https://api.example.test/v1",
			Model:               "gpt-test",
			Auth:                peoplesweep.AuthBearer,
			Credential:          peoplesweep.CredentialEnv,
			CredentialEnv:       "TEST_KEY",
			OutputMode:          peoplesweep.OutputModeNativeJSONSchema,
			TokenLimitParameter: "max_completion_tokens",
			RetentionPosture:    "zero_retention",
			TrainingPosture:     "no_training",
			AllowedSources:      []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
			SourceSince:         "2020-01-01",
			AllowSensitive:      true,
			RequestTimeout:      time.Second,
		}},
		Commitments: peoplesweep.CommitmentConfig{Enabled: true, Timezone: "UTC"},
	}
	cfg.ApplyDefaults()
	require.NoError(t, cfg.Validate())
	profile, err := cfg.Profile()
	require.NoError(t, err)
	return cfg, profile
}

func grantBothConsents(t *testing.T, st *store.Store, profile peoplesweep.ProviderProfile) {
	t.Helper()
	ctx := t.Context()
	_, err := st.EnsurePersonInferenceProfile(ctx, profile)
	require.NoError(t, err)
	_, _, err = st.GrantPersonInferenceConsent(ctx, profile.Fingerprint, "owner")
	require.NoError(t, err)
	_, _, err = st.GrantPersonCommitmentConsent(ctx, profile.Fingerprint, "owner")
	require.NoError(t, err)
}

func newCommitmentTestWorker(
	t *testing.T, st *store.Store, cfg peoplesweep.Config, runner *scriptedCommitmentRunner, clock func() time.Time,
) *peoplesweep.Worker {
	t.Helper()
	var idSeq int
	return &peoplesweep.Worker{
		Timezone: "UTC", Config: cfg, Store: st, Source: st,
		Context: peoplesweep.NewContextRetriever(st), Sink: st, Runner: runner,
		Catalog: st, Brief: st, Archive: st, Clock: clock,
		NewID:    func() string { idSeq++; return fmt.Sprintf("commit-%d", idSeq) },
		WorkerID: "test-worker",
	}
}

func seedDirectChatMessage(t *testing.T, f *storetest.Fixture, sourceID, convID int64, sourceMsgID string, senderID int64, body string, sentAt time.Time) int64 {
	t.Helper()
	msgID, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        sourceID,
			ConversationID:  convID,
			SourceMessageID: sourceMsgID,
			MessageType:     "signal",
			SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
	})
	require.NoError(t, err)
	return msgID
}

func readArchivedAt(t *testing.T, st *store.Store, msgID int64) time.Time {
	t.Helper()
	var raw string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT archived_at FROM messages WHERE id = ?`), msgID).Scan(&raw))
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999-07:00", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC()
		}
	}
	t.Fatalf("unparseable archived_at %q", raw)
	return time.Time{}
}

func commitmentStateInDB(t *testing.T, st *store.Store, personID, msgID int64) string {
	t.Helper()
	var state string
	require.NoError(t, st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT owner_state FROM person_commitments WHERE person_id = ? AND message_id = ?`),
		personID, msgID).Scan(&state))
	return state
}

func TestPersonCommitmentsDiscoveryApplyAndDecisions(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	carolP := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	chatSource, err := st.GetOrCreateSource("signal", "+15550100")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	convID, err := st.EnsureConversationWithType(chatSource.ID, "dm-alex", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(convID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(convID, alexP, "member"))

	// Oversized message seeded FIRST so it precedes eligible messages in both
	// journal and backfill order; stopping early instead of skipping must fail.
	_ = seedDirectChatMessage(t, f, chatSource.ID, convID, "chat-big", alexP, strings.Repeat("x", 600), now.Add(-96*time.Hour))

	// Sent email is older than the overdue chat below so only overdue-first
	// ordering places the chat ahead of this email.
	sentEmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "deck", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Deck", Body: "I'll send the deck by 2026-10-23.", SentAt: now.Add(-72 * time.Hour),
	})
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	require.NoError(t, st.ReplaceMessageLabels(sentEmailID, []int64{sentLabels["SENT"]}))

	// Unverified Sent and incoming email are rejected.
	_ = f.PersistEmail(storetest.EmailSpec{
		Thread: "unverified", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Unverified", Body: "I'll wire the money tomorrow.", SentAt: now.Add(-20 * time.Hour),
	})
	_ = f.PersistEmail(storetest.EmailSpec{
		Thread: "incoming", From: "alex@example.test", To: []string{storetest.OwnerAddress},
		Subject: "Update", Body: "I'll send you the invoice tomorrow.", SentAt: now.Add(-18 * time.Hour),
	})

	// Direct chat mentioning a third person is still eligible; non-mention outsider is rejected.
	chatMsgID := seedDirectChatMessage(t, f, chatSource.ID, convID, "chat-1", alexP, "I'll share the notes by 2026-10-18.", now.Add(-48*time.Hour))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, chatMsgID, "mention", []int64{carolP}, []string{"Carol"}))
	outsiderChatID := seedDirectChatMessage(t, f, chatSource.ID, convID, "chat-outsider", alexP, "I'll loop Carol in tomorrow.", now.Add(-36*time.Hour))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, outsiderChatID, "to", []int64{carolP}, []string{"Carol"}))

	sweepCfg, profile := commitmentSweepConfig(t)
	sweepCfg.Commitments.MaxBytes = 500
	_, err = st.EnsurePersonInferenceProfile(ctx, profile)
	require.NoError(t, err)

	// Separate commitment consent lifecycle.
	active, err := st.HasActivePersonCommitmentConsent(ctx, profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	_, created, err := st.GrantPersonCommitmentConsent(ctx, profile.Fingerprint, "owner")
	require.NoError(t, err)
	assert.True(t, created)
	active, err = st.HasActivePersonCommitmentConsent(ctx, profile.Fingerprint)
	require.NoError(t, err)
	assert.True(t, active)

	window, err := st.LoadPersonCommitmentWindow(ctx, person.ID, profile, sweepCfg.Commitments, now)
	require.NoError(t, err)
	require.Len(t, window.Sources, 2, "only sent email and non-oversized direct chat are admitted")

	var emailSrc, chatSrc peoplesweep.CommitmentSource
	for _, s := range window.Sources {
		switch s.MessageID {
		case sentEmailID:
			emailSrc = s
		case chatMsgID:
			chatSrc = s
		}
	}
	require.Equal(t, peoplesweep.CommitmentOwedBy, emailSrc.Direction)
	require.Equal(t, peoplesweep.CommitmentOwedTo, chatSrc.Direction)

	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?), (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		person.ID, peoplesweep.CommitmentTargetKey(sentEmailID, peoplesweep.CommitmentOwedBy), sentEmailID, peoplesweep.CommitmentOwedBy,
		emailSrc.Text, 0, utf8.RuneCountInString(emailSrc.Text), "Send deck", "2026-10-23",
		emailSrc.EventTime, emailSrc.RecordedTime, emailSrc.ContentSHA256,
		person.ID, peoplesweep.CommitmentTargetKey(chatMsgID, peoplesweep.CommitmentOwedTo), chatMsgID, peoplesweep.CommitmentOwedTo,
		chatSrc.Text, 0, utf8.RuneCountInString(chatSrc.Text), "Share notes", "2026-10-18",
		chatSrc.EventTime, chatSrc.RecordedTime, chatSrc.ContentSHA256)
	require.NoError(t, err)

	// Listing orders overdue first within fresh group and honors SQL limit.
	one, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 1)
	require.NoError(t, err)
	require.Len(t, one, 1)
	assert.Equal(t, chatMsgID, one[0].AnchorMessageID, "overdue promise sorts first")

	listed, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	assert.Equal(t, chatMsgID, listed[0].AnchorMessageID)
	assert.Equal(t, personfacts.StatusFresh, listed[0].Freshness)
	assert.Equal(t, sentEmailID, listed[1].AnchorMessageID)

	// Snooze and done hide from listing; expired snooze reopens automatically.
	snoozeUntil := now.Add(24 * time.Hour)
	decided, err := st.DecidePersonCommitmentContext(ctx, listed[0].ID, store.LoopStateSnoozed, &snoozeUntil, now)
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateSnoozed, decided.State)

	decidedDone, err := st.DecidePersonCommitmentContext(ctx, listed[1].ID, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateDone, decidedDone.State)

	openOnly, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, openOnly)

	afterSnooze, err := st.ListPersonCommitmentsContext(ctx, person.ID, snoozeUntil.Add(time.Minute), 0, 10)
	require.NoError(t, err)
	require.Len(t, afterSnooze, 1)
	assert.Equal(t, store.LoopStateOpen, afterSnooze[0].State)

	// Editing the cited body marks the promise stale; deleting cascades it.
	require.NoError(t, st.UpsertMessageBody(chatMsgID, sql.NullString{String: "Edited text without promise.", Valid: true}, sql.NullString{}))
	afterEdit, err := st.ListPersonCommitmentsContext(ctx, person.ID, snoozeUntil.Add(time.Minute), 0, 10)
	require.NoError(t, err)
	require.Len(t, afterEdit, 1)
	assert.Equal(t, personfacts.StatusStale, afterEdit[0].Freshness)

	_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM messages WHERE id = ?`), chatMsgID)
	require.NoError(t, err)
	var remaining int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM person_commitments WHERE message_id = ?`), chatMsgID).Scan(&remaining))
	assert.Zero(t, remaining)

	// RevokeAllPersonInferenceConsents revokes commitment consent too.
	revokedCount, err := st.RevokeAllPersonInferenceConsents(ctx, "owner")
	require.NoError(t, err)
	assert.Equal(t, int64(1), revokedCount)
}

func TestPersonCommitmentsMigrationWidensBatchPurpose(t *testing.T) {
	ctx := t.Context()
	f := newPersonSweepBudgetFixture(t, "commitment-purpose-migration")
	installLegacyPersonSweepBatchPurpose(t, f.store)

	_, err := f.store.DB().ExecContext(ctx, f.store.Rebind(
		`DELETE FROM applied_migrations WHERE name IN (?, ?)`),
		"person_sweep_batch_purpose_v2", "person_commitments_v1")
	require.NoError(t, err)
	require.NoError(t, f.store.InitSchema())

	primaryReq := sweepReservation(f, 0, 100, "provider-fingerprint", generousSweepBudget())
	primaryReq.Purpose = peoplesweep.ProviderCallPurposeCommitment
	primary, err := f.store.ReservePersonSweepBudget(ctx, primaryReq)
	require.NoError(t, err)
	require.NoError(t, f.store.MarkPersonSweepBudgetStarted(ctx, primary, sweepAttemptLease(f)))

	repairReq := primaryReq
	repairReq.CallOrdinal = 1
	repairReq.Purpose = peoplesweep.ProviderCallPurposeCommitmentRepair
	repairReq.InputHash = strings.Repeat("c", 64)
	_, err = f.store.ReservePersonSweepBudget(ctx, repairReq)
	require.NoError(t, err)
}

type scriptedCommitmentWindow struct {
	Sources []struct {
		ID        string `json:"id"`
		Direction string `json:"direction"`
		Text      string `json:"text"`
		Start     int64  `json:"start"`
	} `json:"sources"`
}

type scriptedCommitmentRunner struct {
	t               *testing.T
	calls           int
	extractionCalls int
	briefCalls      int
	responder       func(window scriptedCommitmentWindow) jsontext.Value
}

func (r *scriptedCommitmentRunner) PrepareStructured(_ context.Context, req peoplesweep.StructuredRequest) (peoplesweep.PreparedStructuredRequest, error) {
	wire, err := json.Marshal(req)
	if err != nil {
		return peoplesweep.PreparedStructuredRequest{}, err
	}
	return peoplesweep.NewPreparedStructuredRequest(req, wire)
}

func (r *scriptedCommitmentRunner) PrepareRepair(peoplesweep.StructuredRequest, peoplesweep.ValidationFailure) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.PreparedStructuredRequest{}, errors.New("unexpected repair")
}

func (r *scriptedCommitmentRunner) BeginStructuredExecution(_ context.Context, _ peoplesweep.PreparedStructuredRequest) (peoplesweep.StructuredExecutionSession, error) {
	return scriptedCommitmentSession{runner: r}, nil
}

func (r *scriptedCommitmentRunner) RunPreparedStructured(_ context.Context, prepared peoplesweep.PreparedStructuredRequest) (peoplesweep.StructuredResponse, error) {
	req := prepared.Request()
	resp := peoplesweep.StructuredResponse{
		ProviderRequestID: "req-" + req.ProgramID,
		ProviderVersion:   "v1",
		ModelVersion:      "m1",
		Usage:             peoplesweep.TokenUsage{InputTokens: 20, OutputTokens: 10},
		UsageKnown:        true,
	}
	if req.ProgramID == peoplesweep.BriefProgramID {
		r.briefCalls++
		packet := decodeBriefPacket(r.t, req.InputText)
		resp.Output = briefCandidateForPacket(r.t, packet)
		return resp, nil
	}
	if req.ProgramID != peoplesweep.CommitmentProgramID {
		r.extractionCalls++
		resp.Output = jsontext.Value(`{"claims":[]}`)
		return resp, nil
	}
	r.calls++
	_, payload, ok := strings.Cut(req.InputText, "\n")
	require.True(r.t, ok)
	var window scriptedCommitmentWindow
	require.NoError(r.t, json.Unmarshal([]byte(payload), &window))
	resp.Output = r.responder(window)
	return resp, nil
}

func (r *scriptedCommitmentRunner) RunStructured(context.Context, peoplesweep.StructuredRequest) (peoplesweep.StructuredResponse, error) {
	return peoplesweep.StructuredResponse{}, errors.New("unexpected RunStructured")
}

type scriptedCommitmentSession struct{ runner *scriptedCommitmentRunner }

type scriptedCommitmentCall struct {
	runner   *scriptedCommitmentRunner
	prepared peoplesweep.PreparedStructuredRequest
}

func (c scriptedCommitmentCall) Execute(ctx context.Context, markStarted func(context.Context) error) (peoplesweep.StructuredResponse, error) {
	if err := markStarted(ctx); err != nil {
		return peoplesweep.StructuredResponse{}, err
	}
	return c.runner.RunPreparedStructured(ctx, c.prepared)
}

func (s scriptedCommitmentSession) PrimaryCall(prepared peoplesweep.PreparedStructuredRequest) (peoplesweep.PreparedStructuredCall, error) {
	return scriptedCommitmentCall{runner: s.runner, prepared: prepared}, nil
}

func (s scriptedCommitmentSession) SemanticValidationFailure(peoplesweep.StructuredResponse) (peoplesweep.ValidationFailure, error) {
	return peoplesweep.ValidationFailure{}, errors.New("unexpected semantic failure")
}

func (s scriptedCommitmentSession) PrepareRepair(peoplesweep.ValidationFailure) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.PreparedStructuredRequest{}, errors.New("unexpected repair")
}

func (s scriptedCommitmentSession) RepairCall(peoplesweep.PreparedStructuredRequest) (peoplesweep.PreparedStructuredCall, error) {
	return nil, errors.New("unexpected repair call")
}

func TestPersonCommitmentsWorkerPreservesDecisionAcrossShiftedQuoteRescan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	// Unrelated tracked person whose identity changes must NOT restart Alex's frontier.
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	_, _, err = st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)

	quote := "I'll send the roadmap by 2026-10-23."
	msgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "roadmap", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Roadmap", Body: quote, SentAt: now.Add(-24 * time.Hour),
	})
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	require.NoError(t, st.ReplaceMessageLabels(msgID, []int64{sentLabels["SENT"]}))

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)

	call := 0
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(window scriptedCommitmentWindow) jsontext.Value {
			call++
			require.Len(t, window.Sources, 1)
			src := window.Sources[0]
			// Vary the quote span on the second pass to prove rediscovery does
			// not create duplicate rows or lose the owner's done decision.
			q, start, end := src.Text, src.Start, src.Start+int64(utf8.RuneCountInString(src.Text))
			if call > 1 {
				q = "send the roadmap by 2026-10-23"
				start = src.Start + int64(utf8.RuneCountInString("I'll "))
				end = start + int64(utf8.RuneCountInString(q))
			}
			b, err := json.Marshal(map[string]any{"promises": []map[string]any{{
				"source_id":  src.ID,
				"direction":  src.Direction,
				"quote":      q,
				"start":      start,
				"end":        end,
				"summary":    "Send the roadmap",
				"due_on":     "2026-10-23",
				"due_phrase": "by 2026-10-23",
			}}})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })

	res, err := worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person.ID, Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 1, runner.calls)
	assert.Equal(t, 1, res.PeopleSucceeded)

	listed, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, "Send the roadmap", listed[0].Summary)
	require.NotNil(t, listed[0].DueOn)
	assert.Equal(t, "2026-10-23", *listed[0].DueOn)

	// Unrelated global identity/account change must NOT mark Alex due again.
	carolP := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	_, _, err = st.CreatePersonFromParticipant(carolP)
	require.NoError(t, err)
	due, err := st.PersonCommitmentsDue(ctx, person.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, due, "unrelated identity changes must not restart caught-up frontiers")

	// Mark done, then force a rescan by resetting Alex's frontier (e.g. re-tracking).
	_, err = st.DecidePersonCommitmentContext(ctx, listed[0].ID, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, false)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	now = now.Add(25 * time.Hour)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person.ID, Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, runner.calls)

	openAfter, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, openAfter, "done decision must survive shifted-quote rescan")

	var rowCount int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM person_commitments WHERE person_id = ?`), person.ID).Scan(&rowCount))
	assert.Equal(t, 1, rowCount, "rescan must update existing row, never duplicate")
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, person.ID, msgID))
}

func TestPersonCommitmentMicrosecondTimestampFreshness(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	chatSource, err := st.GetOrCreateSource("slack", "T123")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	convID, err := st.EnsureConversationWithType(chatSource.ID, "dm-alex", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(convID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(convID, alexP, "member"))

	microSentAt := time.Date(2026, 10, 19, 15, 30, 45, 123456000, time.UTC)
	seedDirectChatMessage(t, f, chatSource.ID, convID, "slack-1", alexP, "I'll send the summary tomorrow.", microSentAt)

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)

	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			require.Len(t, w.Sources, 1)
			src := w.Sources[0]
			b, err := json.Marshal(map[string]any{"promises": []map[string]any{{
				"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
				"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
				"summary": "Send summary", "due_on": nil, "due_phrase": "tomorrow",
			}}})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person.ID, Limit: 1})
	require.NoError(t, err)

	listed, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, personfacts.StatusFresh, listed[0].Freshness)
}

func TestPersonCommitmentsSurvivePersonMergeAndSplit(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	_ = f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	aliceP := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	alice, _, err := st.CreatePersonFromParticipant(aliceP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	insertSent := func(thread, to, body string, ago time.Duration) (int64, time.Time, time.Time, string) {
		sentAt := now.Add(-ago)
		id := f.PersistEmail(storetest.EmailSpec{
			Thread: thread, From: storetest.OwnerAddress, To: []string{to},
			Subject: thread, Body: body, SentAt: sentAt,
		})
		require.NoError(t, st.ReplaceMessageLabels(id, []int64{sentLabels["SENT"]}))
		sum := sha256.Sum256([]byte(body))
		return id, sentAt, readArchivedAt(t, st, id), hex.EncodeToString(sum[:])
	}

	bodyA := "I'll send Alice the spec."
	msgA, sentA, recA, hashA := insertSent("alice-spec", "alice@example.test", bodyA, 24*time.Hour)
	bodyB1 := "I'll send Bob the contract."
	msgB1, sentB1, recB1, hashB1 := insertSent("bob-contract", "bob@example.test", bodyB1, 18*time.Hour)
	// Cc'ing or mentioning Alice on Bob's Sent email must not block moving Bob's
	// saved decision back to Bob on split.
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, msgB1, "cc", []int64{aliceP}, []string{"Alice"}))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, msgB1, "mention", []int64{aliceP}, []string{"Alice"}))
	// Bob Cc-only on a Sent email addressed to owner's other mailbox must also
	// follow Bob back on split instead of staying stuck under Alice.
	require.NoError(t, st.AddAccountIdentity(f.Source.ID, "owner-other@example.com", "manual"))
	bodyBCc := "I'll send Bob the copied update."
	msgBCc, sentBCc, recBCc, hashBCc := insertSent("bob-cc-only", "owner-other@example.com", bodyBCc, 15*time.Hour)
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, msgBCc, "cc", []int64{bobP}, []string{"Bob"}))
	bodyB2 := "I'll call Bob tomorrow."
	msgB2, sentB2, recB2, hashB2 := insertSent("bob-call", "bob@example.test", bodyB2, 12*time.Hour)

	insertCommitment := func(personID, msgID int64, quote, summary string, sentAt, recAt time.Time, hash string) int64 {
		var id int64
		err := st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
			personID, peoplesweep.CommitmentTargetKey(msgID, peoplesweep.CommitmentOwedBy), msgID,
			peoplesweep.CommitmentOwedBy, quote, 0, utf8.RuneCountInString(quote),
			summary, sentAt, recAt, hash).Scan(&id)
		require.NoError(t, err)
		return id
	}

	cA := insertCommitment(alice.ID, msgA, bodyA, "Send Alice spec", sentA, recA, hashA)
	cB1 := insertCommitment(bob.ID, msgB1, bodyB1, "Send Bob contract", sentB1, recB1, hashB1)
	cBCc := insertCommitment(bob.ID, msgBCc, bodyBCc, "Send Bob copied update", sentBCc, recBCc, hashBCc)
	_ = insertCommitment(bob.ID, msgB2, bodyB2, "Call Bob", sentB2, recB2, hashB2)

	_, err = st.DecidePersonCommitmentContext(ctx, cA, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	snoozeUntil := now.Add(48 * time.Hour)
	_, err = st.DecidePersonCommitmentContext(ctx, cB1, store.LoopStateSnoozed, &snoozeUntil, now)
	require.NoError(t, err)
	_, err = st.DecidePersonCommitmentContext(ctx, cBCc, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: alice.ID, AbsorbedID: bob.ID,
		ExpectedSurvivorRevision: alice.Revision, ExpectedAbsorbedRevision: bob.Revision,
		IdempotencyKey: "merge-commitments", Actor: "test",
	})
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alice.ID, msgA))
	assert.Equal(t, store.LoopStateSnoozed, commitmentStateInDB(t, st, alice.ID, msgB1))
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alice.ID, msgBCc))
	assert.Equal(t, store.LoopStateOpen, commitmentStateInDB(t, st, alice.ID, msgB2))

	// Deleting one of Bob's messages before split must not break merge undo.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM messages WHERE id = ?`), msgB2)
	require.NoError(t, err)

	split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         []int64{bobP},
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "split-commitments", Actor: "test",
	})
	require.NoError(t, err)

	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alice.ID, msgA))
	assert.Equal(t, store.LoopStateSnoozed, commitmentStateInDB(t, st, split.NewPerson.ID, msgB1))
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, split.NewPerson.ID, msgBCc))
	// Snoozed commitment reopens for Bob once snooze expires.
	bobReopened, err := st.ListPersonCommitmentsContext(ctx, split.NewPerson.ID, snoozeUntil.Add(time.Minute), 0, 10)
	require.NoError(t, err)
	require.Len(t, bobReopened, 1)
	assert.Equal(t, msgB1, bobReopened[0].AnchorMessageID)
}

func TestPersonCommitmentsSurviveDuplicateMerge(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	_ = f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")

	body := "I'll send the revised proposal by Friday."
	sentAt := now.Add(-24 * time.Hour)
	survivorID := f.PersistEmail(storetest.EmailSpec{
		Thread: "proposal-1", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Proposal", Body: body, SentAt: sentAt,
	})
	dupID := f.PersistEmail(storetest.EmailSpec{
		Thread: "proposal-2", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Proposal", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(survivorID, []int64{sentLabels["SENT"]}))
	require.NoError(t, st.ReplaceMessageLabels(dupID, []int64{sentLabels["SENT"]}))

	digest := sha256.Sum256([]byte(body))
	var cid int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		person.ID, peoplesweep.CommitmentTargetKey(dupID, peoplesweep.CommitmentOwedBy), dupID,
		peoplesweep.CommitmentOwedBy, body, 0, utf8.RuneCountInString(body),
		"Send proposal", sentAt, readArchivedAt(t, st, dupID), hex.EncodeToString(digest[:])).Scan(&cid))

	_, err = st.DecidePersonCommitmentContext(ctx, cid, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	_, err = st.MergeDuplicates(ctx, survivorID, []int64{dupID}, "dedup-commitments")
	require.NoError(t, err)

	openOnly, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, openOnly, "transferred done decision hides commitment from list")
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, person.ID, survivorID))
}

func TestPersonCommitmentsRetrackingAndSentLabelRediscovery(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	msg1 := f.PersistEmail(storetest.EmailSpec{
		Thread: "t1", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "First", Body: "I'll send the first report tomorrow.", SentAt: now.Add(-48 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(msg1, []int64{sentLabels["SENT"]}))
	// msgDelayed starts without SENT label so initial scan skips it.
	msgDelayed := f.PersistEmail(storetest.EmailSpec{
		Thread: "delayed", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Delayed", Body: "I'll send the revised numbers tomorrow.", SentAt: now.Add(-36 * time.Hour),
	})

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)

	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Follow up", "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person.ID, Limit: 1})
	require.NoError(t, err)
	initial, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, initial, 1)
	assert.Equal(t, msg1, initial[0].AnchorMessageID)
	_, err = st.DecidePersonCommitmentContext(ctx, initial[0].ID, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	// Adding only SENT label after a completed scan makes msgDelayed discoverable.
	changed, err := st.ReconcileMessageLabels(ctx, msgDelayed, []int64{sentLabels["SENT"]}, true)
	require.NoError(t, err)
	require.True(t, changed)
	now = now.Add(25 * time.Hour)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person.ID, Limit: 1})
	require.NoError(t, err)

	afterLabel, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, afterLabel, 1)
	assert.Equal(t, msgDelayed, afterLabel[0].AnchorMessageID)

	// Untrack, archive msg2 while untracked, then re-track: msg2 is discovered and msg1 stays done.
	_, err = st.SetPersonTrackingContext(ctx, person.ID, false)
	require.NoError(t, err)
	msg2 := f.PersistEmail(storetest.EmailSpec{
		Thread: "t2", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Second", Body: "I'll send the second report tomorrow.", SentAt: now.Add(-12 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(msg2, []int64{sentLabels["SENT"]}))
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person.ID, Limit: 1})
	require.NoError(t, err)

	openNow, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, openNow, 2)
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, person.ID, msg1))
}

func TestPersonCommitmentsBlankOrQuotedBodyRemainsVisibleAsStale(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)

	emailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "quoted-edit", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Deck", Body: "I'll send the deck by Friday.", SentAt: now.Add(-24 * time.Hour),
	})
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	require.NoError(t, st.ReplaceMessageLabels(emailID, []int64{sentLabels["SENT"]}))

	chatSource, err := st.GetOrCreateSource("signal", "+15550100")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	convID, err := st.EnsureConversationWithType(chatSource.ID, "dm-alex", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(convID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(convID, alexP, "member"))
	chatID := seedDirectChatMessage(t, f, chatSource.ID, convID, "chat-blank", alexP, "I'll share the notes tomorrow.", now.Add(-12*time.Hour))

	sweepCfg, profile := commitmentSweepConfig(t)
	window, err := st.LoadPersonCommitmentWindow(ctx, person.ID, profile, sweepCfg.Commitments, now)
	require.NoError(t, err)
	require.Len(t, window.Sources, 2)

	var ids []int64
	for _, src := range window.Sources {
		var id int64
		require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
			person.ID, peoplesweep.CommitmentTargetKey(src.MessageID, src.Direction), src.MessageID,
			src.Direction, src.Text, src.Start, src.Start+int64(utf8.RuneCountInString(src.Text)),
			"Saved promise", src.EventTime, src.RecordedTime, src.ContentSHA256).Scan(&id))
		ids = append(ids, id)
	}

	require.NoError(t, st.UpsertMessageBody(emailID, sql.NullString{String: "> Earlier quoted line\n> Another quoted line", Valid: true}, sql.NullString{}))
	require.NoError(t, st.UpsertMessageBody(chatID, sql.NullString{String: "   \n\t  ", Valid: true}, sql.NullString{}))

	// Discovery still requires authored text.
	afterWindow, err := st.LoadPersonCommitmentWindow(ctx, person.ID, profile, sweepCfg.Commitments, now)
	require.NoError(t, err)
	assert.Empty(t, afterWindow.Sources)

	// Saved promises remain visible as stale and accept decisions.
	listed, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, listed, 2)
	for _, item := range listed {
		assert.Equal(t, personfacts.StatusStale, item.Freshness)
	}
	for _, id := range ids {
		decided, err := st.DecidePersonCommitmentContext(ctx, id, store.LoopStateDone, nil, now)
		require.NoError(t, err)
		assert.Equal(t, store.LoopStateDone, decided.State)
		assert.Equal(t, personfacts.StatusStale, decided.Freshness)
	}
}

func TestPersonCommitmentsColdToFullDateWideningAndIsSentFlip(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, bob.ID, true)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	// Older email (Oct 5) outside initial source_since=2026-10-15, and newer email (Oct 18) inside.
	oldEmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "oct5", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Oct 5", Body: "I'll send the budget soon.", SentAt: time.Date(2026, 10, 5, 10, 0, 0, 0, time.UTC),
	})
	newEmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "oct18", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Oct 18", Body: "I'll send the slides tomorrow.", SentAt: time.Date(2026, 10, 18, 10, 0, 0, 0, time.UTC),
	})
	require.NoError(t, st.ReplaceMessageLabels(oldEmailID, []int64{sentLabels["SENT"]}))
	require.NoError(t, st.ReplaceMessageLabels(newEmailID, []int64{sentLabels["SENT"]}))

	// Slack direct chat starts excluded (Cold).
	chatSource, err := st.GetOrCreateSource("slack", "T999")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	coldConvID, err := st.EnsureConversationWithType(chatSource.ID, "dm-cold", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(coldConvID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(coldConvID, alexP, "member"))
	coldMsgID := seedDirectChatMessage(t, f, chatSource.ID, coldConvID, "slack-cold", alexP, "I'll share the cold-room notes.", now.Add(-24*time.Hour))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, chatSource.ID, "dm-cold", conversationpolicy.Cold))

	// Signal direct chat with an initially unsent message (is_sent = FALSE).
	sigSource, err := st.GetOrCreateSource("signal", "+15550101")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(sigSource.ID, storetest.OwnerAddress, "account_email"))
	sigConvID, err := st.EnsureConversationWithType(sigSource.ID, "dm-sig", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(sigConvID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(sigConvID, alexP, "member"))
	unsentMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: sigSource.ID, ConversationID: sigConvID, SourceMessageID: "sig-unsent",
			MessageType: "signal", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-6 * time.Hour), Valid: true},
			IsSent: sql.NullBool{Bool: false, Valid: true},
		},
		BodyText: sql.NullString{String: "I'll send the contract tonight.", Valid: true},
	})
	require.NoError(t, err)

	cfg, _ := commitmentSweepConfig(t)
	provider := cfg.Providers["default"]
	provider.SourceSince = "2026-10-15"
	cfg.Providers["default"] = provider
	profile, err := cfg.Profile()
	require.NoError(t, err)
	grantBothConsents(t, st, profile)

	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })

	// Complete initial scan for both Alex and Bob.
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: bob.ID, Limit: 1})
	require.NoError(t, err)
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, initial, 1)
	assert.Equal(t, newEmailID, initial[0].AnchorMessageID)
	_, err = st.DecidePersonCommitmentContext(ctx, initial[0].ID, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	// 1) Promoting Cold chat to Full resets only Alex's backfill (not Bob's),
	// even when Alex's scan is still in progress past coldMsgID.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_commitment_frontiers SET backfill_message_id = ? WHERE person_id = ?`), coldMsgID+100, alex.ID)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, chatSource.ID, "dm-cold", conversationpolicy.Full))
	var alexBackfill int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT backfill_message_id FROM person_commitment_frontiers WHERE person_id = ?`), alex.ID).Scan(&alexBackfill))
	assert.Zero(t, alexBackfill, "promoting Cold chat to Full must reset an in-progress backfill cursor")
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "policy transition on Alex's chat must not restart Bob")
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	afterFull, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, afterFull, 1)
	assert.Equal(t, coldMsgID, afterFull[0].AnchorMessageID)

	// 2) Flipping only is_sent from FALSE to TRUE triggers discovery on both SQLite and PG.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE id = ?`), unsentMsgID)
	require.NoError(t, err)
	now = now.Add(25 * time.Hour)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	afterSentFlip, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, 0, 10)
	require.NoError(t, err)
	var foundSentFlip bool
	for _, item := range afterSentFlip {
		if item.AnchorMessageID == unsentMsgID {
			foundSentFlip = true
		}
	}
	assert.True(t, foundSentFlip, "is_sent FALSE->TRUE flip must trigger discovery")

	// 3) Widening provider source_since discovers older Oct 5 email while preserving done decision.
	provider.SourceSince = "2026-10-01"
	cfg.Providers["default"] = provider
	wideProfile, err := cfg.Profile()
	require.NoError(t, err)
	grantBothConsents(t, st, wideProfile)
	worker.Config = cfg
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	afterWiden, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, 0, 10)
	require.NoError(t, err)
	var foundOld bool
	for _, item := range afterWiden {
		if item.AnchorMessageID == oldEmailID {
			foundOld = true
		}
	}
	assert.True(t, foundOld, "widening source_since must discover newly eligible historical promise")
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alex.ID, newEmailID))
}

func TestPersonCommitmentsListPrioritizesFreshOverEditedStaleAndSkipsCold(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")

	seedEmailCommitment := func(thread, body string, ago time.Duration) int64 {
		sentAt := now.Add(-ago)
		msgID := f.PersistEmail(storetest.EmailSpec{
			Thread: thread, From: storetest.OwnerAddress, To: []string{"alex@example.test"},
			Subject: thread, Body: body, SentAt: sentAt,
		})
		require.NoError(t, st.ReplaceMessageLabels(msgID, []int64{sentLabels["SENT"]}))
		sum := sha256.Sum256([]byte(body))
		_, err := st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
			person.ID, peoplesweep.CommitmentTargetKey(msgID, peoplesweep.CommitmentOwedBy), msgID,
			peoplesweep.CommitmentOwedBy, body, 0, utf8.RuneCountInString(body),
			"Summary "+thread, sentAt, readArchivedAt(t, st, msgID), hex.EncodeToString(sum[:]))
		require.NoError(t, err)
		return msgID
	}

	// Two older promises whose bodies are edited (becoming stale) precede one
	// newer unchanged fresh promise in promised_at order.
	stale1 := seedEmailCommitment("stale-1", "I'll send draft 1.", 72*time.Hour)
	stale2 := seedEmailCommitment("stale-2", "I'll send draft 2.", 48*time.Hour)
	freshID := seedEmailCommitment("fresh-1", "I'll send the final deck.", 24*time.Hour)
	require.NoError(t, st.UpsertMessageBody(stale1, sql.NullString{String: "Edited 1", Valid: true}, sql.NullString{}))
	require.NoError(t, st.UpsertMessageBody(stale2, sql.NullString{String: "Edited 2", Valid: true}, sql.NullString{}))

	// Also add an older promise from a Cold chat; SQL filtering must skip it.
	chatSource, err := st.GetOrCreateSource("slack", "T888")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	coldConvID, err := st.EnsureConversationWithType(chatSource.ID, "dm-excluded", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(coldConvID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(coldConvID, alexP, "member"))
	coldBody := "I'll share the excluded chat notes."
	coldSent := now.Add(-96 * time.Hour)
	coldMsgID := seedDirectChatMessage(t, f, chatSource.ID, coldConvID, "cold-1", alexP, coldBody, coldSent)
	coldSum := sha256.Sum256([]byte(coldBody))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		person.ID, peoplesweep.CommitmentTargetKey(coldMsgID, peoplesweep.CommitmentOwedTo), coldMsgID,
		peoplesweep.CommitmentOwedTo, coldBody, 0, utf8.RuneCountInString(coldBody),
		"Cold promise", coldSent, readArchivedAt(t, st, coldMsgID), hex.EncodeToString(coldSum[:]))
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, chatSource.ID, "dm-excluded", conversationpolicy.Cold))

	top1, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 1)
	require.NoError(t, err)
	require.Len(t, top1, 1)
	assert.Equal(t, freshID, top1[0].AnchorMessageID, "fresh promise must sort ahead of older edited-stale and excluded-cold promises at limit=1")
	assert.Equal(t, personfacts.StatusFresh, top1[0].Freshness)
}

func TestPersonCommitmentsWindowWideningOwnerIdentityAndFromMeDirectChat(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, bob.ID, true)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")

	// Recent email (2d old) and older email (45d old, sent_at & archived_at both 45d ago).
	recentID := f.PersistEmail(storetest.EmailSpec{
		Thread: "recent", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Recent", Body: "I'll send the recent summary tomorrow.", SentAt: now.Add(-48 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(recentID, []int64{sentLabels["SENT"]}))

	olderTime := now.Add(-45 * 24 * time.Hour)
	olderID := f.PersistEmail(storetest.EmailSpec{
		Thread: "older-45d", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Older", Body: "I'll send the Q3 report next week.", SentAt: olderTime,
	})
	require.NoError(t, st.ReplaceMessageLabels(olderID, []int64{sentLabels["SENT"]}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), olderTime, olderID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_sweep_changes SET recorded_at = ? WHERE message_id = ?`), olderTime, olderID)
	require.NoError(t, err)

	// Email from an unconfirmed alternate owner address (not yet in account_identities).
	altOwnerAddr := "owner-alt@example.test"
	altMsgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "alt-owner", From: altOwnerAddr, To: []string{"alex@example.test"},
		Subject: "Alt", Body: "I'll send the follow-up deck on Friday.", SentAt: now.Add(-24 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(altMsgID, []int64{sentLabels["SENT"]}))

	// Beeper-style direct chat where provider marks source_is_from_me = TRUE
	// without any matching account_identities row for selfP.
	beeperSource, err := st.GetOrCreateSource("beeper", "beeper-acct")
	require.NoError(t, err)
	beeperSelfP := f.EnsureParticipant("", "Me", "")
	beeperConvID, err := st.EnsureConversationWithType(beeperSource.ID, "dm-beeper", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(beeperConvID, beeperSelfP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(beeperConvID, alexP, "member"))
	beeperMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: beeperConvID, SourceMessageID: "beeper-1",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: beeperSelfP, Valid: true},
			IsFromMe: true,
			SentAt:   sql.NullTime{Time: now.Add(-12 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: "I'll send the Beeper files tonight.", Valid: true},
	})
	require.NoError(t, err)

	// Same provider-marked direct chat with a third party must still be rejected.
	carolP := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	beeperGroupID, err := st.EnsureConversationWithType(beeperSource.ID, "dm-beeper-group", "direct_chat", "Group")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(beeperGroupID, beeperSelfP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(beeperGroupID, alexP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(beeperGroupID, carolP, "member"))
	beeperGroupMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: beeperGroupID, SourceMessageID: "beeper-2",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: beeperSelfP, Valid: true},
			IsFromMe: true,
			SentAt:   sql.NullTime{Time: now.Add(-11 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: "I'll send the group notes tonight.", Valid: true},
	})
	require.NoError(t, err)

	// Start with a 30-day discovery window.
	cfg, profile := commitmentSweepConfig(t)
	cfg.Commitments.Window = 30 * 24 * time.Hour
	grantBothConsents(t, st, profile)

	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: bob.ID, Limit: 1})
	require.NoError(t, err)

	// Initial 30d scan discovers recentID and beeperMsgID (source_is_from_me without
	// account_identities), while skipping olderID (45d), altMsgID (unconfirmed),
	// and beeperGroupMsgID (third party).
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	gotIDs := make([]int64, 0, len(initial))
	var recentCID int64
	for _, item := range initial {
		gotIDs = append(gotIDs, item.AnchorMessageID)
		if item.AnchorMessageID == recentID {
			recentCID = item.ID
		}
		if item.AnchorMessageID == beeperMsgID {
			assert.Equal(t, peoplesweep.CommitmentOwedBy, item.Direction)
		}
	}
	assert.ElementsMatch(t, []int64{recentID, beeperMsgID}, gotIDs)
	assert.NotContains(t, gotIDs, beeperGroupMsgID)
	_, err = st.DecidePersonCommitmentContext(ctx, recentCID, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	// 1) Widening commitments.window from 30d to 90d marks Alex due and discovers
	// the 45-day-old promise while preserving the saved done decision.
	cfg.Commitments.Window = 90 * 24 * time.Hour
	worker.Config = cfg
	dueAfterWiden, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, dueAfterWiden, "widening commitments.window must mark person due")
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	afterWiden, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	gotAfterWiden := make([]int64, 0, len(afterWiden))
	for _, item := range afterWiden {
		gotAfterWiden = append(gotAfterWiden, item.AnchorMessageID)
	}
	assert.ElementsMatch(t, []int64{olderID, beeperMsgID}, gotAfterWiden)
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alex.ID, recentID))

	// Under a 30-day list window, the 45-day promise is stale and sorts after fresh beeperMsgID.
	shortListed, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, 30*24*time.Hour, 10)
	require.NoError(t, err)
	require.Len(t, shortListed, 2)
	assert.Equal(t, beeperMsgID, shortListed[0].AnchorMessageID)
	assert.Equal(t, personfacts.StatusFresh, shortListed[0].Freshness)
	assert.Equal(t, olderID, shortListed[1].AnchorMessageID)
	assert.Equal(t, personfacts.StatusStale, shortListed[1].Freshness)

	// 2) Adding altOwnerAddr to account_identities resets Alex's backfill without
	// affecting unrelated Bob, and discovers altMsgID on the next sweep.
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: bob.ID, Limit: 1})
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(f.Source.ID, altOwnerAddr, "manual"))
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "adding an owner identity touching only Alex must not restart Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "adding an owner identity touching Alex must restart Alex's commitment backfill")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	afterOwnerAdd, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	gotAfterOwner := make([]int64, 0, len(afterOwnerAdd))
	for _, item := range afterOwnerAdd {
		gotAfterOwner = append(gotAfterOwner, item.AnchorMessageID)
	}
	assert.ElementsMatch(t, []int64{olderID, altMsgID, beeperMsgID}, gotAfterOwner)
}

func TestPersonCommitmentsAuthorshipLinkTypeRosterAndConcurrentRestart(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	_, _, err := st.CreatePersonFromParticipant(ownerP)
	require.NoError(t, err)

	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, bob.ID, true)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")

	// Baseline promise for Alex (will be marked done and must survive all restarts).
	baseID := f.PersistEmail(storetest.EmailSpec{
		Thread: "base", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Base", Body: "I'll send the base report tomorrow.", SentAt: now.Add(-72 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(baseID, []int64{sentLabels["SENT"]}))

	// 1) Direct chat message initially lacking source_is_from_me (unattributed selfP).
	beeperSource, err := st.GetOrCreateSource("beeper", "beeper-1")
	require.NoError(t, err)
	beeperSelfP := f.EnsureParticipant("", "Me", "")
	fromMeConvID, err := st.EnsureConversationWithType(beeperSource.ID, "dm-from-me", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(fromMeConvID, beeperSelfP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(fromMeConvID, alexP, "member"))
	fromMeMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: fromMeConvID, SourceMessageID: "fm-1",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: beeperSelfP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-48 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: "I'll send the corrected chat doc tonight.", Valid: true},
	})
	require.NoError(t, err)

	// 2) Sent email from an unlinked alias participant; will be linked to owner via LinkParticipants.
	aliasP := f.EnsureParticipant("owner-alias@example.test", "Owner Alias", "example.test")
	aliasMsgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "alias-email", From: "owner-alias@example.test", To: []string{"alex@example.test"},
		Subject: "Alias", Body: "I'll send the alias memo by Friday.", SentAt: now.Add(-36 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(aliasMsgID, []int64{sentLabels["SENT"]}))

	// 3) Conversation initially typed as group_chat (Full policy tier), later corrected to direct_chat.
	chatSource, err := st.GetOrCreateSource("slack", "T900")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	retypeConvID, err := st.EnsureConversationWithType(chatSource.ID, "dm-retype", "group_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(retypeConvID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(retypeConvID, alexP, "member"))
	retypeMsgID := seedDirectChatMessage(t, f, chatSource.ID, retypeConvID, "retype-1", alexP, "I'll send the retyped chat plan.", now.Add(-30*time.Hour))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, chatSource.ID, "dm-retype", conversationpolicy.Full))

	// 4) Direct chat with an untracked third party (carolP) who is later removed via ReplaceConversationParticipants.
	carolP := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	rosterConvID, err := st.EnsureConversationWithType(chatSource.ID, "dm-roster", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(rosterConvID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(rosterConvID, alexP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(rosterConvID, carolP, "member"))
	rosterMsgID := seedDirectChatMessage(t, f, chatSource.ID, rosterConvID, "roster-1", alexP, "I'll send the roster summary.", now.Add(-24*time.Hour))

	// 5) Cold chat promoted to Full while a sweep is in flight.
	raceConvID, err := st.EnsureConversationWithType(chatSource.ID, "dm-race", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(raceConvID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(raceConvID, alexP, "member"))
	raceMsgID := seedDirectChatMessage(t, f, chatSource.ID, raceConvID, "race-1", alexP, "I'll send the concurrent policy doc.", now.Add(-12*time.Hour))
	require.NoError(t, st.SetConversationPolicyOverride(ctx, chatSource.ID, "dm-race", conversationpolicy.Cold))

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)

	var onCall func()
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			if onCall != nil {
				fn := onCall
				onCall = nil
				fn()
			}
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })

	runAlex := func() {
		t.Helper()
		_, err := worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
		require.NoError(t, err)
	}
	listAlexIDs := func() []int64 {
		t.Helper()
		items, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 20)
		require.NoError(t, err)
		ids := make([]int64, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.AnchorMessageID)
		}
		return ids
	}

	// Initial completed scan for Alex and Bob.
	runAlex()
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: bob.ID, Limit: 1})
	require.NoError(t, err)
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 20)
	require.NoError(t, err)
	require.Len(t, initial, 1)
	assert.Equal(t, baseID, initial[0].AnchorMessageID)
	_, err = st.DecidePersonCommitmentContext(ctx, initial[0].ID, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	// 1) Flipping only source_is_from_me discovers fromMeMsgID and preserves done on baseID.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET source_is_from_me = TRUE WHERE id = ?`), fromMeMsgID)
	require.NoError(t, err)
	now = now.Add(25 * time.Hour)
	runAlex()
	assert.Contains(t, listAlexIDs(), fromMeMsgID)
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alex.ID, baseID))

	// 2) LinkParticipants adding aliasP to owner profile resets Alex (not Bob) and discovers aliasMsgID.
	_, err = st.LinkParticipants(ownerP, aliasP)
	require.NoError(t, err)
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "linking owner alias touching Alex must not restart Bob")
	runAlex()
	assert.Contains(t, listAlexIDs(), aliasMsgID)

	// 3) Correcting group_chat -> direct_chat via EnsureConversationWithType (policy already Full) restarts Alex (not Bob).
	_, err = st.EnsureConversationWithType(chatSource.ID, "dm-retype", "direct_chat", "Alex")
	require.NoError(t, err)
	bobDue, err = st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "retyping Alex's conversation must not restart Bob")
	runAlex()
	assert.Contains(t, listAlexIDs(), retypeMsgID)

	// 4) Removing untracked carolP from direct_chat restarts Alex and discovers rosterMsgID;
	// repeating an unchanged ReplaceConversationParticipants snapshot leaves Alex not due.
	require.NoError(t, st.ReplaceConversationParticipants(rosterConvID, []store.ConversationParticipantRef{
		{ParticipantID: ownerP, Role: "member"},
		{ParticipantID: alexP, Role: "member"},
	}))
	runAlex()
	assert.Contains(t, listAlexIDs(), rosterMsgID)
	require.NoError(t, st.ReplaceConversationParticipants(rosterConvID, []store.ConversationParticipantRef{
		{ParticipantID: ownerP, Role: "member"},
		{ParticipantID: alexP, Role: "member"},
	}))
	alexDueUnchanged, err := st.PersonCommitmentsDue(ctx, alex.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, alexDueUnchanged, "unchanged membership snapshot must not restart Alex")

	// 5) Promoting dm-race Cold -> Full while an in-flight sweep is running bumps
	// frontier_version so the in-flight commit cannot overwrite the restart.
	triggerID := f.PersistEmail(storetest.EmailSpec{
		Thread: "trigger-inflight", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Trigger", Body: "I'll send the trigger note tomorrow.", SentAt: now.Add(-1 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(triggerID, []int64{sentLabels["SENT"]}))
	now = now.Add(25 * time.Hour)
	onCall = func() {
		require.NoError(t, st.SetConversationPolicyOverride(ctx, chatSource.ID, "dm-race", conversationpolicy.Full))
	}
	runAlex()
	alexDueAfterRace, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDueAfterRace, "concurrent policy restart must not be overwritten by in-flight sweep")
	runAlex()
	finalIDs := listAlexIDs()
	assert.ElementsMatch(t, []int64{fromMeMsgID, aliasMsgID, retypeMsgID, rosterMsgID, triggerID, raceMsgID}, finalIDs)
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alex.ID, baseID))
}

func TestPersonCommitmentsSentOriginOwnerRemovalBeeperProofAndCrossSourceDedup(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, bob.ID, true)
	require.NoError(t, err)

	// 1) Archived IMAP email moved out of Sent retains imap_content_origin="sent"
	// with no Sent label: must stay discoverable, visible, and actionable.
	imapSource, err := st.GetOrCreateSource("imap", "imap-acct")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(imapSource.ID, storetest.OwnerAddress, "account_email"))
	imapConvID, err := st.EnsureConversationWithType(imapSource.ID, "imap-thread-1", "email_thread", "Moved Sent")
	require.NoError(t, err)
	movedSentBody := "I'll send the moved IMAP draft tomorrow."
	movedSentID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: imapSource.ID, ConversationID: imapConvID, SourceMessageID: "imap-moved-1",
			MessageType: "email", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			Subject: sql.NullString{String: "Moved Sent", Valid: true},
			SentAt:  sql.NullTime{Time: now.Add(-48 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: movedSentBody, Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerP}},
			{Type: "to", ParticipantIDs: []int64{alexP}},
		},
	})
	require.NoError(t, err)
	require.NoError(t, st.SetMessageMetadata(movedSentID, sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true}))

	// 2) Beeper incoming promise owed_to owner where only room self proof verifies
	// owner identity (no account_identities row for beeperSelfP).
	beeperSource, err := st.GetOrCreateSource("beeper", "beeper-acct-proof")
	require.NoError(t, err)
	beeperSelfP := f.EnsureParticipant("", "Me", "")
	beeperConvID, err := st.EnsureConversationWithType(beeperSource.ID, "dm-beeper-in", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(beeperConvID, beeperSelfP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(beeperConvID, alexP, "member"))
	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, beeperConvID, store.MessagingRouteEvidence{
		ChatID: "dm-beeper-in", AccountID: "beeper-acct-proof", Network: "whatsapp",
		ProviderType: "single", ObservedAt: now.Add(-time.Hour), SelfParticipantIDs: []int64{beeperSelfP},
	}))
	beeperInID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: beeperConvID, SourceMessageID: "beeper-in-1",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: alexP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-24 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: "I'll send you the Beeper invoice tomorrow.", Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "to", ParticipantIDs: []int64{beeperSelfP}},
		},
	})
	require.NoError(t, err)

	// Same room self proof with a third party must still be rejected.
	carolP := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	beeperGroupID, err := st.EnsureConversationWithType(beeperSource.ID, "dm-beeper-in-group", "direct_chat", "Group")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(beeperGroupID, beeperSelfP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(beeperGroupID, alexP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(beeperGroupID, carolP, "member"))
	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, beeperGroupID, store.MessagingRouteEvidence{
		ChatID: "dm-beeper-in-group", AccountID: "beeper-acct-proof", Network: "whatsapp",
		ProviderType: "single", ObservedAt: now.Add(-time.Hour), SelfParticipantIDs: []int64{beeperSelfP},
	}))
	beeperGroupIDMsg, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: beeperGroupID, SourceMessageID: "beeper-in-2",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: alexP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-23 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: "I'll send the group invoice tomorrow.", Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "to", ParticipantIDs: []int64{beeperSelfP}},
		},
	})
	require.NoError(t, err)

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })

	// 3) Mistakenly confirm Alex as an owner identity before initial sweep so Alex's
	// direct-chat and email promises are initially skipped, then remove the mistake.
	require.NoError(t, st.AddAccountIdentity(f.Source.ID, "alex@example.test", "manual"))
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: bob.ID, Limit: 1})
	require.NoError(t, err)
	emptyInit, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, emptyInit)

	removed, err := st.RemoveAccountIdentity(f.Source.ID, "alex@example.test")
	require.NoError(t, err)
	require.Equal(t, int64(1), removed)
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "removing mistakenly confirmed Alex identity must not restart Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "removing mistakenly confirmed Alex identity must restart Alex's backfill")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	listed, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	gotIDs := make([]int64, 0, len(listed))
	var movedCID int64
	for _, item := range listed {
		gotIDs = append(gotIDs, item.AnchorMessageID)
		if item.AnchorMessageID == movedSentID {
			movedCID = item.ID
		}
		if item.AnchorMessageID == beeperInID {
			assert.Equal(t, peoplesweep.CommitmentOwedTo, item.Direction)
		}
	}
	assert.ElementsMatch(t, []int64{movedSentID, beeperInID}, gotIDs)
	assert.NotContains(t, gotIDs, beeperGroupIDMsg)

	// Moved IMAP Sent promise accepts owner decisions without returning 404.
	decided, err := st.DecidePersonCommitmentContext(ctx, movedCID, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateDone, decided.State)

	// 4) Cross-source duplicate merge where only the losing copy has verified Sent
	// evidence:
	// 4a) Survivor is IMAP (no Sent label/origin), losing duplicate is Gmail with SENT label.
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	dedupBody1 := "I'll send the cross-source contract on Monday."
	sentAt1 := now.Add(-12 * time.Hour)
	survivorIMAPID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: imapSource.ID, ConversationID: imapConvID, SourceMessageID: "imap-surv-1",
			MessageType: "email", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			Subject: sql.NullString{String: "Cross 1", Valid: true},
			SentAt:  sql.NullTime{Time: sentAt1, Valid: true},
		},
		BodyText: sql.NullString{String: dedupBody1, Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerP}},
			{Type: "to", ParticipantIDs: []int64{alexP}},
		},
	})
	require.NoError(t, err)
	dupGmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "cross-gmail-1", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Cross 1", Body: dedupBody1, SentAt: sentAt1,
	})
	require.NoError(t, st.ReplaceMessageLabels(dupGmailID, []int64{sentLabels["SENT"]}))
	sum1 := sha256.Sum256([]byte(dedupBody1))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		alex.ID, peoplesweep.CommitmentTargetKey(dupGmailID, peoplesweep.CommitmentOwedBy), dupGmailID,
		peoplesweep.CommitmentOwedBy, dedupBody1, 0, utf8.RuneCountInString(dedupBody1),
		"Cross 1", sentAt1, readArchivedAt(t, st, dupGmailID), hex.EncodeToString(sum1[:]))
	require.NoError(t, err)
	_, err = st.MergeDuplicates(ctx, survivorIMAPID, []int64{dupGmailID}, "cross-source-sent-label")
	require.NoError(t, err)

	// 4b) Survivor is Gmail Inbox (no SENT label), losing duplicate is moved IMAP
	// with only metadata imap_content_origin="sent".
	dedupBody2 := "I'll send the cross-source addendum on Tuesday."
	sentAt2 := now.Add(-10 * time.Hour)
	survivorGmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "cross-gmail-2", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Cross 2", Body: dedupBody2, SentAt: sentAt2,
	})
	dupIMAPID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: imapSource.ID, ConversationID: imapConvID, SourceMessageID: "imap-dup-2",
			MessageType: "email", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			Subject: sql.NullString{String: "Cross 2", Valid: true},
			SentAt:  sql.NullTime{Time: sentAt2, Valid: true},
		},
		BodyText: sql.NullString{String: dedupBody2, Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerP}},
			{Type: "to", ParticipantIDs: []int64{alexP}},
		},
	})
	require.NoError(t, err)
	require.NoError(t, st.SetMessageMetadata(dupIMAPID, sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true}))
	sum2 := sha256.Sum256([]byte(dedupBody2))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		alex.ID, peoplesweep.CommitmentTargetKey(dupIMAPID, peoplesweep.CommitmentOwedBy), dupIMAPID,
		peoplesweep.CommitmentOwedBy, dedupBody2, 0, utf8.RuneCountInString(dedupBody2),
		"Cross 2", sentAt2, readArchivedAt(t, st, dupIMAPID), hex.EncodeToString(sum2[:]))
	require.NoError(t, err)
	_, err = st.MergeDuplicates(ctx, survivorGmailID, []int64{dupIMAPID}, "cross-source-imap-origin")
	require.NoError(t, err)

	afterDedup, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	afterDedupIDs := make([]int64, 0, len(afterDedup))
	for _, item := range afterDedup {
		afterDedupIDs = append(afterDedupIDs, item.AnchorMessageID)
	}
	assert.Contains(t, afterDedupIDs, survivorIMAPID, "transferred Gmail SENT label must keep survivor visible across sources")
	assert.Contains(t, afterDedupIDs, survivorGmailID, "transferred IMAP sent origin must keep survivor visible across sources")
}

func TestPersonCommitmentOwnerMergeSplitDirectChat(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	ownerPerson, _, err := st.CreatePersonFromParticipant(ownerP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)

	chatSource, err := st.GetOrCreateSource("signal", "+15550100")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "dm-owner-bob", "direct_chat", "Bob")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(chatConv, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(chatConv, bobP, "member"))
	body := "I'll send the direct-chat report tonight."
	sentAt := now.Add(-2 * time.Hour)
	chatMsgID := seedDirectChatMessage(t, f, chatSource.ID, chatConv, "dm-owner-bob-1", bobP, body, sentAt)
	sum := sha256.Sum256([]byte(body))
	var cid int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		bob.ID, peoplesweep.CommitmentTargetKey(chatMsgID, peoplesweep.CommitmentOwedTo), chatMsgID,
		peoplesweep.CommitmentOwedTo, body, 0, utf8.RuneCountInString(body),
		"Send direct-chat report", sentAt, readArchivedAt(t, st, chatMsgID), hex.EncodeToString(sum[:])).Scan(&cid))
	snoozeUntil := now.Add(24 * time.Hour)
	_, err = st.DecidePersonCommitmentContext(ctx, cid, store.LoopStateSnoozed, &snoozeUntil, now)
	require.NoError(t, err)

	// Merge Bob into Owner, then split Bob back out: Bob's decided direct-chat
	// promise must move back to Bob instead of staying trapped on Owner.
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: ownerPerson.ID, AbsorbedID: bob.ID,
		ExpectedSurvivorRevision: ownerPerson.Revision, ExpectedAbsorbedRevision: bob.Revision,
		IdempotencyKey: "merge-bob-into-owner", Actor: "test",
	})
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateSnoozed, commitmentStateInDB(t, st, ownerPerson.ID, chatMsgID))

	split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         []int64{bobP},
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "split-bob-from-owner", Actor: "test",
	})
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateSnoozed, commitmentStateInDB(t, st, split.NewPerson.ID, chatMsgID))
	var ownerCount int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM person_commitments WHERE person_id = ?`), ownerPerson.ID).Scan(&ownerCount))
	assert.Zero(t, ownerCount)
	reopened, err := st.ListPersonCommitmentsContext(ctx, split.NewPerson.ID, snoozeUntil.Add(time.Minute), 0, 10)
	require.NoError(t, err)
	require.Len(t, reopened, 1)
	assert.Equal(t, chatMsgID, reopened[0].AnchorMessageID)

	// Reverse direction: merge Owner into Bob, then split Owner back out;
	// commitments must stay on Bob rather than moving onto the owner profile.
	bobCurrent, err := st.GetPersonContext(ctx, split.NewPerson.ID)
	require.NoError(t, err)
	ownerCurrent, err := st.GetPersonContext(ctx, ownerPerson.ID)
	require.NoError(t, err)
	mergedRev, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: bobCurrent.ID, AbsorbedID: ownerCurrent.ID,
		ExpectedSurvivorRevision: bobCurrent.Revision, ExpectedAbsorbedRevision: ownerCurrent.Revision,
		IdempotencyKey: "merge-owner-into-bob", Actor: "test",
	})
	require.NoError(t, err)
	splitRev, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: mergedRev.Person.ID, MergeID: mergedRev.Merge.ID,
		ParticipantIDs:         []int64{ownerP},
		ExpectedSourceRevision: mergedRev.Person.Revision,
		IdempotencyKey:         "split-owner-from-bob", Actor: "test",
	})
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateSnoozed, commitmentStateInDB(t, st, bobCurrent.ID, chatMsgID))
	var newOwnerCount int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM person_commitments WHERE person_id = ?`), splitRev.NewPerson.ID).Scan(&newOwnerCount))
	assert.Zero(t, newOwnerCount)
}

func TestPersonCommitmentListBoundedAgeStaleScan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)
	window := 30 * 24 * time.Hour

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	chatSource, err := st.GetOrCreateSource("signal", "+15550101")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "dm-stale-list", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(chatConv, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(chatConv, alexP, "member"))

	insertChatCommitment := func(key, body string, sentAt time.Time, dueOn *string, staleBody bool) int64 {
		msgID := seedDirectChatMessage(t, f, chatSource.ID, chatConv, key, alexP, body, sentAt)
		hashText := body
		if staleBody {
			hashText = "before-edit:" + body
		}
		sum := sha256.Sum256([]byte(hashText))
		var due any
		if dueOn != nil {
			due = *dueOn
		}
		_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
			alex.ID, peoplesweep.CommitmentTargetKey(msgID, peoplesweep.CommitmentOwedTo), msgID,
			peoplesweep.CommitmentOwedTo, body, 0, utf8.RuneCountInString(body),
			"Summary "+key, due, sentAt, readArchivedAt(t, st, msgID), hex.EncodeToString(sum[:]))
		require.NoError(t, err)
		return msgID
	}

	// Bucket 0 edited-stale promise (recent timestamp, mismatched body hash).
	editedStaleID := insertChatCommitment("edited-stale", "I'll send the revised notes.", now.Add(-2*time.Hour), nil, true)
	// Bucket 1 overdue age-stale promise.
	yesterday := "2026-04-20"
	overdueOldID := insertChatCommitment("age-overdue", "I'll send the overdue contract.", now.Add(-45*24*time.Hour), &yesterday, false)
	// Bucket 1 non-overdue age-stale promises spanning >1 SQL page (pageSize=32).
	oldestRegularID := insertChatCommitment("age-regular-0", "I'll follow up on item 0.", now.Add(-60*24*time.Hour), nil, false)
	for i := 1; i < 36; i++ {
		insertChatCommitment(fmt.Sprintf("age-regular-%d", i), fmt.Sprintf("I'll follow up on item %d.", i), now.Add(-time.Duration(59*24-i)*time.Hour), nil, false)
	}

	countListQueries := func(fn func()) (pageQueries, bodyReads int) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		defer slog.SetDefault(prev)
		fn()
		for line := range strings.SplitSeq(buf.String(), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var rec struct {
				Msg  string `json:"msg"`
				Stmt string `json:"stmt"`
			}
			if json.Unmarshal([]byte(line), &rec) != nil || (rec.Msg != "sql" && rec.Msg != "sql slow") {
				continue
			}
			if strings.Contains(rec.Stmt, "FROM person_commitments pc") {
				pageQueries++
			}
			if strings.Contains(rec.Stmt, "FROM message_bodies") {
				bodyReads++
			}
		}
		return pageQueries, bodyReads
	}

	var top1 []store.PersonCommitment
	pages1, bodies1 := countListQueries(func() {
		top1, err = st.ListPersonCommitmentsContext(ctx, alex.ID, now, window, 1)
		require.NoError(t, err)
	})
	require.Len(t, top1, 1)
	assert.Equal(t, overdueOldID, top1[0].AnchorMessageID)
	assert.Equal(t, personfacts.StatusStale, top1[0].Freshness)
	assert.Equal(t, 1, pages1, "limit=1 must stop after 1 page instead of scanning all age-stale pages")
	assert.Equal(t, 2, bodies1, "limit=1 must hydrate only Bucket 0 edited-stale (1) + first Bucket 1 age-stale (1)")

	var top2 []store.PersonCommitment
	pages2, bodies2 := countListQueries(func() {
		top2, err = st.ListPersonCommitmentsContext(ctx, alex.ID, now, window, 2)
		require.NoError(t, err)
	})
	require.Len(t, top2, 2)
	assert.Equal(t, []int64{overdueOldID, oldestRegularID}, []int64{top2[0].AnchorMessageID, top2[1].AnchorMessageID})
	assert.Equal(t, 1, pages2, "limit=2 must stop after 1 page instead of scanning all age-stale pages")
	assert.Equal(t, 3, bodies2, "limit=2 must hydrate only Bucket 0 edited-stale (1) + first two Bucket 1 age-stale (2)")

	// An overdue edited-stale promise in Bucket 0 still ranks ahead of non-overdue
	// age-stale rows and ahead of newer overdue age-stale rows when older.
	olderYesterday := "2026-04-19"
	overdueEditedID := insertChatCommitment("edited-overdue", "I'll send the urgent draft.", now.Add(-time.Hour), &olderYesterday, true)
	top2WithEditedOverdue, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, window, 2)
	require.NoError(t, err)
	require.Len(t, top2WithEditedOverdue, 2)
	assert.Equal(t, []int64{overdueOldID, overdueEditedID}, []int64{top2WithEditedOverdue[0].AnchorMessageID, top2WithEditedOverdue[1].AnchorMessageID})
	_ = editedStaleID
}

func TestPersonCommitmentBeeperRouteRecoveryRestartsScan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	carolP := f.EnsureParticipant("carol@example.test", "Carol", "example.test")
	beeperSelfP := f.EnsureParticipant("beeper-self-route@example.test", "Owner Beeper", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	carol, _, err := st.CreatePersonFromParticipant(carolP)
	require.NoError(t, err)
	for _, id := range []int64{alex.ID, bob.ID, carol.ID} {
		_, err = st.SetPersonTrackingContext(ctx, id, true)
		require.NoError(t, err)
	}

	beeperSource, err := st.GetOrCreateSource("beeper", "beeper-route-acct")
	require.NoError(t, err)
	alexConv, err := st.EnsureConversationWithType(beeperSource.ID, "beeper-alex-dm", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(alexConv, alexP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(alexConv, beeperSelfP, "member"))
	alexEvidence := store.MessagingRouteEvidence{
		ChatID: "beeper-alex-dm", AccountID: "beeper-route-acct", Network: "signal",
		ProviderType: "single", ObservedAt: now.Add(-2 * time.Hour), MembershipComplete: true,
		ParticipantIDs: []int64{alexP, beeperSelfP}, SelfParticipantIDs: []int64{beeperSelfP},
	}
	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, alexConv, alexEvidence))
	alexMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: alexConv, SourceMessageID: "beeper-alex-1",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: alexP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true},
		},
		BodyText:   sql.NullString{String: "I'll send the updated schedule tonight.", Valid: true},
		Recipients: []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{beeperSelfP}}},
	})
	require.NoError(t, err)

	carolConv, err := st.EnsureConversationWithType(beeperSource.ID, "beeper-carol-dm", "direct_chat", "Carol")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(carolConv, carolP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(carolConv, beeperSelfP, "member"))
	// Carol initially lacks SelfParticipantIDs proof.
	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, carolConv, store.MessagingRouteEvidence{
		ChatID: "beeper-carol-dm", AccountID: "beeper-route-acct", Network: "signal",
		ProviderType: "single", ObservedAt: now.Add(-2 * time.Hour), MembershipComplete: true,
		ParticipantIDs: []int64{carolP, beeperSelfP},
	}))
	carolMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: beeperSource.ID, ConversationID: carolConv, SourceMessageID: "beeper-carol-1",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: carolP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true},
		},
		BodyText:   sql.NullString{String: "I'll review your notes by Friday.", Valid: true},
		Recipients: []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{beeperSelfP}}},
	})
	require.NoError(t, err)

	// Record a source-level route proof failure before initial sweeps finish.
	require.NoError(t, st.SetSourceMessagingRouteFailureContext(ctx, beeperSource.ID, "account_lookup_failed"))

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	for _, id := range []int64{alex.ID, bob.ID, carol.ID} {
		_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: id, Limit: 1})
		require.NoError(t, err)
	}
	initAlex, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, initAlex)

	// Clearing source route failure restarts Alex (and Carol) without touching Bob.
	require.NoError(t, st.SetSourceMessagingRouteFailureContext(ctx, beeperSource.ID, ""))
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "clearing Beeper source route failure must not restart unrelated Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue)

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	gotAlex, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, gotAlex, 1)
	assert.Equal(t, alexMsgID, gotAlex[0].AnchorMessageID)

	// Routine Beeper sync advancing only ObservedAt must not churn Alex's frontier.
	alexEvidence.ObservedAt = now.Add(-10 * time.Minute)
	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, alexConv, alexEvidence))
	alexDueRoutine, err := st.PersonCommitmentsDue(ctx, alex.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, alexDueRoutine, "routine ObservedAt refresh without self-proof change must not restart scan")

	// Sweep Carol (still missing SelfParticipantIDs), then add SelfParticipantIDs proof.
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: carol.ID, Limit: 1})
	require.NoError(t, err)
	initCarol, err := st.ListPersonCommitmentsContext(ctx, carol.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, initCarol)

	require.NoError(t, st.SetConversationMessagingRouteEvidence(ctx, carolConv, store.MessagingRouteEvidence{
		ChatID: "beeper-carol-dm", AccountID: "beeper-route-acct", Network: "signal",
		ProviderType: "single", ObservedAt: now.Add(-5 * time.Minute), MembershipComplete: true,
		ParticipantIDs: []int64{carolP, beeperSelfP}, SelfParticipantIDs: []int64{beeperSelfP},
	}))
	carolDue, err := st.PersonCommitmentsDue(ctx, carol.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, carolDue)
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: carol.ID, Limit: 1})
	require.NoError(t, err)
	gotCarol, err := st.ListPersonCommitmentsContext(ctx, carol.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, gotCarol, 1)
	assert.Equal(t, carolMsgID, gotCarol[0].AnchorMessageID)
}

func TestPersonCommitmentMaxBytesIncreaseRestartsScan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)
	chatSource, err := st.GetOrCreateSource("signal", "+15550102")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "dm-max-bytes", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(chatConv, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(chatConv, alexP, "member"))

	shortBody := "I'll send the summary."
	shortMsgID := seedDirectChatMessage(t, f, chatSource.ID, chatConv, "mb-short", alexP, shortBody, now.Add(-3*time.Hour))

	longBody := strings.Repeat("Background context for the project review. ", 18) + "I'll deliver the long report tomorrow."
	longMsgID := seedDirectChatMessage(t, f, chatSource.ID, chatConv, "mb-long", alexP, longBody, now.Add(-2*time.Hour))

	cfg, profile := commitmentSweepConfig(t)
	cfg.Commitments.MaxBytes = 400
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)

	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, initial, 1)
	assert.Equal(t, shortMsgID, initial[0].AnchorMessageID)
	_, err = st.DecidePersonCommitmentContext(ctx, initial[0].ID, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	sameDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, 400, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, sameDue)
	lowerDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, 200, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, lowerDue)

	// Raising MaxBytes marks Alex due and discovers the previously skipped long
	// message without losing the done decision on the short message.
	cfg.Commitments.MaxBytes = 4096
	raisedDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, raisedDue)

	worker.Config = cfg
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)

	afterRaise, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, afterRaise, 1)
	assert.Equal(t, longMsgID, afterRaise[0].AnchorMessageID)
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alex.ID, shortMsgID))
}

func TestPersonCommitmentLinkOwnerIntoAliasRestartsExistingAliasContacts(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	aliasP := f.EnsureParticipant("owner-alias@example.test", "Owner Alias", "example.test")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")

	// Existing person holds only the unconfirmed alias; confirmed ownerP is not
	// bound to any person yet.
	_, _, err := st.CreatePersonFromParticipant(aliasP)
	require.NoError(t, err)
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = st.SetPersonTrackingContext(ctx, id, true)
		require.NoError(t, err)
	}

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	aliasEmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "alias-sent-1", From: "owner-alias@example.test", To: []string{"alex@example.test"},
		Subject: "Alias promise", Body: "I'll send the alias report tonight.", SentAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(aliasEmailID, []int64{sentLabels["SENT"]}))

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: id, Limit: 1})
		require.NoError(t, err)
	}
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, initial, "email from unconfirmed alias must be skipped before linking owner")

	// Linking confirmed ownerP into the existing alias person turns the alias
	// into an owner identity and must restart Alex's backfill (not Bob's).
	_, err = st.LinkParticipants(aliasP, ownerP)
	require.NoError(t, err)
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "linking owner into alias person must not restart unrelated Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "linking owner into alias person must restart Alex's backfill")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	discovered, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, aliasEmailID, discovered[0].AnchorMessageID)
	assert.Equal(t, peoplesweep.CommitmentOwedBy, discovered[0].Direction)
}

func TestPersonCommitmentRecipientCorrectionRestartsSenderScan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	outsiderP := f.EnsureParticipant("outsider@example.test", "Outsider", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = st.SetPersonTrackingContext(ctx, id, true)
		require.NoError(t, err)
	}

	chatSource, err := st.GetOrCreateSource("signal", "+15550105")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "dm-recip-fix", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(chatConv, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(chatConv, alexP, "member"))

	// Seed Alex's direct-chat promise initially carrying an untracked outsider
	// recipient so the first completed scan rejects it.
	chatMsgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: chatSource.ID, ConversationID: chatConv, SourceMessageID: "recip-fix-1",
			MessageType: "signal", SenderID: sql.NullInt64{Int64: alexP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-2 * time.Hour), Valid: true},
		},
		BodyText:   sql.NullString{String: "I'll send the corrected checklist tonight.", Valid: true},
		Recipients: []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{outsiderP}}},
	})
	require.NoError(t, err)

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: id, Limit: 1})
		require.NoError(t, err)
	}
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, initial)

	// Recipient-only correction (outsider -> owner) must restart Alex's backfill
	// without touching unrelated Bob.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE message_recipients SET participant_id = ? WHERE message_id = ?`), ownerP, chatMsgID)
	require.NoError(t, err)
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "recipient correction on Alex's message must not restart Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "recipient correction on Alex's message must restart Alex's backfill")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	discovered, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, chatMsgID, discovered[0].AnchorMessageID)

	// Ingesting a fresh message with recipients must NOT reset Alex's completed
	// backfill cursor (backfill_message_id stays -1; it advances via journal).
	_, err = st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: chatSource.ID, ConversationID: chatConv, SourceMessageID: "recip-fix-2",
			MessageType: "signal", SenderID: sql.NullInt64{Int64: alexP, Valid: true},
			SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true},
		},
		BodyText:   sql.NullString{String: "Thanks!", Valid: true},
		Recipients: []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{ownerP}}},
	})
	require.NoError(t, err)
	var backfillAfterInsert int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT backfill_message_id FROM person_commitment_frontiers WHERE person_id = ?`), alex.ID).Scan(&backfillAfterInsert))
	assert.Equal(t, int64(-1), backfillAfterInsert, "ordinary new message insert with recipients must not reset completed backfill")
}

func TestPersonCommitmentSplitOwnerOutRestartsUndiscoveredScan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	ownerPerson, _, err := st.CreatePersonFromParticipant(ownerP)
	require.NoError(t, err)
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = st.SetPersonTrackingContext(ctx, id, true)
		require.NoError(t, err)
	}

	chatSource, err := st.GetOrCreateSource("signal", "+15550106")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "dm-split-owner", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(chatConv, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(chatConv, alexP, "member"))
	// Roster-only direct-chat message (no message_recipients row).
	chatMsgID := seedDirectChatMessage(t, f, chatSource.ID, chatConv, "split-owner-1", alexP, "I'll send the roster-only contract tonight.", now.Add(-2*time.Hour))

	// Merge Owner into tracked Alex BEFORE initial commitment sweep runs.
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: alex.ID, AbsorbedID: ownerPerson.ID,
		ExpectedSurvivorRevision: alex.Revision, ExpectedAbsorbedRevision: ownerPerson.Revision,
		IdempotencyKey: "merge-owner-into-alex-undiscovered", Actor: "test",
	})
	require.NoError(t, err)

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: id, Limit: 1})
		require.NoError(t, err)
	}
	whileMerged, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, whileMerged, "promises must be skipped while Alex is merged with owner")

	// Split Owner back out of Alex even though zero commitments exist yet:
	// Alex's frontier must reset without touching unrelated Bob.
	_, err = st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         []int64{ownerP},
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "split-owner-out-of-alex-undiscovered", Actor: "test",
	})
	require.NoError(t, err)

	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "splitting owner out of Alex must not restart unrelated Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "splitting owner out of Alex must restart Alex's backfill")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	afterSplit, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, afterSplit, 1)
	assert.Equal(t, chatMsgID, afterSplit[0].AnchorMessageID)
	assert.Equal(t, peoplesweep.CommitmentOwedTo, afterSplit[0].Direction)
}

func TestPersonCommitmentsPreserveIDAcrossPersonAndDuplicateMerges(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	_ = f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	aliceP := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	alice, _, err := st.CreatePersonFromParticipant(aliceP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	body := "I'll send the updated schedule tonight."
	sentAt := now.Add(-2 * time.Hour)
	bobMsgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "preserve-id-1", From: storetest.OwnerAddress, To: []string{"bob@example.test"},
		Subject: "Schedule", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(bobMsgID, []int64{sentLabels["SENT"]}))
	sum := sha256.Sum256([]byte(body))
	var origID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		bob.ID, peoplesweep.CommitmentTargetKey(bobMsgID, peoplesweep.CommitmentOwedBy), bobMsgID,
		peoplesweep.CommitmentOwedBy, body, 0, utf8.RuneCountInString(body),
		"Send schedule", sentAt, readArchivedAt(t, st, bobMsgID), hex.EncodeToString(sum[:])).Scan(&origID))

	// Mark done before merging Bob into Alice, then reopen using the original ID.
	_, err = st.DecidePersonCommitmentContext(ctx, origID, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: alice.ID, AbsorbedID: bob.ID,
		ExpectedSurvivorRevision: alice.Revision, ExpectedAbsorbedRevision: bob.Revision,
		IdempotencyKey: "merge-preserve-id", Actor: "test",
	})
	require.NoError(t, err)

	reopened, err := st.DecidePersonCommitmentContext(ctx, origID, store.LoopStateOpen, nil, now)
	require.NoError(t, err, "reopening original commitment ID after person merge must not 404")
	assert.Equal(t, origID, reopened.ID)
	assert.Equal(t, alice.ID, reopened.PersonID)
	assert.Equal(t, store.LoopStateOpen, reopened.State)

	// Mark done again, then duplicate-merge bobMsgID into a surviving copy and
	// reopen using the same original ID.
	_, err = st.DecidePersonCommitmentContext(ctx, origID, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	survMsgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "preserve-id-surv", From: storetest.OwnerAddress, To: []string{"bob@example.test"},
		Subject: "Schedule", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(survMsgID, []int64{sentLabels["SENT"]}))
	_, err = st.MergeDuplicates(ctx, survMsgID, []int64{bobMsgID}, "dedup-preserve-id")
	require.NoError(t, err)

	reopenedAfterDedup, err := st.DecidePersonCommitmentContext(ctx, origID, store.LoopStateOpen, nil, now)
	require.NoError(t, err, "reopening original commitment ID after duplicate merge must not 404")
	assert.Equal(t, origID, reopenedAfterDedup.ID)
	assert.Equal(t, survMsgID, reopenedAfterDedup.AnchorMessageID)
	assert.Equal(t, store.LoopStateOpen, reopenedAfterDedup.State)
}

func TestPersonCommitmentCrossSourceMergeDraftSurvivorPreservesSentOrigin(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)

	imapSource, err := st.GetOrCreateSource("imap", "imap-draft-surv@example.com")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(imapSource.ID, storetest.OwnerAddress, "account_email"))
	imapConvID, err := st.EnsureConversationWithType(imapSource.ID, "imap-draft-conv", "email_thread", "Draft Survivor")
	require.NoError(t, err)
	imapDraftLabels, err := st.EnsureLabelsBatch(ctx, imapSource.ID, map[string]store.LabelInfo{
		"Drafts": {Name: "Drafts", Type: "system"},
	})
	require.NoError(t, err)

	body := "I'll send the final contract tomorrow."
	sentAt := now.Add(-2 * time.Hour)
	survivorIMAPID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: imapSource.ID, ConversationID: imapConvID, SourceMessageID: "imap-draft-surv-1",
			MessageType: "email", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			Subject: sql.NullString{String: "Draft Survivor", Valid: true},
			SentAt:  sql.NullTime{Time: sentAt, Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerP}},
			{Type: "to", ParticipantIDs: []int64{alexP}},
		},
	})
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageLabels(survivorIMAPID, []int64{imapDraftLabels["Drafts"]}))

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	dupGmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "gmail-sent-dup", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Draft Survivor", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(dupGmailID, []int64{sentLabels["SENT"]}))
	sum := sha256.Sum256([]byte(body))
	var cid int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		alex.ID, peoplesweep.CommitmentTargetKey(dupGmailID, peoplesweep.CommitmentOwedBy), dupGmailID,
		peoplesweep.CommitmentOwedBy, body, 0, utf8.RuneCountInString(body),
		"Send final contract", sentAt, readArchivedAt(t, st, dupGmailID), hex.EncodeToString(sum[:])).Scan(&cid))

	// Merge Gmail SENT copy into IMAP survivor carrying a Drafts label:
	// preserveCommitmentSentOriginTx must still write imap_content_origin="sent"
	// so loopLiveMessageSQL/sentConfirmedSQL overrides the draft marker.
	_, err = st.MergeDuplicates(ctx, survivorIMAPID, []int64{dupGmailID}, "cross-source-draft-survivor")
	require.NoError(t, err)

	listed, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, 0, 10)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, cid, listed[0].ID)
	assert.Equal(t, survivorIMAPID, listed[0].AnchorMessageID)

	decided, err := st.DecidePersonCommitmentContext(ctx, cid, store.LoopStateDone, nil, now)
	require.NoError(t, err)
	assert.Equal(t, store.LoopStateDone, decided.State)
}

func TestPersonCommitmentEmailTrailingQuotedHistoryTrimmedBeforeMaxBytes(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	_ = f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	reply := "I'll send the revised quote by 2026-04-25."
	quotedTail := "\n\nOn Mon, Apr 20, 2026 at 10:00 AM Alex <alex@example.test> wrote:\n" +
		strings.Repeat("> Previous thread line with quoted text.\n", 4)
	body := reply + quotedTail

	msgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "long-quoted-tail", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Re: Quote", Body: body, SentAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(msgID, []int64{sentLabels["SENT"]}))

	cfg, profile := commitmentSweepConfig(t)
	cfg.Commitments.MaxBytes = 128
	require.NoError(t, cfg.Validate())
	replyBytes, err := peoplesweep.CommitmentSourceBytes(reply)
	require.NoError(t, err)
	bodyBytes, err := peoplesweep.CommitmentSourceBytes(body)
	require.NoError(t, err)
	require.LessOrEqual(t, replyBytes, cfg.Commitments.MaxBytes)
	require.Greater(t, bodyBytes, cfg.Commitments.MaxBytes)
	grantBothConsents(t, st, profile)
	window, err := st.LoadPersonCommitmentWindow(ctx, alex.ID, profile, cfg.Commitments, now)
	require.NoError(t, err)
	require.Len(t, window.Sources, 1, "short reply with large trailing quoted history must not be skipped as oversized")
	assert.Equal(t, msgID, window.Sources[0].MessageID)
	assert.Equal(t, reply, window.Sources[0].Text)
	assert.Equal(t, int64(0), window.Sources[0].Start)

	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			require.Len(t, w.Sources, 1)
			src := w.Sources[0]
			b, err := json.Marshal(map[string]any{"promises": []map[string]any{{
				"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
				"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
				"summary": "Send revised quote", "due_on": "2026-04-25", "due_phrase": "2026-04-25",
			}}})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)

	listed, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, msgID, listed[0].AnchorMessageID)
	assert.Equal(t, personfacts.StatusFresh, listed[0].Freshness)
	assert.Equal(t, reply, listed[0].Quote)
}

func TestPersonCommitmentPreSweepCrossSourceMergePreservesSentOrigin(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	imapSource, err := st.GetOrCreateSource("imap", "imap-presweep@example.com")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(imapSource.ID, storetest.OwnerAddress, "account_email"))
	imapConvID, err := st.EnsureConversationWithType(imapSource.ID, "imap-presweep-conv", "email_thread", "Pre-Sweep Merge")
	require.NoError(t, err)

	body := "I'll send the signed contract tomorrow."
	sentAt := now.Add(-2 * time.Hour)
	survivorIMAPID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: imapSource.ID, ConversationID: imapConvID, SourceMessageID: "imap-presweep-1",
			MessageType: "email", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			Subject: sql.NullString{String: "Pre-Sweep Merge", Valid: true},
			SentAt:  sql.NullTime{Time: sentAt, Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerP}},
			{Type: "to", ParticipantIDs: []int64{alexP}},
		},
	})
	require.NoError(t, err)

	// Losing copy is in a different IMAP source carrying retained imap_content_origin="sent",
	// merged BEFORE any commitment sweep has run.
	imapSentSource, err := st.GetOrCreateSource("imap", "imap-presweep-sent@example.com")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(imapSentSource.ID, storetest.OwnerAddress, "account_email"))
	imapSentConvID, err := st.EnsureConversationWithType(imapSentSource.ID, "imap-presweep-sent-conv", "email_thread", "Pre-Sweep Merge")
	require.NoError(t, err)
	losingSentID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: imapSentSource.ID, ConversationID: imapSentConvID, SourceMessageID: "imap-presweep-sent-1",
			MessageType: "email", SenderID: sql.NullInt64{Int64: ownerP, Valid: true},
			Subject: sql.NullString{String: "Pre-Sweep Merge", Valid: true},
			SentAt:  sql.NullTime{Time: sentAt, Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerP}},
			{Type: "to", ParticipantIDs: []int64{alexP}},
		},
	})
	require.NoError(t, err)
	require.NoError(t, st.SetMessageMetadata(losingSentID, sql.NullString{String: `{"imap_content_origin":"sent"}`, Valid: true}))

	_, err = st.MergeDuplicates(ctx, survivorIMAPID, []int64{losingSentID}, "pre-sweep-sent-origin")
	require.NoError(t, err)

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	window, err := st.LoadPersonCommitmentWindow(ctx, alex.ID, profile, cfg.Commitments, now)
	require.NoError(t, err)
	require.Len(t, window.Sources, 1, "survivor must retain verified Sent origin from pre-sweep duplicate merge")
	assert.Equal(t, survivorIMAPID, window.Sources[0].MessageID)
	assert.Equal(t, peoplesweep.CommitmentOwedBy, window.Sources[0].Direction)
}

func TestPersonCommitmentDirectChatSourceFromMeWithoutSender(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	// Importer such as iMessage without --me: source_is_from_me=true, NULL sender_id,
	// and roster containing only the counterparty.
	chatSource, err := st.GetOrCreateSource("apple_messages", "local-imessage")
	require.NoError(t, err)
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "imessage-dm-alex", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(chatConv, alexP, "member"))

	body := "I'll text you the flight details tonight."
	msgID, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: chatSource.ID, ConversationID: chatConv, SourceMessageID: "imsg-from-me-1",
			MessageType: "apple_messages", IsFromMe: true,
			SentAt: sql.NullTime{Time: now.Add(-2 * time.Hour), Valid: true},
		},
		BodyText: sql.NullString{String: body, Valid: true},
	})
	require.NoError(t, err)

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	window, err := st.LoadPersonCommitmentWindow(ctx, alex.ID, profile, cfg.Commitments, now)
	require.NoError(t, err)
	require.Len(t, window.Sources, 1, "direct-chat source_is_from_me message without SenderID must be discoverable")
	assert.Equal(t, msgID, window.Sources[0].MessageID)
	assert.Equal(t, peoplesweep.CommitmentOwedBy, window.Sources[0].Direction)

	// Adding an outsider to the direct-chat roster must still reject the message.
	outsiderP := f.EnsureParticipant("outsider@example.test", "Outsider", "example.test")
	require.NoError(t, st.EnsureConversationParticipant(chatConv, outsiderP, "member"))
	windowWithOutsider, err := st.LoadPersonCommitmentWindow(ctx, alex.ID, profile, cfg.Commitments, now)
	require.NoError(t, err)
	assert.Empty(t, windowWithOutsider.Sources)
}

func TestPersonCommitmentMergeParticipantsAbsorbingOwnerRestartsAliasContacts(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	// Bound alias participant has no primary email (e.g. phone/chat handle) and
	// shares a person profile with an unconfirmed email alias.
	aliasP, err := st.EnsureParticipantByIdentifier("phone", "+15550199", "Owner Phone")
	require.NoError(t, err)
	emailAliasP := f.EnsureParticipant("owner-merge-alias@example.test", "Owner Alias", "example.test")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")

	// Existing person holds only the unconfirmed aliases; confirmed ownerP is unbound.
	_, _, err = st.CreatePersonFromParticipant(aliasP)
	require.NoError(t, err)
	_, err = st.LinkParticipants(aliasP, emailAliasP)
	require.NoError(t, err)
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = st.SetPersonTrackingContext(ctx, id, true)
		require.NoError(t, err)
	}

	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	aliasEmailID := f.PersistEmail(storetest.EmailSpec{
		Thread: "merge-part-alias-1", From: "owner-merge-alias@example.test", To: []string{"alex@example.test"},
		Subject: "Alias merge promise", Body: "I'll send the merged alias report tonight.", SentAt: now.Add(-2 * time.Hour),
	})
	require.NoError(t, st.ReplaceMessageLabels(aliasEmailID, []int64{sentLabels["SENT"]}))

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: id, Limit: 1})
		require.NoError(t, err)
	}
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, initial)

	// Merge confirmed ownerP INTO bound aliasP: aliasP inherits the owner email
	// identifier and must restart Alex's backfill without touching Bob.
	require.NoError(t, st.MergeParticipantsContext(ctx, ownerP, aliasP))
	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "merging owner participant into alias must not restart unrelated Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "merging owner participant into alias must restart Alex's backfill")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	discovered, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, aliasEmailID, discovered[0].AnchorMessageID)
	assert.Equal(t, peoplesweep.CommitmentOwedBy, discovered[0].Direction)
}

func TestPersonCommitmentSameSourceDraftMergeWithSentRestartsScan(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	_ = f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = st.SetPersonTrackingContext(ctx, id, true)
		require.NoError(t, err)
	}

	labels := f.EnsureLabels(map[string]string{"DRAFT": "DRAFT", "SENT": "SENT"}, "system")
	body := "I'll send the launch checklist by Friday."
	sentAt := now.Add(-2 * time.Hour)
	draftID := f.PersistEmail(storetest.EmailSpec{
		Thread: "draft-to-sent", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Checklist", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(draftID, []int64{labels["DRAFT"]}))

	cfg, profile := commitmentSweepConfig(t)
	grantBothConsents(t, st, profile)
	runner := &scriptedCommitmentRunner{
		t: t,
		responder: func(w scriptedCommitmentWindow) jsontext.Value {
			promises := make([]map[string]any, 0, len(w.Sources))
			for _, src := range w.Sources {
				promises = append(promises, map[string]any{
					"source_id": src.ID, "direction": src.Direction, "quote": src.Text,
					"start": src.Start, "end": src.Start + int64(utf8.RuneCountInString(src.Text)),
					"summary": "Promise " + src.ID, "due_on": nil, "due_phrase": nil,
				})
			}
			b, err := json.Marshal(map[string]any{"promises": promises})
			require.NoError(t, err)
			return b
		},
	}
	worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
	for _, id := range []int64{alex.ID, bob.ID} {
		_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: id, Limit: 1})
		require.NoError(t, err)
	}
	initial, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	assert.Empty(t, initial, "draft message must be skipped before Sent copy is merged")

	// A newly archived same-source Sent copy is merged into the existing draft
	// survivor BEFORE the next commitment sweep runs.
	sentDupID := f.PersistEmail(storetest.EmailSpec{
		Thread: "draft-to-sent", From: storetest.OwnerAddress, To: []string{"alex@example.test"},
		Subject: "Checklist", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(sentDupID, []int64{labels["SENT"]}))
	_, err = st.MergeDuplicates(ctx, draftID, []int64{sentDupID}, "same-source-draft-sent")
	require.NoError(t, err)

	bobDue, err := st.PersonCommitmentsDue(ctx, bob.ID, now.Add(48*time.Hour), cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.False(t, bobDue, "merging Alex's draft with Sent copy must not restart Bob")
	alexDue, err := st.PersonCommitmentsDue(ctx, alex.ID, now, cfg.Commitments.MinInterval, cfg.Commitments.Window, cfg.Commitments.MaxBytes, profile.SourceSince+"|"+profile.SourceUntil)
	require.NoError(t, err)
	assert.True(t, alexDue, "merging Alex's draft with Sent copy must restart Alex's commitment scan")

	_, err = worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: alex.ID, Limit: 1})
	require.NoError(t, err)
	discovered, err := st.ListPersonCommitmentsContext(ctx, alex.ID, now, cfg.Commitments.Window, 10)
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, draftID, discovered[0].AnchorMessageID)
	assert.Equal(t, peoplesweep.CommitmentOwedBy, discovered[0].Direction)
}

func TestPersonCommitmentSplitPreservesSharedCcDecisionForBothProfiles(t *testing.T) {
	ctx := t.Context()
	f := storetest.New(t)
	st := f.Store
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	_ = f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
	aliceP := f.EnsureParticipant("alice@example.test", "Alice", "example.test")
	bobP := f.EnsureParticipant("bob@example.test", "Bob", "example.test")
	alice, _, err := st.CreatePersonFromParticipant(aliceP)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobP)
	require.NoError(t, err)

	// Sent email addressed to owner with both Alice and Bob on Cc matches both
	// profiles under discovery eligibility.
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")
	body := "I'll circulate the board slides tomorrow."
	sentAt := now.Add(-2 * time.Hour)
	sharedMsgID := f.PersistEmail(storetest.EmailSpec{
		Thread: "shared-cc-split", From: storetest.OwnerAddress, To: []string{storetest.OwnerAddress},
		Subject: "Board slides", Body: body, SentAt: sentAt,
	})
	require.NoError(t, st.ReplaceMessageLabels(sharedMsgID, []int64{sentLabels["SENT"]}))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, sharedMsgID, "cc", []int64{aliceP, bobP}, []string{"Alice", "Bob"}))

	sum := sha256.Sum256([]byte(body))
	var aliceCID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, promised_at, recorded_at, body_sha256)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
		alice.ID, peoplesweep.CommitmentTargetKey(sharedMsgID, peoplesweep.CommitmentOwedBy), sharedMsgID,
		peoplesweep.CommitmentOwedBy, body, 0, utf8.RuneCountInString(body),
		"Circulate board slides", sentAt, readArchivedAt(t, st, sharedMsgID), hex.EncodeToString(sum[:])).Scan(&aliceCID))
	_, err = st.DecidePersonCommitmentContext(ctx, aliceCID, store.LoopStateDone, nil, now)
	require.NoError(t, err)

	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: alice.ID, AbsorbedID: bob.ID,
		ExpectedSurvivorRevision: alice.Revision, ExpectedAbsorbedRevision: bob.Revision,
		IdempotencyKey: "merge-shared-cc", Actor: "test",
	})
	require.NoError(t, err)

	split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         []int64{bobP},
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "split-shared-cc", Actor: "test",
	})
	require.NoError(t, err)

	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, alice.ID, sharedMsgID), "Alice must retain done decision")
	assert.Equal(t, store.LoopStateDone, commitmentStateInDB(t, st, split.NewPerson.ID, sharedMsgID), "Bob must also retain done decision for shared Cc email")
	bobOpen, err := st.ListPersonCommitmentsContext(ctx, split.NewPerson.ID, now, 0, 10)
	require.NoError(t, err)
	assert.Empty(t, bobOpen, "done decision must remain closed for Bob after split")
}

func TestPersonCommitmentDiscoversWithSingleRequestBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		enrollBrief bool
	}{
		{name: "without_brief", enrollBrief: false},
		{name: "with_brief", enrollBrief: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := storetest.New(t)
			st := f.Store
			now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)

			ownerP := f.EnsureParticipant(storetest.OwnerAddress, "Owner", "example.com")
			alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
			person, _, err := st.CreatePersonFromParticipant(alexP)
			require.NoError(t, err)
			_, err = st.SetPersonTrackingContext(ctx, person.ID, true)
			require.NoError(t, err)
			if tc.enrollBrief {
				_, err = st.SetPersonBriefEnrollmentContext(ctx, person.ID, true, "owner", false)
				require.NoError(t, err)
			}

			chatSource, err := st.GetOrCreateSource("signal", "+15550199")
			require.NoError(t, err)
			require.NoError(t, st.AddAccountIdentity(chatSource.ID, storetest.OwnerAddress, "account_email"))
			convID, err := st.EnsureConversationWithType(chatSource.ID, "dm-alex-budget", "direct_chat", "Alex")
			require.NoError(t, err)
			require.NoError(t, st.EnsureConversationParticipant(convID, ownerP, "member"))
			require.NoError(t, st.EnsureConversationParticipant(convID, alexP, "member"))

			// Seed two messages with ChangeBatchSize = 1 so the archive exceeds a
			// single backstop page; caught-up runs must neither re-extract unchanged
			// history nor start a partial backstop.
			msg1ID := seedDirectChatMessage(t, f, chatSource.ID, convID, "chat-budget-1", alexP, "Checking in on the project timeline.", now.Add(-4*time.Hour))
			msg2Body := "I will send the revised draft tomorrow."
			msg2ID := seedDirectChatMessage(t, f, chatSource.ID, convID, "chat-budget-2", alexP, msg2Body, now.Add(-2*time.Hour))
			require.Greater(t, msg2ID, msg1ID)

			cfg, profile := commitmentSweepConfig(t)
			cfg.Budgets.MaxRequestsPerPerson = 1
			cfg.ChangeBatchSize = 1
			if tc.enrollBrief {
				cfg.Brief.Enabled = new(true)
			}
			require.NoError(t, cfg.Validate())
			grantBothConsents(t, st, profile)

			catalog, err := st.BuildPersonFactCatalogContext(ctx, profile.AllowSensitive)
			require.NoError(t, err)
			require.NotEmpty(t, catalog.Targets, "regression requires configured fact targets")

			runner := &scriptedCommitmentRunner{
				t: t,
				responder: func(window scriptedCommitmentWindow) jsontext.Value {
					items := make([]map[string]any, 0, 1)
					for _, src := range window.Sources {
						if src.Text == msg2Body {
							items = append(items, map[string]any{
								"source_id":  src.ID,
								"direction":  src.Direction,
								"summary":    "Send the revised draft",
								"quote":      src.Text,
								"start":      src.Start,
								"end":        src.Start + int64(utf8.RuneCountInString(src.Text)),
								"due_on":     nil,
								"due_phrase": "tomorrow",
							})
						}
					}
					raw, marshalErr := json.Marshal(map[string]any{"promises": items})
					require.NoError(t, marshalErr)
					return jsontext.Value(raw)
				},
			}
			worker := newCommitmentTestWorker(t, st, cfg, runner, func() time.Time { return now })
			runReq := peoplesweep.RunRequest{Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental, Limit: 1}

			// First two runs finish ordinary fact extraction across both messages
			// under the 1-request budget; optional lanes defer with budget exceeded.
			for i := range 2 {
				res, runErr := worker.Run(ctx, runReq)
				require.NoError(t, runErr)
				require.Equal(t, 1, res.PeopleSucceeded, "extraction pass %d", i+1)
				require.Len(t, res.People, 1)
				assert.Equal(t, peoplesweep.FailureBudget, res.People[0].CommitmentFailureClass)
				if tc.enrollBrief {
					assert.Equal(t, peoplesweep.FailureBudget, res.People[0].BriefFailureClass)
					assert.Zero(t, res.People[0].BriefVersion)
				}
			}
			assert.Equal(t, 2, runner.extractionCalls)
			assert.Zero(t, runner.briefCalls)
			assert.Zero(t, runner.calls)

			var backstopUpperBefore string
			var lastBackstopBefore sql.NullString
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`
				SELECT backstop_upper_key, last_backstop_at
				FROM person_sweep_cursors WHERE person_id = ?`), person.ID).
				Scan(&backstopUpperBefore, &lastBackstopBefore))
			assert.Empty(t, backstopUpperBefore)

			if tc.enrollBrief {
				// With fact cursors caught up, the next scheduled run spends the
				// single request on the brief without re-extracting unchanged facts;
				// promises defer once more until the following run.
				now = now.Add(10 * time.Minute)
				briefRes, briefErr := worker.Run(ctx, runReq)
				require.NoError(t, briefErr)
				require.Equal(t, 1, briefRes.PeopleSucceeded)
				require.Len(t, briefRes.People, 1)
				assert.Equal(t, 1, briefRes.People[0].BriefVersion)
				assert.Empty(t, briefRes.People[0].BriefFailureClass)
				assert.Equal(t, peoplesweep.FailureBudget, briefRes.People[0].CommitmentFailureClass)
				assert.Equal(t, 2, runner.extractionCalls, "caught-up brief pass must not re-extract unchanged history")
				assert.Equal(t, 1, runner.briefCalls)
				assert.Zero(t, runner.calls)
			}

			// Next sweep has caught-up fact cursors (and current brief when enrolled)
			// and must spend the single request on promise discovery.
			now = now.Add(10 * time.Minute)
			res, err := worker.Run(ctx, runReq)
			require.NoError(t, err)
			require.Equal(t, 1, res.PeopleSucceeded)
			require.Len(t, res.People, 1)
			assert.Empty(t, res.People[0].CommitmentFailureClass)
			assert.Equal(t, 2, runner.extractionCalls, "caught-up sweep must not re-extract unchanged history")
			if tc.enrollBrief {
				assert.Equal(t, 1, runner.briefCalls)
			} else {
				assert.Zero(t, runner.briefCalls)
			}
			assert.Equal(t, 1, runner.calls, "commitment discovery must run within the 1-request budget")

			var backstopUpperAfter string
			var lastBackstopAfter sql.NullString
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`
				SELECT backstop_upper_key, last_backstop_at
				FROM person_sweep_cursors WHERE person_id = ?`), person.ID).
				Scan(&backstopUpperAfter, &lastBackstopAfter))
			assert.Empty(t, backstopUpperAfter, "caught-up pass must not start a backstop")
			assert.Equal(t, lastBackstopBefore, lastBackstopAfter, "caught-up pass must not shift last_backstop_at")

			discovered, err := st.ListPersonCommitmentsContext(ctx, person.ID, now, 0, 10)
			require.NoError(t, err)
			require.Len(t, discovered, 1)
			assert.Equal(t, msg2ID, discovered[0].AnchorMessageID)
			assert.Equal(t, peoplesweep.CommitmentOwedTo, discovered[0].Direction)

			// Follow-up sweep must be completely idle.
			idle, err := worker.Run(ctx, runReq)
			require.NoError(t, err)
			assert.Zero(t, idle.PeopleAttempted)
			assert.Equal(t, 2, runner.extractionCalls)
			if tc.enrollBrief {
				assert.Equal(t, 1, runner.briefCalls)
			} else {
				assert.Zero(t, runner.briefCalls)
			}
			assert.Equal(t, 1, runner.calls)
		})
	}
}
