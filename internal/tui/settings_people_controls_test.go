package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestSettingsPeopleControlsDisableRequiresConfirmation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads: []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-profile", ConfiguredFingerprint: "fp-1", ConfiguredEnabled: true,
			Running: "codex-profile", RunningFingerprint: "fp-1", RunningEnabled: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	assert.Contains(tuitest.StripANSI(model.renderView()), "[i] People inference controls")
	assert.NotContains(tuitest.StripANSI(model.renderView()), "[p] People inference")
	model, noOnboarding := sendKey(t, model, key('p'))
	assert.Nil(noOnboarding)

	model, load := sendKey(t, model, key('i'))
	require.NotNil(load)
	model = sendSettingsMsg(t, model, load())
	assert.Contains(tuitest.StripANSI(model.renderView()), "fp-1")
	model, confirm := sendKey(t, model, key('d'))
	assert.Nil(confirm)
	assert.Contains(tuitest.StripANSI(model.renderView()), "Disable people inference")
	assert.Contains(tuitest.StripANSI(model.renderView()), "fp-1")
	assert.Empty(backend.disabledFingerprint)
	model, cancel := sendKey(t, model, key('n'))
	assert.Nil(cancel)
	assert.Empty(backend.disabledFingerprint)
	model, _ = sendKey(t, model, key('d'))
	model, disable := sendKey(t, model, key('y'))
	require.NotNil(disable)
	model = sendSettingsMsg(t, model, disable())
	assert.Equal("fp-1", backend.disabledFingerprint)
	assert.False(model.settings.peopleControls.status.ConfiguredEnabled)
	assert.Contains(tuitest.StripANSI(model.renderView()), "disabled")
	assert.Contains(tuitest.StripANSI(model.renderView()), "Restart")
	model, back := sendKey(t, model, keyEsc())
	assert.Nil(back)
	assert.Contains(tuitest.StripANSI(model.renderView()), "People inference: codex-profile")
}

func TestSettingsPeopleControlsRevokeUsesReviewedFingerprint(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:  []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-router", ConfiguredEnabled: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, key('v'))
	assert.Contains(tuitest.StripANSI(model.renderView()), "Revoke consent")
	assert.Contains(tuitest.StripANSI(model.renderView()), "fp-router")
	model, revoke := sendKey(t, model, key('y'))
	require.NotNil(revoke)
	model = sendSettingsMsg(t, model, revoke())
	assert.Equal("router", backend.revokedProfile)
	assert.Equal("fp-router", backend.revokedFingerprint)
	assert.Contains(tuitest.StripANSI(model.renderView()), "Consent revoked")
}

func TestSettingsPeopleControlsRemoveRequiresDisabledProfileAndConfirmation(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:  []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{ProfileCount: 2, Configured: "router", ConfiguredFingerprint: "fp-router", ConfiguredEnabled: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, blocked := sendKey(t, model, key('x'))
	assert.Nil(blocked)
	assert.Empty(model.settings.peopleControls.confirm)
	assert.Empty(backend.removedProfile)

	backend.status.ConfiguredEnabled = false
	backend.status.ProfileCount = 1
	model, refresh := sendKey(t, model, key('r'))
	model = sendSettingsMsg(t, model, refresh())
	assert.NotContains(tuitest.StripANSI(model.renderView()), "[x] Remove profile")
	assert.Contains(tuitest.StripANSI(model.renderView()), "Add another profile before removing this one")
	model, blocked = sendKey(t, model, key('x'))
	assert.Nil(blocked)
	model, blocked = sendKey(t, model, key('y'))
	require.Nil(blocked)
	assert.Empty(backend.removedProfile)

	backend.status.ProfileCount = 2
	model, refresh = sendKey(t, model, key('r'))
	model = sendSettingsMsg(t, model, refresh())
	assert.Contains(tuitest.StripANSI(model.renderView()), "[x] Remove profile")
	model, confirm := sendKey(t, model, key('x'))
	assert.Nil(confirm)
	view := tuitest.StripANSI(model.renderView())
	assert.Contains(view, "Remove profile router")
	assert.Contains(view, "fp-router")
	assert.Contains(view, "stored credential")
	model, _ = sendKey(t, model, key('n'))
	assert.Empty(backend.removedProfile)
	model, _ = sendKey(t, model, key('x'))
	model, remove := sendKey(t, model, key('y'))
	require.NotNil(remove)
	model = sendSettingsMsg(t, model, remove())
	assert.Equal("router", backend.removedProfile)
	assert.Equal("fp-router", backend.removedFingerprint)
	assert.Contains(tuitest.StripANSI(model.renderView()), "Profile removed")
	assert.NotContains(tuitest.StripANSI(model.renderView()), "[x] Remove profile")
	model, _ = sendKey(t, model, keyEsc())
	assert.Contains(tuitest.StripANSI(model.renderView()), "People inference: backup")
}

func TestSettingsPeopleControlsReloadAfterConfigConflict(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:      []SettingsSnapshot{settingsFixture()},
		status:     PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-old", ConfiguredEnabled: true},
		disableErr: &SettingsConflictError{Scope: SettingsConflictConfig, Err: errors.New("HTTP 412")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, key('d'))
	model, disable := sendKey(t, model, key('y'))
	backend.status.ConfiguredFingerprint = "fp-new"
	updated, reload := model.Update(disable())
	model = asModel(t, updated)
	require.NotNil(reload)
	assert.Nil(model.settings.peopleInferenceStatus)
	model, blocked := sendKey(t, model, keyEsc())
	assert.Nil(blocked)
	assert.True(model.settings.peopleControls.active)
	model, blocked = sendKey(t, model, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	assert.Nil(blocked)
	assert.False(model.quitting)
	model = sendSettingsMsg(t, model, reload())
	assert.Equal("fp-old", backend.disabledFingerprint)
	assert.Contains(tuitest.StripANSI(model.renderView()), "fp-new")
	assert.Contains(tuitest.StripANSI(model.renderView()), "changed")
	assert.Empty(model.settings.peopleControls.confirm)
	model, back := sendKey(t, model, keyEsc())
	assert.Nil(back)
	assert.Contains(tuitest.StripANSI(model.renderView()), "fp-new")
}

func TestSettingsPeopleControlsWaitsForPendingMutationBeforeExit(t *testing.T) {
	for _, operation := range []string{"disable", "revoke", "remove"} {
		t.Run(operation, func(t *testing.T) {
			require := require.New(t)

			assert := assert.New(t)
			backend := &fakePeopleInferenceControlBackend{
				loads:  []SettingsSnapshot{settingsFixture()},
				status: PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-1", ConfiguredEnabled: true},
			}
			if operation == "remove" {
				backend.status.ConfiguredEnabled = false
				backend.status.ProfileCount = 2
			}
			model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
			model.settingsBackend = backend
			model, load := sendKey(t, model, key('i'))
			model = sendSettingsMsg(t, model, load())
			keyCode := 'd'
			switch operation {
			case "revoke":
				keyCode = 'v'
			case "remove":
				keyCode = 'x'
			}
			model, _ = sendKey(t, model, key(keyCode))
			model, mutate := sendKey(t, model, key('y'))
			require.NotNil(mutate)
			model, blocked := sendKey(t, model, keyEsc())
			assert.Nil(blocked)
			assert.True(model.settings.peopleControls.active)
			assert.Contains(tuitest.StripANSI(model.renderView()), "wait for the result")
			model, blocked = sendKey(t, model, tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
			assert.Nil(blocked)
			assert.False(model.quitting)
			model = sendSettingsMsg(t, model, mutate())
			assert.NotNil(model.settings.peopleInferenceStatus)
			model, back := sendKey(t, model, keyEsc())
			assert.Nil(back)
			assert.False(model.settings.peopleControls.active)
		})
	}
}

func TestSettingsPeopleControlsClearsCacheWhenConflictRefreshFails(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:      []SettingsSnapshot{settingsFixture()},
		status:     PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-old", ConfiguredEnabled: true},
		disableErr: &SettingsConflictError{Scope: SettingsConflictConfig, Err: errors.New("HTTP 412")},
		loadErrors: []error{nil, errors.New("daemon unavailable")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, key('d'))
	model, disable := sendKey(t, model, key('y'))
	updated, reload := model.Update(disable())
	model = asModel(t, updated)
	require.NotNil(reload)
	model = sendSettingsMsg(t, model, reload())
	assert.Nil(model.settings.peopleInferenceStatus)
	model, back := sendKey(t, model, keyEsc())
	assert.Nil(back)
	assert.NotContains(tuitest.StripANSI(model.renderView()), "People inference: router")
	assert.Contains(tuitest.StripANSI(model.renderView()), "status could not be refreshed")
}

type fakePeopleInferenceControlBackend struct {
	fakeSettingsBackend

	status              PeopleInferenceStatus
	disabledFingerprint string
	revokedProfile      string
	revokedFingerprint  string
	removedProfile      string
	removedFingerprint  string
	disableErr          error
	loadErrors          []error
	loadCalls           int
}

func (b *fakePeopleInferenceControlBackend) LoadPeopleInferenceStatus(context.Context) (PeopleInferenceStatus, error) {
	index := b.loadCalls
	b.loadCalls++
	if index < len(b.loadErrors) && b.loadErrors[index] != nil {
		return PeopleInferenceStatus{}, b.loadErrors[index]
	}
	return b.status, nil
}

func (b *fakePeopleInferenceControlBackend) DisablePeopleInference(_ context.Context, fingerprint string) (PeopleInferenceStatus, error) {
	b.disabledFingerprint = fingerprint
	if b.disableErr != nil {
		return PeopleInferenceStatus{}, b.disableErr
	}
	b.status.ConfiguredEnabled = false
	b.status.PendingRestart = true
	return b.status, nil
}

func (b *fakePeopleInferenceControlBackend) RevokePeopleInferenceConsent(_ context.Context, profile, fingerprint string) (PeopleInferenceStatus, error) {
	b.revokedProfile, b.revokedFingerprint = profile, fingerprint
	return b.status, nil
}

func (b *fakePeopleInferenceControlBackend) RemovePeopleInferenceProfile(_ context.Context, profile, fingerprint string) (PeopleInferenceStatus, error) {
	b.removedProfile, b.removedFingerprint = profile, fingerprint
	b.status.ProfileCount--
	b.status.Configured = "backup"
	b.status.ConfiguredFingerprint = "fp-backup"
	b.status.PendingRestart = true
	return b.status, nil
}

func TestSettingsPeopleControlsOfferRestartOnlyWhenIdle(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-profile", ConfiguredFingerprint: "fp-1", ConfiguredEnabled: true,
			Running: "codex-profile", RunningFingerprint: "fp-1", RunningEnabled: true, PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, key('d'))
	model, disable := sendKey(t, model, key('y'))
	require.NotNil(t, disable)

	model, cmd := sendKey(t, model, key('R'))
	assert.Nil(t, cmd, "R restarted during an unresolved change")
	assert.True(t, model.settings.peopleControls.pending)

	model = sendSettingsMsg(t, model, disable())
	assert.Contains(t, tuitest.StripANSI(model.renderView()), "[R] Restart")
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	assert.False(t, model.settings.peopleControls.active)
	assert.True(t, model.settings.restarting)
}

func TestSettingsPeopleControlsWaitForSettingsToLoadBeforeRestart(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads:  []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-profile", ConfiguredFingerprint: "fp-1", PendingRestart: true},
	}
	model := NewBuilder().WithSize(120, 30).Build()
	model.settingsBackend = backend
	model, loadSettings := sendKey(t, model, key(','))
	require.NotNil(t, loadSettings)
	model, loadControls := sendKey(t, model, key('i'))
	require.NotNil(t, loadControls)
	model = sendSettingsMsg(t, model, loadControls())

	model, restart := sendKey(t, model, key('R'))
	assert.Nil(t, restart, "R restarted before Settings finished loading")
	assert.False(t, model.settings.restarting)
	assert.True(t, model.settings.peopleControls.active)

	model = sendSettingsMsg(t, model, loadSettings())
	assert.False(t, model.settings.loading)
	model, restart = sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	assert.True(t, model.settings.restarting)
}

func TestSettingsRestartRefreshesVisiblePeopleInferenceStatus(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-b", ConfiguredFingerprint: "fp-b", ConfiguredEnabled: true,
			Running: "codex-a", RunningFingerprint: "fp-a", RunningEnabled: true, PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, keyEsc())
	require.Contains(t, tuitest.StripANSI(model.renderView()), "People inference: codex-b · Running: codex-a")

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	backend.status.Running, backend.status.RunningFingerprint, backend.status.PendingRestart = "codex-b", "fp-b", false
	model = sendSettingsMsg(t, model, restart())

	view := tuitest.StripANSI(model.renderView())
	assert.Contains(t, view, "msgvault restarted.")
	assert.Contains(t, view, "People inference: codex-b · Running: codex-b")
	assert.NotContains(t, view, "[R] Restart")
	assert.False(t, model.settings.statusIsError)
}

func TestSettingsRestartHidesPeopleInferenceStatusThatFailsToRefresh(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-b", ConfiguredFingerprint: "fp-b", ConfiguredEnabled: true,
			Running: "codex-a", RunningFingerprint: "fp-a", RunningEnabled: true, PendingRestart: true},
		loadErrors: []error{nil, errors.New("connection refused")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, keyEsc())

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	view := strings.Join(strings.Fields(tuitest.StripANSI(model.renderView())), " ")
	assert.NotContains(t, view, "Running: codex-a")
	assert.NotContains(t, view, "[R] Restart")
	assert.Contains(t, view, "msgvault restarted, but a reload failed: connection refused")
	assert.Contains(t, view, "Press i to reload people inference status.")
	assert.Contains(t, view, "Relaunch msgvault tui to update whether semantic search is offered and refresh results already shown.")
	assert.True(t, model.settings.statusIsError)

	backend.status.Running, backend.status.RunningFingerprint, backend.status.PendingRestart = "codex-b", "fp-b", false
	model, load = sendKey(t, model, key('i'))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, keyEsc())
	assert.Contains(t, tuitest.StripANSI(model.renderView()), "People inference: codex-b · Running: codex-b")
}

func TestSettingsRestartSaysToReloadBothSettingsAndPeopleInferenceStatus(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []SettingsSnapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-b", ConfiguredFingerprint: "fp-b", ConfiguredEnabled: true,
			Running: "codex-a", RunningFingerprint: "fp-a", RunningEnabled: true, PendingRestart: true},
		loadErrors: []error{nil, errors.New("load people inference status: API error (503)")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := sendKey(t, model, key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = sendKey(t, model, keyEsc())

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	backend.loadErr = errors.New("connection refused")
	model = sendSettingsMsg(t, model, restart())

	view := strings.Join(strings.Fields(tuitest.StripANSI(model.renderView())), " ")
	assert.NotContains(t, view, "Running: codex-a")
	assert.Contains(t, view, "msgvault restarted, but settings didn't reload: connection refused")
	assert.Contains(t, view, "Press Esc, then [,] to reload Settings.")
	assert.Contains(t, view, "Another reload failed: load people inference status: API error (503)")
	assert.NotContains(t, view, "status: load people inference status")
	assert.Contains(t, view, "Press i to reload people inference status.")
	assert.Contains(t, view, "Relaunch msgvault tui to update whether semantic search is offered and refresh results already shown.")
	assert.True(t, model.settings.statusIsError)
}

func TestSettingsRestartSkipsPeopleInferenceStatusThatWasNotShown(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{loads: []SettingsSnapshot{restartPendingSnapshot()}}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	assert.Equal(t, 0, backend.loadCalls)
	assert.NotContains(t, tuitest.StripANSI(model.renderView()), "People inference:")
	assert.Equal(t, "msgvault restarted.\nRelaunch msgvault tui to update whether semantic search is offered and refresh results already shown.", model.settings.status)
}
