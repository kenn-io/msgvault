package tui

import (
	"archive/zip"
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
	calls := 0
	engine := &querytest.MockEngine{
		ListMessagesFunc: func(context.Context, query.MessageFilter) ([]query.MessageSummary, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("archive unavailable")
			}
			return []query.MessageSummary{{ID: 1, Subject: "Hello"}}, nil
		},
	}
	model := NewBuilder().WithLevel(levelMessageList).WithSize(100, 30).Build()
	model.engine = engine

	model = sendMsg(t, model, model.loadMessages()())
	require.Equal(modalError, model.modal)
	assert.Contains(stripANSI(model.renderErrorModal()), "[r] Retry")

	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(cmd)
	assert.Equal(modalNone, model.modal)
	assert.True(model.loading)

	model = sendMsg(t, model, runPeopleCommandMessage[messagesLoadedMsg](t, cmd))
	assert.Equal(modalNone, model.modal)
	assert.False(model.loading)
	require.Len(model.messages, 1)
	assert.Equal("Hello", model.messages[0].Subject)
}

func TestErrorBoxOtherKeysDismissWithoutRetrying(t *testing.T) {
	calls := 0
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model.engine = &querytest.MockEngine{
		ListMessagesFunc: func(context.Context, query.MessageFilter) ([]query.MessageSummary, error) {
			calls++
			return nil, errors.New("archive unavailable")
		},
	}
	model = sendMsg(t, model, model.loadMessages()())

	model, cmd := sendKey(t, model, keyEnter())

	assert.Nil(t, cmd)
	assert.Equal(t, modalNone, model.modal)
	assert.Equal(t, 1, calls)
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

func TestBlockedAttachmentOffersNoRetry(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageDetail).Build()
	open := model.actions.OpenAttachment(query.AttachmentInfo{Filename: "run.exe", URL: "file:///run.exe"})

	model = sendMsg(t, model, open())

	assert.NotContains(t, stripANSI(model.renderExportResultModal()), "[r] Retry")
}

func TestSaveMessageFailureRetrySavesTheMessage(t *testing.T) {
	// A sync or duplicate merge can supply a raw email the archive lacked.
	for name, firstErr := range map[string]error{
		"read error":  errors.New("archive unavailable"),
		"missing raw": nil,
	} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			t.Chdir(t.TempDir())
			calls := 0
			model := NewBuilder().WithLevel(levelMessageDetail).WithDetail(&query.MessageDetail{ID: 42}).Build()
			model.actions = NewActionController(&querytest.MockEngine{
				GetMessageRawFunc: func(context.Context, int64) ([]byte, error) {
					calls++
					if calls == 1 {
						return nil, firstErr
					}
					return []byte("Subject: Test\r\n\r\nBody"), nil
				},
			}, "", nil)
			model, cmd := sendKey(t, model, key('s'))
			require.NotNil(cmd)
			model = sendMsg(t, model, cmd())
			assert.Equal("Save Failed", model.modalResultTitle)

			model, cmd = sendKey(t, model, key('r'))
			require.NotNil(cmd)
			assert.True(model.savingMessage)
			model = sendMsg(t, model, runPeopleCommandMessage[saveMessageResultMsg](t, cmd))

			assert.Equal("Message Saved", model.modalResultTitle)
			_, err := os.Stat("message-42.eml")
			require.NoError(err)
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
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		rejectErr:         errors.New("daemon unavailable"),
	}
	model := peopleBriefModel(backend, testPersonBrief())
	model = runPeopleBriefCommandForTest(t, model, "brief reject wrong thread")
	assert.Equal("[r retry] Brief command failed: daemon unavailable", model.peopleState.briefNotice)

	// The first reject may have landed with its response lost, and a
	// generation made version 3 current since. The retry still names version
	// 2, the one on screen, so the daemon never rejects version 3.
	backend.rejectErr = nil
	newer := testPersonBrief()
	newer.Version = 3
	backend.brief = newer
	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(cmd)
	model = sendMsg(t, model, runPeopleCommandMessage[peopleBriefCommandMsg](t, cmd))

	assert.Equal([]string{"wrong thread", "wrong thread"}, backend.rejectRequests)
	assert.Equal([]int{2, 2}, backend.rejectVersions)
	assert.Equal("Brief rejected.", model.peopleState.briefNotice)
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

func TestBriefRejectOfReplacedVersionReloadsWithoutRetry(t *testing.T) {
	assert := assert.New(t)
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		rejectErr: &daemonclient.APIError{
			Status: http.StatusConflict, Code: "person_brief_version_changed", Message: "replaced",
		},
	}
	model := peopleBriefModel(backend, testPersonBrief())
	model = runPeopleBriefCommandForTest(t, model, "brief reject wrong thread")

	assert.Equal([]int{2}, backend.rejectVersions)
	assert.Equal("Brief version 2 is no longer current; nothing was rejected.",
		model.peopleState.briefNotice)
	assert.Equal(peopleBriefCommandNone, model.peopleState.briefRetry.command)
	assert.True(model.peopleState.briefLoading, "the newer version loads in place of the replaced one")
}

func TestBriefRetryWaitsForRunningWork(t *testing.T) {
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		rejectErr:         errors.New("daemon unavailable"),
	}
	failed := runPeopleBriefCommandForTest(t, peopleBriefModel(backend, testPersonBrief()), "brief reject wrong thread")

	t.Run("brief command running", func(t *testing.T) {
		model, cmd := sendKey(t, failed, key('r'))
		require.NotNil(t, cmd)
		requestID := model.peopleState.requestID

		model, cmd = sendKey(t, model, key('r'))
		assert.Nil(t, cmd)
		assert.Equal(t, requestID, model.peopleState.requestID)
		assert.True(t, model.peopleState.briefCommandRunning)
	})

	t.Run("notes loading", func(t *testing.T) {
		model := failed
		model.peopleState.attributesLoading = true
		requestID := model.peopleState.requestID

		model, cmd := sendKey(t, model, key('r'))
		assert.Nil(t, cmd)
		assert.Equal(t, requestID, model.peopleState.requestID)
		assert.True(t, model.peopleState.attributesLoading)
		assert.False(t, model.peopleState.briefCommandRunning)
	})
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

func TestPartialExportWhoseOnlyFailureIsALinkOffersNoRetry(t *testing.T) {
	const goodHash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	ctrl, _ := exportRetryController(t, map[string][]byte{goodHash: []byte("good")})
	detail := &query.MessageDetail{ID: 1, Subject: "Test", Attachments: []query.AttachmentInfo{
		{Filename: "good.pdf", ContentHash: goodHash},
		{Filename: "link.pdf", URL: "https://example.com/link.pdf"},
	}}

	result := runPeopleCommandMessage[ExportResultMsg](t, ctrl.ExportAttachments(detail, map[int]bool{0: true, 1: true}))

	assert.Nil(t, result.retry)
}

func TestLinkDownloadOffersNoRetry(t *testing.T) {
	ctrl, _ := exportRetryController(t, nil)

	result := runPeopleCommandMessage[ExportResultMsg](t, ctrl.DownloadAttachment(query.AttachmentInfo{Filename: "a.pdf", URL: "https://example.com/a.pdf"}))

	require.Error(t, result.Err)
	assert.Nil(t, result.retry)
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

func TestMarkingFailureRetryMarksAFreshCopy(t *testing.T) {
	const hash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	att := query.AttachmentInfo{Filename: "contract.pdf", MimeType: "application/pdf", ContentHash: hash}
	for _, name := range []string{"download", "open"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			ctrl, outputDir := exportRetryController(t, map[string][]byte{hash: []byte("contract")})
			var marked []string
			ctrl.markUntrusted = func(path string) error {
				marked = append(marked, path)
				if len(marked) < 3 {
					return errors.New("marker unavailable")
				}
				return nil
			}
			var opened []string
			ctrl.openTarget = func(_ context.Context, target string) error {
				opened = append(opened, target)
				return nil
			}
			cmd := ctrl.DownloadAttachment(att)
			if name == "open" {
				cmd = ctrl.OpenAttachment(att)
			}

			for range 2 {
				result := runPeopleCommandMessage[ExportResultMsg](t, cmd)
				require.Error(result.Err)
				require.NotNil(result.retry)
				assert.Empty(opened)
				cmd = result.retry
			}
			result := runPeopleCommandMessage[ExportResultMsg](t, cmd)
			require.NoError(result.Err)

			last := filepath.Join(outputDir, "contract_2.pdf")
			assert.Equal([]string{
				filepath.Join(outputDir, "contract.pdf"), filepath.Join(outputDir, "contract_1.pdf"), last,
			}, marked)
			if name == "open" {
				assert.Equal([]string{last}, opened)
			} else {
				assert.Empty(opened)
			}
		})
	}
}

func TestRetryDownloadsAgainWhenTheSavedCopyIsGone(t *testing.T) {
	const hash = "abc123def456abc123def456abc123def456abc123def456abc123def456abc1"
	att := query.AttachmentInfo{Filename: "contract.pdf", MimeType: "application/pdf", ContentHash: hash}
	for _, name := range []string{"download", "open"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			ctrl, outputDir := exportRetryController(t, map[string][]byte{hash: []byte("contract")})
			saved := filepath.Join(outputDir, "contract.pdf")
			marks := 0
			ctrl.markUntrusted = func(path string) error {
				marks++
				if marks == 1 {
					return errors.New("marker unavailable")
				}
				_, err := os.Stat(path)
				return err
			}
			opens := 0
			ctrl.openTarget = func(context.Context, string) error {
				opens++
				if name == "open" && opens == 1 {
					return errors.New("no opener")
				}
				return nil
			}
			cmd := ctrl.DownloadAttachment(att)
			if name == "open" {
				ctrl.markUntrusted = func(path string) error {
					_, err := os.Stat(path)
					return err
				}
				cmd = ctrl.OpenAttachment(att)
			}

			first := runPeopleCommandMessage[ExportResultMsg](t, cmd)
			require.Error(first.Err)
			require.NotNil(first.retry)
			// The reader deletes the copy the error box named before retrying.
			require.NoError(os.Remove(saved))

			retried := runPeopleCommandMessage[ExportResultMsg](t, first.retry)
			require.NoError(retried.Err)
			got, err := os.ReadFile(saved)
			require.NoError(err)
			assert.Equal("contract", string(got))
		})
	}
}

func TestBriefRefusalsThatNeedAChangeOfferNoRetry(t *testing.T) {
	for _, code := range []string{"person_brief_not_found", "person_brief_not_tracked", "person_profile_not_found"} {
		t.Run(code, func(t *testing.T) {
			backend := &fakePeopleBriefBackend{
				fakePeopleBackend: &fakePeopleBackend{},
				rejectErr:         &daemonclient.APIError{Status: http.StatusNotFound, Code: code, Message: "missing"},
			}
			model := peopleBriefModel(backend, testPersonBrief())
			model = runPeopleBriefCommandForTest(t, model, "brief reject wrong thread")

			assert.NotContains(t, model.peopleState.briefNotice, "[r retry]")
			assert.Equal(t, peopleBriefCommandNone, model.peopleState.briefRetry.command)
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
	assert.Equal("[r generate again, may charge twice] Brief command failed: connection reset",
		model.peopleState.briefNotice)
	require.NotNil(cmd, "the failure reloads the brief")
	model = sendMsg(t, model, runPeopleCommandMessage[peopleBriefLoadedMsg](t, cmd))

	require.NotNil(model.peopleState.brief)
	assert.Equal(3, model.peopleState.brief.Version)
	assert.Equal(peopleBriefCommandGenerate, model.peopleState.briefRetry.command)
}

func TestBriefGenerationRefusalKeepsThePlainRetryHint(t *testing.T) {
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		generateErr: &daemonclient.APIError{
			Status: http.StatusConflict, Code: "person_brief_busy", Message: "busy",
		},
	}
	model := runPeopleBriefCommandForTest(t, peopleBriefModel(backend, testPersonBrief()), "brief generate")

	assert.Equal(t, "[r retry] No brief: another worker is sweeping this person right now. "+
		"Retry once it finishes.", model.peopleState.briefNotice)
}

func TestCalendarHidesItsRetryHintWhileRBelongsToTheBrief(t *testing.T) {
	backend := &fakePeopleBriefBackend{
		fakePeopleBackend: &fakePeopleBackend{},
		generateErr:       errors.New("connection reset"),
	}
	model := runPeopleBriefCommandForTest(t, peopleBriefModel(backend, testPersonBrief()), "brief generate")
	model.peopleState.relationshipErr = errors.New("calendar unavailable")

	lines := strings.Join(model.peopleOverviewRelationshipLines(), "\n")

	assert.Contains(t, lines, "calendar unavailable")
	assert.NotContains(t, lines, "[r retry]", "r would run the brief command, not reload the calendar")
}

func TestInvalidSemanticSearchQueryStaysInline(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model.searchMode = searchModeSemantic

	err := model.searchInputValidationError("invoice before:notadate")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid search query")
}

func TestAttachmentWithoutAValidHashOffersNoRetry(t *testing.T) {
	for name, hash := range map[string]string{"missing": "", "invalid": "not-a-hash"} {
		t.Run(name, func(t *testing.T) {
			ctrl, _ := exportRetryController(t, nil)
			att := query.AttachmentInfo{Filename: "contract.pdf", MimeType: "application/pdf", ContentHash: hash}

			download := runPeopleCommandMessage[ExportResultMsg](t, ctrl.DownloadAttachment(att))
			open := runPeopleCommandMessage[ExportResultMsg](t, ctrl.OpenAttachment(att))

			require.Error(t, download.Err)
			assert.Nil(t, download.retry)
			require.Error(t, open.Err)
			assert.Nil(t, open.retry)
		})
	}
}

func deletionPrepModel(engine query.Engine) Model {
	model := NewBuilder().WithLevel(levelAggregates).WithViewType(query.ViewSenders).Build()
	model.actions = NewActionControllerWithOptions(engine, ActionControllerOptions{})
	model.accounts = []query.AccountInfo{{ID: 1, SourceType: "gmail", Identifier: "owner@example.com"}}
	model.selection.aggregateKeys = map[string]bool{"alice@example.com": true}
	model.selection.aggregateViewType = query.ViewSenders
	return model
}

func TestDeletionPreparationFailureRetriesWithR(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	calls := 0
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("archive unavailable")
			}
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 1, SourceType: "gmail",
				SourceIdentifier: "owner@example.com", SourceMessageID: "gid1",
			}}, nil
		},
	}
	model := deletionPrepModel(engine)

	updated, _ := model.stageForDeletion()
	model = asModel(t, updated)
	require.Equal(modalDeleteResult, model.modal)
	assert.Contains(stripANSI(model.renderDeleteResultModal()), "[r] Retry")

	model, cmd := sendKey(t, model, key('r'))
	if cmd != nil {
		for _, msg := range runBatchCommand(t, cmd) {
			if prepared, ok := msg.(deletionPreparedMsg); ok {
				model = sendMsg(t, model, prepared)
			}
		}
	}

	assert.Equal(2, calls)
	assert.Equal(modalDeleteConfirm, model.modal)
	require.NotNil(model.pendingManifest)
	assert.Equal([]string{"gid1"}, model.pendingManifest.GmailIDs)
}

func TestDeletionPreparationWithNothingToStageOffersNoRetry(t *testing.T) {
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
			return nil, nil
		},
	}
	model := deletionPrepModel(engine)

	updated, _ := model.stageForDeletion()
	model = asModel(t, updated)

	require.Equal(t, modalDeleteResult, model.modal)
	assert.NotContains(t, stripANSI(model.renderDeleteResultModal()), "[r] Retry")
}

func TestAllMatchesDeletionPreparationFailureRetriesWithR(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	calls := 0
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("archive unavailable")
			}
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 1, SourceType: "gmail",
				SourceIdentifier: "owner@example.com", SourceMessageID: "gid1",
			}}, nil
		},
	}
	model := deletionPrepModel(engine)
	model.selection.aggregateKeys = map[string]bool{}

	updated, cmd := model.stageAllMatchesForDeletion()
	model = asModel(t, updated)
	model = sendMsg(t, model, runPeopleCommandMessage[deletionPreparedMsg](t, cmd))
	require.Equal(modalDeleteResult, model.modal)
	assert.Contains(stripANSI(model.renderDeleteResultModal()), "[r] Retry")

	model, cmd = sendKey(t, model, key('r'))
	require.NotNil(cmd)
	model = sendMsg(t, model, runPeopleCommandMessage[deletionPreparedMsg](t, cmd))

	assert.Equal(2, calls)
	assert.Equal(modalDeleteConfirm, model.modal)
	require.NotNil(model.pendingManifest)
	assert.Equal([]string{"gid1"}, model.pendingManifest.GmailIDs)
}

func TestSuccessfulLoadsCarryNoRetry(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model.engine = &querytest.MockEngine{Messages: map[int64]*query.MessageDetail{1: {ID: 1, Subject: "Hello"}}}

	assert.Nil(t, runPeopleCommandMessage[dataLoadedMsg](t, model.loadData()).retry)
	assert.Nil(t, runPeopleCommandMessage[messagesLoadedMsg](t, model.loadMessages()).retry)
	assert.Nil(t, runPeopleCommandMessage[threadMessagesLoadedMsg](t, model.loadThreadMessages(1)).retry)
	assert.Nil(t, runPeopleCommandMessage[messageDetailLoadedMsg](t, model.loadMessageDetail(1)).retry)
	assert.Nil(t, runPeopleCommandMessage[searchResultsMsg](t, model.loadSearch("needle")).retry)
	assert.Nil(t, runPeopleCommandMessage[meetingMessagesLoadedMsg](t, model.loadMeetingMessagesWithOffset(0, false)).retry)
	assert.Nil(t, runPeopleCommandMessage[meetingSearchLoadedMsg](t, model.loadMeetingSearch("needle", 0, false)).retry)
	assert.Nil(t, runPeopleCommandMessage[meetingDetailLoadedMsg](t, model.loadMeetingDetail(1)).retry)
	model.textEngine = meetingModeTextEngine{}
	assert.Nil(t, runPeopleCommandMessage[textConversationsLoadedMsg](t, model.loadTextConversations()).retry)
	assert.Nil(t, runPeopleCommandMessage[textAggregateLoadedMsg](t, model.loadTextAggregate()).retry)
	assert.Nil(t, runPeopleCommandMessage[textMessagesLoadedMsg](t, model.loadTextMessages()).retry)
	assert.Nil(t, runPeopleCommandMessage[textMessageLoadedMsg](t, model.loadTextMessage(1)).retry)
	assert.Nil(t, runPeopleCommandMessage[textSearchResultMsg](t, model.loadTextSearch("needle")).retry)
}
