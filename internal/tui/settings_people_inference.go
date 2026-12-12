package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/textutil"
)

// PeopleInferenceBackend performs enrollment on the daemon. The TUI never
// stores credentials or reproduces the daemon's check and consent rules.
type PeopleInferenceBackend interface {
	StartCodexLogin(ctx context.Context, profile string) (CodexDeviceLogin, error)
	PollCodexLogin(ctx context.Context, sessionID string) (CodexLoginPoll, error)
	CancelCodexLogin(ctx context.Context, sessionID string) error
	ListCodexModels(ctx context.Context, sessionID string) ([]CodexModelChoice, error)
	SaveCodexProfile(ctx context.Context, sessionID string, profile CodexProfileRequest) (string, error)
	CheckCodexProfile(ctx context.Context, profile string) (PeopleInferenceDisclosure, error)
	ConsentCodexProfile(ctx context.Context, profile, fingerprint string) error
	SelectCodexProfile(ctx context.Context, profile string) error
	LoadPeopleInferenceStatus(ctx context.Context) (PeopleInferenceStatus, error)
}

type CodexDeviceLogin struct {
	SessionID string
	URL       string
	Code      string
	Deadline  time.Time
}

type CodexLoginPoll struct {
	Complete bool
	Failed   bool
}

type CodexModelChoice struct {
	ID                     string
	DefaultReasoningEffort string
	ReasoningEfforts       []string
}

type CodexProfileRequest struct {
	Name             string
	Model            string
	ReasoningEffort  string
	RetentionPosture string
	TrainingPosture  string
	AllowedSources   []string
	SourceSince      string
	SourceUntil      string
	AllowSensitive   bool
}

type PeopleInferenceDisclosure struct {
	Profile     string
	Fingerprint string
	Text        string
}

type PeopleInferenceStatus struct {
	ProfileCount          int
	Configured            string
	ConfiguredFingerprint string
	ConfiguredEnabled     bool
	Running               string
	RunningFingerprint    string
	RunningEnabled        bool
	PendingRestart        bool
}

type codexSettingsState struct {
	active       bool
	requestID    uint64
	stage        string
	policy       CodexProfileRequest
	sensitiveSet bool
	editing      string
	editor       textinput.Model
	login        CodexDeviceLogin
	models       []CodexModelChoice
	modelCursor  int
	effortCursor int
	profile      string
	disclosure   PeopleInferenceDisclosure
	consented    bool
	status       PeopleInferenceStatus
	message      string
	ctx          context.Context
	cancel       context.CancelFunc
}

type codexLoginStartedMsg struct {
	login     CodexDeviceLogin
	err       error
	requestID uint64
}
type codexLoginPolledMsg struct {
	poll      CodexLoginPoll
	err       error
	requestID uint64
}
type codexModelsLoadedMsg struct {
	models    []CodexModelChoice
	err       error
	requestID uint64
}
type codexProfileSavedMsg struct {
	profile   string
	err       error
	requestID uint64
}
type codexCheckedMsg struct {
	disclosure PeopleInferenceDisclosure
	err        error
	requestID  uint64
}
type codexConsentedMsg struct {
	err       error
	requestID uint64
}
type codexSelectedMsg struct {
	status    PeopleInferenceStatus
	err       error
	requestID uint64
}
type codexStatusLoadedMsg struct {
	status    PeopleInferenceStatus
	err       error
	requestID uint64
}
type codexPollTickMsg struct{ requestID uint64 }

func (m Model) peopleInferenceBackend() PeopleInferenceBackend {
	backend, _ := m.settingsBackend.(PeopleInferenceBackend)
	return backend
}

func (m Model) openCodexSettings() (tea.Model, tea.Cmd) {
	backend := m.peopleInferenceBackend()
	if backend == nil {
		return m, nil
	}
	m.settingsRequestID++
	id := m.settingsRequestID
	ctx, cancel := context.WithCancel(context.Background())
	m.settings.codex = codexSettingsState{active: true, stage: "setup", requestID: id, ctx: ctx, cancel: cancel}
	m.settings.scrollOffset = 0
	return m, nil
}

func (m Model) closeCodexSettings() (Model, tea.Cmd) {
	s := m.settings.codex
	if s.cancel != nil {
		s.cancel()
	}
	// A refresh from any step can report a pending restart; carry it back so
	// Settings offers R.
	if s.stage == "selected" || s.status.PendingRestart {
		status := s.status
		m.settings.peopleInferenceStatus = &status
	}
	m.settings.codex = codexSettingsState{}
	m.settings.scrollOffset = 0
	if s.login.SessionID == "" {
		return m, nil
	}
	backend := m.peopleInferenceBackend()
	return m, func() tea.Msg {
		_ = backend.CancelCodexLogin(context.Background(), s.login.SessionID)
		return nil
	}
}

func (m Model) handleCodexSettingsKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.settings.codex
	if s.stage == "setup" && s.editing != "" {
		return m.handleCodexPolicyEdit(msg)
	}
	if s.stage == "saving" && (msg.String() == keyNameEsc || msg.String() == keyNameCtrlC) {
		s.message = "Profile save in progress; wait for the result."
		return m, nil
	}
	switch msg.String() {
	case keyNameEsc:
		return m.closeCodexSettings()
	case keyNameCtrlC:
		updated, cancel := m.closeCodexSettings()
		m = updated
		m.quitting = true
		if cancel == nil {
			return m, tea.Quit
		}
		return m, func() tea.Msg { _ = cancel(); return tea.Quit() }
	}
	backend := m.peopleInferenceBackend()
	id := s.requestID
	session := s.login.SessionID
	ctx := s.ctx
	if s.stage == "setup" {
		switch msg.String() {
		case "1", "2", "3", "4", "5":
			return m.beginCodexPolicyEdit(msg.String())
		case "c", "m":
			source := map[string]string{"c": "conversation_text", "m": "meeting_text"}[msg.String()]
			if slices.Contains(s.policy.AllowedSources, source) {
				s.policy.AllowedSources = slices.DeleteFunc(s.policy.AllowedSources, func(v string) bool { return v == source })
			} else {
				s.policy.AllowedSources = append(s.policy.AllowedSources, source)
			}
			return m, nil
		case "y", "n":
			s.sensitiveSet = true
			s.policy.AllowSensitive = msg.String() == "y"
			return m, nil
		case keyNameEnter:
			if err := s.validatePolicy(); err != nil {
				s.message = err.Error()
				m.settings.scrollOffset = 0
				return m, nil
			}
			s.stage, s.message = "starting", ""
			name := s.policy.Name
			return m, func() tea.Msg {
				login, err := backend.StartCodexLogin(ctx, name)
				return codexLoginStartedMsg{login: login, err: err, requestID: id}
			}
		}
		return m, nil
	}
	switch msg.String() {
	case "r":
		if s.stage == "waiting" && session != "" {
			return m, m.pollCodexLogin(id, session)
		}
		return m, func() tea.Msg {
			status, err := backend.LoadPeopleInferenceStatus(ctx)
			return codexStatusLoadedMsg{status: status, err: err, requestID: id}
		}
	case "m":
		if s.stage == "authenticated" || (s.stage == "models" && len(s.models) == 0) {
			return m, func() tea.Msg {
				models, err := backend.ListCodexModels(ctx, s.login.SessionID)
				return codexModelsLoadedMsg{models: models, err: err, requestID: id}
			}
		}
	case "up", "k":
		if s.stage == "models" && s.modelCursor > 0 {
			s.modelCursor--
			s.selectDefaultEffort()
			m.revealSettingsFocus()
		}
	case "down", "j":
		if s.stage == "models" && s.modelCursor+1 < len(s.models) {
			s.modelCursor++
			s.selectDefaultEffort()
			m.revealSettingsFocus()
		}
	case "e":
		if s.stage == "models" && len(s.models) > 0 && len(s.models[s.modelCursor].ReasoningEfforts) > 0 {
			s.effortCursor = (s.effortCursor + 1) % len(s.models[s.modelCursor].ReasoningEfforts)
			m.revealSettingsFocus()
		}
	case keyNameEnter:
		if s.stage == "models" && len(s.models) > 0 {
			model := s.models[s.modelCursor]
			if len(model.ReasoningEfforts) == 0 {
				s.message = "Selected model has no supported reasoning effort."
				m.settings.scrollOffset = 0
				return m, nil
			}
			request := s.policy
			request.Model = model.ID
			request.ReasoningEffort = model.ReasoningEfforts[s.effortCursor]
			s.stage, s.message = "saving", ""
			return m, func() tea.Msg {
				profile, err := backend.SaveCodexProfile(ctx, s.login.SessionID, request)
				return codexProfileSavedMsg{profile: profile, err: err, requestID: id}
			}
		}
	case "c":
		if s.stage == "profile" && s.profile != "" {
			return m, func() tea.Msg {
				disclosure, err := backend.CheckCodexProfile(ctx, s.profile)
				return codexCheckedMsg{disclosure: disclosure, err: err, requestID: id}
			}
		}
	case "a":
		if s.stage == "checked" && s.disclosure.Fingerprint != "" {
			profile, fingerprint := s.disclosure.Profile, s.disclosure.Fingerprint
			return m, func() tea.Msg {
				err := backend.ConsentCodexProfile(ctx, profile, fingerprint)
				return codexConsentedMsg{err: err, requestID: id}
			}
		}
	case "s":
		if !s.consented {
			m.settings.scrollOffset = 0
			if s.disclosure.Fingerprint == "" {
				s.message = "Run a synthetic check before selecting."
			} else {
				s.message = "Grant consent before selecting."
			}
			return m, nil
		}
		profile := s.disclosure.Profile
		return m, func() tea.Msg {
			if err := backend.SelectCodexProfile(ctx, profile); err != nil {
				return codexSelectedMsg{err: err, requestID: id}
			}
			status, err := backend.LoadPeopleInferenceStatus(ctx)
			return codexSelectedMsg{status: status, err: err, requestID: id}
		}
	}
	return m, nil
}

func (s *codexSettingsState) selectDefaultEffort() {
	s.effortCursor = 0
	if s.modelCursor >= len(s.models) {
		return
	}
	model := s.models[s.modelCursor]
	for i, effort := range model.ReasoningEfforts {
		if effort == model.DefaultReasoningEffort {
			s.effortCursor = i
			return
		}
	}
}

func (m Model) beginCodexPolicyEdit(field string) (tea.Model, tea.Cmd) {
	s := &m.settings.codex
	input := textinput.New()
	input.CharLimit = 512
	input.SetWidth(max(min(m.width-12, 64), 12))
	switch field {
	case "1":
		input.SetValue(s.policy.Name)
	case "2":
		input.SetValue(s.policy.SourceSince)
	case "3":
		input.SetValue(s.policy.SourceUntil)
	case "4":
		input.SetValue(s.policy.RetentionPosture)
	case "5":
		input.SetValue(s.policy.TrainingPosture)
	}
	s.editing, s.editor, s.message = field, input, ""
	m.revealSettingsFocus()
	return m, s.editor.Focus()
}

func (m Model) handleCodexPolicyEdit(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	s := &m.settings.codex
	switch msg.String() {
	case keyNameCtrlC:
		updated, cmd := m.closeCodexSettings()
		m = updated
		m.quitting = true
		if cmd != nil {
			return m, func() tea.Msg { _ = cmd(); return tea.Quit() }
		}
		return m, tea.Quit
	case keyNameEsc:
		s.editor.Blur()
		s.editing = ""
		return m, nil
	case keyNameEnter:
		value := strings.TrimSpace(s.editor.Value())
		switch s.editing {
		case "1":
			s.policy.Name = value
		case "2":
			s.policy.SourceSince = value
		case "3":
			s.policy.SourceUntil = value
		case "4":
			s.policy.RetentionPosture = value
		case "5":
			s.policy.TrainingPosture = value
		}
		s.editor.Blur()
		s.editing = ""
		return m, nil
	}
	var cmd tea.Cmd
	s.editor, cmd = s.editor.Update(msg)
	return m, cmd
}

func (s *codexSettingsState) validatePolicy() error {
	if s.policy.Name == "" || len(s.policy.AllowedSources) == 0 || !s.sensitiveSet ||
		s.policy.RetentionPosture == "" || s.policy.TrainingPosture == "" {
		return errors.New("complete the profile policy before starting Codex sign-in")
	}
	since, err := time.Parse("2006-01-02", s.policy.SourceSince)
	if err != nil {
		return errors.New("enter a valid source since date (YYYY-MM-DD)")
	}
	if s.policy.SourceUntil != "" {
		until, err := time.Parse("2006-01-02", s.policy.SourceUntil)
		if err != nil || until.Before(since) {
			return errors.New("enter a valid source until date on or after source since")
		}
	}
	return nil
}

func (m Model) pollCodexLogin(id uint64, session string) tea.Cmd {
	backend := m.peopleInferenceBackend()
	ctx := m.settings.codex.ctx
	return func() tea.Msg {
		poll, err := backend.PollCodexLogin(ctx, session)
		return codexLoginPolledMsg{poll: poll, err: err, requestID: id}
	}
}

func (m Model) handleCodexSettingsMsg(msg tea.Msg) (tea.Model, tea.Cmd) {
	s := &m.settings.codex
	requestID := uint64(0)
	switch v := msg.(type) {
	case codexLoginStartedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			if v.login.SessionID != "" {
				backend := m.peopleInferenceBackend()
				return m, func() tea.Msg { _ = backend.CancelCodexLogin(context.Background(), v.login.SessionID); return nil }
			}
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.stage, s.message = "setup", v.err.Error()
			return m, nil
		}
		s.login, s.stage = v.login, "waiting"
		return m, codexPollTick(s.requestID)
	case codexPollTickMsg:
		if s.active && s.stage == "waiting" && v.requestID == s.requestID {
			return m, m.pollCodexLogin(s.requestID, s.login.SessionID)
		}
		return m, nil
	case codexLoginPolledMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		if v.err != nil {
			if s.message != v.err.Error() || v.poll.Failed {
				m.settings.scrollOffset = 0
			}
			s.message = v.err.Error()
			if v.poll.Failed {
				s.stage = "error"
				return m, nil
			}
			return m, codexPollTick(s.requestID)
		}
		if s.message != "" || v.poll.Complete {
			m.settings.scrollOffset = 0
		}
		s.message = ""
		if v.poll.Complete {
			s.stage = "authenticated"
			backend := m.peopleInferenceBackend()
			session := s.login.SessionID
			ctx := s.ctx
			return m, func() tea.Msg {
				models, err := backend.ListCodexModels(ctx, session)
				return codexModelsLoadedMsg{models: models, err: err, requestID: requestID}
			}
		}
		return m, codexPollTick(s.requestID)
	case codexModelsLoadedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.message = v.err.Error()
			return m, nil
		}
		s.models, s.stage = v.models, "models"
		s.modelCursor = 0
		s.selectDefaultEffort()
		s.message = ""
		m.revealSettingsFocus()
	case codexProfileSavedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.stage = "models"
			s.message = v.err.Error()
			return m, nil
		}
		s.profile = v.profile
		s.stage = "profile"
		s.login.SessionID = ""
		s.message = ""
	case codexCheckedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.recordMutationError(v.err)
			return m, nil
		}
		s.disclosure, s.consented, s.stage = v.disclosure, false, "checked"
		s.message = ""
	case codexConsentedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.recordMutationError(v.err)
			return m, nil
		}
		s.consented, s.stage = true, "consented"
		s.message = ""
	case codexSelectedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.recordMutationError(v.err)
			return m, nil
		}
		s.status, s.stage = v.status, "selected"
		s.message = ""
	case codexStatusLoadedMsg:
		requestID = v.requestID
		if !s.active || requestID != s.requestID {
			return m, nil
		}
		m.settings.scrollOffset = 0
		if v.err != nil {
			s.message = v.err.Error()
			return m, nil
		}
		s.status = v.status
	}
	return m, nil
}

func (s *codexSettingsState) recordMutationError(err error) {
	var conflict *SettingsConflictError
	if errors.As(err, &conflict) && conflict.Scope == SettingsConflictConfig {
		s.disclosure = PeopleInferenceDisclosure{}
		s.consented = false
		s.stage = "profile"
		s.message = "Configuration changed; reload settings and run synthetic check."
		return
	}
	s.message = err.Error()
}

func codexPollTick(id uint64) tea.Cmd {
	return tea.Tick(time.Second, func(time.Time) tea.Msg { return codexPollTickMsg{requestID: id} })
}

func (m Model) codexSettingsParts() (string, string, string, int) {
	s := m.settings.codex
	var lines []string
	var actions string
	if s.message != "" {
		lines = append(lines, textutil.SanitizeTerminalMultiline(s.message))
	}
	if s.status.PendingRestart {
		lines = append(lines, m.settingsRestartNoticeText())
	}
	focus := settingsWrappedRows(lines, max(m.width, 20))
	switch s.stage {
	case "setup":
		lines = append(lines,
			"Codex profile setup",
			"[1] Profile name: "+textutil.SanitizeTerminal(s.policy.Name),
			"Sources: [c] conversation  [m] meetings",
			"Selected: "+textutil.SanitizeTerminal(strings.Join(s.policy.AllowedSources, ", ")),
			"[2] Since: "+textutil.SanitizeTerminal(s.policy.SourceSince),
			"[3] Until (optional): "+textutil.SanitizeTerminal(s.policy.SourceUntil),
			"Sensitive content: [y] allow  [n] exclude",
			"[4] Retention statement: "+textutil.SanitizeTerminal(s.policy.RetentionPosture),
			"[5] Training statement: "+textutil.SanitizeTerminal(s.policy.TrainingPosture),
		)
		if s.editing != "" {
			focus = settingsWrappedRows(lines, max(m.width, 20))
			lines = append(lines, "Edit field "+s.editing+": "+s.editor.View())
		}
		actions = "[Enter] Sign in with Codex"
	case "starting":
		lines = append(lines, "Starting Codex sign-in…")
	case "waiting":
		lines = append(lines, "Open: "+textutil.SanitizeTerminal(s.login.URL), "Code: "+textutil.SanitizeTerminal(s.login.Code))
		if !s.login.Deadline.IsZero() {
			lines = append(lines, "Expires: "+s.login.Deadline.UTC().Format("15:04 UTC"))
		}
		lines = append(lines, "Waiting for sign-in…")
		actions = "[r] Check now"
	case "authenticated":
		lines = append(lines, "Signed in.")
		actions = "[m] List available models"
	case "models":
		if len(s.models) == 0 {
			lines = append(lines, "No Codex models available.")
			actions = "[m] Retry"
			break
		}
		lines = append(lines, "Choose a model:")
		for i, model := range s.models {
			prefix := "  "
			if i == s.modelCursor {
				focus = settingsWrappedRows(lines, max(m.width, 20))
				prefix = "▶ "
			}
			lines = append(lines, prefix+textutil.SanitizeTerminal(model.ID))
			if i == s.modelCursor && len(model.ReasoningEfforts) > 0 {
				lines = append(lines, "Reasoning: "+textutil.SanitizeTerminal(model.ReasoningEfforts[s.effortCursor])+"  [e] Change")
			}
		}
		actions = "[j/k] Move  [Enter] Use model and reasoning"
	case "saving":
		lines = append(lines, "Saving Codex profile…")
	case "profile":
		lines = append(lines, "Profile saved for "+textutil.SanitizeTerminal(s.profile))
		actions = "[c] Run synthetic check"
	case "checked", "consented":
		lines = append(lines, "Synthetic check passed.", textutil.SanitizeTerminalMultiline(s.disclosure.Text))
		if s.consented {
			lines = append(lines, "Consent granted.")
			actions = "[s] Select profile"
		} else {
			actions = "[a] Grant consent"
		}
	case "selected":
		lines = append(lines, "Selected profile: "+textutil.SanitizeTerminal(s.status.Configured))
	case "error":
		lines = append(lines, "Sign-in failed")
	}
	if s.status.Configured != "" || s.status.Running != "" {
		lines = append(lines, fmt.Sprintf("Configured: %s  Running: %s", textutil.SanitizeTerminal(s.status.Configured), textutil.SanitizeTerminal(s.status.Running)))
	}
	if actions != "" {
		actions += "\n"
	}
	return m.styles.titleBar.Render("People inference · Codex"), strings.Join(lines, "\n"), actions + "[r] Refresh  [Esc] Cancel and return" + m.settingsRestartAction(), focus
}

// restartCheckFunc confirms the restarted daemon answers and reports what it
// now has.
type restartCheckFunc func(ctx context.Context, backend SettingsBackend, requestID uint64) settingsRestartedMsg

// peopleInferenceStatusLoader is the part of both people inference backends
// that reads the daemon's status.
type peopleInferenceStatusLoader interface {
	LoadPeopleInferenceStatus(ctx context.Context) (PeopleInferenceStatus, error)
}

// restartCheck picks the check after a restart. It reloads people inference
// status only when the screen showed one, so the line still confirms what runs.
func (m Model) restartCheck() restartCheckFunc {
	people, _ := m.settingsBackend.(peopleInferenceStatusLoader)
	if people == nil || m.settings.peopleInferenceStatus == nil {
		return checkRestartedDaemon
	}
	return func(ctx context.Context, backend SettingsBackend, requestID uint64) settingsRestartedMsg {
		return checkRestartedDaemonAndPeopleStatus(ctx, backend, people, requestID)
	}
}

// checkRestartedDaemonAndPeopleStatus runs checkRestartedDaemon, then reloads
// people inference status, both under one restart check timeout.
func checkRestartedDaemonAndPeopleStatus(
	ctx context.Context, backend SettingsBackend, people peopleInferenceStatusLoader, requestID uint64,
) settingsRestartedMsg {
	ctx, cancel := context.WithTimeout(ctx, settingsRestartCheckTimeout)
	defer cancel()
	msg := checkRestartedDaemon(ctx, backend, requestID)
	status, err := people.LoadPeopleInferenceStatus(ctx)
	if err != nil {
		msg.peopleStatusErr = settingsCheckError(err)
		return msg
	}
	msg.peopleStatus = &status
	return msg
}

// peopleStatusReloadStep tells the user how to load people inference status
// again; the controls reload it each time they open.
const peopleStatusReloadStep = "\nPress i to reload people inference status."

// restartedStatusWithPeople is the status line after a restart. A people
// inference status that didn't reload is an error, since the line it left out
// is the one confirming the change; a settings reload failure is reported
// alongside it.
func (m Model) restartedStatusWithPeople(msg settingsRestartedMsg) (string, bool) {
	if msg.peopleStatusErr == nil {
		return m.settingsRestartedStatus(msg)
	}
	return m.peopleStatusFailedStatus(msg)
}

// peopleStatusFailedStatus is the restart status when people inference status
// didn't reload, naming the settings failure first when that failed too. The
// label leaves naming the subject to the error and the reload step, since
// backend errors already name it.
func (m Model) peopleStatusFailedStatus(msg settingsRestartedMsg) (string, bool) {
	people := msg.peopleStatusErr.Error() + peopleStatusReloadStep + settingsRelaunchStep
	if msg.reloadErr == nil {
		return "msgvault restarted, but a reload failed: " + people, true
	}
	status, _ := m.settingsRestartedStatus(msg)
	return strings.TrimSuffix(status, settingsRelaunchStep) + "\nAnother reload failed: " + people, true
}
