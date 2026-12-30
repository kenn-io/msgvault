package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// mockIngestFunc records IngestRawMessage calls for inspection in tests.
type mockIngestFunc struct {
	calls []mockIngestCall
	err   error
}

type mockIngestCall struct {
	SourceID     int64
	Identifier   string
	SourceMsgID  string
	RawHash      string
	LabelIDs     []int64
	FallbackDate time.Time
	RawLen       int
}

func (m *mockIngestFunc) fn(
	ctx context.Context, st *store.Store,
	sourceID int64, identifier, attachmentsDir string,
	labelIDs []int64, sourceMsgID, rawHash string,
	raw []byte, fallbackDate time.Time,
	log *slog.Logger,
) error {
	m.calls = append(m.calls, mockIngestCall{
		SourceID:     sourceID,
		Identifier:   identifier,
		SourceMsgID:  sourceMsgID,
		RawHash:      rawHash,
		LabelIDs:     append([]int64(nil), labelIDs...),
		FallbackDate: fallbackDate,
		RawLen:       len(raw),
	})
	return m.err
}

func openTestStorePst(t *testing.T) *store.Store {
	t.Helper()
	testutil.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	return st
}

// TestImportPst_MissingFile verifies that ImportPst returns an error for a
// non-existent PST file without panicking or corrupting the database.
func TestImportPst_MissingFile(t *testing.T) {
	st := openTestStorePst(t)
	mock := &mockIngestFunc{}

	_, err := ImportPst(t.Context(), st, "/nonexistent/path.pst", PstImportOptions{
		Identifier: "user@example.com",
		NoResume:   true,
		IngestFunc: mock.fn,
	})
	require.Error(t, err, "expected error for non-existent PST file")
	assert.Empty(t, mock.calls, "expected 0 ingest calls")
}

// TestImportPst_RequiresIdentifier verifies that ImportPst rejects an empty identifier.
func TestImportPst_RequiresIdentifier(t *testing.T) {
	st := openTestStorePst(t)
	_, err := ImportPst(t.Context(), st, "any.pst", PstImportOptions{
		Identifier: "",
	})
	require.ErrorContains(t, err, "identifier is required")
}

// TestPstCheckpoint_RoundTrip verifies that savePstCheckpoint stores a checkpoint
// that can be decoded back to the original values.
func TestPstCheckpoint_RoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := openTestStorePst(t)
	src, err := st.GetOrCreateSource("pst", "user@example.com")
	require.NoError(err, "get/create source")

	syncID, err := st.StartSync(src.ID, "import-pst")
	require.NoError(err, "start sync")

	cp := &store.Checkpoint{
		MessagesProcessed: 42,
		MessagesAdded:     40,
	}
	require.NoError(savePstCheckpoint(t.Context(), st, syncID, "/path/to/file.pst", "abc123", 3, "Inbox/Archive", 100, cp),
		"savePstCheckpoint")

	active, err := st.GetActiveSync(src.ID)
	require.NoError(err, "get active sync")
	require.NotNil(active, "expected active sync")
	require.True(active.CursorBefore.Valid, "expected cursor_before to be set")

	var saved pstCheckpoint
	require.NoError(json.Unmarshal([]byte(active.CursorBefore.String), &saved), "unmarshal checkpoint")

	assert.Equal("/path/to/file.pst", saved.File)
	assert.Equal(3, saved.FolderIndex)
	assert.Equal("Inbox/Archive", saved.FolderPath)
	assert.Equal(int64(100), saved.MsgIndex)
	assert.Equal("abc123", saved.ArchiveID)
}

// TestPstArchiveFingerprint verifies the helper produces stable, distinct
// identifiers per file. Without this, importing two PST archives with the
// same source identifier would collide on PST EntryIDs (which are unique
// only within a single archive) and falsely skip or update unrelated rows.
func TestPstArchiveFingerprint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()

	// Two files with different headers — fingerprints must differ.
	headerA := append([]byte("!BDN\x00\x00\x00\x00"), make([]byte, 4096)...)
	headerB := append([]byte("!BDN\xff\xff\xff\xff"), make([]byte, 4096)...)
	pathA := filepath.Join(dir, "a.pst")
	pathB := filepath.Join(dir, "b.pst")
	require.NoError(os.WriteFile(pathA, headerA, 0o644))
	require.NoError(os.WriteFile(pathB, headerB, 0o644))

	fpA, err := pstArchiveFingerprint(pathA)
	require.NoError(err, "fingerprint A")
	fpB, err := pstArchiveFingerprint(pathB)
	require.NoError(err, "fingerprint B")

	assert.NotEqual(fpB, fpA, "expected distinct fingerprints")
	assert.Len(fpA, 12, "expected 12-hex-char fingerprints")
	assert.Len(fpB, 12, "expected 12-hex-char fingerprints")

	// Same bytes → same fingerprint, regardless of path. This is what
	// makes re-importing the same file idempotent under the new key.
	pathC := filepath.Join(dir, "renamed.pst")
	require.NoError(os.WriteFile(pathC, headerA, 0o644))
	fpC, err := pstArchiveFingerprint(pathC)
	require.NoError(err, "fingerprint C")
	assert.Equal(fpA, fpC, "same bytes should fingerprint the same")
}

func TestPstFolderItemIDsKeepFolderOmissionsApart(t *testing.T) {
	// A folder named "A/B" and a folder "B" inside "A" share a path.
	named := pstreader.FolderEntry{Path: "Top/A/B", ID: 8354}
	nested := pstreader.FolderEntry{Path: "Top/A/B", ID: 8386}
	if pstFolderItemID("pst-folder-x-", named, "") == pstFolderItemID("pst-folder-x-", nested, "") {
		t.Fatal("both folders' omissions use one ID")
	}
	// A "#" in a name can't pass for a suffix.
	hashed := pstreader.FolderEntry{Path: "Top/A#subfolders", ID: 8418}
	parent := pstreader.FolderEntry{Path: "Top/A", ID: 8450}
	if pstFolderItemID("pst-folder-x-", hashed, "") == pstFolderItemID("pst-folder-x-", parent, "#subfolders") {
		t.Fatal("a folder's messages and another's subfolders use one ID")
	}
}

func TestImportPstCanceledDuringSetup(t *testing.T) {
	st := openTestStorePst(t)
	path := filepath.Join(t.TempDir(), "mail.pst")
	require.NoError(t, os.WriteFile(path, make([]byte, 4096), 0o600))
	var logs bytes.Buffer
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ImportPst(ctx, st, path, PstImportOptions{
		Identifier: "user@example.com",
		Logger:     slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.NotContains(t, logs.String(), "level=WARN")
}

func TestRecoveredLegacyNames(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	st := testutil.NewTestStore(t)
	setPstFiles(t, nil, "original.bin")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), "UPDATE attachments SET source_part_key = NULL, attachment_role = 'unknown', role_source = 'unknown'")
	require.NoError(t, err)
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
		a := pstFile("original.bin")
		a.Filename = "other.bin"
		return []pstreader.AttachmentEntry{a, pstFile("original.bin")}, nil
	}
	_, err = ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(t, err)
	_, before := pstCounts(t, st)
	require.Equal(t, map[string]int{"original.bin": 2, "other.bin": 2}, before)
	_, err = st.RepairHistoricalAttachmentRolesBatch(t.Context(), 100)
	require.NoError(t, err)
	_, after := pstCounts(t, st)
	assert.Equal(t, before, after)
}

func TestRecoveredInvite(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	st := testutil.NewTestStore(t)
	setPstFiles(t, pstreader.ErrAttachmentsOverLimit)
	setPstHeaders(t, func(id string) string {
		return "Message-ID: <" + id + "@example.test>\r\nFrom: organizer@example.test\r\nDate: Mon, 6 Jul 2015 10:00:00 +0000"
	})
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true, AttachmentsDir: t.TempDir()}
	_, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), opts)
	require.NoError(t, err)
	readPstAttachments = func(*pstlib.Message, int64) ([]pstreader.AttachmentEntry, error) {
		return []pstreader.AttachmentEntry{{Filename: "invite.ics", MIMEType: "text/calendar; method=REQUEST", Content: []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:meeting@example.test\r\nDTSTART:20270302T120000Z\r\nORGANIZER:mailto:organizer@example.test\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")}}, nil
	}
	later, err := ImportPst(t.Context(), st, laterPstExport(t), opts)
	require.NoError(t, err)
	require.Zero(t, later.MessagesAdded)
	_, files := pstCounts(t, st)
	require.Equal(t, 2, files["invite.ics"])
	var events int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE message_type='calendar_event'").Scan(&events))
	assert.Positive(t, events)
}
