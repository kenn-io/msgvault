package settings

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/tui/render"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestSettingsLoadGenerationSurvivesCloseAndReopen(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	model := newTestModel(100, 24)
	model.settingsBackend = &fakeSettingsBackend{}

	model, firstLoad := model.Update(key(','))
	requirements.NotNil(firstLoad)
	firstRequestID := model.settings.requestID
	model, _ = model.Update(keyEsc())
	requirements.False(model.settings.active)

	model, secondLoad := model.Update(key(','))
	requirements.NotNil(secondLoad)
	secondRequestID := model.settings.requestID
	requirements.Greater(secondRequestID, firstRequestID)

	stale := settingsFixture()
	stale.Fields[0].Label = "Stale setting"
	model = sendSettingsMsg(t, model, settingsLoadedMsg{
		snapshot: stale, requestID: firstRequestID,
	})
	assertions.True(model.settings.loading)
	assertions.Empty(model.settings.fields)

	fresh := settingsFixture()
	fresh.Fields[0].Label = "Fresh setting"
	model = sendSettingsMsg(t, model, settingsLoadedMsg{
		snapshot: fresh, requestID: secondRequestID,
	})
	assertions.False(model.settings.loading)
	requirements.Len(model.settings.fields, 1)
	assertions.Equal("Fresh setting", model.settings.fields[0].Label)

	value := "sql"
	model.settings.drafts["analytics.engine"] = Update{
		Key: "analytics.engine", Value: &Value{String: &value},
	}
	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	saveRequestID := model.settings.requestID
	requirements.Greater(saveRequestID, secondRequestID)
	model = sendSettingsMsg(t, model, settingsSavedMsg{
		snapshot: fresh, requestID: saveRequestID,
	})
	model, _ = model.Update(keyEsc())
	model, thirdLoad := model.Update(key(','))
	requirements.NotNil(thirdLoad)
	assertions.Greater(model.settings.requestID, saveRequestID)
}

func TestSettingsOmitsBrowserOnlyFields(t *testing.T) {
	assertions := assert.New(t)
	snapshot := Snapshot{
		ETag: "etag-1",
		Groups: []Group{
			{ID: "browser", Label: "Browser"},
			{ID: "server", Label: "Server"},
		},
		Fields: []Field{
			{
				Key: "web.theme", Group: "browser", Label: "Theme",
				Kind: KindString, Value: stringSettingValue("dark"),
			},
			{
				Key: "server.bind_addr", Group: "server", Label: "Bind address",
				Kind: KindString, Value: stringSettingValue("127.0.0.1"),
			},
		},
	}
	model := loadedSettingsModel(t, snapshot)

	view := model.View()
	assertions.Contains(view, "Server")
	assertions.Contains(view, "Bind address")
	assertions.NotContains(view, "web.theme")
	assertions.NotContains(view, "Theme")
	assertions.NotContains(view, "Browser")
}

func TestSettingsWideAndNarrowNavigationUseTheSameDraft(t *testing.T) {
	assertions := assert.New(t)
	snapshot := Snapshot{
		ETag: "etag-1",
		Groups: []Group{
			{ID: "archive", Label: "Archive"},
			{ID: "search", Label: "Search"},
		},
		Fields: []Field{
			{
				Key: "analytics.engine", Group: "archive", Label: "Analytics engine",
				Kind: KindString, Value: stringSettingValue("auto"), Options: []string{"auto", "sql"},
			},
			{
				Key: "vector.enabled", Group: "search", Label: "Semantic search",
				Kind: KindBoolean, Value: boolSettingValue(false),
			},
		},
	}
	model := loadedSettingsModel(t, snapshot)
	assertions.Contains(model.View(), "Archive")
	assertions.Contains(model.View(), "Analytics engine")

	model, _ = model.Update(key('l'))
	assertions.Equal("search", model.settings.currentGroup())
	model, _ = model.Update(key(' '))
	require.True(t, model.settings.dirty())

	model.Resize(60, 24)
	model.settings.narrowFields = false
	categories := model.View()
	assertions.Contains(categories, "Categories")
	assertions.NotContains(categories, "Semantic search")
	model, _ = model.Update(keyEnter())
	assertions.Contains(model.View(), "Semantic search")
	assertions.Contains(model.View(), "enabled")
}

func TestSettingsRendersFieldMetadata(t *testing.T) {
	snapshot := Snapshot{
		ETag:   "etag-1",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.builder_threads", Group: "archive", Label: "Builder threads",
			Description: "Threads used for cache builds.", Kind: KindInteger,
			Value: intSettingValue(2), ReadOnly: true, RestartRequired: true,
			Validation: Validation{Hint: "Between 1 and 16."},
		}},
	}
	model := loadedSettingsModel(t, snapshot)

	view := model.View()
	assert.Contains(t, view, "Threads used for cache builds")
	assert.Contains(t, view, "read-only")
	assert.Contains(t, view, "restart required")
	assert.Contains(t, view, "Validation: Between 1 and 16")
	model, _ = model.Update(keyEnter())
	assert.False(t, model.settings.editing)
	assert.False(t, model.settings.dirty())
}

func TestSettingsSelectEditorAndSavePublishTypedDraft(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	initial := Snapshot{
		ETag:   "etag-old",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.engine", Group: "archive", Label: "Analytics engine",
			Kind: KindString, Value: stringSettingValue("auto"),
			Options: []string{"auto", "sql", "duckdb"}, RestartRequired: true,
		}},
	}
	saved := initial
	saved.ETag = "etag-new"
	saved.PendingRestart = true
	saved.Fields = append([]Field(nil), initial.Fields...)
	saved.Fields[0].Value = stringSettingValue("sql")
	backend := &fakeSettingsBackend{loads: []Snapshot{initial}, save: saved}
	model := loadedSettingsModelWithBackend(t, backend)

	model, _ = model.Update(keyEnter())
	assertions.True(model.settings.editing)
	model, _ = model.Update(key('l'))
	model, _ = model.Update(keyEnter())
	assertions.True(model.settings.dirty())
	assertions.Contains(model.View(), "sql")

	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	model = sendSettingsMsg(t, model, save())

	assertions.False(model.settings.dirty())
	assertions.Equal("etag-new", model.settings.etag)
	assertions.True(model.settings.pendingRestart)
	assertions.Contains(model.View(), "Settings saved")
	requirements.Len(backend.saves, 1)
	requirements.Len(backend.saves[0].Updates, 1)
	assertions.Equal("analytics.engine", backend.saves[0].Updates[0].Key)
	requirements.NotNil(backend.saves[0].Updates[0].Value.String)
	assertions.Equal("sql", *backend.saves[0].Updates[0].Value.String)
	assertions.Empty(backend.saves[0].Credentials)
}

func TestSettingsInvalidNumberKeepsEditorAndDraftsUnchanged(t *testing.T) {
	minimum := 1.0
	snapshot := Snapshot{
		ETag:   "etag-1",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.builder_threads", Group: "archive", Label: "Builder threads",
			Kind: KindInteger, Validation: Validation{
				Hint: "At least one thread.", Minimum: &minimum,
			},
		}},
	}
	model := loadedSettingsModel(t, snapshot)
	model, _ = model.Update(keyEnter())
	model, _ = model.Update(key('0'))
	model, _ = model.Update(keyEnter())

	assert.True(t, model.settings.editing)
	assert.False(t, model.settings.dirty())
	assert.Contains(t, model.View(), "Invalid value: value must be at least 1")
}

func TestSettingsSecretInputAndDraftNeverRenderSecretBytes(t *testing.T) {
	assertions := assert.New(t)
	const secret = "credential-must-never-render"
	snapshot := Snapshot{
		ETag:   "etag-1",
		Groups: []Group{{ID: "search", Label: "Search"}},
		Fields: []Field{{
			Key: "vector.embeddings.api_key", Group: "search", Label: "Embedding API key",
			Kind: KindSecret, CredentialID: "vector.embeddings",
			Secret: &SecretSettingState{Configured: true, Source: "environment"},
		}},
	}
	model := loadedSettingsModel(t, snapshot)
	assertions.Contains(model.settingsFooter(), "[x] Clear")

	model, _ = model.Update(keyEnter())
	for _, r := range secret {
		model, _ = model.Update(key(r))
		assertions.NotContains(model.View(), secret)
	}
	editingView := model.View()
	assertions.NotContains(editingView, secret)
	assertions.Contains(editingView, "*")

	model, _ = model.Update(keyEnter())
	committedView := model.View()
	assertions.NotContains(committedView, secret)
	assertions.Contains(committedView, "configured")
	assertions.Contains(committedView, "environment")
}

func TestSettingsProviderCredentialClearExplainsEnvironmentFallback(t *testing.T) {
	model := loadedSettingsModel(t, Snapshot{
		ETag:           "config-current",
		CredentialETag: "credentials-current",
		Groups:         []Group{{ID: "search", Label: "Search"}},
		Fields: []Field{{
			Key: "vector.embeddings.api_key", Group: "search", Label: "Embedding API key",
			Kind: KindSecret, CredentialID: "vector.embeddings",
			Secret: &SecretSettingState{Configured: true, Source: "environment"},
		}},
	})

	model, _ = model.Update(key('x'))
	field, ok := model.settings.selectedField()
	require.True(t, ok)
	display := model.secretSettingDisplay(field)
	assert.Contains(t, display, "environment may remain")
	assert.NotContains(t, display, "not configured after save")
}

func TestSettingsLegacyConfigSecretUsesConfigLaneAndCtrlSSavesActiveEditor(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	const secret = "config-secret-must-never-render"
	initial := Snapshot{
		ETag:           "config-old",
		CredentialETag: "credentials-current",
		Groups:         []Group{{ID: "integrations", Label: "Integrations"}},
		Fields: []Field{{
			Key: "integrations.tasks.api_key", Group: "integrations", Label: "Tasks API key",
			Kind: KindSecret, Secret: &SecretSettingState{Configured: false, Source: "none"},
		}},
	}
	saved := initial
	saved.ETag = "config-new"
	saved.Fields = append([]Field(nil), initial.Fields...)
	saved.Fields[0].Secret = &SecretSettingState{Configured: true, Source: "stored"}
	backend := &fakeSettingsBackend{loads: []Snapshot{initial}, save: saved}
	model := loadedSettingsModelWithBackend(t, backend)

	model, _ = model.Update(keyEnter())
	for _, r := range secret {
		model, _ = model.Update(key(r))
	}
	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	model = sendSettingsMsg(t, model, save())

	assertions.False(model.settings.editing)
	assertions.False(model.settings.dirty())
	assertions.NotContains(model.View(), secret)
	requirements.Len(backend.saves, 1)
	assertions.Equal("config-old", backend.saves[0].ConfigETag)
	assertions.Empty(backend.saves[0].Updates)
	assertions.Empty(backend.saves[0].Credentials)
	requirements.Len(backend.saves[0].ConfigSecrets, 1)
	assertions.Equal(ConfigSecretUpdate{
		Key: "integrations.tasks.api_key", Action: "set", Value: secret,
	}, backend.saves[0].ConfigSecrets[0])
}

func TestSettingsErrorRedactionHandlesOverlappingSecretDrafts(t *testing.T) {
	const (
		configSecret   = "shared-secret-prefix"
		providerSecret = "shared-secret-prefix-provider-tail"
	)
	model := loadedSettingsModel(t, Snapshot{
		Groups: []Group{{ID: "integrations", Label: "Integrations"}},
		Fields: []Field{
			{
				Key: "integrations.tasks.api_key", Group: "integrations", Label: "Tasks API key",
				Kind: KindSecret, Secret: &SecretSettingState{},
			},
			{
				Key: "vector.embeddings.api_key", Group: "integrations", Label: "Embedding API key",
				Kind: KindSecret, CredentialID: "vector.embeddings", Secret: &SecretSettingState{},
			},
		},
	})
	model.settings.configSecretDrafts["integrations.tasks.api_key"] = ConfigSecretUpdate{
		Key: "integrations.tasks.api_key", Action: "set", Value: configSecret,
	}
	model.settings.credentialDrafts["vector.embeddings.api_key"] = CredentialUpdate{
		Key: "vector.embeddings.api_key", CredentialID: "vector.embeddings",
		Action: "set", Value: providerSecret,
	}

	redacted := model.redactSettingsSecrets("save failed: " + providerSecret + " and " + configSecret)

	assert.Equal(t, "save failed: [redacted] and [redacted]", redacted)
}

func TestSettingsEscapeRequiresDiscardConfirmationWhenDirty(t *testing.T) {
	assertions := assert.New(t)
	snapshot := Snapshot{
		ETag:   "etag-1",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.auto_build_cache", Group: "archive", Label: "Build cache automatically",
			Kind: KindBoolean, Value: boolSettingValue(true),
		}},
	}
	model := loadedSettingsModel(t, snapshot)

	model, _ = model.Update(key(' '))
	assertions.True(model.settings.dirty())
	assertions.Contains(model.View(), "Settings *")

	model, _ = model.Update(keyEsc())
	assertions.True(model.settings.active)
	assertions.True(model.settings.confirmDiscard)
	assertions.Contains(model.View(), "Discard unsaved changes")

	model, _ = model.Update(keyEnter())
	assertions.True(model.settings.active)
	assertions.True(model.settings.confirmDiscard)

	model, _ = model.Update(key('y'))
	assertions.False(model.settings.active)

}

func TestSettingsEscapeCannotCloseWhileSaveIsInProgress(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	model := loadedSettingsModel(t, Snapshot{
		ETag:   "etag-1",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.auto_build_cache", Group: "archive", Label: "Build cache automatically",
			Kind: KindBoolean, Value: boolSettingValue(true),
		}},
	})
	model, _ = model.Update(key(' '))
	requirements.True(model.settings.dirty())
	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	requirements.True(model.settings.saving)

	model, _ = model.Update(keyEsc())

	assertions.True(model.settings.active)
	assertions.True(model.settings.saving)
	assertions.False(model.settings.confirmDiscard)
	assertions.Contains(model.View(), "Save in progress")
}

func TestSettingsCategoriesScrollToKeepCursorVisible(t *testing.T) {
	model := newTestModel(60, 10)
	model.settings.groups = []Group{
		{ID: "one", Label: "Category one"},
		{ID: "two", Label: "Category two"},
		{ID: "three", Label: "Category three"},
		{ID: "four", Label: "Category four"},
		{ID: "five", Label: "Category five"},
		{ID: "six", Label: "Category six"},
	}
	model.settings.groupCursor = 5

	view := tuitest.StripANSI(model.renderSettingsCategories(30, 4))

	assert.Contains(t, view, "Category six")
	assert.NotContains(t, view, "Category one")
}

func TestSettingsConflictReloadsLatestETagAndRetainsDrafts(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	initial := Snapshot{
		ETag:   "etag-old",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.auto_build_cache", Group: "archive", Label: "Build cache automatically",
			Kind: KindBoolean, Value: boolSettingValue(true),
		}},
	}
	latest := initial
	latest.ETag = "etag-latest"
	backend := &fakeSettingsBackend{
		loads:   []Snapshot{initial, latest},
		saveErr: &ConflictError{Scope: ConflictConfig, Err: errors.New("stale settings")},
	}
	model := loadedSettingsModelWithBackend(t, backend)
	model, _ = model.Update(key(' '))
	requirements.True(model.settings.dirty())

	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	model = sendSettingsMsg(t, model, save())

	assertions.Equal("etag-latest", model.settings.etag)
	assertions.True(model.settings.dirty(), "the user's local draft must survive conflict recovery")
	assertions.Contains(model.View(), "Drafts kept")
	requirements.Len(backend.saves, 1)
	assertions.Equal("etag-old", backend.saves[0].ConfigETag)
	assertions.Len(backend.saves[0].Updates, 1)
	assertions.Empty(backend.saves[0].Credentials)
}

func TestSettingsConflictDropsNewlyReadOnlyDrafts(t *testing.T) {
	initial := Snapshot{
		ETag: "old", Groups: []Group{{ID: "search", Label: "Search"}},
		Fields: []Field{
			{Key: "vector.enabled", Group: "search", Kind: KindBoolean, Value: boolSettingValue(false)},
			{Key: "vector.embeddings.api_key", Group: "search", Kind: KindSecret, CredentialID: "vector.embeddings", Secret: &SecretSettingState{}},
			{Key: "vector.embeddings.batch_size", Group: "search", Kind: KindInteger, Value: intSettingValue(4)},
		},
	}
	latest := initial
	latest.Fields = append([]Field(nil), initial.Fields...)
	latest.Fields[0].ReadOnly = true
	latest.Fields[1].ReadOnly = true
	backend := &fakeSettingsBackend{loads: []Snapshot{initial, latest}, saveErr: &ConflictError{Scope: ConflictConfig}}
	model := loadedSettingsModelWithBackend(t, backend)
	model.settings.drafts["vector.enabled"] = Update{Key: "vector.enabled", Value: boolSettingValue(true)}
	model.settings.drafts["vector.embeddings.batch_size"] = Update{Key: "vector.embeddings.batch_size", Value: intSettingValue(8)}
	model.settings.credentialDrafts["vector.embeddings.api_key"] = CredentialUpdate{Key: "vector.embeddings.api_key", CredentialID: "vector.embeddings", Action: "set", Value: "secret"}
	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	require.NotNil(t, save)
	model = sendSettingsMsg(t, model, save())
	assert.NotContains(t, model.settings.drafts, "vector.enabled")
	assert.Empty(t, model.settings.credentialDrafts)
	assert.Contains(t, model.settings.drafts, "vector.embeddings.batch_size")
	model, _ = model.Update(key(' '))
	assert.NotContains(t, model.settings.drafts, "vector.enabled")
}

func TestSettingsCredentialConflictUsesCredentialETagAndRetainsSecretDraft(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	const secret = "stale-credential-draft-must-not-render"
	initial := Snapshot{
		ETag:           "config-etag",
		CredentialETag: "credential-old",
		Groups:         []Group{{ID: "search", Label: "Search"}},
		Fields: []Field{{
			Key: "vector.embeddings.api_key", Group: "search", Label: "Embedding API key",
			Kind: KindSecret, CredentialID: "vector.embeddings",
			Secret: &SecretSettingState{Configured: false},
		}},
	}
	latest := initial
	latest.CredentialETag = "credential-latest"
	backend := &fakeSettingsBackend{
		loads: []Snapshot{initial, latest},
		saveErr: &ConflictError{
			Scope: ConflictCredentials,
			Err:   errors.New("credential store changed"),
		},
	}
	model := loadedSettingsModelWithBackend(t, backend)
	model, _ = model.Update(keyEnter())
	for _, r := range secret {
		model, _ = model.Update(key(r))
	}
	model, _ = model.Update(keyEnter())

	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	model = sendSettingsMsg(t, model, save())

	assertions.Equal("credential-latest", model.settings.credentialETag)
	assertions.True(model.settings.dirty())
	assertions.NotContains(model.View(), secret)
	assertions.Contains(model.View(), "Drafts kept")
	requirements.Len(backend.saves, 1)
	assertions.Equal("config-etag", backend.saves[0].ConfigETag)
	assertions.Equal("credential-old", backend.saves[0].CredentialETag)
	assertions.Empty(backend.saves[0].Updates, "secret writes must not use PATCH settings updates")
	requirements.Len(backend.saves[0].Credentials, 1)
	assertions.Equal("vector.embeddings.api_key", backend.saves[0].Credentials[0].Key)
	assertions.Equal("vector.embeddings", backend.saves[0].Credentials[0].CredentialID)
}

func TestSettingsPartialSaveDropsSavedDraftsAndKeepsFailedCredentialDraft(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	const secret = "partial-save-secret-must-not-render"
	initial := Snapshot{
		ETag:           "config-old",
		CredentialETag: "credential-old",
		Groups: []Group{
			{ID: "archive", Label: "Archive"},
			{ID: "search", Label: "Search"},
		},
		Fields: []Field{
			{
				Key: "analytics.auto_build_cache", Group: "archive", Label: "Build cache automatically",
				Kind: KindBoolean, Value: boolSettingValue(true),
			},
			{
				Key: "vector.embeddings.api_key", Group: "search", Label: "Embedding API key",
				Kind: KindSecret, CredentialID: "vector.embeddings",
				Secret: &SecretSettingState{Configured: false},
			},
		},
	}
	latest := initial
	latest.ETag = "config-latest"
	latest.Fields = append([]Field(nil), initial.Fields...)
	latest.Fields[0].Value = boolSettingValue(false)
	backend := &fakeSettingsBackend{
		loads: []Snapshot{initial, latest},
		saveErr: &PartialSaveError{
			SavedKeys: []string{"analytics.auto_build_cache"},
			Err:       errors.New("credential store unavailable"),
		},
	}
	model := loadedSettingsModelWithBackend(t, backend)
	model, _ = model.Update(key(' '))
	model, _ = model.Update(key('l'))
	model, _ = model.Update(keyEnter())
	for _, r := range secret {
		model, _ = model.Update(key(r))
	}
	model, _ = model.Update(keyEnter())
	requirements.True(model.settings.dirty())

	model, save := model.Update(tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
	requirements.NotNil(save)
	model = sendSettingsMsg(t, model, save())

	assertions.NotContains(model.View(), secret)
	assertions.Contains(model.View(), "Some settings were saved")
	assertions.Contains(model.View(), "Remaining drafts kept")
	assertions.NotContains(model.settings.drafts, "analytics.auto_build_cache")
	assertions.Contains(model.settings.credentialDrafts, "vector.embeddings.api_key")
	requirements.Len(backend.saves, 1)
	assertions.Len(backend.saves[0].Updates, 1)
	assertions.Len(backend.saves[0].Credentials, 1)
}

type fakeSettingsBackend struct {
	loads     []Snapshot
	loadIndex int
	loadErr   error
	saveErr   error
	save      Snapshot
	saves     []fakeSettingsSave

	restartErr error
	restarts   int
	loadStalls bool
}

func (b *fakeSettingsBackend) RestartDaemon(context.Context) error {
	b.restarts++
	return b.restartErr
}

type fakeSettingsSave struct {
	SaveRequest
}

func (b *fakeSettingsBackend) LoadSettings(ctx context.Context) (Snapshot, error) {
	if b.loadStalls {
		<-ctx.Done()
		return Snapshot{}, ctx.Err()
	}
	if b.loadErr != nil {
		return Snapshot{}, b.loadErr
	}
	if len(b.loads) == 0 {
		return Snapshot{}, nil
	}
	index := min(b.loadIndex, len(b.loads)-1)
	b.loadIndex++
	return b.loads[index], nil
}

func (b *fakeSettingsBackend) SaveSettings(
	_ context.Context,
	request SaveRequest,
) (Snapshot, error) {
	b.saves = append(b.saves, fakeSettingsSave{SaveRequest: request})
	if b.saveErr != nil {
		return Snapshot{}, b.saveErr
	}
	return b.save, nil
}

func settingsFixture() Snapshot {
	return Snapshot{
		ETag:   "etag-1",
		Groups: []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.engine", Group: "archive", Label: "Analytics engine",
			Kind: KindString, Value: stringSettingValue("auto"),
		}},
	}
}

func loadedSettingsModel(t *testing.T, snapshot Snapshot) Model {
	t.Helper()
	return loadedSettingsModelWithBackend(t, &fakeSettingsBackend{loads: []Snapshot{snapshot}})
}

func loadedSettingsModelWithBackend(t *testing.T, backend *fakeSettingsBackend) Model {
	t.Helper()
	model := newTestModel(120, 30)
	model.settingsBackend = backend
	model, load := model.Update(key(','))
	require.NotNil(t, load)
	return sendSettingsMsg(t, model, load())
}

func sendSettingsMsg(t *testing.T, model Model, msg tea.Msg) Model {
	t.Helper()
	updated, _ := model.Update(msg)
	return updated
}

func stringSettingValue(value string) *Value {
	return &Value{String: &value}
}

func boolSettingValue(value bool) *Value {
	return &Value{Boolean: &value}
}

func intSettingValue(value int) *Value {
	return &Value{Integer: &value}
}

func TestSecretSettingDisplayShowsTheDaemonHint(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		secret *SecretSettingState
		want   string
	}{
		{name: "hint and source", secret: &SecretSettingState{Configured: true, Source: "stored", Hint: "sk-…x9Q"}, want: "sk-…x9Q (stored)"},
		{name: "hint without source", secret: &SecretSettingState{Configured: true, Hint: "tes…key"}, want: "tes…key"},
		{name: "set without hint", secret: &SecretSettingState{Configured: true, Source: "environment"}, want: "configured (environment)"},
		{name: "control characters are stripped", secret: &SecretSettingState{Configured: true, Hint: "sk-\x1b[31m…x9Q"}, want: "sk-…x9Q"},
		{name: "not set", secret: &SecretSettingState{Configured: false}, want: "not configured"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			model := Model{}
			assert.Equal(t, tc.want, model.secretSettingDisplay(Field{Key: "k", Kind: KindSecret, Secret: tc.secret}))
		})
	}
}

func restartPendingSnapshot() Snapshot {
	return Snapshot{
		ETag:           "etag-1",
		PendingRestart: true,
		Groups:         []Group{{ID: "archive", Label: "Archive"}},
		Fields: []Field{{
			Key: "analytics.engine", Group: "archive", Label: "Analytics engine",
			Kind: KindString, Value: stringSettingValue("sql"), RestartRequired: true,
		}},
	}
}

func TestSettingsRestartWithRStaysInSettings(t *testing.T) {
	pending := restartPendingSnapshot()
	pending.Groups = append(pending.Groups, Group{ID: "search", Label: "Search"})
	pending.Fields = append(pending.Fields,
		Field{Key: "search.a", Group: "search", Label: "Search A", Kind: KindString, Value: stringSettingValue("a")},
		Field{Key: "search.b", Group: "search", Label: "Search B", Kind: KindString, Value: stringSettingValue("b")},
	)
	restarted := pending
	restarted.PendingRestart = false
	backend := &fakeSettingsBackend{loads: []Snapshot{pending, restarted}}
	model := loadedSettingsModelWithBackend(t, backend)

	model.settings.groupCursor, model.settings.rowCursor = 1, 1

	assert.Contains(t, model.View(), "[R] Restart")
	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	view := model.View()
	assert.Contains(t, view, "Restarting msgvault: stopping running syncs and waiting for open searches…")
	assert.Contains(t, view, "Search B")
	assert.Contains(t, view, "[Ctrl+C] Quit")
	for _, k := range []tea.KeyPressMsg{key('p'), key('i'), key('R'), keyEsc()} {
		var cmd tea.Cmd
		model, cmd = model.Update(k)
		assert.Nil(t, cmd)
	}
	assert.True(t, model.settings.active)

	model = sendSettingsMsg(t, model, restart())

	assert.Equal(t, 1, backend.restarts)
	assert.Equal(t, "msgvault restarted.\nRelaunch msgvault tui to update whether semantic search is offered and refresh results already shown.", model.settings.status)
	assert.False(t, model.settings.statusIsError)
	assert.Equal(t, 1, model.settings.groupCursor)
	assert.Equal(t, 1, model.settings.rowCursor)

	view = model.View()
	assert.Contains(t, view, "msgvault restarted.")
	assert.NotContains(t, view, "[R] Restart")

	model, _ = model.Update(keyEsc())
	assert.False(t, model.settings.active)

}

func TestSettingsRestartFailureKeepsManualSteps(t *testing.T) {
	backend := &fakeSettingsBackend{
		loads:      []Snapshot{restartPendingSnapshot()},
		restartErr: errors.New("msgvault couldn't restart: Restart is not available"),
	}
	model := loadedSettingsModelWithBackend(t, backend)

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	assert.True(t, model.settings.statusIsError)
	view := strings.Join(strings.Fields(model.View()), " ")
	assert.Contains(t, view, "msgvault couldn't restart: Restart is not available")
	assert.Contains(t, view, "msgvault daemon restart")
	assert.Contains(t, view, "Press R to try again once the problem above is fixed.")

	_, retry := model.Update(key('R'))
	require.NotNil(t, retry)
}

func TestSettingsRestartUnconfirmedSaysToReopenSettings(t *testing.T) {
	backend := &fakeSettingsBackend{
		loads:      []Snapshot{restartPendingSnapshot()},
		restartErr: fmt.Errorf("%w after 2 minutes. Run msgvault daemon status to check", ErrRestartUnconfirmed),
	}
	model := loadedSettingsModelWithBackend(t, backend)

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	assert.True(t, model.settings.statusIsError)
	view := strings.Join(strings.Fields(model.View()), " ")
	assert.Contains(t, view, "msgvault restart not confirmed after 2 minutes. Run msgvault daemon status to check")
	assert.NotContains(t, view, "msgvault daemon restart")
	assert.NotContains(t, view, "Press R to")
	assert.NotContains(t, view, "[R]")
	assert.Contains(t, view, "Press Esc, then [,] to reload Settings.")

	_, cmd := model.Update(key('R'))
	assert.Nil(t, cmd)
	assert.Equal(t, 1, backend.restarts)
}

func TestSettingsRestartRefusesUnsavedEdits(t *testing.T) {
	backend := &fakeSettingsBackend{loads: []Snapshot{restartPendingSnapshot()}}
	model := loadedSettingsModelWithBackend(t, backend)
	model.settings.drafts["analytics.engine"] = Update{Key: "analytics.engine", Value: stringSettingValue("duckdb")}

	model, cmd := model.Update(key('R'))

	assert.Nil(t, cmd)
	view := strings.Join(strings.Fields(model.View()), " ")
	assert.Contains(t, view, "Save your changes, then press R to restart msgvault.")
	assert.NotContains(t, view, "[R] Restart")
}

func TestSettingsRestartReloadFailureSaysToReopenSettings(t *testing.T) {
	reloaded := restartPendingSnapshot()
	reloaded.PendingRestart = false
	reloaded.Fields[0].Value = stringSettingValue("duckdb")
	backend := &fakeSettingsBackend{loads: []Snapshot{restartPendingSnapshot(), reloaded}}
	model := loadedSettingsModelWithBackend(t, backend)
	backend.loadErr = errors.New("connection refused")

	model, restart := model.Update(key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())

	assert.True(t, model.settings.statusIsError)
	view := strings.Join(strings.Fields(model.View()), " ")
	assert.Contains(t, view, "msgvault restarted, but settings didn't reload: connection refused")
	assert.NotContains(t, view, "Restart pending")
	assert.NotContains(t, view, "[R]")
	assert.Contains(t, view, "Press Esc, then [,] to reload Settings.")

	backend.loadErr = nil
	model, _ = model.Update(keyEsc())
	require.False(t, model.settings.active)
	model, load := model.Update(key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())

	assert.Equal(t, 1, backend.restarts)
	assert.False(t, model.settings.statusIsError)
	view = model.View()
	assert.Contains(t, view, "duckdb")
	assert.NotContains(t, view, "didn't reload")
}

func TestSettingsRestartStopsWaitingOnStalledChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &fakeSettingsBackend{loads: []Snapshot{restartPendingSnapshot()}}
		model := loadedSettingsModelWithBackend(t, backend)
		backend.loadStalls = true

		model, restart := model.Update(key('R'))
		require.NotNil(t, restart)
		model = sendSettingsMsg(t, model, restart())

		assert.False(t, model.settings.restarting)
		assert.True(t, model.settings.statusIsError)
		assert.NotContains(t, model.View(), "Restarting msgvault")
	})
}

func TestSettingsRestartSaysToRelaunchTUI(t *testing.T) {
	const relaunch = "Relaunch msgvault tui to update whether semantic search is offered and refresh results already shown."
	for _, tt := range []struct {
		name       string
		restartErr error
		loadErr    error
	}{
		{name: "confirmed"},
		{name: "unconfirmed", restartErr: fmt.Errorf("%w after 2 minutes", ErrRestartUnconfirmed)},
		{name: "settings reload failed", loadErr: errors.New("connection refused")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			backend := &fakeSettingsBackend{loads: []Snapshot{restartPendingSnapshot()}, restartErr: tt.restartErr}
			model := loadedSettingsModelWithBackend(t, backend)
			backend.loadErr = tt.loadErr

			model, restart := model.Update(key('R'))
			require.NotNil(t, restart)
			model = sendSettingsMsg(t, model, restart())

			assert.True(t, strings.HasSuffix(model.settings.status, "\n"+relaunch), model.settings.status)
		})
	}
}

func newTestModel(width, height int) Model {
	styles := render.NewStyles(false)
	m := New(nil, &styles)
	m.Resize(width, height)
	return m
}

func key(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Text: string(r)} }
func keyEnter() tea.KeyPressMsg  { return tea.KeyPressMsg{Code: tea.KeyEnter} }
func keyEsc() tea.KeyPressMsg    { return tea.KeyPressMsg{Code: tea.KeyEscape} }
