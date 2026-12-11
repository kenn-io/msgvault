package tui

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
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
	assert := assert.New(t)
	require := require.New(t)
	t.Chdir(t.TempDir())
	calls := 0
	model := NewBuilder().WithLevel(levelMessageDetail).WithDetail(&query.MessageDetail{ID: 42}).Build()
	model.actions = NewActionController(&querytest.MockEngine{
		GetMessageRawFunc: func(context.Context, int64) ([]byte, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("archive unavailable")
			}
			return []byte("Subject: Test\r\n\r\nBody"), nil
		},
	}, "", nil)
	model, cmd := sendKey(t, model, key('s'))
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	model, cmd = sendKey(t, model, key('r'))
	require.NotNil(cmd)
	assert.True(model.savingMessage)
	model = sendMsg(t, model, runPeopleCommandMessage[saveMessageResultMsg](t, cmd))

	assert.Equal("Message Saved", model.modalResultTitle)
	_, err := os.Stat("message-42.eml")
	require.NoError(err)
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
	assert.Contains(model.peopleState.briefNotice, "daemon unavailable [r retry]")

	backend.rejectErr = nil
	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(cmd)
	model = sendMsg(t, model, runPeopleCommandMessage[peopleBriefCommandMsg](t, cmd))

	assert.Equal([]string{"wrong thread", "wrong thread"}, backend.rejectRequests)
	assert.Equal("Brief rejected.", model.peopleState.briefNotice)
}
