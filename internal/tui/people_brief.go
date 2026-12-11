package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/textutil"
)

// briefCommandUsage names every command the brief palette accepts. It is shown
// whenever the palette is open and whenever a typed command is not one of them.
const briefCommandUsage = "brief enroll · brief generate · brief reject <reason>"

// peopleBriefUnpromoted is the overview's stand-in for a contact that has no
// durable person yet, because a brief is addressed by person ID.
const peopleBriefUnpromoted = "Promote with p to see the brief"

// briefDateFormat renders a generation or evidence date. The paragraph carries
// its own short dates; these are the machine-checkable ones beside them.
const briefDateFormat = "2006-01-02"

type peopleBriefCommand uint8

const (
	peopleBriefCommandNone peopleBriefCommand = iota
	peopleBriefCommandEnroll
	peopleBriefCommandGenerate
	peopleBriefCommandReject
)

type peopleBriefLoadedMsg struct {
	brief                  *peoplebrowser.PersonBrief
	err                    error
	requestID              uint64
	participantID          int64
	personID               int64
	presentationGeneration uint64
}

// peopleBriefRetry is the failed command r repeats; the zero value means none.
// version is the brief a reject named, so a retry never rejects a version
// generated after the owner looked.
type peopleBriefRetry struct {
	command peopleBriefCommand
	reason  string
	version int
	// hint names what r does, shown after the failure's reason.
	hint string
}

type peopleBriefCommandMsg struct {
	command                peopleBriefCommand
	reason                 string
	version                int
	enrollment             *peoplebrowser.PersonBriefEnrollment
	run                    *peoplebrowser.PersonBriefRun
	brief                  *peoplebrowser.PersonBrief
	err                    error
	requestID              uint64
	participantID          int64
	personID               int64
	presentationGeneration uint64
}

// peopleBriefReader reports the backend's optional brief read surface.
func (m Model) peopleBriefReader() (peoplebrowser.PersonBriefReader, bool) {
	reader, ok := m.peopleBackend.(peoplebrowser.PersonBriefReader)
	return reader, ok
}

// peopleBriefWriter reports the backend's optional brief mutation surface.
func (m Model) peopleBriefWriter() (peoplebrowser.PersonBriefWriter, bool) {
	writer, ok := m.peopleBackend.(peoplebrowser.PersonBriefWriter)
	return writer, ok
}

// peopleBriefPersonID returns the durable person the open contact resolves to,
// or zero when the contact has not been promoted.
func (m Model) peopleBriefPersonID() int64 {
	contact := m.peopleState.contact
	if contact == nil || contact.Profile == nil {
		return 0
	}
	return contact.Profile.ID
}

// beginPeopleBriefLoad starts a brief read for the open contact, or reports
// that there is nothing to read.
func (m *Model) beginPeopleBriefLoad() tea.Cmd {
	personID := m.peopleBriefPersonID()
	if personID <= 0 {
		return nil
	}
	if _, ok := m.peopleBriefReader(); !ok {
		return nil
	}
	m.peopleState.briefLoading = true
	m.peopleState.briefErr = nil
	return m.loadPeopleBrief(personID)
}

// peopleBriefRetryDue reports that the Overview's brief failed or never
// loaded and that the backend can serve one, so r has something to restart.
func (m Model) peopleBriefRetryDue() bool {
	if m.peopleState.briefLoading || m.peopleBriefPersonID() <= 0 {
		return false
	}
	if _, ok := m.peopleBriefReader(); !ok {
		return false
	}
	return m.peopleState.briefErr != nil || !m.peopleState.briefLoaded
}

func (m Model) loadPeopleBrief(personID int64) tea.Cmd {
	reader, ok := m.peopleBriefReader()
	if !ok {
		return nil
	}
	requestID := m.peopleState.requestID
	participantID := m.peopleState.participantID
	presentationGeneration := m.presentationGeneration
	return safeCmdWithPanic(
		func() tea.Msg {
			brief, err := reader.GetPersonBrief(context.Background(), personID)
			return peopleBriefLoadedMsg{
				brief: brief, err: err, requestID: requestID,
				participantID: participantID, personID: personID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return peopleBriefLoadedMsg{
				err: fmt.Errorf("people brief panic: %v", r), requestID: requestID,
				participantID: participantID, personID: personID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
}

func (m Model) handlePeopleBriefLoaded(msg peopleBriefLoadedMsg) (tea.Model, tea.Cmd) {
	if !m.peopleAsyncContextMatches(
		msg.presentationGeneration, msg.requestID, msg.participantID, msg.personID,
		peopleTabOverview,
	) {
		return m, nil
	}
	m.peopleState.briefLoading = false
	if msg.err != nil {
		m.peopleState.briefErr = fmt.Errorf("load brief failed: %w", msg.err)
		m.peopleState.briefStructured = false
		m.updatePeopleLoading()
		return m, nil
	}
	m.peopleState.brief = msg.brief
	m.peopleState.briefLoaded = true
	m.peopleState.briefErr = nil
	if msg.brief == nil {
		m.peopleState.briefStructured = false
	}
	m.updatePeopleLoading()
	return m, nil
}

func (m Model) runPeopleBriefCommand(
	command peopleBriefCommand, personID int64, reason string, version int,
) tea.Cmd {
	writer, ok := m.peopleBriefWriter()
	if !ok {
		return nil
	}
	requestID := m.peopleState.requestID
	participantID := m.peopleState.participantID
	presentationGeneration := m.presentationGeneration
	result := func() peopleBriefCommandMsg {
		msg := peopleBriefCommandMsg{
			command: command, reason: reason, version: version, requestID: requestID,
			participantID: participantID, personID: personID,
			presentationGeneration: presentationGeneration,
		}
		switch command {
		case peopleBriefCommandEnroll:
			// The palette has no flags, so enrolling also adds the tracking
			// row enrollment requires; without it the daemon refuses.
			msg.enrollment, msg.err = writer.SetPersonBriefEnrollment(
				context.Background(), personID, true, true)
		case peopleBriefCommandGenerate:
			msg.run, msg.err = writer.GeneratePersonBrief(context.Background(), personID)
		case peopleBriefCommandReject:
			msg.brief, msg.err = writer.RejectPersonBrief(context.Background(), personID, version, reason)
		case peopleBriefCommandNone:
			msg.err = errors.New("unknown brief command")
		}
		return msg
	}
	return safeCmdWithPanic(
		func() tea.Msg { return result() },
		func(r any) tea.Msg {
			return peopleBriefCommandMsg{
				command: command, reason: reason, version: version,
				err:       fmt.Errorf("people brief command panic: %v", r),
				requestID: requestID, participantID: participantID, personID: personID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
}

func (m Model) handlePeopleBriefCommand(msg peopleBriefCommandMsg) (tea.Model, tea.Cmd) {
	if !m.peopleAsyncContextMatches(
		msg.presentationGeneration, msg.requestID, msg.participantID, msg.personID,
		peopleTabOverview,
	) {
		return m, nil
	}
	m.peopleState.briefCommandRunning = false
	var retryable bool
	switch {
	case peopleBriefVersionChanged(msg.err):
		// The reject named a version a newer one replaced, and the daemon
		// rejected nothing. Show the newer version instead of offering a retry
		// that would keep failing.
		m.peopleState.briefNotice = "Brief version " + strconv.Itoa(msg.version) +
			" is no longer current; nothing was rejected."
	case msg.err != nil:
		m.peopleState.briefNotice, retryable = peopleBriefCommandFailureNotice(msg.err)
	default:
		switch msg.command {
		case peopleBriefCommandEnroll:
			m.peopleState.briefNotice = "Person enrolled for briefs; tracking is on."
		case peopleBriefCommandGenerate:
			m.peopleState.briefNotice, retryable = peopleBriefRunNotice(msg.run)
		case peopleBriefCommandReject:
			m.peopleState.briefNotice = peopleBriefRejectNotice(msg.brief)
		case peopleBriefCommandNone:
			m.peopleState.briefNotice = ""
		}
	}
	if retryable {
		m.peopleState.briefRetry = peopleBriefRetry{
			command: msg.command, reason: msg.reason, version: msg.version,
			hint: peopleBriefRetryHint(msg.command, msg.err),
		}
	}
	if msg.command == peopleBriefCommandNone {
		m.updatePeopleLoading()
		return m, nil
	}
	// Every mutation, even one whose answer failed, can change the current
	// version, so re-read it rather than projecting the daemon's answer onto
	// the cached brief. The re-read takes a fresh request ID, which supersedes
	// a notes load still in flight, so bumpRequestID settles that one instead
	// of stranding the spinner on it.
	m.peopleState.bumpRequestID()
	if cmd := m.beginPeopleBriefLoad(); cmd != nil {
		m.loading = true
		return m, tea.Batch(m.startSpinner(), cmd)
	}
	m.updatePeopleLoading()
	return m, nil
}

// peopleBriefRefusals maps each gate a manual generation can hit, and which
// the model never ran for, to the sentence the owner can act on. Running the
// command again unchanged cannot succeed until the setup changes.
var peopleBriefRefusals = map[string]string{
	"person_brief_not_enrolled": "No brief: this person is not enrolled. Run brief enroll first.",
	"person_brief_lane_disabled": "No brief: brief generation is turned off in the daemon " +
		"configuration.",
	"person_brief_policy_refused": "No brief: the people inference profile does not allow " +
		"sensitive content, which every brief carries.",
	"person_brief_no_supported_lane": "No brief: the people inference profile does not allow " +
		"conversation text, the only source a brief reads in this version.",
	"brief_generation_unavailable": "No brief: brief generation isn't available on the daemon.",
}

// peopleBriefCommandFailureNotice turns a refused brief command into the
// sentence the owner can act on. The daemon answers each gate a manual
// generation can hit with its own stable code, so the palette says what stands
// in the way instead of echoing an HTTP status line. retryable reports whether
// running the command again unchanged can succeed.
func peopleBriefCommandFailureNotice(err error) (notice string, retryable bool) {
	var coded interface{ APIErrorCode() string }
	notice = "Brief failed: " + textutil.SanitizeTerminal(peopleBriefFailureReason(err))
	if errors.As(err, &coded) {
		code := coded.APIErrorCode()
		if refusal, ok := peopleBriefRefusals[code]; ok {
			return refusal, false
		}
		switch code {
		case "person_brief_busy":
			return "No brief: another worker is sweeping this person right now. " +
				"Retry once it finishes.", true
		case "person_brief_not_found", "person_brief_not_tracked", "person_profile_not_found":
			return notice, false
		case "person_brief_failed":
			return "Brief failed: the daemon hit an internal error.", retryableAPIError(err)
		}
	}
	return notice, retryableAPIError(err)
}

// peopleBriefFailureReason gives the daemon's own message for a failure it
// answered, without the HTTP status line, so the reason fits beside the hint.
func peopleBriefFailureReason(err error) string {
	if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok {
		return apiErr.Message
	}
	return err.Error()
}

// peopleBriefRetryHint names what r does after a retryable failure. A
// generation that failed without a refusal the daemon explained may have
// already run the model, so its hint warns that r can charge a second time.
func peopleBriefRetryHint(command peopleBriefCommand, err error) string {
	var coded interface{ APIErrorCode() string }
	refused := errors.As(err, &coded) && coded.APIErrorCode() == "person_brief_busy"
	if command == peopleBriefCommandGenerate && !refused {
		return "[r retry, may charge again]"
	}
	return "[r retry]"
}

// peopleBriefVersionChanged reports the daemon's answer to a reject whose
// version a newer one replaced.
func peopleBriefVersionChanged(err error) bool {
	var coded interface{ APIErrorCode() string }
	return errors.As(err, &coded) && coded.APIErrorCode() == "person_brief_version_changed"
}

// peopleBriefTransientFailures words each failure class a provider or daemon
// hiccup causes, which running the generation again can clear.
var peopleBriefTransientFailures = map[string]string{
	"rate_limited":  "No brief: the provider hit its rate limit.",
	"timeout":       "No brief: the provider timed out.",
	"provider_http": "No brief: the provider returned an error.",
	"internal":      "No brief: the daemon hit an internal error.",
}

// peopleBriefRunNotice words a finished generation, leading with the reason so
// a long attempt ID gives way first beside the retry hint. retryable reports a
// run that ended without a version for a reason a second try can clear.
func peopleBriefRunNotice(run *peoplebrowser.PersonBriefRun) (notice string, retryable bool) {
	if run == nil {
		return "Brief generation returned no run.", false
	}
	attempt := run.AttemptID
	if attempt == "" {
		attempt = "none"
	}
	if run.BriefVersion > 0 {
		return "Brief attempt " + textutil.SanitizeTerminal(attempt) +
			": version " + strconv.Itoa(run.BriefVersion) + ".", false
	}
	reason, retryable := peopleBriefTransientFailures[run.BriefFailureClass]
	if !retryable {
		reason = "No brief (" + textutil.SanitizeTerminal(cmp.Or(run.BriefFailureClass, "no reason reported")) + ")."
	}
	return reason + " Attempt " + textutil.SanitizeTerminal(attempt) + ".", retryable
}

func peopleBriefRejectNotice(brief *peoplebrowser.PersonBrief) string {
	if brief == nil {
		return "Brief rejected."
	}
	return "Brief v" + strconv.Itoa(brief.Version) + " rejected."
}

// parsePeopleBriefCommand maps one typed palette line onto a command. The
// reason is everything after "brief reject" and may be empty.
func parsePeopleBriefCommand(line string) (peopleBriefCommand, string) {
	trimmed := strings.TrimSpace(line)
	rest, ok := strings.CutPrefix(trimmed, "brief")
	if !ok || (rest != "" && !strings.HasPrefix(rest, " ")) {
		return peopleBriefCommandNone, ""
	}
	rest = strings.TrimSpace(rest)
	switch {
	case rest == "enroll":
		return peopleBriefCommandEnroll, ""
	case rest == "generate":
		return peopleBriefCommandGenerate, ""
	case rest == "reject":
		return peopleBriefCommandReject, ""
	case strings.HasPrefix(rest, "reject "):
		return peopleBriefCommandReject, strings.TrimSpace(strings.TrimPrefix(rest, "reject "))
	default:
		return peopleBriefCommandNone, ""
	}
}

func newPeopleBriefCommandForm() peopleFormState {
	input := textinput.New()
	input.Placeholder = "brief generate"
	input.CharLimit = 200
	input.SetWidth(54)
	input.Focus()
	return peopleFormState{overlay: peopleOverlayBriefCommand, commandInput: input}
}

// handlePeopleBriefKey owns the brief's keys on the Overview tab: b toggles the
// structured view, : opens the command palette, and Esc leaves the structured
// view without leaving the contact. None of them needs a command: the palette's
// input takes focus when the overlay is built.
func (m Model) handlePeopleBriefKey(msg tea.KeyPressMsg) (Model, bool) {
	if m.peopleState.briefStructured {
		switch msg.String() {
		case keyNameEsc, keyNameBackspace, "b":
			m.peopleState.briefStructured = false
			m.peopleState.scrollOffset = 0
			return m, true
		case "[", "]", "n":
			// The relationship year and the notes editor belong to the
			// overview, which this view has replaced. Swallow them rather than
			// acting on a surface the reader cannot see.
			return m, true
		}
	}
	switch msg.String() {
	case "b":
		if m.peopleState.brief == nil {
			return m, false
		}
		m.peopleState.briefStructured = true
		m.peopleState.scrollOffset = 0
		return m, true
	case ":":
		if m.peopleBriefPersonID() <= 0 {
			return m, false
		}
		if _, ok := m.peopleBriefWriter(); !ok {
			return m, false
		}
		m.peopleState.briefNotice = ""
		m.peopleState.briefRetry = peopleBriefRetry{}
		m.peopleState.form = newPeopleBriefCommandForm()
		return m, true
	}
	return m, false
}

// handlePeopleBriefCommandKey drives the palette. It never runs while a
// command is in flight: submitting closes the overlay before dispatching, so
// the outcome lands on the Overview's info line rather than in a modal the
// reader has to dismiss.
func (m Model) handlePeopleBriefCommandKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	form := &m.peopleState.form
	switch msg.String() {
	case keyNameEsc:
		form.close()
		m.updatePeopleLoading()
		return m, nil
	case keyNameCtrlC:
		m.quitting = true
		return m, tea.Quit
	case keyNameEnter:
		return m.submitPeopleBriefCommand()
	}
	var cmd tea.Cmd
	form.commandInput, cmd = form.commandInput.Update(msg)
	form.notice = ""
	return m, cmd
}

func (m Model) submitPeopleBriefCommand() (tea.Model, tea.Cmd) {
	form := &m.peopleState.form
	personID := m.peopleBriefPersonID()
	if personID <= 0 {
		form.notice = peopleBriefUnpromoted
		return m, nil
	}
	command, reason := parsePeopleBriefCommand(form.commandInput.Value())
	if command == peopleBriefCommandNone {
		form.notice = "Unknown command. Try " + briefCommandUsage
		return m, nil
	}
	if _, ok := m.peopleBriefWriter(); !ok {
		form.notice = "Brief commands are unavailable on this backend."
		return m, nil
	}
	// Bind a reject to the version on screen, so a generation landing first
	// cannot redirect it to a version the owner never saw.
	version := 0
	if command == peopleBriefCommandReject {
		if m.peopleState.brief == nil {
			form.notice = "No brief on screen to reject."
			return m, nil
		}
		version = m.peopleState.brief.Version
	}
	form.close()
	return m.startPeopleBriefCommand(command, personID, reason, version)
}

func (m Model) startPeopleBriefCommand(
	command peopleBriefCommand, personID int64, reason string, version int,
) (tea.Model, tea.Cmd) {
	// The command captures the request ID its answer is matched against, so
	// bump it first: an answer that arrives after the contact moved on is
	// dropped by peopleAsyncContextMatches. The same bump supersedes a notes
	// load still in flight, which bumpRequestID settles rather than strands.
	m.peopleState.bumpRequestID()
	cmd := m.runPeopleBriefCommand(command, personID, reason, version)
	m.peopleState.briefCommandRunning = true
	m.peopleState.briefRetry = peopleBriefRetry{}
	m.peopleState.briefNotice = peopleBriefRunningNotice(command)
	m.loading = true
	return m, tea.Batch(m.startSpinner(), cmd)
}

func peopleBriefRunningNotice(command peopleBriefCommand) string {
	switch command {
	case peopleBriefCommandEnroll:
		return "Enrolling for briefs..."
	case peopleBriefCommandGenerate:
		return "Generating a brief; this spends provider budget..."
	case peopleBriefCommandReject:
		return "Rejecting the current brief..."
	case peopleBriefCommandNone:
		return ""
	}
	return ""
}

func (m Model) peopleBriefCommandFormView() string {
	form := m.peopleState.form
	lines := []string{
		m.styles.modalTitle.Render("Brief commands"), "",
		"> " + form.commandInput.View(), "", briefCommandUsage,
	}
	if form.notice != "" {
		lines = append(lines, "", m.styles.err.Render(form.notice))
	}
	return strings.Join(lines, "\n") + "\n\nEnter runs · Esc cancels"
}

// peopleOverviewBriefLines renders the brief under the contact-state lines: the
// stored version and date, then the paragraph the owner reads.
func (m Model) peopleOverviewBriefLines() []string {
	if _, ok := m.peopleBriefReader(); !ok {
		return nil
	}
	heading := []string{"", " Last time we talked"}
	if m.peopleBriefPersonID() <= 0 {
		return append(heading, " "+peopleBriefUnpromoted)
	}
	switch {
	case m.peopleState.briefErr != nil:
		return append(heading, " Brief is unavailable."+m.reloadHint(" Press r to retry."))
	case m.peopleState.briefLoading && m.peopleState.brief == nil:
		return append(heading, " "+m.spinnerIndicator()+" Loading brief...")
	case !m.peopleState.briefLoaded:
		return append(heading, " The brief has not loaded."+m.reloadHint(" Press r to retry."))
	case m.peopleState.brief == nil:
		return append(heading, " No brief yet. Press : to run "+briefCommandUsage)
	}
	brief := m.peopleState.brief
	lines := make([]string, 0, len(heading)+4)
	lines = append(lines, heading...)
	lines = append(lines, " "+peopleBriefVersionLine(brief))
	for _, line := range wrapText(
		textutil.SanitizeTerminal(brief.RenderedText), max(m.width-1, 1),
	) {
		lines = append(lines, " "+line)
	}
	return append(lines, " Press b for the structured view")
}

func peopleBriefVersionLine(brief *peoplebrowser.PersonBrief) string {
	line := "Brief v" + strconv.Itoa(brief.Version) + ", " + formatPeopleBriefDate(brief.GeneratedAt)
	if brief.RejectedAt != nil {
		line += " (rejected)"
	}
	return line
}

// peopleBriefStructuredLines renders one section per structured kind with the
// date of every archive item the kind's entries cite. The last interaction
// leads: it is the one item every brief carries, so a brief made of nothing
// else must still show it rather than read as empty.
func (m Model) peopleBriefStructuredLines() []string {
	brief := m.peopleState.brief
	if brief == nil {
		return []string{" No brief to expand"}
	}
	header := " " + peopleBriefVersionLine(brief) + " — structured view"
	if brief.DroppedItemCount > 0 {
		header += " · Dropped items: " + strconv.Itoa(brief.DroppedItemCount)
	}
	lines := []string{header}
	if brief.RejectedAt != nil {
		rejected := " Rejected " + formatPeopleBriefDate(*brief.RejectedAt)
		if reason := strings.TrimSpace(brief.RejectedReason); reason != "" {
			rejected += ": " + textutil.SanitizeTerminal(reason)
		}
		lines = append(lines, rejected)
	}
	if len(brief.Evidence) > 0 && !slices.ContainsFunc(brief.Items, func(item peoplebrowser.PersonBriefItem) bool {
		return len(item.Evidence) > 0
	}) {
		lines = append(lines, "", " Whole brief evidence (item links unavailable)")
		lines = append(lines, peopleBriefEvidenceLines(brief.Evidence)...)
	}
	for _, section := range []struct {
		heading string
		kind    peoplebrowser.PersonBriefItemKind
	}{
		{"Last interaction", peoplebrowser.PersonBriefLastInteraction},
		{"Highlights", peoplebrowser.PersonBriefHighlight},
		{"Follow-ups", peoplebrowser.PersonBriefFollowUp},
		{"Appreciations", peoplebrowser.PersonBriefAppreciation},
		{"Uncertainties", peoplebrowser.PersonBriefUncertainty},
	} {
		lines = append(lines, "", " "+section.heading)
		lines = append(lines, m.peopleBriefSectionLines(brief.Items, section.kind)...)
	}
	return append(lines, "", " Esc returns to the overview")
}

func (m Model) peopleBriefSectionLines(
	items []peoplebrowser.PersonBriefItem, kind peoplebrowser.PersonBriefItemKind,
) []string {
	var lines []string
	for _, item := range items {
		if item.Kind != kind {
			continue
		}
		for index, line := range wrapText(
			textutil.SanitizeTerminal(peopleBriefItemText(item)), max(m.width-4, 1),
		) {
			prefix := "   "
			if index == 0 {
				prefix = " - "
			}
			lines = append(lines, prefix+line)
		}
		if why := strings.TrimSpace(item.Why); why != "" {
			lines = append(lines, "     why: "+textutil.SanitizeTerminal(why))
		}
		lines = append(lines, peopleBriefEvidenceLines(item.Evidence)...)
	}
	if len(lines) == 0 {
		return []string{" - None"}
	}
	return lines
}

func peopleBriefItemText(item peoplebrowser.PersonBriefItem) string {
	text := item.Text
	if reason := strings.TrimSpace(item.Reason); reason != "" {
		text += " (" + reason + ")"
	}
	return text
}

func peopleBriefEvidenceLines(evidence []peoplebrowser.PersonBriefEvidence) []string {
	if len(evidence) == 0 {
		return []string{"     no source linked"}
	}
	parts := make([]string, 0, len(evidence))
	for _, reference := range evidence {
		part := formatPeopleBriefDate(reference.EventTime)
		if !reference.Supported {
			part += " (unsupported)"
		}
		parts = append(parts, part)
	}
	return []string{"     " + strings.Join(parts, ", ")}
}

func formatPeopleBriefDate(value time.Time) string {
	if value.IsZero() {
		return "—"
	}
	return value.Format(briefDateFormat)
}
