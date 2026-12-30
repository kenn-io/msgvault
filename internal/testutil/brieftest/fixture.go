package brieftest

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type Chat struct {
	Store          *store.Store
	SourceID       int64
	ConversationID int64
	AliceID        int64
	BobID          int64
	AlicePersonID  int64
	BobPersonID    int64
}

func NewChat(t *testing.T, st *store.Store) Chat {
	t.Helper()
	source, err := st.GetOrCreateSource("slack", "person-sweep-journal")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "person-sweep-chat", "direct_chat", "Synthetic chat")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), source.ID, "person-sweep-chat", conversationpolicy.Full))
	aliceID, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(t, err)
	bobID, err := st.EnsureParticipant("bob@example.test", "Bob", "example.test")
	require.NoError(t, err)
	alice, _, err := st.CreatePersonFromParticipant(aliceID)
	require.NoError(t, err)
	bob, _, err := st.CreatePersonFromParticipant(bobID)
	require.NoError(t, err)
	return Chat{
		Store: st, SourceID: source.ID, ConversationID: conversationID,
		AliceID: aliceID, BobID: bobID,
		AlicePersonID: alice.ID, BobPersonID: bob.ID,
	}
}

func (f Chat) InsertMessage(
	t *testing.T, sourceMessageID, messageType string, senderID int64, sentAt time.Time,
) int64 {
	t.Helper()
	messageID, err := f.Store.UpsertMessage(&store.Message{
		SourceID: f.SourceID, SourceMessageID: sourceMessageID,
		ConversationID: f.ConversationID, MessageType: messageType,
		SenderID: sql.NullInt64{Int64: senderID, Valid: true},
		SentAt:   sql.NullTime{Time: sentAt, Valid: true},
		Subject:  sql.NullString{String: "Synthetic subject", Valid: true},
	})
	require.NoError(t, err)
	return messageID
}

func (f Chat) AddBody(t *testing.T, id int64, body string) {
	t.Helper()
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`), id, body)
	require.NoError(t, err)
}

type Fixture struct {
	Journal Chat
	Config  peoplesweep.Config
	Runner  *Runner
	Worker  peoplesweep.Worker
	Now     time.Time
}

func RunIDs(prefix string) func() string {
	sequence := 0
	return func() string { sequence++; return fmt.Sprintf("%s-%d", prefix, sequence) }
}

func New(t *testing.T, suffix string) Fixture {
	t.Helper()
	requirements := require.New(t)
	f := NewChat(t, testutil.NewTestStore(t))
	_, err := f.Store.SetPersonTrackingContext(t.Context(), f.AlicePersonID, true)
	requirements.NoError(err)
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	first := f.InsertMessage(t, "brief-e2e-1-"+suffix, "chat", f.AliceID,
		time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC))
	f.AddBody(t, first, "I finally finished the move last weekend")
	second := f.InsertMessage(t, "brief-e2e-2-"+suffix, "chat", f.AliceID,
		time.Date(2026, 8, 22, 12, 0, 0, 0, time.UTC))
	f.AddBody(t, second, "I start the new role in September")
	_, err = f.Store.SetPersonBriefEnrollmentContext(
		t.Context(), f.AlicePersonID, true, "test-owner", false)
	requirements.NoError(err)

	config := peoplesweep.Config{Enabled: true,
		Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol: peoplesweep.ProtocolOpenAIChat, Endpoint: "https://api.example.test/v1",
			Model: "gpt-test", Auth: peoplesweep.AuthBearer,
			Credential: peoplesweep.CredentialEnv, CredentialEnv: "TEST_KEY",
			OutputMode:          peoplesweep.OutputModeNativeJSONSchema,
			TokenLimitParameter: "max_completion_tokens",
			RetentionPosture:    "zero_retention", TrainingPosture: "no_training",
			AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
			SourceSince:    "2025-01-01", AllowSensitive: true, RequestTimeout: time.Second,
		}}}
	config.ApplyDefaults()
	requirements.NoError(config.Validate())
	profile, err := config.Profile()
	requirements.NoError(err)
	_, err = f.Store.EnsurePersonInferenceProfile(t.Context(), profile)
	requirements.NoError(err)
	_, _, err = f.Store.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test-owner")
	requirements.NoError(err)

	runner := &Runner{T: t}
	ids := []string{"run-" + suffix, "attempt-" + suffix}
	worker := peoplesweep.Worker{Config: config, Store: sweep.New(f.Store.Core()), Source: f.Store,
		Context: peoplesweep.NewContextRetriever(f.Store), Sink: f.Store, Runner: runner,
		Catalog: f.Store, Brief: f.Store, Archive: f.Store,
		Clock: func() time.Time { return now },
		NewID: func() string {
			id := ids[0]
			if len(ids) > 1 {
				ids = ids[1:]
			}
			return id
		}, WorkerID: "worker-" + suffix}
	return Fixture{Journal: f, Config: config, Runner: runner,
		Worker: worker, Now: now}
}

const DMARCPass = "mx.example.test; dmarc=pass header.from=example.test"

func Mailbox(t *testing.T, st *store.Store, name string) *storetest.Fixture {
	t.Helper()
	source, err := st.GetOrCreateSource("gmail", name)
	require.NoError(t, err)
	return &storetest.Fixture{T: t, Store: st, Source: source}
}

func PersistEmail(mail *storetest.Fixture, from, body, results string, at time.Time) int64 {
	mail.T.Helper()
	message := email.NewMessage().From(from).To(storetest.OwnerAddress).Body(body).CRLF()
	if results != "" {
		message.Header("Authentication-Results", results)
	}
	return mail.PersistEmail(storetest.EmailSpec{
		From: from, To: []string{storetest.OwnerAddress}, Body: body,
		SentAt: at, Raw: string(message.Bytes()),
	})
}

func NewVerifiedEmail(t *testing.T) (Fixture, *storetest.Fixture) {
	t.Helper()
	f := New(t, "verified-email")
	mail := Mailbox(t, f.Journal.Store, "pinned")
	f.Worker.SenderAuthPins = map[int64][]string{mail.Source.ID: {"mx.example.test"}}
	f.Worker.NewID = RunIDs("email")
	return f, mail
}

// SingleEmail limits the packet to one item so the runner cites the newest email.
func SingleEmail(t *testing.T) (Fixture, *storetest.Fixture) {
	t.Helper()
	f, mail := NewVerifiedEmail(t)
	f.Worker.Config.Brief.VerifiedEmail = true
	f.Worker.Config.Brief.MaxItems, f.Worker.Config.Brief.OverlapItems = 1, 1
	return f, mail
}

func RunEvent(t *testing.T, f Fixture, mode peoplesweep.BriefMode) peoplesweep.RunResult {
	t.Helper()
	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental,
		PersonID: f.Journal.AlicePersonID, Limit: 1, Brief: mode,
	})
	require.NoError(t, err)
	return result
}
