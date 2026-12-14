package telegramsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
)

const (
	photoID    = 501
	documentID = 502
)

type fakeMediaServer struct {
	t        *testing.T
	history  []tg.MessageClass
	files    map[int64][]byte
	fileErr  map[int64]error
	getFiles int
	onFile   func()
}

func newFakeMediaServer(t *testing.T, messages ...tg.MessageClass) *fakeMediaServer {
	f := &fakeMediaServer{t: t, files: map[int64][]byte{}, fileErr: map[int64]error{}}
	for _, m := range messages {
		f.history = append([]tg.MessageClass{m}, f.history...)
	}
	return f
}

func (f *fakeMediaServer) client() *tg.Client {
	return tg.NewClient(chain(tgmock.Invoker(f.invoke), readOnly(syncReadOnlyMethods)))
}

func (f *fakeMediaServer) top() int {
	if len(f.history) == 0 {
		return 1
	}
	return f.history[0].GetID()
}

func (f *fakeMediaServer) invoke(input bin.Encoder) (bin.Encoder, error) {
	users := []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}}
	switch req := input.(type) {
	case *tg.UsersGetUsersRequest:
		return &tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me"}}}, nil
	case *tg.MessagesGetDialogsRequest:
		return &tg.MessagesDialogs{
			Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: f.top()}},
			Messages: []tg.MessageClass{&tg.Message{ID: f.top(), PeerID: &tg.PeerUser{UserID: 11}}},
			Users:    users,
		}, nil
	case *tg.MessagesGetHistoryRequest:
		res := &tg.MessagesMessages{Users: users}
		for _, m := range f.history {
			if m.GetID() > req.MinID {
				res.Messages = append(res.Messages, m)
			}
		}
		return res, nil
	case *tg.UploadGetFileRequest:
		f.getFiles++
		if f.onFile != nil {
			f.onFile()
		}
		var id int64
		switch loc := req.Location.(type) {
		case *tg.InputPhotoFileLocation:
			assert.Equal(f.t, "y", loc.ThumbSize)
			id = loc.ID
		case *tg.InputDocumentFileLocation:
			assert.Empty(f.t, loc.ThumbSize)
			id = loc.ID
		}
		if err := f.fileErr[id]; err != nil {
			return nil, err
		}
		data := f.files[id]
		start := min(int(req.Offset), len(data))
		end := min(start+req.Limit, len(data))
		return &tg.UploadFile{Type: &tg.StorageFilePartial{}, Bytes: data[start:end]}, nil
	default:
		f.t.Fatalf("unexpected Telegram RPC %T", input)
		return nil, nil
	}
}

func mediaMessage(id int, media tg.MessageMediaClass) *tg.Message {
	return &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: 11}, FromID: &tg.PeerUser{UserID: 11},
		Date: int(syncStart.Add(time.Duration(id) * time.Minute).Unix()), Media: media}
}

func photoMedia(size int) *tg.MessageMediaPhoto {
	return &tg.MessageMediaPhoto{Photo: &tg.Photo{ID: photoID, AccessHash: 7, FileReference: []byte{1}, Sizes: []tg.PhotoSizeClass{
		&tg.PhotoSize{Type: "m", W: 320, H: 240, Size: 10},
		&tg.PhotoSizeProgressive{Type: "y", W: 1280, H: 960, Sizes: []int{100, size}},
		&tg.PhotoStrippedSize{Type: "i", Bytes: []byte{1}},
	}}}
}

func documentMedia(size int) *tg.MessageMediaDocument {
	return &tg.MessageMediaDocument{Document: &tg.Document{ID: documentID, AccessHash: 8, FileReference: []byte{2}, MimeType: "application/pdf", Size: int64(size),
		Attributes: []tg.DocumentAttributeClass{&tg.DocumentAttributeFilename{FileName: "report.pdf"}}}}
}

func mediaOptions(t *testing.T) SyncOptions {
	return SyncOptions{AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll, MaxBytes: 1 << 20}}
}

func slotOfMessage(t *testing.T, st *store.Store, sourceID int64, key string) store.AttachmentRef {
	t.Helper()
	ids, err := st.MessageExistsBatchContext(t.Context(), sourceID, []string{key})
	require.NoError(t, err)
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids[key])
	require.NoError(t, err)
	require.Len(t, refs, 1)
	return refs[0]
}

func assertStored(t *testing.T, dir string, ref store.AttachmentRef, want []byte) {
	t.Helper()
	assert.Equal(t, attachmentpolicy.StateStored, ref.State)
	require.NotEmpty(t, ref.ContentHash)
	got, err := os.ReadFile(filepath.Join(dir, ref.StoragePath))
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestSyncDownloadsMediaOfNewMessages(t *testing.T) {
	st, sourceID := newSyncStore(t)
	photo := bytes.Repeat([]byte("p"), 700<<10)
	server := newFakeMediaServer(t, mediaMessage(1, photoMedia(len(photo))), mediaMessage(2, documentMedia(5)),
		mediaMessage(3, &tg.MessageMediaContact{FirstName: "Ada", LastName: "Lovelace", PhoneNumber: "+15550100"}))
	server.files[photoID] = photo
	server.files[documentID] = []byte("%PDF-")
	opts := mediaOptions(t)
	before, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(t, err)

	summary, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)

	assert.Equal(t, int64(3), summary.MediaDownloaded)
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:1"), photo)
	doc := slotOfMessage(t, st, sourceID, "user11:2")
	assertStored(t, opts.AttachmentsDir, doc, []byte("%PDF-"))
	assert.Equal(t, "report.pdf", doc.Filename)
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:3"),
		[]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nN:Lovelace;Ada;;;\r\nFN:Ada Lovelace\r\nTEL:+15550100\r\nEND:VCARD\r\n"))
	after, err := st.DerivedDataRevisionContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before, after, "media of new messages does not invalidate the cache")
}

func TestSyncNoMediaLeavesSlotsPending(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	opts := mediaOptions(t)
	opts.NoMedia = true

	summary, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	assert.Zero(t, summary.MediaDownloaded)
	assert.Zero(t, server.getFiles)
	assert.Equal(t, attachmentpolicy.DownloadState(""), slotOfMessage(t, st, sourceID, "user11:1").State)
}

func TestSyncSkipsMediaOverSizeLimit(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(2<<20)), mediaMessage(2, photoMedia(4)))
	server.files[photoID] = []byte("jpeg")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	doc := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, doc.State)
	assert.Equal(t, attachmentpolicy.SkipSizeCap, doc.SkipReason)
	assert.Equal(t, 2<<20, doc.Size)
	assert.Equal(t, 1, server.getFiles)
}

func TestSyncSkipsMediaThatStreamsOverSizeLimit(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)), mediaMessage(2, photoMedia(4)))
	server.files[documentID] = bytes.Repeat([]byte("d"), 2<<20)
	server.files[photoID] = []byte("jpeg")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	doc := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, doc.State)
	assert.Equal(t, attachmentpolicy.SkipSizeCap, doc.SkipReason)
	assert.Empty(t, doc.ContentHash)
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:2"), []byte("jpeg"))
}

func TestSyncDisabledMediaMarksSlotsSkipped(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, photoMedia(4)))
	opts := mediaOptions(t)
	opts.MediaPolicy.DisabledReason = attachmentpolicy.SkipPolicyScope

	_, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	photo := slotOfMessage(t, st, sourceID, "user11:1")
	assert.Equal(t, attachmentpolicy.StateSkipped, photo.State)
	assert.Equal(t, attachmentpolicy.SkipPolicyScope, photo.SkipReason)
	assert.Zero(t, server.getFiles)
}

func TestSyncMarksFailedMediaAndContinues(t *testing.T) {
	st, sourceID := newSyncStore(t)
	var messages []tg.MessageClass
	for id := 1; id <= 3; id++ {
		doc := documentMedia(5)
		doc.Document.(*tg.Document).ID = int64(600 + id)
		messages = append(messages, mediaMessage(id, doc))
	}
	server := newFakeMediaServer(t, messages...)
	server.fileErr[601] = tgerr.New(400, "FILE_ID_INVALID")
	server.fileErr[602] = tgerr.New(500, "INTERNAL")
	server.files[603] = []byte("%PDF-")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MediaFailed)
	var status string
	var errorsCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT status, errors_count FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1"), sourceID).Scan(&status, &errorsCount))
	assert.Equal(t, "completed", status)
	assert.Equal(t, 2, errorsCount)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	for _, key := range []string{"user11:1", "user11:2"} {
		ref := slotOfMessage(t, st, sourceID, key)
		assert.Equal(t, attachmentpolicy.StateFailed, ref.State)
		assert.Equal(t, attachmentpolicy.SkipFetchFailure, ref.SkipReason)
	}
	assertStored(t, opts.AttachmentsDir, slotOfMessage(t, st, sourceID, "user11:3"), []byte("%PDF-"))
}

func TestSyncMediaFloodWaitPausesSync(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	server.fileErr[documentID] = tgerr.New(420, "FLOOD_WAIT_3600")

	summary, err := Sync(t.Context(), server.client(), st, sourceID, mediaOptions(t))
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	assert.Equal(t, time.Hour, summary.Paused.Wait)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Equal(t, attachmentpolicy.DownloadState(""), slotOfMessage(t, st, sourceID, "user11:1").State)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_count FROM conversations WHERE source_id = ?"), sourceID).Scan(&count))
	assert.Equal(t, 1, count, "a pause finishes the stored messages")

	delete(server.fileErr, documentID)
	server.files[documentID] = []byte("%PDF-")
	server.files[photoID] = []byte("jpeg")
	server.history = append([]tg.MessageClass{mediaMessage(2, photoMedia(4))}, server.history...)
	summary, err = Sync(t.Context(), server.client(), st, sourceID, mediaOptions(t))
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	assert.Equal(t, attachmentpolicy.DownloadState(""), slotOfMessage(t, st, sourceID, "user11:1").State, "the next run does not read the stored page again")
}

func TestSyncMediaSkipsMessagesAlreadyArchived(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	server.files[documentID] = []byte("%PDF-")
	opts := mediaOptions(t)
	opts.NoMedia = true
	_, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	syncID, err := st.StartSyncContext(t.Context(), sourceID, SyncType)
	require.NoError(t, err)
	require.NoError(t, st.CompleteSyncAndUpdateSourceCursorContext(t.Context(), syncID, sourceID, `{"version":1,"peers":{}}`))

	server.files[photoID] = []byte("jpeg")
	server.history = append([]tg.MessageClass{mediaMessage(2, photoMedia(4))}, server.history...)
	summary, err := Sync(t.Context(), server.client(), st, sourceID, mediaOptions(t))
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	assert.Equal(t, attachmentpolicy.DownloadState(""), slotOfMessage(t, st, sourceID, "user11:1").State)
	assert.Equal(t, attachmentpolicy.StateStored, slotOfMessage(t, st, sourceID, "user11:2").State)
}

func TestSyncMediaStorageErrorStopsSync(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	server.files[documentID] = []byte("%PDF-")
	opts := mediaOptions(t)
	opts.AttachmentsDir = filepath.Join(opts.AttachmentsDir, "file")
	require.NoError(t, os.WriteFile(opts.AttachmentsDir, nil, 0o600))

	_, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.ErrorIs(t, err, ErrMediaStorage)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_count FROM conversations WHERE source_id = ?"), sourceID).Scan(&count))
	assert.Equal(t, 1, count, "a storage error finishes the stored messages")
}

func TestLargestPhotoSize(t *testing.T) {
	size, kind := largestPhotoSize(photoMedia(900).Photo.(*tg.Photo).Sizes)
	assert.Equal(t, int64(900), size)
	assert.Equal(t, "y", kind)
	_, kind = largestPhotoSize([]tg.PhotoSizeClass{&tg.PhotoStrippedSize{Type: "i"}})
	assert.Empty(t, kind)
}

func TestContactVCardEscapesValues(t *testing.T) {
	got := string(contactVCard(&tg.MessageMediaContact{FirstName: "A;B", LastName: "C,D"}))
	assert.True(t, strings.Contains(got, `N:C\,D;A\;B;;;`), got)
	assert.NotContains(t, got, "TEL:")
}

func TestSyncMediaDatabaseErrorStopsSync(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	server.files[documentID] = []byte("%PDF-")
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_attachment_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'disk full'; END $$`)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_attachment_update BEFORE UPDATE ON attachments FOR EACH ROW EXECUTE FUNCTION fail_attachment_update()`)
		require.NoError(t, err)
	} else {
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_attachment_update BEFORE UPDATE ON attachments BEGIN SELECT RAISE(FAIL, 'disk full'); END`)
		require.NoError(t, err)
	}

	_, err := Sync(t.Context(), server.client(), st, sourceID, mediaOptions(t))
	require.ErrorIs(t, err, ErrMediaStorage)
}

func TestSyncMarksShortDownloadFailed(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(500)))
	server.files[documentID] = []byte("%PDF-")
	opts := mediaOptions(t)

	summary, err := Sync(t.Context(), server.client(), st, sourceID, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MediaFailed)
	assert.Equal(t, attachmentpolicy.StateFailed, slotOfMessage(t, st, sourceID, "user11:1").State)
	var files int
	require.NoError(t, filepath.WalkDir(opts.AttachmentsDir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files++
		}
		return err
	}))
	assert.Zero(t, files)
}

func TestStorageErrorKeepsCancellation(t *testing.T) {
	assert.NotErrorIs(t, storageError(fmt.Errorf("query: %w", context.Canceled)), ErrMediaStorage)
	assert.ErrorIs(t, storageError(errors.New("disk full")), ErrMediaStorage)
	assert.NoError(t, storageError(nil))
}

func TestSyncYieldsAfterPageMedia(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	server.files[documentID] = []byte("%PDF-")
	ctx, preempt := jobctx.WithPreemption(t.Context())
	server.onFile = preempt

	summary, err := Sync(ctx, server.client(), st, sourceID, mediaOptions(t))
	require.NoError(t, err)
	assert.True(t, summary.Preempted)
	assert.Equal(t, int64(1), summary.MediaDownloaded)
	var status string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT status FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1"), sourceID).Scan(&status))
	assert.Equal(t, "paused", status)
}

func TestSyncYieldsBeforeNextChat(t *testing.T) {
	st, sourceID := newSyncStore(t)
	server := newFakeMediaServer(t, mediaMessage(1, documentMedia(5)))
	ctx, preempt := jobctx.WithPreemption(t.Context())
	preempt()

	summary, err := Sync(ctx, server.client(), st, sourceID, mediaOptions(t))
	require.NoError(t, err)
	assert.True(t, summary.Preempted)
	assert.Zero(t, summary.MessagesAdded)
}
