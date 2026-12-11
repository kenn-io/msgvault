package tui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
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

	t.Run("a stale version offers no retry", func(t *testing.T) {
		stale := &fakePeopleBriefBackend{
			fakePeopleBackend: &fakePeopleBackend{},
			rejectErr: &daemonclient.APIError{
				Status: http.StatusConflict, Code: "person_brief_version_changed", Message: "refused",
			},
		}
		model := runPeopleBriefCommandForTest(t, peopleBriefModel(stale, testPersonBrief()), "brief reject wrong thread")

		assert.Equal(t, []int{2}, stale.rejectVersions)
		assert.NotContains(t, model.peopleState.briefNotice, "[r retry]")
		assert.Equal(t, peopleBriefCommandNone, model.peopleState.briefRetry.command)
		assert.Equal(t, "Brief version 2 is no longer current; nothing was rejected.", model.peopleState.briefNotice)
		assert.True(t, model.peopleState.briefLoading, "the newer version loads in place of the replaced one")
	})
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

func TestNotesSaveFailureWrapsInsideTheTerminal(t *testing.T) {
	failure := errors.New("dial tcp 127.0.0.1:8080: connect: connection refused while reaching the archive daemon")
	for _, tc := range []struct {
		name string
		// fail drives the real failing request and returns the resulting model.
		fail func(t *testing.T, backend *fakePeopleAttributesBackend) Model
		key  string
	}{
		{
			name: "save value",
			key:  "Ctrl+S",
			fail: func(t *testing.T, backend *fakePeopleAttributesBackend) Model {
				t.Helper()
				model := peopleOverviewNotesModel(backend, true)
				model.peopleState.attributes = &peoplebrowser.Attributes{
					PersonID: 51, Groups: []peoplebrowser.AttributeGroup{{Definition: peopleNotesDefinition()}},
				}
				model.peopleState.attributesLoaded = true
				model, _ = sendKey(t, model, key('n'))
				model, _ = sendKey(t, model, key('x'))
				model, save := sendKey(t, model, tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl})
				return sendMsg(t, model, runPeopleCommandMessage[peopleAttributeSetMsg](t, save))
			},
		},
		{
			name: "create field",
			key:  "Enter",
			fail: func(t *testing.T, backend *fakePeopleAttributesBackend) Model {
				t.Helper()
				model := peopleAttributesModel(backend)
				model, _ = sendKey(t, model, key('n'))
				model.peopleState.form.nameInput.SetValue("Custom field")
				model.peopleState.form.fieldFocus = peopleFieldFocusSave
				model, create := sendKey(t, model, keyEnter())
				return sendMsg(t, model, runPeopleCommandMessage[peopleFieldCreatedMsg](t, create))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := tc.fail(t, &fakePeopleAttributesBackend{
				setAttributeErrs: []error{failure}, createFieldErr: failure,
			})
			model.width, model.height = 80, 40
			require.Contains(t, model.peopleState.form.notice, tc.key+" to retry.")

			view := stripANSI(model.View().Content)
			assert.Contains(t, view, "retry.")
			for line := range strings.SplitSeq(view, "\n") {
				assert.LessOrEqual(t, lipgloss.Width(line), 80)
			}
		})
	}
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

func TestRetryKeyOnTheOverviewStaysOffWhileItWouldRunTheBriefCommand(t *testing.T) {
	tests := []struct {
		name string
		// setup returns the Overview model with the hint's condition in place.
		setup func(t *testing.T) Model
		lines func(Model) []string
		// shown is text the lines keep; hidden is the r hint they drop.
		shown, hidden string
		why           string
	}{
		{
			name: "calendar failed while a failed brief command owns r",
			setup: func(t *testing.T) Model {
				t.Helper()
				backend := &fakePeopleBriefBackend{
					fakePeopleBackend: &fakePeopleBackend{}, generateErr: errors.New("connection reset"),
				}
				model := runPeopleBriefCommandForTest(t, peopleBriefModel(backend, testPersonBrief()), "brief generate")
				require.Equal(t, peopleBriefCommandGenerate, model.peopleState.briefRetry.command)
				model.peopleState.relationshipErr = errors.New("calendar unavailable")
				return model
			},
			lines:  Model.peopleOverviewRelationshipLines,
			shown:  "calendar unavailable",
			hidden: "[r retry]",
			why:    "r would run the brief command, not reload the calendar",
		},
		{
			name: "brief reload failed after a failed brief command",
			setup: func(t *testing.T) Model {
				t.Helper()
				backend := &fakePeopleBriefBackend{
					fakePeopleBackend: &fakePeopleBackend{},
					generateErr:       errors.New("connection reset"),
					briefErr:          errors.New("daemon unavailable"),
				}
				model := peopleBriefModel(backend, testPersonBrief())
				model, _ = sendKey(t, model, key(':'))
				model = typePeopleBriefCommand(t, model, "brief generate")
				model, cmd := sendKey(t, model, keyEnter())
				require.NotNil(t, cmd)
				updated, reload := model.Update(runPeopleCommandMessage[peopleBriefCommandMsg](t, cmd))
				require.NotNil(t, reload)
				model = sendMsg(t, asModel(t, updated), runPeopleCommandMessage[peopleBriefLoadedMsg](t, reload))
				require.Error(t, model.peopleState.briefErr)
				require.Equal(t, peopleBriefCommandGenerate, model.peopleState.briefRetry.command)
				return model
			},
			lines: func(m Model) []string {
				return append(m.peopleOverviewBriefLines(), m.peopleOverviewNotesLines()...)
			},
			shown:  "Brief is unavailable.",
			hidden: "Press r to retry",
			why:    "r would generate again, not reload",
		},
		{
			name: "brief command running over a failed brief load",
			setup: func(t *testing.T) Model {
				t.Helper()
				backend := &fakePeopleBriefBackend{
					fakePeopleBackend: &fakePeopleBackend{}, briefErr: errors.New("daemon unavailable"),
				}
				model := peopleBriefModel(backend, nil)
				model.peopleState.briefLoaded = false
				load := model.beginPeopleBriefLoad()
				require.NotNil(t, load)
				model = sendMsg(t, model, runPeopleCommandMessage[peopleBriefLoadedMsg](t, load))
				require.Error(t, model.peopleState.briefErr)
				model, _ = sendKey(t, model, key(':'))
				model = typePeopleBriefCommand(t, model, "brief generate")
				model, cmd := sendKey(t, model, keyEnter())
				require.NotNil(t, cmd)
				require.True(t, model.peopleState.briefCommandRunning)
				return model
			},
			lines: func(m Model) []string {
				return append(m.peopleOverviewBriefLines(), m.peopleOverviewNotesLines()...)
			},
			shown:  "Brief is unavailable.",
			hidden: "Press r to retry",
			why:    "r waits for the running command",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			lines := strings.Join(tc.lines(tc.setup(t)), "\n")
			assert.Contains(t, lines, tc.shown)
			assert.NotContains(t, lines, tc.hidden, tc.why)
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

func TestDeletionPreparationRetry(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allMatches bool
		refused    bool
	}{
		{name: "selected"},
		{name: "all matches", allMatches: true},
		{name: "daemon refuses the query", refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			calls := 0
			model := deletionPrepModel(&querytest.MockEngine{
				GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
					calls++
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
			if tc.refused {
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
