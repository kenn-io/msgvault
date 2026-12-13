package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestLoopsCommitmentsAPIAndDecisions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()

	f := storetest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	alexP := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(alexP)
	require.NoError(err)
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(err)
	sentLabels := f.EnsureLabels(map[string]string{"SENT": "SENT"}, "system")

	seedCommitment := func(thread, body string, ago time.Duration, due string) (int64, int64) {
		msgID := f.PersistEmail(storetest.EmailSpec{
			Thread: thread, From: storetest.OwnerAddress, To: []string{"alex@example.test"},
			Subject: thread, Body: body, SentAt: now.Add(-ago),
		})
		require.NoError(f.Store.ReplaceMessageLabels(msgID, []int64{sentLabels["SENT"]}))
		var archivedAt time.Time
		require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT archived_at FROM messages WHERE id = ?`), msgID).Scan(&archivedAt))
		digest := sha256.Sum256([]byte(body))
		var cid int64
		require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
			person.ID, peoplesweep.CommitmentTargetKey(msgID, peoplesweep.CommitmentOwedBy), msgID, peoplesweep.CommitmentOwedBy,
			body, 0, len(body), "Send "+thread, due,
			now.Add(-ago), archivedAt.UTC(), hex.EncodeToString(digest[:])).Scan(&cid))
		return msgID, cid
	}

	body1 := "I'll send the contract by yesterday."
	overdue := now.Add(-24 * time.Hour).Format(time.DateOnly)
	msg1, cid1 := seedCommitment("contract", body1, 48*time.Hour, overdue)
	_, _ = seedCommitment("notes", "I'll send the notes tomorrow.", 24*time.Hour, now.Add(24*time.Hour).Format(time.DateOnly))

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	server := NewServerWithOptions(ServerOptions{Config: cfg, Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
	l := &loopFixture{f: f, router: server.Router()}

	// Limit 1 sets commitments_truncated independently of reply-loop truncated.
	paged := l.list(t, fmt.Sprintf("?person_id=%d&limit=1", person.ID))
	require.Len(paged.Commitments, 1)
	assert.False(paged.Truncated)
	assert.True(paged.CommitmentsTruncated)
	c := paged.Commitments[0]
	assert.Equal(fmt.Sprintf("c%d", cid1), c.ID)
	assert.Equal("owed_by", c.Direction)
	assert.Equal("fresh", c.Freshness)
	assert.Equal("open", c.State)
	assert.True(c.Overdue)
	assert.Equal(msg1, c.Promise.MessageID)
	assert.Equal(body1, c.Promise.Text)

	// Mark done via decision route -> disappears from list; reopen by ID restores it.
	w := l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/commitments/c%d/decision", cid1), `{"state":"done"}`)
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var decision CommitmentDecisionResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &decision))
	assert.Equal("done", decision.State)
	assert.Len(l.list(t, fmt.Sprintf("?person_id=%d", person.ID)).Commitments, 1)

	w = l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/commitments/c%d/decision", cid1), `{"state":"open"}`)
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	assert.Len(l.list(t, fmt.Sprintf("?person_id=%d", person.ID)).Commitments, 2)

	// Invalid ID, past snooze, and unknown commitment return 400/404.
	assert.Equal(http.StatusBadRequest, l.do(t, http.MethodPost, "/api/v1/loops/commitments/12/decision", `{"state":"done"}`).Code)
	assert.Equal(http.StatusBadRequest, l.do(t, http.MethodPost, fmt.Sprintf("/api/v1/loops/commitments/c%d/decision", cid1),
		fmt.Sprintf(`{"state":"snoozed","until":%q}`, now.Add(-time.Hour).Format(time.RFC3339))).Code)
	assert.Equal(http.StatusNotFound, l.do(t, http.MethodPost, "/api/v1/loops/commitments/c999999/decision", `{"state":"done"}`).Code)

	// Nondefault commitments.window controls both freshness labels and fresh-first ordering.
	msgOld, _ := seedCommitment("old-45d", "I'll send the 45-day-old summary.", 45*24*time.Hour, overdue)
	cfgShort := config.NewDefaultConfig()
	cfgShort.Data.DataDir = t.TempDir()
	cfgShort.People.Sweep.Commitments.Window = 30 * 24 * time.Hour
	shortServer := NewServerWithOptions(ServerOptions{Config: cfgShort, Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
	shortList := (&loopFixture{f: f, router: shortServer.Router()}).list(t, fmt.Sprintf("?person_id=%d", person.ID))
	require.Len(shortList.Commitments, 3)
	assert.Equal(msgOld, shortList.Commitments[2].Promise.MessageID, "45-day promise must sort after fresh promises under a 30-day window")
	assert.Equal("stale", shortList.Commitments[2].Freshness)

	msg120d, _ := seedCommitment("old-120d", "I'll send the 120-day-old summary.", 120*24*time.Hour, overdue)
	cfgLong := config.NewDefaultConfig()
	cfgLong.Data.DataDir = t.TempDir()
	cfgLong.People.Sweep.Commitments.Window = 180 * 24 * time.Hour
	longServer := NewServerWithOptions(ServerOptions{Config: cfgLong, Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
	longList := (&loopFixture{f: f, router: longServer.Router()}).list(t, fmt.Sprintf("?person_id=%d", person.ID))
	var found120d *LoopCommitment
	for i := range longList.Commitments {
		if longList.Commitments[i].Promise.MessageID == msg120d {
			found120d = &longList.Commitments[i]
		}
	}
	require.NotNil(found120d)
	assert.Equal("fresh", found120d.Freshness, "120-day promise must remain fresh under a 180-day window")
}

func TestPeopleInferenceKeyReplacementRevokesCommitmentConsent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()

	f := storetest.New(t)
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
			SourceSince:         "2026-01-01",
			AllowSensitive:      true,
			RequestTimeout:      time.Second,
		}},
		Commitments: peoplesweep.CommitmentConfig{Enabled: true},
	}
	cfg.ApplyDefaults()
	profile, err := cfg.Profile()
	require.NoError(err)
	_, err = f.Store.EnsurePersonInferenceProfile(ctx, profile)
	require.NoError(err)
	_, _, err = f.Store.GrantPersonInferenceConsent(ctx, profile.Fingerprint, "owner")
	require.NoError(err)
	_, _, err = f.Store.GrantPersonCommitmentConsent(ctx, profile.Fingerprint, "owner")
	require.NoError(err)

	target := peopleInferenceKeyTarget{fingerprints: []string{profile.Fingerprint}, store: f.Store}
	require.NoError(target.revokeAuthority(ctx))
	infActive, err := f.Store.HasActivePersonInferenceConsent(ctx, profile.Fingerprint)
	require.NoError(err)
	assert.False(infActive)
	commitActive, err := f.Store.HasActivePersonCommitmentConsent(ctx, profile.Fingerprint)
	require.NoError(err)
	assert.False(commitActive)
}
