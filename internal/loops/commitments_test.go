package loops_test

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCommitmentIDs(t *testing.T) {
	assert := assert.New(t)
	id, err := loops.ParseCommitmentID(loops.FormatCommitmentID(12))
	require.NoError(t, err)
	assert.Equal(int64(12), id)
	for _, value := range []string{"", "12", "c", "c0", "c-1", "c+1", "c01", "x12"} {
		_, err := loops.ParseCommitmentID(value)
		assert.ErrorIs(err, loops.ErrInvalidCommitmentID, value)
	}
}

// promiseModel stands in for the provider. It reports every line that starts
// with "I'll" as a promise, and records which messages it was sent.
type promiseModel struct {
	sent   []int64
	texts  []string
	calls  int
	before func()
	// broken makes any call holding this text return unusable output.
	broken string
}

type sentMessage struct {
	Message string `json:"message"`
	Text    string `json:"text"`
}

func (m *promiseModel) answer(input string) (string, error) {
	m.calls++
	if m.before != nil {
		m.before()
	}
	var packet struct {
		Messages []sentMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(input[strings.Index(input, "\n")+1:]), &packet); err != nil {
		return "", err
	}
	promises := []map[string]any{}
	for _, message := range packet.Messages {
		id, err := strconv.ParseInt(message.Message[1:], 10, 64)
		if err != nil {
			return "", fmt.Errorf("parse message key: %w", err)
		}
		m.sent = append(m.sent, id)
		m.texts = append(m.texts, message.Text)
		for line := range strings.Lines(message.Text) {
			if line = strings.TrimSpace(line); strings.HasPrefix(line, "I'll") {
				promises = append(promises, map[string]any{"message": message.Message, "quote": line, "summary": "Do it", "due_on": nil})
			}
		}
	}
	if m.broken != "" && strings.Contains(input, m.broken) {
		return "", peoplesweep.ErrInvalidStructuredOutput
	}
	out, err := json.Marshal(map[string]any{"promises": promises})
	return string(out), err
}

func (m *promiseModel) PrepareStructured(_ context.Context, r peoplesweep.StructuredRequest) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.NewPreparedStructuredRequest(r, []byte(r.InputText))
}

func (m *promiseModel) BeginStructuredExecution(context.Context, peoplesweep.PreparedStructuredRequest) (peoplesweep.StructuredExecutionSession, error) {
	return promiseSession{model: m}, nil
}

var errNotUsed = errors.New("not used when reading promises")

func (m *promiseModel) PrepareRepair(peoplesweep.StructuredRequest, peoplesweep.ValidationFailure) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.PreparedStructuredRequest{}, errNotUsed
}

func (m *promiseModel) RunPreparedStructured(context.Context, peoplesweep.PreparedStructuredRequest) (peoplesweep.StructuredResponse, error) {
	return peoplesweep.StructuredResponse{}, errNotUsed
}

func (m *promiseModel) RunStructured(context.Context, peoplesweep.StructuredRequest) (peoplesweep.StructuredResponse, error) {
	return peoplesweep.StructuredResponse{}, errNotUsed
}

type promiseSession struct {
	model    *promiseModel
	prepared peoplesweep.PreparedStructuredRequest
}

func (s promiseSession) PrimaryCall(p peoplesweep.PreparedStructuredRequest) (peoplesweep.PreparedStructuredCall, error) {
	s.prepared = p
	return s, nil
}

func (s promiseSession) SemanticValidationFailure(peoplesweep.StructuredResponse) (peoplesweep.ValidationFailure, error) {
	return peoplesweep.ValidationFailure{}, errNotUsed
}

func (s promiseSession) PrepareRepair(peoplesweep.ValidationFailure) (peoplesweep.PreparedStructuredRequest, error) {
	return peoplesweep.PreparedStructuredRequest{}, errNotUsed
}

func (s promiseSession) RepairCall(peoplesweep.PreparedStructuredRequest) (peoplesweep.PreparedStructuredCall, error) {
	return nil, errNotUsed
}

func (s promiseSession) Execute(ctx context.Context, started func(context.Context) error) (peoplesweep.StructuredResponse, error) {
	if err := started(ctx); err != nil {
		return peoplesweep.StructuredResponse{}, err
	}
	output, err := s.model.answer(s.prepared.Request().InputText)
	return peoplesweep.StructuredResponse{Output: jsontext.Value(output), ProviderVersion: "test", ModelVersion: "test"}, err
}

// promisesOnly gives the sweep no fact work, so a run only reads promises.
type promisesOnly struct{ *sweep.Store }

func (promisesOnly) ClaimPersonSweep(context.Context, peoplesweep.ClaimRequest) (*peoplesweep.Lease, error) {
	return nil, nil //nolint:nilnil // The store reports no claimable work this way.
}

type promiseSweep struct {
	t      *testing.T
	f      *storetest.Fixture
	model  *promiseModel
	worker *peoplesweep.Worker
	runs   int
}

func newPromiseSweep(t *testing.T) *promiseSweep {
	t.Helper()
	require := require.New(t)
	f := storetest.New(t)
	cfg := peoplesweep.Config{
		Enabled: true, Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol: peoplesweep.ProtocolOpenAIChat, Endpoint: "https://api.example.test/v1", Model: "test",
			Auth: peoplesweep.AuthBearer, Credential: peoplesweep.CredentialEnv, CredentialEnv: "TEST_KEY",
			OutputMode: peoplesweep.OutputModeNativeJSONSchema, TokenLimitParameter: "max_completion_tokens",
			RetentionPosture: "zero_retention", TrainingPosture: "no_training",
			AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
			SourceSince:    "2026-01-01", AllowSensitive: true, RequestTimeout: time.Minute,
		}},
		Commitments: peoplesweep.CommitmentConfig{Enabled: true},
	}
	cfg.ApplyDefaults()
	profile, err := cfg.Profile()
	require.NoError(err)
	_, err = f.Store.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	_, _, err = f.Store.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "owner")
	require.NoError(err)
	_, _, err = f.Store.GrantPersonCommitmentConsent(t.Context(), profile.Fingerprint, "owner")
	require.NoError(err)
	s := &promiseSweep{t: t, f: f, model: &promiseModel{}}
	s.worker = &peoplesweep.Worker{
		Config: cfg, Store: promisesOnly{sweep.New(f.Store)}, Source: f.Store, Sink: f.Store, Runner: s.model, Catalog: f.Store,
		Context: peoplesweep.NewContextRetriever(f.Store), Commitments: loops.CommitmentReader{Store: f.Store},
		Clock: func() time.Time { return now }, WorkerID: "test",
		NewID: func() string { s.runs++; return "id-" + strconv.Itoa(s.runs) },
	}
	return s
}

func (s *promiseSweep) track(address string) int64 {
	s.t.Helper()
	person, _, err := s.f.Store.CreatePersonFromParticipant(s.f.EnsureParticipant(address, "", "example.test"))
	require.NoError(s.t, err)
	_, err = s.f.Store.SetPersonTrackingContext(s.t.Context(), person.ID, true)
	require.NoError(s.t, err)
	return person.ID
}

// run sweeps once and returns the messages the provider was sent.
func (s *promiseSweep) run() []int64 {
	s.t.Helper()
	s.model.sent, s.model.texts, s.model.calls = nil, nil, 0
	_, err := s.worker.Run(s.t.Context(), peoplesweep.RunRequest{Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental})
	require.NoError(s.t, err)
	return s.model.sent
}

func (s *promiseSweep) email(from string, to []string, body string, sentAt time.Time) int64 {
	s.t.Helper()
	return s.f.PersistEmail(storetest.EmailSpec{Thread: body, From: from, To: to, Subject: "Plans", Body: body, SentAt: sentAt})
}

func (s *promiseSweep) listed(personID int64) []int64 {
	s.t.Helper()
	var ids []int64
	for _, c := range list(s.t, s.f, loops.Options{PersonID: personID}).Commitments {
		ids = append(ids, c.MessageID)
	}
	return ids
}

func TestCommitmentOnlySweepHistory(t *testing.T) {
	s := newPromiseSweep(t)
	s.track(alex)
	s.email(alex, []string{me}, "I'll call tomorrow.", ago(day))
	s.email(alex, []string{me}, "I'll send the draft.", ago(2*day))
	s.worker.Config.Commitments.MaxItems = 1
	s.worker.Config.Budgets.InputCostMicroUSDPerMillionTokens = 1_000_000
	s.worker.Config.Budgets.OutputCostMicroUSDPerMillionTokens = 1_000_000
	result, err := s.worker.Run(t.Context(), peoplesweep.RunRequest{Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental})
	require.NoError(t, err)
	require.Equal(t, 2, result.Usage.Requests)
	require.Positive(t, result.Usage.EstimatedCostMicroUSD)

	profile, err := s.worker.Config.Profile()
	require.NoError(t, err)
	for _, fingerprint := range []string{"", profile.Fingerprint} {
		runs, err := sweep.New(s.f.Store).ListPersonSweepRuns(t.Context(), peoplesweep.RunFilter{
			ProviderFingerprint: fingerprint, Limit: 1,
		})
		require.NoError(t, err)
		require.Len(t, runs, 1)
		assert.Equal(t, result.RunID, runs[0].ID)
		assert.Zero(t, runs[0].Attempts)
		assert.Equal(t, result.Usage, runs[0].Usage)
	}
}

func TestSweepReadsEachMessageOnceAndListsBothDirections(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	mine := s.email(me, []string{alex}, "Hi.\nI'll send the deck tomorrow.\nI'll book the room.", ago(3*day))
	theirs := s.email(alex, []string{me}, "I'll review the draft.", ago(2*day))
	none := s.email(alex, []string{me}, "The office is closed today.", ago(day))

	assert.ElementsMatch([]int64{mine, theirs, none}, s.run())
	assert.Empty(s.run(), "a message with no promise is read once too")

	result := list(t, s.f, loops.Options{PersonID: person})
	require.Len(result.Commitments, 2)
	first := result.Commitments[0]
	assert.Equal(mine, first.MessageID)
	assert.Equal(loops.OwedBy, first.Direction)
	assert.Equal(person, first.Counterparty.PersonID)
	require.Len(first.Promises, 2, "one entry holds every promise in its message")
	assert.Equal("I'll book the room.", first.Promises[1].Quote)
	assert.Equal(theirs, result.Commitments[1].MessageID)
	assert.Equal(loops.OwedTo, result.Commitments[1].Direction)
}

func TestSweepSkipsMailThatReplyLoopsIgnore(t *testing.T) {
	assert := assert.New(t)
	s := newPromiseSweep(t)
	s.track(alex)
	const promise = "I'll send it."
	s.f.PersistEmail(storetest.EmailSpec{Thread: "list", From: alex, To: []string{me}, Body: promise, ListID: "news", SentAt: ago(day)})
	s.f.PersistEmail(storetest.EmailSpec{Thread: "auto", From: alex, To: []string{me}, Body: promise, SentAt: ago(day),
		Raw: "From: " + alex + "\r\nTo: " + me + "\r\nAuto-Submitted: auto-replied\r\n\r\n" + promise})
	s.f.PersistEmail(storetest.EmailSpec{Thread: "group", From: me, To: []string{alex, "sam@example.test"}, Body: promise, SentAt: ago(day)})
	s.f.PersistEmail(storetest.EmailSpec{Thread: "untracked", From: "sam@example.test", To: []string{me}, Body: promise, SentAt: ago(day)})
	s.f.PersistEmail(storetest.EmailSpec{Thread: "old", From: alex, To: []string{me}, Body: promise, SentAt: ago(91 * day)})
	s.f.PersistEmail(storetest.EmailSpec{Thread: "quoted", From: alex, To: []string{me}, SentAt: ago(day),
		Body: "Thanks for that.\n\nOn Mon, Oct 12, 2026 at 9:00 AM Me <" + me + "> wrote:\n> I'll send it."})
	s.run()
	require.Len(t, s.model.texts, 1, "only the reply is sent")
	assert.Contains(s.model.texts[0], "Thanks for that.")
	assert.NotContains(s.model.texts[0], promise, "quoted history stays here")
	assert.Empty(list(t, s.f, loops.Options{}).Commitments)
}

func TestSweepStopsReadingForSomeoneUntrackedDuringIt(t *testing.T) {
	s := newPromiseSweep(t)
	s.worker.Config.Commitments.MaxItems = 1
	people := map[string]int64{alex: s.track(alex), "sam@example.test": s.track("sam@example.test")}
	for address := range people {
		for i := range 2 {
			s.email(address, []string{me}, "I'll do task "+strconv.Itoa(i)+" for "+address, ago(time.Duration(i+1)*day))
		}
	}
	s.model.before = func() {
		s.model.before = nil
		_, err := s.f.Store.SetPersonTrackingContext(t.Context(), people[alex], false)
		require.NoError(t, err)
		_, err = s.f.Store.SetPersonTrackingContext(t.Context(), people["sam@example.test"], false)
		require.NoError(t, err)
	}
	assert.Len(t, s.run(), 1, "nothing is sent after tracking ends")
}

func TestSweepReadsMessagesThatBecomeEligibleLater(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	other := s.email("alex@home.test", []string{me}, "I'll bring the keys.", ago(5*day))
	assert.Empty(s.run(), "nobody tracked sent it yet")

	_, err := s.f.Store.LinkParticipants(s.f.EnsureParticipant(alex, "", "example.test"), s.f.EnsureParticipant("alex@home.test", "", "home.test"))
	require.NoError(err)
	assert.Equal([]int64{other}, s.run())
	assert.Equal([]int64{other}, s.listed(person))
}

func TestChangedTextIsReadAgainAndKeepsItsDecision(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	id := s.email(alex, []string{me}, "I'll call you.", ago(day))
	s.run()
	require.NoError(loops.DecideCommitment(t.Context(), s.f.Store, id, store.LoopStateDone, nil, now))
	assert.Empty(s.listed(person))

	edit := func(body string) {
		_, err := s.f.Store.DB().ExecContext(t.Context(), s.f.Store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), body, id)
		require.NoError(err)
	}
	edit("I'll call you.")
	assert.Empty(s.run(), "the same text is not a change")
	edit("I'll call you on Monday.")
	assert.Equal([]int64{id}, s.run())
	assert.Empty(s.listed(person), "done outlives the edit")
	require.NoError(loops.DecideCommitment(t.Context(), s.f.Store, id, store.LoopStateOpen, nil, now))
	result := list(t, s.f, loops.Options{PersonID: person})
	require.Len(result.Commitments, 1)
	assert.Equal("I'll call you on Monday.", result.Commitments[0].Promises[0].Quote)

	// An edit that lands while the provider is reading must not save the old text.
	edit("I'll call you on Tuesday.")
	s.model.before = func() { s.model.before = nil; edit("I'll call you on Friday.") }
	s.run()
	assert.Empty(s.listed(person))
	s.run()
	assert.Equal("I'll call you on Friday.", list(t, s.f, loops.Options{}).Commitments[0].Promises[0].Quote)
}

func TestDecisionsFollowTheMessageThroughIdentityChanges(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	from, into := s.track(alex), s.track("alex@home.test")
	done := s.email(alex, []string{me}, "I'll pay you back.", ago(2*day))
	open := s.email(alex, []string{me}, "I'll fix the gate.", ago(day))
	s.run()
	require.NoError(loops.DecideCommitment(t.Context(), s.f.Store, done, store.LoopStateDone, nil, now))
	assert.Equal([]int64{open}, s.listed(from))

	survivor, err := s.f.Store.GetPerson(into)
	require.NoError(err)
	absorbed, err := s.f.Store.GetPerson(from)
	require.NoError(err)
	merged, err := s.f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: into, AbsorbedID: from, ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision, IdempotencyKey: "merge", Actor: "test",
	})
	require.NoError(err)
	assert.Empty(s.run(), "a different person is no reason to read again")
	assert.Equal([]int64{open}, s.listed(into))

	split, err := s.f.Store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: into, MergeID: merged.Merge.ID,
		ParticipantIDs: []int64{s.f.EnsureParticipant(alex, "", "example.test")}, ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey: "split", Actor: "test",
	})
	require.NoError(err)
	assert.Empty(s.listed(into))
	assert.Equal([]int64{open}, s.listed(split.NewPerson.ID))
}

func TestDecideCommitment(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	id := s.email(alex, []string{me}, "I'll call you.", ago(day))
	silent := s.email(alex, []string{me}, "The office is closed today.", ago(day))
	s.run()
	past, soon, later := now.Add(-time.Hour), now.Add(time.Hour), now.Add(2*time.Hour)
	decide := func(id int64, state string, until *time.Time) error {
		return loops.DecideCommitment(t.Context(), s.f.Store, id, state, until, now)
	}
	require.ErrorIs(decide(id, store.LoopStateSnoozed, nil), loops.ErrInvalidCommitmentDecision)
	require.ErrorIs(decide(id, store.LoopStateSnoozed, &past), loops.ErrInvalidCommitmentDecision)
	require.ErrorIs(decide(id, store.LoopStateDone, &soon), loops.ErrInvalidCommitmentDecision)
	require.ErrorIs(decide(id, "later", nil), loops.ErrInvalidCommitmentDecision)
	require.ErrorIs(decide(silent, store.LoopStateDone, nil), loops.ErrDecisionNotFound)

	require.NoError(decide(id, store.LoopStateSnoozed, &soon))
	assert.Empty(s.listed(person))
	result, err := loops.List(t.Context(), s.f.Store, loops.Options{}, later)
	require.NoError(err)
	assert.Len(result.Commitments, 1, "a snooze ends by itself")
}

func TestListOrdersOverdueFirstAndDropsExpiredPromises(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	save := func(sent time.Time, due string) int64 {
		body := "I'll send it by " + due
		id := s.email(me, []string{alex}, body, sent)
		promise := peoplesweep.CommitmentPromise{Summary: "Send it", Quote: body}
		if due != "" {
			promise.DueOn = &due
		}
		require.NoError(s.f.Store.SaveCommitmentReads(t.Context(), []peoplesweep.CommitmentRead{
			{MessageID: id, BodySHA256: store.CommitmentBodyHash(body), Promises: []peoplesweep.CommitmentPromise{promise}},
		}))
		return id
	}
	save(ago(91*day), "")
	save(ago(200*day), "2026-07-01")
	longDue := save(ago(120*day), "2026-12-01")
	undated := save(ago(80*day), "")
	overdue := save(ago(5*day), "2026-10-18")
	today := save(ago(4*day), "2026-10-19")
	assert.Equal([]int64{overdue, longDue, undated, today}, s.listed(0))

	limited := list(t, s.f, loops.Options{Limit: 2})
	assert.Len(limited.Commitments, 2)
	assert.True(limited.CommitmentsTruncated)
	assert.False(limited.Truncated)
}

func TestSweepIsolatesAMessageTheProviderCannotRead(t *testing.T) {
	assert := assert.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	var good []int64
	for i := range 15 {
		good = append(good, s.email(alex, []string{me}, "I'll do task "+strconv.Itoa(i)+".", ago(time.Duration(i+2)*day)))
	}
	bad := s.email(alex, []string{me}, "I'll do the poison task.", ago(day))
	s.model.broken = "poison"
	// The default allows four calls a night, too few to isolate it at once.
	s.run()
	assert.GreaterOrEqual(len(s.listed(person)), 8)
	for range 3 {
		s.run()
	}
	listed := s.listed(person)
	slices.Sort(listed)
	slices.Sort(good)
	assert.Equal(good, listed)

	s.model.broken = ""
	assert.Equal([]int64{bad}, s.run(), "it is tried again on the next run")

	runs := map[peoplesweep.RunStatus]int{}
	for _, status := range []peoplesweep.RunStatus{peoplesweep.RunPartial, peoplesweep.RunSucceeded} {
		var count int
		require.NoError(t, s.f.Store.DB().QueryRowContext(t.Context(), s.f.Store.Rebind(
			`SELECT COUNT(*) FROM person_sweep_runs WHERE status = ?`), status).Scan(&count))
		runs[status] = count
	}
	assert.Equal(map[peoplesweep.RunStatus]int{peoplesweep.RunPartial: 4, peoplesweep.RunSucceeded: 1}, runs)
}

func TestSweepStopsWhenAProviderNeverReturnsUsableOutput(t *testing.T) {
	assert := assert.New(t)
	s := newPromiseSweep(t)
	s.track(alex)
	for i := range 20 {
		s.email(alex, []string{me}, "I'll do task "+strconv.Itoa(i)+".", ago(time.Duration(i+1)*day))
	}
	s.model.broken = "task"
	s.worker.Config.Budgets.MaxRequestsPerPerson = 50
	_, err := s.worker.Run(t.Context(), peoplesweep.RunRequest{Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental})
	require.ErrorIs(t, err, peoplesweep.ErrInvalidStructuredOutput)
	assert.Equal(5, s.model.calls)
	var status string
	require.NoError(t, s.f.Store.DB().QueryRowContext(t.Context(), `SELECT status FROM person_sweep_runs`).Scan(&status))
	assert.Equal(string(peoplesweep.RunFailed), status)
}

func TestSweepReadingPromisesStaysInBudget(t *testing.T) {
	assert := assert.New(t)
	s := newPromiseSweep(t)
	s.worker.Config.Commitments.MaxItems = 1
	s.worker.Config.Budgets.MaxRequestsPerPerson = 2
	s.worker.Config.Budgets.MaxRequestsPerRun = 3
	recipient := map[int64]string{}
	for _, address := range []string{alex, "sam@example.test"} {
		s.track(address)
		for i := range 3 {
			id := s.email(address, []string{me}, "I'll do task "+strconv.Itoa(i)+" for "+address, ago(time.Duration(i+1)*day))
			recipient[id] = address
		}
	}
	readPerPerson := func() []int {
		counts := map[string]int{}
		for _, id := range s.run() {
			counts[recipient[id]]++
		}
		return slices.Sorted(maps.Values(counts))
	}
	assert.Equal([]int{1, 2}, readPerPerson(), "two for the first person, then one before the run limit")
	assert.Equal([]int{1, 2}, readPerPerson(), "the rest stay unread for the next run")
	assert.Empty(s.run())
	assert.Len(s.listed(0), 6)

	var reserved, actual int
	require.NoError(t, s.f.Store.DB().QueryRowContext(t.Context(),
		`SELECT reserved_requests, actual_requests FROM person_sweep_daily_usage`).Scan(&reserved, &actual))
	assert.Zero(reserved)
	assert.Equal(6, actual)

	s.worker.Config.Budgets.MaxRequestsPerDay = 6
	s.email(alex, []string{me}, "I'll do one more.", ago(day))
	assert.Empty(s.run(), "the daily limit counts earlier runs")
}

func TestDuplicateMessagesShareTheirDecision(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	mail := func(thread string) int64 {
		return s.f.PersistEmail(storetest.EmailSpec{Thread: thread, From: alex, To: []string{me}, Body: "I'll call you.", SentAt: ago(day)})
	}
	drop := mail("first")
	s.run()
	keep := mail("second")
	other := mail("third")
	_, err := s.f.Store.MergeDuplicates(t.Context(), keep, []int64{drop}, "unread")
	require.NoError(err)
	assert.Equal([]int64{keep}, s.listed(person), "the kept copy has the same text, so it needs no new reading")
	assert.Equal([]int64{other}, s.run())
	drop, keep = keep, other
	assert.Equal([]int64{drop, keep}, s.listed(person))
	require.NoError(loops.DecideCommitment(t.Context(), s.f.Store, drop, store.LoopStateDone, nil, now))
	_, err = s.f.Store.MergeDuplicates(t.Context(), keep, []int64{drop}, "batch")
	require.NoError(err)
	assert.Empty(s.listed(person))
}

func TestSweepNeedsItsOwnConsentToReadPromises(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	s.email(alex, []string{me}, "I'll call you.", ago(day))
	profile, err := s.worker.Config.Profile()
	require.NoError(err)
	revoke := func() {
		_, err := s.f.Store.RevokePersonCommitmentConsent(t.Context(), profile.Fingerprint, "owner")
		require.NoError(err)
	}

	// Consent withdrawn while the provider is reading keeps the answer out.
	s.model.before = func() { s.model.before = nil; revoke() }
	_, err = s.worker.Run(t.Context(), peoplesweep.RunRequest{Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental})
	require.ErrorIs(err, peoplesweep.ErrPersonSweepConsentRevoked)
	assert.Empty(s.listed(person))
	assert.Empty(s.run(), "nothing is sent without consent")
}

func TestListLeavesOutPromisesFromHiddenMessages(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	s := newPromiseSweep(t)
	person := s.track(alex)
	id := s.email(alex, []string{me}, "I'll call you.", ago(day))
	s.run()
	assert.Equal([]int64{id}, s.listed(person))
	_, err := s.f.Store.DB().ExecContext(t.Context(), s.f.Store.Rebind(`UPDATE messages SET deleted_at = ? WHERE id = ?`), now, id)
	require.NoError(err)
	assert.Empty(s.listed(person))
}
