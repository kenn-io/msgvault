package tui

import (
	"archive/zip"
	"charm.land/lipgloss/v2"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
)

func TestErrorBoxRetryReloadsAFailedList(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	calls, statsCalls := 0, 0
	engine := &querytest.MockEngine{
		ListMessagesFunc: func(context.Context, query.MessageFilter) ([]query.MessageSummary, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("archive unavailable")
			}
			return []query.MessageSummary{{ID: 1, Subject: "Hello"}}, nil
		},
		GetTotalStatsFunc: func(context.Context, query.StatsOptions) (*query.TotalStats, error) {
			statsCalls++
			if statsCalls == 1 {
				return nil, errors.New("archive unavailable")
			}
			return &query.TotalStats{MessageCount: 7}, nil
		},
	}
	model := NewBuilder().WithLevel(levelMessageList).WithSize(100, 30).Build()
	model.engine = engine

	// A filter change reloads the list and its totals, and both fail.
	statsCmd := model.refreshStats()
	for _, msg := range runBatchCommand(t, tea.Batch(model.loadMessages(), statsCmd)) {
		model = sendMsg(t, model, msg)
	}
	require.Equal(modalError, model.modal)
	assert.Contains(stripANSI(model.renderErrorModal()), "[r] Retry")

	dismissed, cmd := sendKey(t, model, keyEnter())
	assert.Nil(cmd, "other keys dismiss without retrying")
	assert.Equal(modalNone, dismissed.modal)

	model, cmd = sendKey(t, model, key('r'))
	require.NotNil(cmd)
	assert.Equal(modalNone, model.modal)
	assert.True(model.loading)

	for _, msg := range runBatchCommand(t, cmd) {
		model = sendMsg(t, model, msg)
	}
	assert.Equal(modalNone, model.modal)
	assert.False(model.loading)
	require.Len(model.messages, 1)
	assert.Equal("Hello", model.messages[0].Subject)
	require.NotNil(model.stats, "retry reloads the totals that failed with the list")
	assert.Equal(int64(7), model.stats.MessageCount)
}

func TestAttachmentFailureRetryRepeatsTheDownload(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	reader := mapAttachmentReader{data: map[string][]byte{}}
	const hash = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	model := NewBuilder().WithLevel(levelMessageDetail).Build()
	model.actions = NewActionControllerWithOptions(&querytest.MockEngine{}, ActionControllerOptions{
		AttachmentReader:    reader,
		AttachmentOutputDir: t.TempDir(),
	})
	download := model.actions.DownloadAttachment(query.AttachmentInfo{Filename: "note.txt", ContentHash: hash})

	model = sendMsg(t, model, download())
	require.Equal("Download Failed", model.modalResultTitle)
	assert.Contains(stripANSI(model.renderExportResultModal()), "[r] Retry")

	reader.data[hash] = []byte("hello")
	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(cmd)
	assert.True(model.loading)

	model = sendMsg(t, model, runPeopleCommandMessage[ExportResultMsg](t, cmd))
	assert.False(model.loading)
	assert.Equal("Download Complete", model.modalResultTitle)
	assert.NotContains(stripANSI(model.renderExportResultModal()), "[r] Retry")
}

func TestAttachmentFailuresThatOfferNoRetry(t *testing.T) {
	const hash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	blocked := query.AttachmentInfo{Filename: "run.exe", ContentHash: hash}
	badLink := query.AttachmentInfo{Filename: "run.exe", URL: "file:///run.exe"}
	link := query.AttachmentInfo{Filename: "a.pdf", URL: "https://example.com/a.pdf"}
	noHash := query.AttachmentInfo{Filename: "contract.pdf", MimeType: "application/pdf"}
	badHash := query.AttachmentInfo{Filename: "contract.pdf", MimeType: "application/pdf", ContentHash: "not-a-hash"}
	for _, tc := range []struct {
		name  string
		att   query.AttachmentInfo
		open  bool
		title string
	}{
		{name: "open blocked file type", att: blocked, open: true, title: "Open Blocked"},
		{name: "open non-web link", att: badLink, open: true, title: "Open Failed"},
		{name: "download link", att: link, title: "Download Failed"},
		{name: "download without hash", att: noHash, title: "Download Failed"},
		{name: "open without hash", att: noHash, open: true, title: "Open Failed"},
		{name: "download invalid hash", att: badHash, title: "Download Failed"},
		{name: "open invalid hash", att: badHash, open: true, title: "Open Failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, _ := exportRetryController(t, nil)
			cmd := ctrl.DownloadAttachment(tc.att)
			if tc.open {
				cmd = ctrl.OpenAttachment(tc.att)
			}

			result := runPeopleCommandMessage[ExportResultMsg](t, cmd)

			require.Error(t, result.Err)
			assert.Equal(t, tc.title, result.Title)
			assert.Nil(t, result.retry)
			model := sendMsg(t, NewBuilder().WithLevel(levelMessageDetail).Build(), result)
			assert.NotContains(t, stripANSI(model.renderExportResultModal()), "[r] Retry")
		})
	}
}

func TestStagingFailureKeepsTheBatchForRetry(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	saver := &captureManifestSaver{err: errors.New("disk full")}
	model := NewBuilder().Build()
	model.actions = NewActionControllerWithOptions(&querytest.MockEngine{}, ActionControllerOptions{ManifestSaver: saver})
	manifest := deletion.NewManifest("test", []string{"a"})
	model.pendingManifest = manifest
	model.modal = modalDeleteConfirm

	model, _ = sendKey(t, model, key('y'))
	require.Equal(modalDeleteResult, model.modal)
	assert.Contains(stripANSI(model.renderDeleteResultModal()), "[r] Retry")

	saver.err = nil
	model, _ = sendKey(t, model, key('r'))

	assert.Same(manifest, saver.manifest)
	assert.Nil(model.pendingManifest)
	assert.Contains(model.modalResult, "Staged 1 messages")
	assert.NotContains(stripANSI(model.renderDeleteResultModal()), "[r] Retry")
}

func TestPeopleBriefCommandFailureRetriesWithR(t *testing.T) {
	assertions := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		rejectErr:         errors.New("daemon unavailable"),
		rejected:          testPersonBrief(),
	}
	// The first reject may have landed with its response lost, and a
	// generation made version 3 current since.
	newer := testPersonBrief()
	newer.Version = 3
	backend.brief = newer
	model := peopleBriefModel(backend, testPersonBrief())
	model, _ = sendKey(t, model, key(':'))
	model = typePeopleBriefCommand(t, model, "brief reject wrong thread")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)
	updated, reload := model.Update(runPeopleCommandMessage[peopleBriefCommandMsg](t, cmd))
	model = asModel(t, updated)
	assertions.Equal("Brief failed: daemon unavailable", model.peopleState.briefNotice)
	assertions.Equal("[r retry]", model.peopleState.briefRetry.hint)
	require.NotNil(reload, "the failure reloads the brief")
	failed := sendMsg(t, model, runPeopleCommandMessage[peopleBriefLoadedMsg](t, reload))
	require.NotNil(failed.peopleState.brief)
	require.Equal(3, failed.peopleState.brief.Version)

	t.Run("waits for notes loading", func(t *testing.T) {
		model := failed
		model.peopleState.attributesLoading = true
		requestID := model.peopleState.requestID

		model, cmd := sendKey(t, model, key('r'))
		assert.Nil(t, cmd)
		assert.Equal(t, requestID, model.peopleState.requestID)
		assert.True(t, model.peopleState.attributesLoading)
		assert.False(t, model.peopleState.briefCommandRunning)
	})

	// The retry still names version 2, the one the owner rejected, so the
	// daemon never rejects version 3.
	backend.rejectErr = nil
	model, cmd = sendKey(t, failed, key('r'))
	require.NotNil(cmd)
	requestID := model.peopleState.requestID

	model, again := sendKey(t, model, key('r'))
	assertions.Nil(again, "r waits for the running brief command")
	assertions.Equal(requestID, model.peopleState.requestID)
	assertions.True(model.peopleState.briefCommandRunning)

	model = sendMsg(t, model, runPeopleCommandMessage[peopleBriefCommandMsg](t, cmd))

	assertions.Equal([]string{"wrong thread", "wrong thread"}, backend.rejectRequests)
	assertions.Equal([]int{2, 2}, backend.rejectVersions)
	assertions.Equal("Brief v2 rejected.", model.peopleState.briefNotice)
}

func TestBriefRejectNeedsABriefOnScreen(t *testing.T) {
	assert := assert.New(t)
	// The brief has not loaded, or its load failed, so a reject has no
	// version to name and would reject whatever is current when it lands.
	backend := &fakePeopleBriefBackend{fakePeopleBackend: &fakePeopleBackend{}, brief: testPersonBrief()}
	model := peopleBriefModel(backend, nil)

	model, _ = sendKey(t, model, key(':'))
	model = typePeopleBriefCommand(t, model, "brief reject wrong thread")
	model, cmd := sendKey(t, model, keyEnter())

	assert.Nil(cmd)
	assert.Empty(backend.rejectRequests)
	assert.Equal(peopleOverlayBriefCommand, model.peopleState.form.overlay)
	assert.Equal("No brief on screen to reject.", model.peopleState.form.notice)
}

func TestNotesSaveFailureNamesCtrlSAndSkipsRetryForRefusals(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleAttributesBackend{setAttributeErrs: []error{
		errors.New("daemon unavailable"),
		&daemonclient.APIError{Status: http.StatusUnauthorized, Code: "unauthorized", Message: "token expired"},
		&daemonclient.APIError{Status: http.StatusBadRequest, Code: "attribute_value_invalid", Message: "too long"},
	}}
	model := peopleOverviewNotesModel(backend, true)
	model.peopleState.attributes = &peoplebrowser.Attributes{
		PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{Definition: peopleNotesDefinition()}},
	}
	model.peopleState.attributesLoaded = true
	model, _ = sendKey(t, model, key('n'))
	model, _ = sendKey(t, model, key('x'))
	ctrlS := tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}

	model, save := sendKey(t, model, ctrlS)
	model = sendMsg(t, model, runPeopleCommandMessage[peopleAttributeSetMsg](t, save))
	assert.Equal("Save failed: daemon unavailable. Ctrl+S to retry.", model.peopleState.form.notice)

	// A long error wraps inside the form, keeping its retry key on screen.
	long := "Save failed: dial tcp 127.0.0.1:8080: connect: connection refused while reaching the archive daemon. Ctrl+S to retry."
	for _, form := range []func(Model) Model{
		func(m Model) Model { return m },
		func(m Model) Model { m.peopleState.form = newPeopleFieldForm(); return m },
	} {
		wide := form(model)
		wide.width, wide.height = 80, 40
		wide.peopleState.form.notice = long
		view := stripANSI(wide.View().Content)
		assert.Contains(view, "retry.")
		for _, line := range strings.Split(view, "\n") {
			assert.LessOrEqual(lipgloss.Width(line), 80)
		}
	}

	// Signing in again fixes an expired credential, so the same draft can save.
	model, save = sendKey(t, model, ctrlS)
	model = sendMsg(t, model, runPeopleCommandMessage[peopleAttributeSetMsg](t, save))
	assert.Contains(model.peopleState.form.notice, "Ctrl+S to retry.")

	model, save = sendKey(t, model, ctrlS)
	model = sendMsg(t, model, runPeopleCommandMessage[peopleAttributeSetMsg](t, save))
	assert.NotContains(model.peopleState.form.notice, "retry")
	require.Len(backend.setRequests, 3)
	assert.Equal("x", *backend.setRequests[2].Value.Text)
}

func exportRetryController(t *testing.T, data map[string][]byte) (*ActionController, string) {
	t.Helper()
	outputDir := t.TempDir()
	return NewActionControllerWithOptions(&querytest.MockEngine{}, ActionControllerOptions{
		AttachmentReader:    mapAttachmentReader{data: data},
		AttachmentOutputDir: outputDir,
	}), outputDir
}

func zipEntryNames(t *testing.T, path string) []string {
	t.Helper()
	r, err := zip.OpenReader(path)
	require.NoError(t, err)
	defer func() { _ = r.Close() }()
	var names []string
	for _, f := range r.File {
		names = append(names, f.Name)
	}
	return names
}

func TestPartialExportRetryExportsTheWholeSelection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const goodHash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	const missingHash = "def456abc123def456abc123def456abc123def456abc123def456abc123def4"
	data := map[string][]byte{goodHash: []byte("good")}
	ctrl, outputDir := exportRetryController(t, data)
	detail := &query.MessageDetail{ID: 1, Subject: "Test", Attachments: []query.AttachmentInfo{
		{Filename: "good.pdf", ContentHash: goodHash},
		{Filename: "missing.pdf", ContentHash: missingHash},
		{Filename: "link.pdf", URL: "https://example.com/link.pdf"},
	}}

	first := runPeopleCommandMessage[ExportResultMsg](t, ctrl.ExportAttachments(detail, map[int]bool{0: true, 1: true, 2: true}))
	require.Error(first.Err)
	require.NotNil(first.retry)
	assert.Equal("Export Complete", first.Title)
	firstZip := filepath.Join(outputDir, "Test_1.zip")
	saved, err := os.ReadFile(firstZip)
	require.NoError(err)

	data[missingHash] = []byte("found")
	retried := runPeopleCommandMessage[ExportResultMsg](t, first.retry)
	retryZip := filepath.Join(outputDir, "Test_1_1.zip")
	assert.Contains(retried.Result, "Exported 2 attachment(s)")
	assert.Contains(retried.Result, retryZip)
	assert.Nil(retried.retry)
	assert.ElementsMatch([]string{"good.pdf", "missing.pdf"}, zipEntryNames(t, retryZip))
	kept, err := os.ReadFile(firstZip)
	require.NoError(err)
	assert.Equal(saved, kept)
}

func TestExportRetryKeepsAFileCreatedAfterTheFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const hash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	data := map[string][]byte{}
	ctrl, outputDir := exportRetryController(t, data)
	detail := &query.MessageDetail{ID: 1, Subject: "Test", Attachments: []query.AttachmentInfo{
		{Filename: "a.pdf", ContentHash: hash},
	}}

	first := runPeopleCommandMessage[ExportResultMsg](t, ctrl.ExportAttachments(detail, map[int]bool{0: true}))
	require.NotNil(first.retry)
	assert.Equal("Export Failed", first.Title)
	target := filepath.Join(outputDir, "Test_1.zip")
	require.NoError(os.WriteFile(target, []byte("irreplaceable"), 0o600))

	data[hash] = []byte("a")
	retried := runPeopleCommandMessage[ExportResultMsg](t, first.retry)
	assert.Contains(retried.Result, filepath.Join(outputDir, "Test_1_1.zip"))
	kept, err := os.ReadFile(target)
	require.NoError(err)
	assert.Equal("irreplaceable", string(kept))
}

func TestOpenRetryDownloadsAFreshCopy(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const hash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	ctrl, outputDir := exportRetryController(t, map[string][]byte{hash: []byte("contract")})
	ctrl.markUntrusted = func(string) error { return nil }
	var opened []string
	var openedContent []string
	ctrl.openTarget = func(_ context.Context, target string) error {
		opened = append(opened, target)
		got, err := os.ReadFile(target)
		require.NoError(err)
		openedContent = append(openedContent, string(got))
		if len(opened) == 1 {
			return errors.New("no opener")
		}
		return nil
	}
	att := query.AttachmentInfo{Filename: "contract.pdf", MimeType: "application/pdf", ContentHash: hash}

	first := runPeopleCommandMessage[ExportResultMsg](t, ctrl.OpenAttachment(att))
	require.NotNil(first.retry)
	// Something else is saved over the first copy before the reader retries.
	firstCopy := filepath.Join(outputDir, "contract.pdf")
	require.NoError(os.WriteFile(firstCopy, []byte("replacement"), 0o600))
	retried := runPeopleCommandMessage[ExportResultMsg](t, first.retry)

	assert.Equal("Attachment Opened", retried.Title)
	assert.Equal([]string{firstCopy, filepath.Join(outputDir, "contract_1.pdf")}, opened)
	assert.Equal([]string{"contract", "contract"}, openedContent)
	got, err := os.ReadFile(firstCopy)
	require.NoError(err)
	assert.Equal("replacement", string(got), "the retry leaves the existing file alone")
}

func TestBriefRejectRefusalsOfferNoRetry(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
		notice string
	}{
		{code: "person_brief_not_found", status: http.StatusNotFound},
		{code: "person_brief_not_tracked", status: http.StatusNotFound},
		{code: "person_profile_not_found", status: http.StatusNotFound},
		{code: "bad_request", status: http.StatusBadRequest},
		{code: "forbidden", status: http.StatusForbidden},
		{
			code: "person_brief_version_changed", status: http.StatusConflict,
			notice: "Brief version 2 is no longer current; nothing was rejected.",
		},
	} {
		t.Run(tc.code, func(t *testing.T) {
			assert := assert.New(t)
			backend := &fakePeopleBriefBackend{
				fakePeopleBackend: &fakePeopleBackend{},
				rejectErr:         &daemonclient.APIError{Status: tc.status, Code: tc.code, Message: "refused"},
			}
			model := peopleBriefModel(backend, testPersonBrief())
			model = runPeopleBriefCommandForTest(t, model, "brief reject wrong thread")

			assert.Equal([]int{2}, backend.rejectVersions)
			assert.NotContains(model.peopleState.briefNotice, "[r retry]")
			assert.Equal(peopleBriefCommandNone, model.peopleState.briefRetry.command)
			if tc.notice != "" {
				assert.Equal(tc.notice, model.peopleState.briefNotice)
				assert.True(model.peopleState.briefLoading, "the newer version loads in place of the replaced one")
			}
		})
	}
}

func TestMeetingSearchParseErrorOffersNoRetry(t *testing.T) {
	model := New(&querytest.MockEngine{}, Options{})

	loaded := runPeopleCommandMessage[meetingSearchLoadedMsg](t, model.loadMeetingSearch("after:banana", 0, false))

	require.Error(t, loaded.err)
	assert.Nil(t, loaded.retry)
}

func TestRefusedSemanticSearchOffersNoRetry(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).
		WithActiveSearch("needle include:cold", searchModeSemantic).Build()
	model.semanticSearch = &recordingSemanticSearcher{
		err: fmt.Errorf("refused: %w", query.ErrSemanticSearchRefused),
	}

	loaded := runPeopleCommandMessage[searchResultsMsg](t, model.loadSearch("needle include:cold"))

	require.Error(t, loaded.err)
	assert.Nil(t, loaded.retry)
}

func TestFailedBriefGenerationShowsASavedBriefAndWarnsOfASecondCharge(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	// The daemon saved version 3, then its answer was lost.
	saved := testPersonBrief()
	saved.Version = 3
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		brief:             saved,
		generateErr:       errors.New("connection reset"),
	}
	model := peopleBriefModel(backend, testPersonBrief())
	model, _ = sendKey(t, model, key(':'))
	model = typePeopleBriefCommand(t, model, "brief generate")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)

	updated, cmd := model.Update(runPeopleCommandMessage[peopleBriefCommandMsg](t, cmd))
	model = asModel(t, updated)
	assert.Equal("Brief failed: connection reset", model.peopleState.briefNotice)
	assert.Equal("[r retry, may charge again]", model.peopleState.briefRetry.hint)
	require.NotNil(cmd, "the failure reloads the brief")
	model = sendMsg(t, model, runPeopleCommandMessage[peopleBriefLoadedMsg](t, cmd))

	require.NotNil(model.peopleState.brief)
	assert.Equal(3, model.peopleState.brief.Version)
	assert.Equal(peopleBriefCommandGenerate, model.peopleState.briefRetry.command)

	model.peopleState.relationshipErr = errors.New("calendar unavailable")
	lines := strings.Join(model.peopleOverviewRelationshipLines(), "\n")
	assert.Contains(lines, "calendar unavailable")
	assert.NotContains(lines, "[r retry]", "r would run the brief command, not reload the calendar")

	// The reload failed too, and notes never loaded: r still runs the command.
	model.peopleState.briefErr = errors.New("daemon unavailable")
	model.peopleState.attributesLoaded = false
	overview := strings.Join(append(model.peopleOverviewBriefLines(), model.peopleOverviewNotesLines()...), "\n")
	assert.Contains(overview, "Brief is unavailable.")
	assert.NotContains(overview, "Press r to retry", "r would generate again, not reload")

	// r does nothing while a brief command runs, so nothing offers it.
	model.peopleState.briefRetry = peopleBriefRetry{}
	model.peopleState.briefCommandRunning = true
	overview = strings.Join(append(model.peopleOverviewBriefLines(), model.peopleOverviewNotesLines()...), "\n")
	assert.NotContains(overview, "Press r to retry", "r waits for the running command")
}

func deletionPrepModel(engine query.Engine) Model {
	model := NewBuilder().WithLevel(levelAggregates).WithViewType(query.ViewSenders).Build()
	model.actions = NewActionControllerWithOptions(engine, ActionControllerOptions{})
	model.accounts = []query.AccountInfo{{ID: 1, SourceType: "gmail", Identifier: "owner@example.com"}}
	model.selection.aggregateKeys = map[string]bool{"alice@example.com": true}
	model.selection.aggregateViewType = query.ViewSenders
	return model
}

func TestDeletionPreparationRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		allMatches     bool
		nothingToStage bool
		refused        bool
	}{
		{name: "selected"},
		{name: "all matches", allMatches: true},
		{name: "nothing to stage", nothingToStage: true},
		{name: "daemon refuses the query", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			calls := 0
			model := deletionPrepModel(&querytest.MockEngine{
				GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
					calls++
					if tc.nothingToStage {
						return nil, nil
					}
					if tc.refused {
						return nil, &daemonclient.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "invalid filter"}
					}
					if calls == 1 {
						return nil, errors.New("archive unavailable")
					}
					return []query.DeletionTarget{{
						MessageID: 1, SourceID: 1, SourceType: "gmail",
						SourceIdentifier: "owner@example.com", SourceMessageID: "gid1",
					}}, nil
				},
			})

			if tc.allMatches {
				model.selection.aggregateKeys = map[string]bool{}
				updated, cmd := model.stageAllMatchesForDeletion()
				model = sendMsg(t, asModel(t, updated), runPeopleCommandMessage[deletionPreparedMsg](t, cmd))
			} else {
				updated, _ := model.stageForDeletion()
				model = asModel(t, updated)
			}
			require.Equal(modalDeleteResult, model.modal)
			if tc.nothingToStage || tc.refused {
				assert.NotContains(stripANSI(model.renderDeleteResultModal()), "[r] Retry")
				return
			}
			assert.Contains(stripANSI(model.renderDeleteResultModal()), "[r] Retry")

			model, cmd := sendKey(t, model, key('r'))
			if tc.allMatches {
				require.NotNil(cmd)
				model = sendMsg(t, model, runPeopleCommandMessage[deletionPreparedMsg](t, cmd))
			}

			assert.Equal(2, calls)
			assert.Equal(modalDeleteConfirm, model.modal)
			require.NotNil(model.pendingManifest)
			assert.Equal([]string{"gid1"}, model.pendingManifest.GmailIDs)
		})
	}
}

// TestErrorModalWrapsItsMessageInsideTheTerminal checks that a long failure
// message wraps inside the error box at 80 columns, so the box's right border
// and the message's closing advice both stay on screen.
func TestErrorModalWrapsItsMessageInsideTheTerminal(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithSize(80, 28).Build()
	model.modal = modalError
	model.modalResult = "API error (503): the query exceeded the server time limit; " +
		"narrow the query and retry"
	model.modalRetry = func(*Model) tea.Cmd { return nil }

	box := stripANSI(model.overlayModal(strings.Repeat("\n", 27)))
	var text strings.Builder
	for line := range strings.SplitSeq(box, "\n") {
		assert.LessOrEqual(t, lipgloss.Width(line), 80, line)
		text.WriteString(strings.Trim(line, "│╭╮╰╯─ ") + " ")
	}
	assert.Contains(t, strings.Join(strings.Fields(text.String()), " "), "narrow the query and retry")
	assert.Contains(t, box, "╮")
	assert.Contains(t, box, "[r] Retry")
}
