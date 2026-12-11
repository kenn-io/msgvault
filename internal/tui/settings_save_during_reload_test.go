package tui

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSettingsSaveDuringRecheckLeavesReloadFinishing(t *testing.T) {
	reloaded := restartPendingSnapshot()
	reloaded.PendingRestart = false
	backend := &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), reloaded}}
	model := loadedSettingsModelWithBackend(t, backend)
	backend.loadErr = errors.New("connection refused")
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.True(t, model.settings.reloadFailed)

	model.settings.drafts["analytics.engine"] = SettingUpdate{Key: "analytics.engine", Value: stringSettingValue("duckdb")}
	backend.loadErr = nil
	model, reload := sendKey(t, model, key('R'))
	require.NotNil(t, reload)
	model, save := sendKey(t, model, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	assert.Nil(t, save)
	model = sendSettingsMsg(t, model, reload())

	assert.False(t, model.settings.loading)
	assert.False(t, model.settings.reloadFailed)
	assert.Contains(t, model.settings.drafts, "analytics.engine")
}
