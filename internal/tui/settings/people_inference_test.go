package settings

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestSettingsCodexConfigConflictRequiresFreshCheck(t *testing.T) {
	assert := assert.New(t)
	model := loadedSettingsModelWithBackend(t, &fakeSettingsBackend{loads: []Snapshot{settingsFixture()}})
	model.settings.codex = codexSettingsState{
		active: true, requestID: 42, stage: "checked", profile: "codex-profile",
		disclosure: PeopleInferenceDisclosure{Profile: "codex-profile", Fingerprint: "fp-old", Text: "Old disclosure"},
	}
	model = sendSettingsMsg(t, model, codexConsentedMsg{
		requestID: 42,
		err:       &ConflictError{Scope: ConflictConfig, Err: errors.New("HTTP 412")},
	})
	assert.Equal("profile", model.settings.codex.stage)
	assert.Empty(model.settings.codex.disclosure.Fingerprint)
	assert.False(model.settings.codex.consented)
	assert.Contains(tuitest.StripANSI(model.View()), "Run synthetic check")
}

func TestSettingsCodexCollectsPolicyBeforeStartingDeviceLogin(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceBackend{loads: []Snapshot{settingsFixture()}}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	assert.Contains(tuitest.StripANSI(model.View()), "[p] People inference")
	model, start := model.Update(key('p'))
	assert.Nil(start)
	assert.Contains(tuitest.StripANSI(model.View()), "Codex profile setup")
	model, start = model.Update(keyEnter())
	assert.Nil(start)
	assert.Contains(tuitest.StripANSI(model.View()), "complete the profile policy")

	model = setCodexSetupField(t, model, '1', "codex-custom")
	model, _ = model.Update(key('c'))
	model = setCodexSetupField(t, model, '2', "2025-01-01")
	model = setCodexSetupField(t, model, '3', "2025-12-31")
	model, _ = model.Update(key('n'))
	model = setCodexSetupField(t, model, '4', "operator assertion: no retention")
	model = setCodexSetupField(t, model, '5', "operator assertion: no training")
	model, start = model.Update(keyEnter())
	require.NotNil(start)
	assert.Contains(tuitest.StripANSI(model.View()), "Starting Codex sign-in")
	model = sendSettingsMsg(t, model, start())
	assert.Equal("codex-custom", backend.startedProfile)
	assert.Contains(tuitest.StripANSI(model.View()), "Waiting for sign-in")
}

func setCodexSetupField(t *testing.T, model Model, shortcut rune, value string) Model {
	t.Helper()
	model, _ = model.Update(key(shortcut))
	for _, r := range value {
		model, _ = model.Update(key(r))
	}
	model, _ = model.Update(keyEnter())
	return model
}

func startConfiguredCodex(t *testing.T, model Model) (Model, tea.Cmd) {
	t.Helper()
	require := require.New(t)
	model, opened := model.Update(key('p'))
	require.Nil(opened)
	model = setCodexSetupField(t, model, '1', "codex-profile")
	model, _ = model.Update(key('c'))
	model = setCodexSetupField(t, model, '2', "2025-01-01")
	model, _ = model.Update(key('n'))
	model = setCodexSetupField(t, model, '4', "operator assertion: no retention")
	model = setCodexSetupField(t, model, '5', "operator assertion: no training")
	return model.Update(keyEnter())
}

// These tests catch a login command blocking the event loop, a stale login
// response reviving a cancelled draft, and selection before check and consent.
func TestSettingsCodexJourneyRequiresCheckAndConsent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleInferenceBackend{
		loads: []Snapshot{settingsFixture()},
		login: CodexDeviceLogin{SessionID: "session-1", URL: "https://example.test/device", Code: "ABCD-EFGH", Deadline: time.Date(2026, 9, 23, 12, 5, 0, 0, time.UTC)},
		models: []CodexModelChoice{
			{ID: "codex-model-a", DefaultReasoningEffort: "medium", ReasoningEfforts: []string{"low", "medium"}},
			{ID: "codex-model-b", DefaultReasoningEffort: "medium", ReasoningEfforts: []string{"medium", "high"}},
		},
		check:  PeopleInferenceDisclosure{Profile: "codex-profile", Fingerprint: "fp-1", Text: "Conversation text since 2025-01-01 may be sent to Codex. Sensitive content: no."},
		status: PeopleInferenceStatus{Configured: "codex-profile", Running: "previous-profile", PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend

	model, start := startConfiguredCodex(t, model)
	require.NotNil(start)
	assert.Contains(model.View(), "Starting Codex sign-in")
	model = sendSettingsMsg(t, model, start())
	view := tuitest.StripANSI(model.View())
	assert.Contains(view, "https://example.test/device")
	assert.Contains(view, "ABCD-EFGH")
	assert.Contains(view, "12:05 UTC")

	model, poll := model.Update(key('r'))
	require.NotNil(poll)
	backend.poll = CodexLoginPoll{Complete: true}
	updated, models := model.Update(poll())
	model = updated
	require.NotNil(models)
	model = sendSettingsMsg(t, model, models())
	assert.Contains(tuitest.StripANSI(model.View()), "codex-model-a")
	model, _ = model.Update(key('j'))
	model, _ = model.Update(key('e'))
	assert.Contains(tuitest.StripANSI(model.View()), "high")
	model, save := model.Update(keyEnter())
	require.NotNil(save)
	model = sendSettingsMsg(t, model, save())
	assert.Equal("session-1", backend.savedDraft)
	assert.Equal(CodexProfileRequest{
		Name: "codex-profile", Model: "codex-model-b", ReasoningEffort: "high",
		AllowedSources: []string{"conversation_text"}, SourceSince: "2025-01-01", AllowSensitive: false,
		RetentionPosture: "operator assertion: no retention", TrainingPosture: "operator assertion: no training",
	}, backend.savedRequest)

	model, selectBeforeCheck := model.Update(key('s'))
	assert.Nil(selectBeforeCheck)
	assert.Contains(tuitest.StripANSI(model.View()), "synthetic check")
	model, check := model.Update(key('c'))
	require.NotNil(check)
	model = sendSettingsMsg(t, model, check())
	assert.Equal("codex-profile", backend.checkedProfile)
	assert.Contains(tuitest.StripANSI(model.View()), backend.check.Text)
	model, selectBeforeConsent := model.Update(key('s'))
	assert.Nil(selectBeforeConsent)
	assert.Contains(tuitest.StripANSI(model.View()), "consent")
	model, consent := model.Update(key('a'))
	require.NotNil(consent)
	model = sendSettingsMsg(t, model, consent())
	assert.Equal("codex-profile", backend.consentedProfile)
	assert.Equal("fp-1", backend.consentedFingerprint)
	model, selectProfile := model.Update(key('s'))
	require.NotNil(selectProfile)
	model = sendSettingsMsg(t, model, selectProfile())
	assert.Equal("codex-profile", backend.selectedProfile)
	assert.Contains(tuitest.StripANSI(model.View()), "previous-profile")
	assert.Contains(tuitest.StripANSI(model.View()), "Restart")
	model, refresh := model.Update(key('r'))
	require.NotNil(refresh)
	model = sendSettingsMsg(t, model, refresh())
	view = tuitest.StripANSI(model.View())
	assert.Contains(view, "codex-profile")
	assert.Contains(view, "previous-profile")
	assert.Contains(view, "Restart")
	assert.NotContains(view, "Grant consent before selecting")
	model, cancel := model.Update(keyEsc())
	if cancel != nil {
		_ = cancel()
	}
	view = tuitest.StripANSI(model.View())
	assert.Contains(view, "People inference: codex-profile")
	assert.Contains(view, "Running: previous-profile")
	assert.Contains(view, "Restart")
}

func TestSettingsCodexLoginWaitDoesNotBlockEscape(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	backend := &fakePeopleInferenceBackend{
		loads:       []Snapshot{settingsFixture()},
		started:     make(chan struct{}),
		startExited: make(chan struct{}),
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	require.NotNil(start)
	go func() { _ = start() }()
	select {
	case <-backend.started:
	case <-time.After(3 * time.Second):
		require.FailNow("login command did not start")
	}
	model, cancel := model.Update(keyEsc())
	assert.Nil(cancel)
	assert.False(model.settings.codex.active)
	select {
	case <-backend.startExited:
	case <-time.After(3 * time.Second):
		require.FailNow("login command did not stop after Escape")
	}
}

func TestSettingsCodexEmptyModelListCanRetry(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	backend := &fakePeopleInferenceBackend{
		loads: []Snapshot{settingsFixture()},
		login: CodexDeviceLogin{SessionID: "session-empty"},
		poll:  CodexLoginPoll{Complete: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	model = sendSettingsMsg(t, model, start())
	model, poll := model.Update(key('r'))
	updated, models := model.Update(poll())
	model = sendSettingsMsg(t, updated, models())
	assert.Contains(tuitest.StripANSI(model.View()), "No Codex models available")
	model, retry := model.Update(key('m'))
	require.NotNil(retry)
	backend.models = []CodexModelChoice{{ID: "codex-model-a", DefaultReasoningEffort: "medium", ReasoningEfforts: []string{"medium"}}}
	model = sendSettingsMsg(t, model, retry())
	assert.Contains(tuitest.StripANSI(model.View()), "codex-model-a")
}

func TestSettingsCodexPollFailureCanRetryPendingLogin(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleInferenceBackend{
		loads: []Snapshot{settingsFixture()},
		login: CodexDeviceLogin{SessionID: "session-retry",
			URL: "https://example.test/device", Code: "RETRY-CODE"},
		models: []CodexModelChoice{{ID: "codex-model-a", DefaultReasoningEffort: "medium", ReasoningEfforts: []string{"medium"}}},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	require.NotNil(start)
	model = sendSettingsMsg(t, model, start())

	backend.pollErr = errors.New("temporary gateway timeout")
	model, poll := model.Update(key('r'))
	require.NotNil(poll)
	updated, nextPoll := model.Update(poll())
	model = updated
	require.NotNil(nextPoll)
	view := tuitest.StripANSI(model.View())
	require.Contains(view, "https://example.test/device")
	assert.Contains(view, "RETRY-CODE")
	assert.Contains(view, "temporary gateway timeout")
	assert.Contains(view, "[r] Check now")

	backend.pollErr = nil
	model, retry := model.Update(key('r'))
	require.NotNil(retry)
	updated, nextPoll = model.Update(retry())
	model = updated
	assert.Equal("session-retry", backend.polledSession)
	require.NotNil(nextPoll)
	view = tuitest.StripANSI(model.View())
	assert.Contains(view, "RETRY-CODE")
	assert.NotContains(view, "temporary gateway timeout")

	backend.poll = CodexLoginPoll{Complete: true}
	model, retry = model.Update(key('r'))
	require.NotNil(retry)
	updated, models := model.Update(retry())
	model = updated
	require.NotNil(models)
	model = sendSettingsMsg(t, model, models())
	assert.Contains(tuitest.StripANSI(model.View()), "codex-model-a")
}

func TestSettingsCodexEscapeCancelsInFlightPoll(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	backend := &fakePeopleInferenceBackend{
		loads:       []Snapshot{settingsFixture()},
		login:       CodexDeviceLogin{SessionID: "session-poll"},
		pollStarted: make(chan struct{}),
		pollExited:  make(chan struct{}),
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	model = sendSettingsMsg(t, model, start())
	model, poll := model.Update(key('r'))
	require.NotNil(poll)
	go func() { _ = poll() }()
	select {
	case <-backend.pollStarted:
	case <-time.After(3 * time.Second):
		require.FailNow("poll command did not start")
	}
	model, cancel := model.Update(keyEsc())
	require.NotNil(cancel)
	_ = cancel()
	select {
	case <-backend.pollExited:
	case <-time.After(3 * time.Second):
		require.FailNow("poll command did not stop after Escape")
	}
	assert.False(model.settings.codex.active)
}

func TestSettingsCodexEscapeCancelsAndIgnoresLateLogin(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleInferenceBackend{loads: []Snapshot{settingsFixture()}, login: CodexDeviceLogin{SessionID: "session-2"}}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	model = sendSettingsMsg(t, model, start())
	model, cancel := model.Update(keyEsc())
	require.NotNil(cancel)
	assert.NotContains(tuitest.StripANSI(model.View()), "session-2")
	_ = cancel()
	assert.Equal("session-2", backend.cancelled)
	model = sendSettingsMsg(t, model, codexLoginStartedMsg{login: backend.login, requestID: 1})
	assert.NotContains(tuitest.StripANSI(model.View()), "Starting Codex sign-in")
	_, lateCancel := model.Update(codexLoginStartedMsg{login: CodexDeviceLogin{SessionID: "late-session"}, requestID: 1})
	require.NotNil(lateCancel)
	_ = lateCancel()
	assert.Equal("late-session", backend.cancelled)
}

func TestSettingsCodexNarrowViewAndCtrlCCancel(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	longURL := "https://example.test/device/" + strings.Repeat("a", 60)
	backend := &fakePeopleInferenceBackend{loads: []Snapshot{settingsFixture()}, login: CodexDeviceLogin{SessionID: "session-3", URL: longURL, Code: "ABCD-EFGH"}}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model.Resize(42, 20)
	assert.Contains(tuitest.StripANSI(model.View()), "People inference")
	model, start := startConfiguredCodex(t, model)
	model = sendSettingsMsg(t, model, start())
	view := tuitest.StripANSI(model.View())
	assert.Contains(strings.ReplaceAll(view, "\n", ""), longURL)
	assert.Contains(view, "ABCD-EFGH")
	_, cancel := model.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	require.NotNil(cancel)
	_ = cancel()
	assert.Equal("session-3", backend.cancelled)
	assert.False(backend.selected)
}

func TestSettingsHidesPeopleInferenceUntilBackendIsWired(t *testing.T) {
	assert := assert.New(t)

	model := loadedSettingsModel(t, settingsFixture())
	assert.NotContains(tuitest.StripANSI(model.View()), "People inference")
	model, command := model.Update(key('p'))
	assert.Nil(command)
	assert.NotContains(tuitest.StripANSI(model.View()), "People inference")
}

type fakePeopleInferenceBackend struct {
	fakeSettingsBackend

	login                CodexDeviceLogin
	poll                 CodexLoginPoll
	pollErr              error
	polledSession        string
	models               []CodexModelChoice
	check                PeopleInferenceDisclosure
	status               PeopleInferenceStatus
	cancelled            string
	selected             bool
	savedDraft           string
	savedRequest         CodexProfileRequest
	checkedProfile       string
	consentedProfile     string
	consentedFingerprint string
	selectedProfile      string
	startedProfile       string
	started              chan struct{}
	startExited          chan struct{}
	pollStarted          chan struct{}
	pollExited           chan struct{}
}

func (b *fakePeopleInferenceBackend) StartCodexLogin(ctx context.Context, name string) (CodexDeviceLogin, error) {
	b.startedProfile = name
	if b.started != nil {
		close(b.started)
		<-ctx.Done()
		close(b.startExited)
		return CodexDeviceLogin{}, ctx.Err()
	}
	return b.login, nil
}
func (b *fakePeopleInferenceBackend) PollCodexLogin(ctx context.Context, session string) (CodexLoginPoll, error) {
	b.polledSession = session
	if b.pollStarted != nil {
		close(b.pollStarted)
		<-ctx.Done()
		close(b.pollExited)
		return CodexLoginPoll{}, ctx.Err()
	}
	return b.poll, b.pollErr
}
func (b *fakePeopleInferenceBackend) CancelCodexLogin(_ context.Context, session string) error {
	b.cancelled = session
	return nil
}
func (b *fakePeopleInferenceBackend) ListCodexModels(context.Context, string) ([]CodexModelChoice, error) {
	return b.models, nil
}
func (b *fakePeopleInferenceBackend) SaveCodexProfile(_ context.Context, draft string, request CodexProfileRequest) (string, error) {
	b.savedDraft, b.savedRequest = draft, request
	return "codex-profile", nil
}
func (b *fakePeopleInferenceBackend) CheckCodexProfile(_ context.Context, profile string) (PeopleInferenceDisclosure, error) {
	b.checkedProfile = profile
	return b.check, nil
}
func (b *fakePeopleInferenceBackend) ConsentCodexProfile(_ context.Context, profile, fingerprint string) error {
	b.consentedProfile, b.consentedFingerprint = profile, fingerprint
	return nil
}
func (b *fakePeopleInferenceBackend) SelectCodexProfile(_ context.Context, profile string) error {
	b.selected = true
	b.selectedProfile = profile
	return nil
}
func (b *fakePeopleInferenceBackend) LoadPeopleInferenceStatus(context.Context) (PeopleInferenceStatus, error) {
	return b.status, nil
}

func TestSettingsCodexTerminalFailureStopsPolling(t *testing.T) {
	assert := assert.New(t)
	backend := &fakePeopleInferenceBackend{
		loads:   []Snapshot{settingsFixture()},
		login:   CodexDeviceLogin{SessionID: "session-1"},
		poll:    CodexLoginPoll{Failed: true},
		pollErr: errors.New("codex device login was cancelled"),
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	model = sendSettingsMsg(t, model, start())
	model, poll := model.Update(key('r'))
	updated, next := model.Update(poll())
	model = updated
	assert.Nil(next)
	assert.Contains(tuitest.StripANSI(model.View()), "Sign-in failed")
	assert.Contains(tuitest.StripANSI(model.View()), "was cancelled")
	assert.NotContains(tuitest.StripANSI(model.View()), "Waiting for sign-in")
}

// codexProfileSaved drives Codex setup to a saved, unselected profile.
func codexProfileSaved(t *testing.T) (Model, *fakePeopleInferenceBackend) {
	t.Helper()
	backend := &fakePeopleInferenceBackend{
		loads:  []Snapshot{settingsFixture()},
		login:  CodexDeviceLogin{SessionID: "session-1"},
		poll:   CodexLoginPoll{Complete: true},
		models: []CodexModelChoice{{ID: "codex-model-a", DefaultReasoningEffort: "medium", ReasoningEfforts: []string{"medium"}}},
		check:  PeopleInferenceDisclosure{Profile: "codex-profile", Fingerprint: "fp-1", Text: "Synthetic disclosure."},
		status: PeopleInferenceStatus{Configured: "codex-profile", Running: "previous-profile", PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, start := startConfiguredCodex(t, model)
	model = sendSettingsMsg(t, model, start())
	model, poll := model.Update(key('r'))
	updated, models := model.Update(poll())
	model = sendSettingsMsg(t, updated, models())
	model, save := model.Update(keyEnter())
	model = sendSettingsMsg(t, model, save())
	require.Equal(t, "profile", model.settings.codex.stage)
	return model, backend
}

func TestSettingsCodexRestartsOnceProfileIsSelected(t *testing.T) {
	model, _ := codexProfileSaved(t)
	model, check := model.Update(key('c'))
	model = sendSettingsMsg(t, model, check())
	model, consent := model.Update(key('a'))
	model = sendSettingsMsg(t, model, consent())

	model, selectProfile := model.Update(key('s'))
	require.NotNil(t, selectProfile)
	model = sendSettingsMsg(t, model, selectProfile())

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	assert.False(t, model.settings.codex.active)
	assert.True(t, model.settings.restarting)
	assert.Contains(t, model.View(), "Restarting msgvault")
}

func TestSettingsCodexEarlierStepLeavesRToTheScreen(t *testing.T) {
	backend := &fakePeopleInferenceBackend{
		loads:  []Snapshot{restartPendingSnapshot()},
		status: PeopleInferenceStatus{PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, _ = model.Update(key('p'))
	model, _ = model.Update(key('1'))

	model, _ = model.Update(key('R'))

	assert.False(t, model.settings.restarting)
	assert.Equal(t, "R", model.settings.codex.editor.Value())
}

func TestSettingsCodexRefreshCarriesPendingRestartToSettings(t *testing.T) {
	model, backend := codexProfileSaved(t)

	model, refresh := model.Update(key('r'))
	model = sendSettingsMsg(t, model, refresh())
	model, _ = model.Update(key('R'))
	assert.True(t, model.settings.codex.active, "R restarted before a profile was selected")
	model, _ = model.Update(keyEsc())

	assert.Contains(t, tuitest.StripANSI(model.View()), "[R] Restart")
	_, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	restarted, ok := restart().(settingsRestartedMsg)
	require.True(t, ok)
	require.NoError(t, restarted.err)
	assert.Equal(t, 1, backend.restarts)
}
