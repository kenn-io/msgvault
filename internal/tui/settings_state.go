package tui

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/query"
)

// SettingsBackend is the daemon settings boundary used by the TUI. The TUI
// intentionally owns these provider-neutral types instead of depending on a
// generated HTTP client contract.
type SettingsBackend interface {
	LoadSettings(ctx context.Context) (SettingsSnapshot, error)
	SaveSettings(ctx context.Context, request SettingsSaveRequest) (SettingsSnapshot, error)
	// RestartDaemon restarts the daemon and returns once the new process
	// answers.
	RestartDaemon(ctx context.Context) error
}

// SettingsConflictScope identifies which optimistic-concurrency token became
// stale. Config and provider credentials are separate persistence domains.
type SettingsConflictScope string

const (
	SettingsConflictConfig            SettingsConflictScope = "config"
	SettingsConflictCredentials       SettingsConflictScope = "credentials"
	SettingsConflictPeopleCredentials SettingsConflictScope = "people_credentials"
)

// ErrRestartUnconfirmed reports that a restart request got no confirmation in
// time, so the daemon may still be restarting, may have stopped, or may never
// have received the request.
var ErrRestartUnconfirmed = errors.New("msgvault restart not confirmed")

// SettingsConflictError reports an optimistic-concurrency conflict. The TUI
// reloads the latest snapshot and reapplies the user's unsaved drafts.
type SettingsConflictError struct {
	Scope SettingsConflictScope
	Err   error
}

func (e *SettingsConflictError) Error() string {
	if e == nil || e.Err == nil {
		return "settings changed concurrently"
	}
	return e.Err.Error()
}

func (e *SettingsConflictError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// SettingsPartialSaveError reports that the backend committed only a subset
// of the requested keys. SavedKeys lets the TUI clear those drafts while
// retaining every mutation that still needs attention.
type SettingsPartialSaveError struct {
	SavedKeys []string
	Err       error
}

func (e *SettingsPartialSaveError) Error() string {
	if e == nil || e.Err == nil {
		return "settings were only partially saved"
	}
	return e.Err.Error()
}

func (e *SettingsPartialSaveError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// SettingKind identifies the editor and renderer for one setting.
type SettingKind string

const (
	SettingKindString      SettingKind = "string"
	SettingKindInteger     SettingKind = "integer"
	SettingKindNumber      SettingKind = "number"
	SettingKindBoolean     SettingKind = "boolean"
	SettingKindStringArray SettingKind = "string_array"
	SettingKindSecret      SettingKind = "secret"
)

// SettingsGroup is a daemon-described settings category.
type SettingsGroup struct {
	ID    string
	Label string
}

// SettingValidation describes safe, non-secret input constraints.
type SettingValidation struct {
	Hint     string
	Required bool
	Minimum  *float64
	Maximum  *float64
}

// SecretSettingState is the only secret state that may be loaded or rendered.
// Secret values themselves are write-only; Hint is the daemon's masked
// "sk-…x9Q" form of a set key, empty when it gives none.
type SecretSettingState struct {
	Configured bool
	Source     string
	Hint       string
}

// SettingValue mirrors the daemon's explicit scalar union without importing a
// generated API package into the TUI.
type SettingValue struct {
	String  *string
	Integer *int
	Number  *float64
	Boolean *bool
	Strings *[]string
}

// SettingField describes one daemon-managed setting.
type SettingField struct {
	Key             string
	CredentialID    string
	Group           string
	Label           string
	Description     string
	Kind            SettingKind
	Value           *SettingValue
	Secret          *SecretSettingState
	Options         []string
	ReadOnly        bool
	RestartRequired bool
	Validation      SettingValidation
}

// SettingsSnapshot is one ETag-addressed settings read.
type SettingsSnapshot struct {
	ETag           string
	CredentialETag string
	Groups         []SettingsGroup
	Fields         []SettingField
	PendingRestart bool
}

// CredentialUpdate is a write-only provider-credential mutation. It is kept
// separate from SettingUpdate so callers cannot accidentally send secrets to
// PATCH /settings.
type CredentialUpdate struct {
	Key          string
	CredentialID string
	Action       string
	Value        string
}

// ConfigSecretUpdate is a write-only legacy config-file secret mutation. It
// uses PATCH /settings and the config ETag, unlike provider credentials.
type ConfigSecretUpdate struct {
	Key    string
	Action string
	Value  string
}

// SettingUpdate is one non-secret PATCH /settings mutation.
type SettingUpdate struct {
	Key   string
	Value *SettingValue
}

// SettingsSaveRequest carries both concurrency tokens while keeping config
// and credential mutations on distinct lanes for the daemon adapter.
type SettingsSaveRequest struct {
	ConfigETag     string
	CredentialETag string
	Updates        []SettingUpdate
	ConfigSecrets  []ConfigSecretUpdate
	Credentials    []CredentialUpdate
}

type settingsState struct {
	active                bool
	codex                 codexSettingsState
	peopleControls        peopleInferenceControlState
	peopleInferenceStatus *PeopleInferenceStatus
	loading               bool
	saving                bool
	restarting            bool
	restartFailed         bool
	reloadFailed          bool
	confirmDiscard        bool
	narrowFields          bool
	scrollOffset          int

	groups             []SettingsGroup
	fields             []SettingField
	etag               string
	credentialETag     string
	pendingRestart     bool
	groupCursor        int
	rowCursor          int
	drafts             map[string]SettingUpdate
	configSecretDrafts map[string]ConfigSecretUpdate
	credentialDrafts   map[string]CredentialUpdate
	status             string
	statusIsError      bool
	requestID          uint64

	editing     bool
	editKey     string
	editOptions []string
	editOption  int
	editor      textinput.Model
}

func newSettingsState() settingsState {
	input := textinput.New()
	input.CharLimit = 2048
	input.SetWidth(48)
	return settingsState{
		drafts:             make(map[string]SettingUpdate),
		configSecretDrafts: make(map[string]ConfigSecretUpdate),
		credentialDrafts:   make(map[string]CredentialUpdate),
		editor:             input,
	}
}

func (s settingsState) dirty() bool {
	return len(s.drafts) > 0 || len(s.configSecretDrafts) > 0 || len(s.credentialDrafts) > 0
}

// settingsShortcutAvailable reports whether comma is a shell command in the
// current interaction state. Active text inputs own printable characters.
func (m Model) settingsShortcutAvailable() bool {
	if m.modal != modalNone {
		return false
	}
	switch m.mode {
	case modePeople:
		if m.peopleState.form.overlay != peopleOverlayNone || m.peopleState.searchActive {
			return false
		}
		if (m.peopleState.level == peopleLevelMessage ||
			m.peopleState.level == peopleLevelActivityMessage) && m.detailSearchActive {
			return false
		}
		return m.peopleState.level != peopleLevelMeetingDetail || !m.meetingState.detailSearchActive
	case modeMeetings:
		return !m.meetingState.searchActive &&
			(m.meetingState.level != meetingLevelDetail || !m.meetingState.detailSearchActive)
	case modeTexts:
		return !m.inlineSearchActive &&
			(m.textState.level != textLevelDetail || !m.detailSearchActive)
	default:
		return !m.inlineSearchActive &&
			(m.level != levelMessageDetail || !m.detailSearchActive)
	}
}

func (s settingsState) currentGroup() string {
	if s.groupCursor < 0 || s.groupCursor >= len(s.groups) {
		return ""
	}
	return s.groups[s.groupCursor].ID
}

func (s settingsState) currentFields() []SettingField {
	group := s.currentGroup()
	result := make([]SettingField, 0)
	for _, field := range s.fields {
		if field.Group == group {
			result = append(result, field)
		}
	}
	return result
}

func (s settingsState) selectedField() (SettingField, bool) {
	fields := s.currentFields()
	if s.rowCursor < 0 || s.rowCursor >= len(fields) {
		return SettingField{}, false
	}
	return fields[s.rowCursor], true
}

type settingsLoadedMsg struct {
	snapshot  SettingsSnapshot
	err       error
	requestID uint64
}

type settingsSavedMsg struct {
	snapshot  SettingsSnapshot
	err       error
	requestID uint64
	conflict  bool
	partial   bool
	savedKeys []string
	reloadErr error
}

type settingsRestartedMsg struct {
	err         error
	requestID   uint64
	snapshot    SettingsSnapshot
	reloadErr   error
	semantic    query.SemanticMessageSearcher
	semanticErr error
}

// settingsSemanticCheckedMsg carries the result of rechecking semantic search
// after a restart left it unchecked.
type settingsSemanticCheckedMsg struct {
	requestID uint64
	semantic  query.SemanticMessageSearcher
	err       error
}

// settingsRestartCheckTimeout bounds settings loads and the semantic search
// check, so a stalled request can't leave Settings waiting.
const settingsRestartCheckTimeout = 15 * time.Second

func (m Model) openSettings() (tea.Model, tea.Cmd) {
	m.settings = newSettingsState()
	m.settings.active = true
	return m.reloadSettings()
}

// reloadSettings loads settings again, keeping the rest of the Settings state.
func (m Model) reloadSettings() (tea.Model, tea.Cmd) {
	m.settings.loading = true
	m.settings.status, m.settings.statusIsError = "", false
	m.settingsRequestID++
	m.settings.requestID = m.settingsRequestID
	requestID := m.settingsRequestID
	backend := m.settingsBackend
	if backend == nil {
		return m, func() tea.Msg {
			return settingsLoadedMsg{err: errors.New("settings are unavailable"), requestID: requestID}
		}
	}
	return m, func() tea.Msg { return loadSettingsWithin(backend, requestID) }
}

// loadSettingsWithin loads settings, giving up when the daemon takes too long
// to answer.
func loadSettingsWithin(backend SettingsBackend, requestID uint64) settingsLoadedMsg {
	ctx, cancel := context.WithTimeout(context.Background(), settingsRestartCheckTimeout)
	defer cancel()
	snapshot, err := backend.LoadSettings(ctx)
	return settingsLoadedMsg{snapshot: snapshot, err: settingsCheckError(err), requestID: requestID}
}

func (m Model) handleSettingsLoaded(msg settingsLoadedMsg) (tea.Model, tea.Cmd) {
	if !m.settings.active || msg.requestID != m.settings.requestID {
		return m, nil
	}
	m.settings.loading = false
	if !m.settings.codex.active && !m.settings.peopleControls.active {
		m.settings.scrollOffset = 0
	}
	return m.settingsLoadResult(msg)
}

// settingsLoadResult shows a failed load as an error, and says so when R's
// reload of settings that failed to load now succeeds.
func (m Model) settingsLoadResult(msg settingsLoadedMsg) (tea.Model, tea.Cmd) {
	retried := m.settings.reloadFailed
	if m.settings.reloadFailed = msg.err != nil; m.settings.reloadFailed {
		m.settings.status, m.settings.statusIsError = "Could not load settings: "+msg.err.Error(), true
		return m, nil
	}
	m.applySettingsSnapshot(msg.snapshot, retried)
	if retried {
		return m.settingsReloaded()
	}
	return m, nil
}

// settingsReloaded ends a successful R reload: it says so, then redoes the
// semantic search check a failed or unconfirmed restart left pending.
func (m Model) settingsReloaded() (tea.Model, tea.Cmd) {
	m.settings.status, m.settings.statusIsError = "Settings reloaded.", false
	if m.settingsRecheckOffered() {
		return m.recheckSettingsSemantic()
	}
	return m, nil
}

// settingsRestartPending reports whether main Settings says the daemon needs
// a restart.
func (m Model) settingsRestartPending() bool {
	return m.settings.pendingRestart ||
		(m.settings.peopleInferenceStatus != nil && m.settings.peopleInferenceStatus.PendingRestart)
}

// settingsRestartOffered reports whether R restarts the daemon from the
// current Settings screen: Settings has loaded, the screen shows a pending
// restart, and nothing there is unfinished.
func (m Model) settingsRestartOffered() bool {
	if m.settingsBackend == nil || m.settings.restarting || m.settings.loading {
		return false
	}
	s := m.settings
	switch {
	case s.peopleControls.active:
		c := s.peopleControls
		return c.status != nil && c.status.PendingRestart &&
			!c.loading && !c.pending && c.confirm == "" && !s.dirty()
	case s.codex.active:
		return s.codex.stage == "selected" && s.codex.status.PendingRestart && !s.dirty()
	default:
		return m.settingsRestartPending() &&
			!s.saving && !s.editing && !s.confirmDiscard && !s.dirty()
	}
}

func (m Model) restartSettingsDaemon() (tea.Model, tea.Cmd) {
	var closeCmd tea.Cmd
	if m.settings.peopleControls.active {
		m = m.closePeopleInferenceControls()
	}
	if m.settings.codex.active {
		m, closeCmd = m.closeCodexSettings()
	}
	m.settings.restarting = true
	m.settings.restartFailed = false
	m.settings.status = ""
	m.settings.scrollOffset = 0
	m.settingsRequestID++
	m.settings.requestID = m.settingsRequestID
	requestID := m.settingsRequestID
	backend := m.settingsBackend
	refreshSemantic := m.refreshSemantic
	return m, tea.Batch(closeCmd, func() tea.Msg {
		ctx := context.Background()
		if err := backend.RestartDaemon(ctx); err != nil {
			return settingsRestartedMsg{err: err, requestID: requestID}
		}
		return checkRestartedDaemon(ctx, backend, refreshSemantic, requestID)
	})
}

// handleSettingsRestarted keeps the user in Settings and shows settings and
// semantic search as the new daemon reports them.
func (m Model) handleSettingsRestarted(msg settingsRestartedMsg) (tea.Model, tea.Cmd) {
	if !m.settings.active || msg.requestID != m.settings.requestID {
		return m, nil
	}
	m.settings.restarting = false
	if msg.err != nil {
		m.failSettingsRestart(msg.err)
		return m, nil
	}
	m.applySettingsSemantic(msg.semantic, msg.semanticErr)
	m.settings.peopleInferenceStatus, m.settings.pendingRestart = nil, false
	if m.settings.reloadFailed = msg.reloadErr != nil; !m.settings.reloadFailed {
		m.applySettingsSnapshot(msg.snapshot, false)
	}
	m.settings.status, m.settings.statusIsError = settingsRestartedStatus(msg)
	return m, nil
}

// failSettingsRestart shows a failed restart. When the request went unconfirmed, the
// daemon's state is unknown, so it stops offering a restart and has R reload
// settings and recheck semantic search, which show what the daemon now has.
func (m *Model) failSettingsRestart(err error) {
	s := &m.settings
	s.restartFailed, s.status, s.statusIsError = true, err.Error(), true
	if errors.Is(err, ErrRestartUnconfirmed) {
		s.peopleInferenceStatus, s.pendingRestart, s.reloadFailed = nil, false, true
		m.applySettingsSemantic(nil, err)
	}
}

func (m *Model) applySettingsSnapshot(snapshot SettingsSnapshot, preserveDrafts bool) {
	previousDrafts := m.settings.drafts
	previousConfigSecretDrafts := m.settings.configSecretDrafts
	previousCredentialDrafts := m.settings.credentialDrafts
	fields := make([]SettingField, 0, len(snapshot.Fields))
	availableGroups := make(map[string]bool)
	for _, field := range snapshot.Fields {
		if strings.HasPrefix(field.Key, "web.") {
			continue
		}
		fields = append(fields, field)
		availableGroups[field.Group] = true
	}

	groups := make([]SettingsGroup, 0, len(snapshot.Groups))
	seenGroups := make(map[string]bool)
	for _, group := range snapshot.Groups {
		if !availableGroups[group.ID] || seenGroups[group.ID] {
			continue
		}
		groups = append(groups, group)
		seenGroups[group.ID] = true
	}
	for _, field := range fields {
		if seenGroups[field.Group] {
			continue
		}
		groups = append(groups, SettingsGroup{ID: field.Group, Label: settingsGroupLabel(field.Group)})
		seenGroups[field.Group] = true
	}

	m.settings.groups = groups
	m.settings.fields = fields
	m.settings.etag = snapshot.ETag
	m.settings.credentialETag = snapshot.CredentialETag
	m.settings.pendingRestart = snapshot.PendingRestart
	m.settings.loading = false
	m.settings.saving = false
	m.settings.confirmDiscard = false
	m.settings.editing = false
	if m.settings.groupCursor >= len(groups) {
		m.settings.groupCursor = max(len(groups)-1, 0)
	}
	m.clampSettingsRow()

	if !preserveDrafts {
		m.settings.drafts = make(map[string]SettingUpdate)
		m.settings.configSecretDrafts = make(map[string]ConfigSecretUpdate)
		m.settings.credentialDrafts = make(map[string]CredentialUpdate)
		m.settings.status = ""
		m.settings.statusIsError = false
		return
	}

	editable := make(map[string]SettingField, len(fields))
	for _, field := range fields {
		if !field.ReadOnly {
			editable[field.Key] = field
		}
	}
	m.settings.drafts = make(map[string]SettingUpdate, len(previousDrafts))
	m.settings.configSecretDrafts = make(map[string]ConfigSecretUpdate, len(previousConfigSecretDrafts))
	m.settings.credentialDrafts = make(map[string]CredentialUpdate, len(previousCredentialDrafts))
	for key, draft := range previousDrafts {
		if _, ok := editable[key]; ok {
			m.settings.drafts[key] = draft
		}
	}
	for key, draft := range previousConfigSecretDrafts {
		field, ok := editable[key]
		if ok && field.Kind == SettingKindSecret && settingCredentialID(field) == "" {
			m.settings.configSecretDrafts[key] = draft
		}
	}
	for key, draft := range previousCredentialDrafts {
		field, ok := editable[key]
		if ok && field.Kind == SettingKindSecret && settingCredentialID(field) == draft.CredentialID {
			m.settings.credentialDrafts[key] = draft
		}
	}
	m.settings.status = "Settings changed elsewhere. Drafts kept; review and save again."
	m.settings.statusIsError = true
}

func settingsGroupLabel(group string) string {
	if group == "" {
		return "Other"
	}
	words := strings.Fields(strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(group))
	for i := range words {
		words[i] = strings.ToUpper(words[i][:1]) + words[i][1:]
	}
	return strings.Join(words, " ")
}

func (m *Model) clampSettingsRow() {
	fields := m.settings.currentFields()
	if len(fields) == 0 {
		m.settings.rowCursor = 0
		return
	}
	m.settings.rowCursor = min(max(m.settings.rowCursor, 0), len(fields)-1)
}

func (m Model) saveSettings() (tea.Model, tea.Cmd) {
	if m.settings.saving || m.settings.loading || !m.settings.dirty() {
		if !m.settings.dirty() {
			m.settings.status, m.settings.scrollOffset = "No unsaved changes.", 0
			m.settings.statusIsError = false
		}
		return m, nil
	}
	updates := m.orderedSettingsUpdates()
	configSecrets := m.orderedConfigSecretUpdates()
	credentials := m.orderedCredentialUpdates()
	backend := m.settingsBackend
	if backend == nil {
		m.settings.status, m.settings.scrollOffset = "Settings are unavailable.", 0
		m.settings.statusIsError = true
		return m, nil
	}
	m.settings.saving = true
	m.settings.confirmDiscard = false
	m.settingsRequestID++
	m.settings.requestID = m.settingsRequestID
	requestID := m.settingsRequestID
	request := SettingsSaveRequest{
		ConfigETag:     m.settings.etag,
		CredentialETag: m.settings.credentialETag,
		Updates:        updates,
		ConfigSecrets:  configSecrets,
		Credentials:    credentials,
	}
	return m, func() tea.Msg {
		snapshot, err := backend.SaveSettings(context.Background(), request)
		var conflict *SettingsConflictError
		var partial *SettingsPartialSaveError
		if !errors.As(err, &conflict) && !errors.As(err, &partial) {
			return settingsSavedMsg{snapshot: snapshot, err: err, requestID: requestID}
		}
		latest := loadSettingsWithin(backend, requestID)
		msg := settingsSavedMsg{
			err: err, requestID: requestID, conflict: true,
			snapshot: latest.snapshot, reloadErr: latest.err,
		}
		if partial != nil {
			msg.conflict = false
			msg.partial = true
			msg.savedKeys = append([]string(nil), partial.SavedKeys...)
		}
		return msg
	}
}

func (m Model) orderedSettingsUpdates() []SettingUpdate {
	updates := make([]SettingUpdate, 0, len(m.settings.drafts))
	seen := make(map[string]bool, len(m.settings.drafts))
	for _, field := range m.settings.fields {
		if update, ok := m.settings.drafts[field.Key]; ok {
			updates = append(updates, update)
			seen[field.Key] = true
		}
	}
	keys := make([]string, 0)
	for key := range m.settings.drafts {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		updates = append(updates, m.settings.drafts[key])
	}
	return updates
}

func (m Model) orderedCredentialUpdates() []CredentialUpdate {
	updates := make([]CredentialUpdate, 0, len(m.settings.credentialDrafts))
	seen := make(map[string]bool, len(m.settings.credentialDrafts))
	for _, field := range m.settings.fields {
		if update, ok := m.settings.credentialDrafts[field.Key]; ok {
			updates = append(updates, update)
			seen[field.Key] = true
		}
	}
	keys := make([]string, 0)
	for key := range m.settings.credentialDrafts {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		updates = append(updates, m.settings.credentialDrafts[key])
	}
	return updates
}

func (m Model) orderedConfigSecretUpdates() []ConfigSecretUpdate {
	updates := make([]ConfigSecretUpdate, 0, len(m.settings.configSecretDrafts))
	seen := make(map[string]bool, len(m.settings.configSecretDrafts))
	for _, field := range m.settings.fields {
		if update, ok := m.settings.configSecretDrafts[field.Key]; ok {
			updates = append(updates, update)
			seen[field.Key] = true
		}
	}
	keys := make([]string, 0)
	for key := range m.settings.configSecretDrafts {
		if !seen[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		updates = append(updates, m.settings.configSecretDrafts[key])
	}
	return updates
}

func (m Model) handleSettingsSaved(msg settingsSavedMsg) (tea.Model, tea.Cmd) {
	if !m.settings.active || msg.requestID != m.settings.requestID {
		return m, nil
	}
	m.settings.saving, m.settings.scrollOffset = false, 0
	if msg.partial {
		m.dropSavedSettingsDrafts(msg.savedKeys)
		if msg.reloadErr == nil {
			m.applySettingsSnapshot(msg.snapshot, true)
			m.dropSavedSettingsDrafts(msg.savedKeys)
		}
		m.settings.status = "Some settings were saved. Remaining drafts kept; review and save again."
		if msg.reloadErr != nil {
			m.settings.status += " The latest settings could not be reloaded."
		}
		m.settings.statusIsError = true
		return m, nil
	}
	if msg.conflict {
		if msg.reloadErr != nil {
			m.settings.status = "Settings changed elsewhere; drafts kept, but the latest settings could not be loaded."
			m.settings.statusIsError = true
			return m, nil
		}
		m.applySettingsSnapshot(msg.snapshot, true)
		return m, nil
	}
	if msg.err != nil {
		m.settings.status = "Could not save settings: " + m.redactSettingsSecrets(msg.err.Error())
		m.settings.statusIsError = true
		return m, nil
	}
	m.applySettingsSnapshot(msg.snapshot, false)
	m.settings.status = "Settings saved."
	m.settings.statusIsError = false
	return m, nil
}

func (m Model) redactSettingsSecrets(message string) string {
	secrets := make([]string, 0, len(m.settings.configSecretDrafts)+len(m.settings.credentialDrafts))
	for key, draft := range m.settings.configSecretDrafts {
		field, ok := m.settingFieldByKey(key)
		if !ok || field.Kind != SettingKindSecret || draft.Value == "" {
			continue
		}
		secrets = append(secrets, draft.Value)
	}
	for key, draft := range m.settings.credentialDrafts {
		field, ok := m.settingFieldByKey(key)
		if !ok || field.Kind != SettingKindSecret || draft.Value == "" {
			continue
		}
		secrets = append(secrets, draft.Value)
	}
	sort.SliceStable(secrets, func(i, j int) bool {
		return len(secrets[i]) > len(secrets[j])
	})
	for _, secret := range secrets {
		message = strings.ReplaceAll(message, secret, "[redacted]")
	}
	return message
}

func (m Model) settingFieldByKey(key string) (SettingField, bool) {
	for _, field := range m.settings.fields {
		if field.Key == key {
			return field, true
		}
	}
	return SettingField{}, false
}

func (m *Model) setSettingsDraft(field SettingField, update SettingUpdate) {
	if m.settings.drafts == nil {
		m.settings.drafts = make(map[string]SettingUpdate)
	}
	if reflect.DeepEqual(field.Value, update.Value) {
		delete(m.settings.drafts, field.Key)
	} else {
		m.settings.drafts[field.Key] = update
	}
}

func (m *Model) setCredentialDraft(field SettingField, update CredentialUpdate) {
	if m.settings.credentialDrafts == nil {
		m.settings.credentialDrafts = make(map[string]CredentialUpdate)
	}
	m.settings.credentialDrafts[field.Key] = update
}

func (m *Model) setConfigSecretDraft(field SettingField, update ConfigSecretUpdate) {
	if m.settings.configSecretDrafts == nil {
		m.settings.configSecretDrafts = make(map[string]ConfigSecretUpdate)
	}
	m.settings.configSecretDrafts[field.Key] = update
}

func settingCredentialID(field SettingField) string {
	return strings.TrimSpace(field.CredentialID)
}

func (m *Model) dropSavedSettingsDrafts(keys []string) {
	for _, key := range keys {
		delete(m.settings.drafts, key)
		delete(m.settings.configSecretDrafts, key)
		delete(m.settings.credentialDrafts, key)
	}
}

func settingValueText(value *SettingValue) string {
	if value == nil {
		return ""
	}
	switch {
	case value.String != nil:
		return *value.String
	case value.Integer != nil:
		return strconv.Itoa(*value.Integer)
	case value.Number != nil:
		return strconv.FormatFloat(*value.Number, 'g', -1, 64)
	case value.Boolean != nil:
		return strconv.FormatBool(*value.Boolean)
	case value.Strings != nil:
		return strings.Join(*value.Strings, ", ")
	default:
		return ""
	}
}

func settingUpdateText(update SettingUpdate) string {
	return settingValueText(update.Value)
}

func parseSettingInput(field SettingField, raw string) (*SettingValue, error) {
	trimmed := strings.TrimSpace(raw)
	if field.Validation.Required && trimmed == "" {
		return nil, errors.New("a value is required")
	}
	var value SettingValue
	switch field.Kind {
	case SettingKindString:
		value.String = &raw
	case SettingKindInteger:
		parsed, err := strconv.Atoi(trimmed)
		if err != nil {
			return nil, errors.New("enter a whole number")
		}
		value.Integer = &parsed
		if err := validateSettingNumber(field.Validation, float64(parsed)); err != nil {
			return nil, err
		}
	case SettingKindNumber:
		parsed, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return nil, errors.New("enter a number")
		}
		value.Number = &parsed
		if err := validateSettingNumber(field.Validation, parsed); err != nil {
			return nil, err
		}
	case SettingKindStringArray:
		items := make([]string, 0)
		for item := range strings.SplitSeq(raw, ",") {
			if item = strings.TrimSpace(item); item != "" {
				items = append(items, item)
			}
		}
		value.Strings = &items
	default:
		return nil, fmt.Errorf("unsupported setting kind %q", field.Kind)
	}
	return &value, nil
}

func validateSettingNumber(validation SettingValidation, value float64) error {
	if validation.Minimum != nil && value < *validation.Minimum {
		return fmt.Errorf("value must be at least %s", strconv.FormatFloat(*validation.Minimum, 'g', -1, 64))
	}
	if validation.Maximum != nil && value > *validation.Maximum {
		return fmt.Errorf("value must be at most %s", strconv.FormatFloat(*validation.Maximum, 'g', -1, 64))
	}
	return nil
}

// checkRestartedDaemon reloads settings and rechecks semantic search from the
// restarted daemon, giving up when it takes too long to answer.
func checkRestartedDaemon(
	ctx context.Context,
	backend SettingsBackend,
	refreshSemantic func(context.Context) (query.SemanticMessageSearcher, error),
	requestID uint64,
) settingsRestartedMsg {
	ctx, cancel := context.WithTimeout(ctx, settingsRestartCheckTimeout)
	defer cancel()
	msg := settingsRestartedMsg{requestID: requestID}
	msg.snapshot, msg.reloadErr = backend.LoadSettings(ctx)
	msg.reloadErr = settingsCheckError(msg.reloadErr)
	if refreshSemantic != nil {
		msg.semantic, msg.semanticErr = refreshSemantic(ctx)
		msg.semanticErr = settingsCheckError(msg.semanticErr)
	}
	return msg
}

// settingsCheckError puts a timed-out check in plain words.
func settingsCheckError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("msgvault took too long to answer")
	}
	return err
}

// settingsRestartedStatus is the status line after a restart: what failed
// first, or that the restart worked.
func settingsRestartedStatus(msg settingsRestartedMsg) (string, bool) {
	switch {
	case msg.reloadErr != nil:
		return "msgvault restarted, but settings didn't reload: " + msg.reloadErr.Error(), true
	case msg.semanticErr != nil:
		return "msgvault restarted, but semantic search couldn't be checked: " + msg.semanticErr.Error(), true
	}
	return "msgvault restarted.", false
}

// applySettingsSemantic installs the searcher a check returned and remembers
// whether the check still needs another try.
func (m *Model) applySettingsSemantic(semantic query.SemanticMessageSearcher, err error) {
	if m.refreshSemantic == nil {
		return
	}
	m.semanticRecheck = err != nil
	if err == nil {
		m.setSemanticSearcher(semantic)
	}
}

// setSemanticSearcher installs the searcher. A semantic search shown across a
// restart drops the request in flight and stops paging: a late answer would
// fail with a modal or show rows from the old daemon, and the new daemon's
// ranking may differ from the offset already shown.
func (m *Model) setSemanticSearcher(semantic query.SemanticMessageSearcher) {
	m.semanticSearch = semantic
	if m.searchMode == searchModeSemantic && m.searchQuery != "" {
		m.dropSearchInFlight()
	}
}

// dropSearchInFlight discards the request in flight and stops paging the
// search until a new one runs. A dropped first page, whether still loading or
// failed, is marked so its empty list reads as unavailable; a search that
// already answered keeps its result.
func (m *Model) dropSearchInFlight() {
	m.searchStale = true
	if m.initialSearchInFlight() {
		m.dropFirstSearchPage()
		m.searchRequestID++
	}
	m.dropSearchPageInFlight()
}

// dropSearchPageInFlight discards the next page of results still loading, so
// it cannot land on results the user left. The results already shown stay, and
// scrolling fetches the page again.
func (m *Model) dropSearchPageInFlight() {
	if m.searchLoadingMore {
		m.searchLoadingMore = false
		m.searchRequestID++
	}
}

// dropFirstSearchPage marks the dropped first page as unavailable, unfreezes
// the screen, stops the email spinners, and clears the failed search's own
// error popup with its error and message. In Texts and Meetings those flags
// belong to that mode's own load, which a restart leaves running.
func (m *Model) dropFirstSearchPage() {
	m.searchTotalCount = searchTotalDropped
	if m.mode == modeEmail {
		m.modal, m.loading, m.inlineSearchLoading, m.transitionBuffer = m.dropFailedSearchPopup(), false, false, ""
	}
}

// dropFailedSearchPopup removes the dropped first page's own error popup along
// with its error and message, and returns the modal that stays. Any other error
// and its popup stay.
func (m *Model) dropFailedSearchPopup() modalType {
	if _, failed := errors.AsType[searchError](m.err); m.modal == modalError && failed {
		m.err, m.modalResult, m.modal = nil, "", modalNone
	}
	return m.modal
}

// initialSearchInFlight reports whether a first search page is still awaiting
// its answer or failed with it. A successful answer or any later request
// supersedes it, so a finished search or a load for another mode never
// matches.
func (m Model) initialSearchInFlight() bool {
	return m.searchFirstPageID != 0 && m.searchFirstPageID == m.searchRequestID
}

// settingsRecheckOffered reports whether R reloads settings that failed to
// load or reruns the semantic search check that failed after a restart.
func (m Model) settingsRecheckOffered() bool {
	s := m.settings
	return m.settingsBackend != nil && (s.reloadFailed || m.semanticRecheck && m.refreshSemantic != nil) &&
		!s.restarting && !s.peopleControls.active && !s.codex.active &&
		!s.loading && !s.saving && !s.editing && !s.confirmDiscard
}

// settingsRestartKey handles R: restart the daemon when Settings offers it,
// otherwise redo whichever check failed.
func (m Model) settingsRestartKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd, bool) {
	switch {
	case msg.String() != "R":
	case m.settingsRestartOffered():
		next, cmd := m.restartSettingsDaemon()
		return next, cmd, true
	case m.settingsRecheckOffered():
		next, cmd := m.settingsRecheck()
		return next, cmd, true
	}
	return m, nil, false
}

// settingsRecheck redoes the failed check: the settings load first, then the
// semantic search check.
func (m Model) settingsRecheck() (tea.Model, tea.Cmd) {
	if m.settings.reloadFailed {
		return m.reloadSettings()
	}
	return m.recheckSettingsSemantic()
}

func (m Model) recheckSettingsSemantic() (tea.Model, tea.Cmd) {
	m.settingsRequestID++
	m.settings.requestID = m.settingsRequestID
	requestID, refresh := m.settingsRequestID, m.refreshSemantic
	return m, func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), settingsRestartCheckTimeout)
		defer cancel()
		semantic, err := refresh(ctx)
		return settingsSemanticCheckedMsg{requestID: requestID, semantic: semantic, err: settingsCheckError(err)}
	}
}

func (m Model) handleSettingsSemanticChecked(msg settingsSemanticCheckedMsg) (tea.Model, tea.Cmd) {
	if !m.settings.active || msg.requestID != m.settings.requestID {
		return m, nil
	}
	m.applySettingsSemantic(msg.semantic, msg.err)
	m.settings.status, m.settings.statusIsError = settingsSemanticStatus(msg.semantic), false
	if msg.err != nil {
		m.settings.status, m.settings.statusIsError = "Semantic search still couldn't be checked: "+msg.err.Error(), true
	}
	return m, nil
}

// settingsSemanticStatus says what a successful check found: semantic search
// ready, or not set up on the daemon.
func settingsSemanticStatus(semantic query.SemanticMessageSearcher) string {
	if semantic == nil {
		return "Semantic search isn't set up."
	}
	return "Semantic search is ready."
}
