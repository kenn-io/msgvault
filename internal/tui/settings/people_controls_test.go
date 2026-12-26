package settings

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
		loads: []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-profile", ConfiguredFingerprint: "fp-1", ConfiguredEnabled: true,
			Running: "codex-profile", RunningFingerprint: "fp-1", RunningEnabled: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	assert.Contains(tuitest.StripANSI(model.View()), "[i] People inference controls")
	assert.NotContains(tuitest.StripANSI(model.View()), "[p] People inference")
	model, noOnboarding := model.Update(key('p'))
	assert.Nil(noOnboarding)

	model, load := model.Update(key('i'))
	require.NotNil(load)
	model = sendSettingsMsg(t, model, load())
	assert.Contains(tuitest.StripANSI(model.View()), "fp-1")
	model, confirm := model.Update(key('d'))
	assert.Nil(confirm)
	assert.Contains(tuitest.StripANSI(model.View()), "Disable people inference")
	assert.Contains(tuitest.StripANSI(model.View()), "fp-1")
	assert.Empty(backend.disabledFingerprint)
	model, cancel := model.Update(key('n'))
	assert.Nil(cancel)
	assert.Empty(backend.disabledFingerprint)
	model, _ = model.Update(key('d'))
	model, disable := model.Update(key('y'))
	require.NotNil(disable)
	model = sendSettingsMsg(t, model, disable())
	assert.Equal("fp-1", backend.disabledFingerprint)
	assert.False(model.settings.peopleControls.status.ConfiguredEnabled)
	assert.Contains(tuitest.StripANSI(model.View()), "disabled")
	assert.Contains(tuitest.StripANSI(model.View()), "Restart")
	model, back := model.Update(keyEsc())
	assert.Nil(back)
	assert.Contains(tuitest.StripANSI(model.View()), "People inference: codex-profile")
}

func TestSettingsPeopleControlsRevokeUsesReviewedFingerprint(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:  []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-router", ConfiguredEnabled: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(key('v'))
	assert.Contains(tuitest.StripANSI(model.View()), "Revoke consent")
	assert.Contains(tuitest.StripANSI(model.View()), "fp-router")
	model, revoke := model.Update(key('y'))
	require.NotNil(revoke)
	model = sendSettingsMsg(t, model, revoke())
	assert.Equal("router", backend.revokedProfile)
	assert.Equal("fp-router", backend.revokedFingerprint)
	assert.Contains(tuitest.StripANSI(model.View()), "Consent revoked")
}

func TestSettingsPeopleControlsRemoveRequiresDisabledProfileAndConfirmation(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:  []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{ProfileCount: 2, Configured: "router", ConfiguredFingerprint: "fp-router", ConfiguredEnabled: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, blocked := model.Update(key('x'))
	assert.Nil(blocked)
	assert.Empty(model.settings.peopleControls.confirm)
	assert.Empty(backend.removedProfile)

	backend.status.ConfiguredEnabled = false
	backend.status.ProfileCount = 1
	model, refresh := model.Update(key('r'))
	model = sendSettingsMsg(t, model, refresh())
	assert.NotContains(tuitest.StripANSI(model.View()), "[x] Remove profile")
	assert.Contains(tuitest.StripANSI(model.View()), "Add another profile before removing this one")
	model, blocked = model.Update(key('x'))
	assert.Nil(blocked)
	model, blocked = model.Update(key('y'))
	require.Nil(blocked)
	assert.Empty(backend.removedProfile)

	backend.status.ProfileCount = 2
	model, refresh = model.Update(key('r'))
	model = sendSettingsMsg(t, model, refresh())
	assert.Contains(tuitest.StripANSI(model.View()), "[x] Remove profile")
	model, confirm := model.Update(key('x'))
	assert.Nil(confirm)
	view := tuitest.StripANSI(model.View())
	assert.Contains(view, "Remove profile router")
	assert.Contains(view, "fp-router")
	assert.Contains(view, "stored credential")
	model, _ = model.Update(key('n'))
	assert.Empty(backend.removedProfile)
	model, _ = model.Update(key('x'))
	model, remove := model.Update(key('y'))
	require.NotNil(remove)
	model = sendSettingsMsg(t, model, remove())
	assert.Equal("router", backend.removedProfile)
	assert.Equal("fp-router", backend.removedFingerprint)
	assert.Contains(tuitest.StripANSI(model.View()), "Profile removed")
	assert.NotContains(tuitest.StripANSI(model.View()), "[x] Remove profile")
	model, _ = model.Update(keyEsc())
	assert.Contains(tuitest.StripANSI(model.View()), "People inference: backup")
}

func TestSettingsPeopleControlsReloadAfterConfigConflict(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:      []Snapshot{settingsFixture()},
		status:     PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-old", ConfiguredEnabled: true},
		disableErr: &ConflictError{Scope: ConflictConfig, Err: errors.New("HTTP 412")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(key('d'))
	model, disable := model.Update(key('y'))
	backend.status.ConfiguredFingerprint = "fp-new"
	updated, reload := model.Update(disable())
	model = updated
	require.NotNil(reload)
	assert.Nil(model.settings.peopleInferenceStatus)
	model, blocked := model.Update(keyEsc())
	assert.Nil(blocked)
	assert.True(model.settings.peopleControls.active)
	model, blocked = model.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	assert.Nil(blocked)
	assert.False(model.Quitting)
	model = sendSettingsMsg(t, model, reload())
	assert.Equal("fp-old", backend.disabledFingerprint)
	assert.Contains(tuitest.StripANSI(model.View()), "fp-new")
	assert.Contains(tuitest.StripANSI(model.View()), "changed")
	assert.Empty(model.settings.peopleControls.confirm)
	model, back := model.Update(keyEsc())
	assert.Nil(back)
	assert.Contains(tuitest.StripANSI(model.View()), "fp-new")
}

func TestSettingsPeopleControlsWaitsForPendingMutationBeforeExit(t *testing.T) {
	for _, operation := range []string{"disable", "revoke", "remove"} {
		t.Run(operation, func(t *testing.T) {
			require := require.New(t)

			assert := assert.New(t)
			backend := &fakePeopleInferenceControlBackend{
				loads:  []Snapshot{settingsFixture()},
				status: PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-1", ConfiguredEnabled: true},
			}
			if operation == "remove" {
				backend.status.ConfiguredEnabled = false
				backend.status.ProfileCount = 2
			}
			model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
			model.settingsBackend = backend
			model, load := model.Update(key('i'))
			model = sendSettingsMsg(t, model, load())
			keyCode := 'd'
			switch operation {
			case "revoke":
				keyCode = 'v'
			case "remove":
				keyCode = 'x'
			}
			model, _ = model.Update(key(keyCode))
			model, mutate := model.Update(key('y'))
			require.NotNil(mutate)
			model, blocked := model.Update(keyEsc())
			assert.Nil(blocked)
			assert.True(model.settings.peopleControls.active)
			assert.Contains(tuitest.StripANSI(model.View()), "wait for the result")
			model, blocked = model.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
			assert.Nil(blocked)
			assert.False(model.Quitting)
			model = sendSettingsMsg(t, model, mutate())
			assert.NotNil(model.settings.peopleInferenceStatus)
			model, back := model.Update(keyEsc())
			assert.Nil(back)
			assert.False(model.settings.peopleControls.active)
		})
	}
}

func TestSettingsPeopleControlsClearsCacheWhenConflictRefreshFails(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	backend := &fakePeopleInferenceControlBackend{
		loads:      []Snapshot{settingsFixture()},
		status:     PeopleInferenceStatus{Configured: "router", ConfiguredFingerprint: "fp-old", ConfiguredEnabled: true},
		disableErr: &ConflictError{Scope: ConflictConfig, Err: errors.New("HTTP 412")},
		loadErrors: []error{nil, errors.New("daemon unavailable")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(key('d'))
	model, disable := model.Update(key('y'))
	updated, reload := model.Update(disable())
	model = updated
	require.NotNil(reload)
	model = sendSettingsMsg(t, model, reload())
	assert.Nil(model.settings.peopleInferenceStatus)
	model, back := model.Update(keyEsc())
	assert.Nil(back)
	assert.NotContains(tuitest.StripANSI(model.View()), "People inference: router")
	assert.Contains(tuitest.StripANSI(model.View()), "status could not be refreshed")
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
		loads: []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-profile", ConfiguredFingerprint: "fp-1", ConfiguredEnabled: true,
			Running: "codex-profile", RunningFingerprint: "fp-1", RunningEnabled: true, PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(key('d'))
	model, disable := model.Update(key('y'))
	require.NotNil(t, disable)

	model, cmd := model.Update(key('R'))
	assert.Nil(t, cmd, "R restarted during an unresolved change")
	assert.True(t, model.settings.peopleControls.pending)

	model = sendSettingsMsg(t, model, disable())
	assert.Contains(t, tuitest.StripANSI(model.View()), "[R] Restart")
	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	assert.False(t, model.settings.peopleControls.active)
	assert.True(t, model.settings.restarting)
}

func TestSettingsPeopleControlsWaitForSettingsToLoadBeforeRestart(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads:  []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-profile", ConfiguredFingerprint: "fp-1", PendingRestart: true},
	}
	model := newTestModel(120, 30)
	model.settingsBackend = backend
	model, loadSettings := model.Update(key(','))
	require.NotNil(t, loadSettings)
	model, loadControls := model.Update(key('i'))
	require.NotNil(t, loadControls)
	model = sendSettingsMsg(t, model, loadControls())

	model, restart := model.Update(key('R'))
	assert.Nil(t, restart, "R restarted before Settings finished loading")
	assert.False(t, model.settings.restarting)
	assert.True(t, model.settings.peopleControls.active)

	model = sendSettingsMsg(t, model, loadSettings())
	assert.False(t, model.settings.loading)
	model, restart = model.Update(key('R'))
	require.NotNil(t, restart)
	assert.True(t, model.settings.restarting)
}

func TestSettingsRestartRefreshesVisiblePeopleInferenceStatus(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-b", ConfiguredFingerprint: "fp-b", ConfiguredEnabled: true,
			Running: "codex-a", RunningFingerprint: "fp-a", RunningEnabled: true, PendingRestart: true},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(keyEsc())
	require.Contains(t, tuitest.StripANSI(model.View()), "People inference: codex-b · Running: codex-a")

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	backend.status.Running, backend.status.RunningFingerprint, backend.status.PendingRestart = "codex-b", "fp-b", false
	model = sendSettingsMsg(t, model, restart())

	view := tuitest.StripANSI(model.View())
	assert.Contains(t, view, "msgvault restarted.")
	assert.Contains(t, view, "People inference: codex-b · Running: codex-b")
	assert.NotContains(t, view, "[R] Restart")
	assert.False(t, model.settings.statusIsError)
}

func TestSettingsRestartHidesPeopleInferenceStatusThatFailsToRefresh(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-b", ConfiguredFingerprint: "fp-b", ConfiguredEnabled: true,
			Running: "codex-a", RunningFingerprint: "fp-a", RunningEnabled: true, PendingRestart: true},
		loadErrors: []error{nil, errors.New("connection refused")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(keyEsc())

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	view := strings.Join(strings.Fields(tuitest.StripANSI(model.View())), " ")
	assert.NotContains(t, view, "Running: codex-a")
	assert.NotContains(t, view, "[R] Restart")
	assert.Contains(t, view, "msgvault restarted, but a reload failed: connection refused")
	assert.Contains(t, view, "Press i to reload people inference status.")
	assert.Contains(t, view, "Relaunch msgvault tui to update whether semantic search is offered and refresh results already shown.")
	assert.True(t, model.settings.statusIsError)

	backend.status.Running, backend.status.RunningFingerprint, backend.status.PendingRestart = "codex-b", "fp-b", false
	model, load = model.Update(key('i'))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(keyEsc())
	assert.Contains(t, tuitest.StripANSI(model.View()), "People inference: codex-b · Running: codex-b")
}

func TestSettingsRestartSaysToReloadBothSettingsAndPeopleInferenceStatus(t *testing.T) {
	backend := &fakePeopleInferenceControlBackend{
		loads: []Snapshot{settingsFixture()},
		status: PeopleInferenceStatus{Configured: "codex-b", ConfiguredFingerprint: "fp-b", ConfiguredEnabled: true,
			Running: "codex-a", RunningFingerprint: "fp-a", RunningEnabled: true, PendingRestart: true},
		loadErrors: []error{nil, errors.New("load people inference status: API error (503)")},
	}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend
	model, load := model.Update(key('i'))
	model = sendSettingsMsg(t, model, load())
	model, _ = model.Update(keyEsc())

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	backend.loadErr = errors.New("connection refused")
	model = sendSettingsMsg(t, model, restart())

	view := strings.Join(strings.Fields(tuitest.StripANSI(model.View())), " ")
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
	backend := &fakePeopleInferenceControlBackend{loads: []Snapshot{restartPendingSnapshot()}}
	model := loadedSettingsModelWithBackend(t, &backend.fakeSettingsBackend)
	model.settingsBackend = backend

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	assert.Equal(t, 0, backend.loadCalls)
	assert.NotContains(t, tuitest.StripANSI(model.View()), "People inference:")
	assert.Equal(t, "msgvault restarted.\nRelaunch msgvault tui to update whether semantic search is offered and refresh results already shown.", model.settings.status)
}
