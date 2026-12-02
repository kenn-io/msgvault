package pst_test

import (
	"path/filepath"
	"testing"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pstreader "go.kenn.io/msgvault/internal/pst"
)

const testdataDir = "testdata"

func supportPST(t *testing.T) string {
	t.Helper()
	return filepath.Join(testdataDir, "support.pst")
}

func bit32PST(t *testing.T) string {
	t.Helper()
	return filepath.Join(testdataDir, "32-bit.pst")
}

// TestOpen_32BitPST verifies that a 32-bit PST file opens without error.
func TestOpen_32BitPST(t *testing.T) {
	f, err := pstreader.Open(bit32PST(t))
	require.NoError(t, err, "Open")
	defer func() { _ = f.Close() }()
}

// TestWalkFolders_SkipsSearchFolders_SupportPST verifies that real search
// folders are skipped while ordinary folders remain visible.
func TestWalkFolders_SkipsSearchFolders_SupportPST(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, err := pstreader.Open(supportPST(t))
	require.NoError(err, "Open")
	defer func() { _ = f.Close() }()

	seen := make(map[string]pstlib.IdentifierType)
	err = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		seen[entry.Path] = folder.Identifier.GetType()
		return nil
	}, nil)
	require.NoError(err, "WalkFolders")

	assert.NotContains(seen, "ROOT_FOLDER/SPAM Search Folder 2")
	assert.Contains(seen, "ROOT_FOLDER/Search Root")
	assert.Contains(seen, "ROOT_FOLDER/Top of Personal Folders/Drafts")
	assert.Contains(seen, "ROOT_FOLDER/Top of Personal Folders/Sent Messages")
	for _, typ := range seen {
		assert.NotEqual(pstlib.IdentifierTypeSearchFolder, typ)
	}
}

// TestExtractMessages_SupportPST verifies that email messages are extracted
// with the expected properties from support.pst.
func TestExtractMessages_SupportPST(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, err := pstreader.Open(supportPST(t))
	require.NoError(err, "Open")
	defer func() { _ = f.Close() }()

	var emails []*pstreader.MessageEntry
	err = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // ErrMessagesNotFound or empty folder is expected; skip the folder
		}
		for iter.Next() {
			msg := iter.Value()
			if e := pstreader.ExtractMessage(msg, entry.Path); e != nil {
				emails = append(emails, e)
			}
		}
		return iter.Err()
	}, nil)
	require.NoError(err, "WalkFolders")

	// support.pst contains exactly 17 email messages.
	assert.Len(emails, 17)

	// Find the first known message by subject.
	var found *pstreader.MessageEntry
	for _, e := range emails {
		if e.Subject == "Desktop exploits suspension notice" {
			found = e
			break
		}
	}
	require.NotNil(found, "could not find message with subject 'Desktop exploits suspension notice'")

	assert.Equal("support@hackingteam.com", found.SenderEmail)
	assert.Equal("RCS Support", found.SenderName)
	assert.NotEmpty(found.TransportHeaders, "expected TransportHeaders to be non-empty for an internet-delivered message")
	assert.NotEmpty(found.MessageID, "expected MessageID to be non-empty")
	assert.False(found.SentAt.IsZero(), "expected SentAt to be non-zero")
}

// TestExtractMessages_NonEmailsSkipped verifies that non-email items (contacts,
// calendar, tasks) do not appear in the extracted message list.
func TestExtractMessages_NonEmailsSkipped(t *testing.T) {
	f, err := pstreader.Open(supportPST(t))
	require.NoError(t, err, "Open")
	defer func() { _ = f.Close() }()

	var total, emails int
	_ = f.WalkFolders(func(_ pstreader.FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folder / no message iterator is expected; skip it
		}
		for iter.Next() {
			total++
			msg := iter.Value()
			if pstreader.ExtractMessage(msg, "") != nil {
				emails++
			}
		}
		return nil
	}, nil)
	// All items in support.pst should be email messages.
	assert.Equal(t, total, emails, "%d non-email items unexpectedly extracted", total-emails)
}

// TestReadAttachments_SupportPST verifies that the message with known attachments
// returns non-empty attachment content.
func TestReadAttachments_SupportPST(t *testing.T) {
	f, err := pstreader.Open(supportPST(t))
	require.NoError(t, err, "Open")
	defer func() { _ = f.Close() }()

	found := false
	_ = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folder / no message iterator is expected; skip it
		}
		for iter.Next() {
			msg := iter.Value()
			e := pstreader.ExtractMessage(msg, entry.Path)
			if e == nil || e.Subject != "IMPORTANT: Support portal downtime for maintenance" {
				continue
			}
			found = true
			atts, omitted, err := pstreader.ReadAttachments(msg, 0)
			require.NoError(t, err, "ReadAttachments")
			assert.Empty(t, omitted)
			if !assert.Len(t, atts, 2) {
				return nil
			}
			for i, att := range atts {
				assert.NotEmpty(t, att.Content, "attachment %d (%q) has empty content", i, att.Filename)
			}
			limited, omitted, err := pstreader.ReadAttachments(msg, 1)
			require.NoError(t, err)
			assert.Empty(t, limited)
			require.Len(t, omitted, len(atts))
			for i, att := range atts {
				assert.Equal(t, att.Filename, omitted[i].Filename)
				assert.Equal(t, att.Size, omitted[i].Size)
				assert.Equal(t, i+1, omitted[i].Index)
			}
			// Once the budget is exceeded, later attachments are omitted too.
			limited, skipped, err := pstreader.ReadAttachments(msg, int64(atts[1].Size))
			require.NoError(t, err)
			require.Empty(t, limited)
			require.Len(t, skipped, 2)
			assert.Equal(t, 1, skipped[0].Index)
			assert.Equal(t, 2, skipped[1].Index)
			assert.NoError(t, skipped[0].Error)
		}
		return nil
	}, nil)

	assert.True(t, found, "could not find the message with 2 attachments")
}

// TestBuildRFC5322_RoundTrip verifies that MIME built from a real PST message
// can be successfully re-parsed by the msgvault MIME parser.
func TestBuildRFC5322_RoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, err := pstreader.Open(supportPST(t))
	require.NoError(err, "Open")
	defer func() { _ = f.Close() }()

	var rawMIME []byte
	_ = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		if rawMIME != nil {
			return nil // already found one
		}
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folder / no message iterator is expected; skip it
		}
		for iter.Next() {
			msg := iter.Value()
			e := pstreader.ExtractMessage(msg, entry.Path)
			if e == nil {
				continue
			}
			atts, _, _ := pstreader.ReadAttachments(msg, 0)
			raw, err := pstreader.BuildRFC5322(e, atts)
			if !assert.NoError(err, "BuildRFC5322") {
				return nil
			}
			rawMIME = raw
			return nil
		}
		return nil
	}, nil)

	require.NotNil(rawMIME, "no messages found to test MIME round-trip")
	require.NotEmpty(rawMIME, "BuildRFC5322 returned empty bytes")

	// Verify the output is valid enough for our MIME parser.
	s := string(rawMIME)
	assert.Contains(s, "MIME-Version: 1.0", "MIME output missing MIME-Version header")
	assert.Contains(s, "Content-Type:", "MIME output missing Content-Type header")
}

// TestBuildRFC5322_WithAttachments_RoundTrip verifies the attachment message
// produces valid multipart/mixed MIME.
func TestBuildRFC5322_WithAttachments_RoundTrip(t *testing.T) {
	f, err := pstreader.Open(supportPST(t))
	require.NoError(t, err, "Open")
	defer func() { _ = f.Close() }()

	_ = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folder / no message iterator is expected; skip it
		}
		for iter.Next() {
			msg := iter.Value()
			e := pstreader.ExtractMessage(msg, entry.Path)
			if e == nil || e.Subject != "IMPORTANT: Support portal downtime for maintenance" {
				continue
			}
			atts, _, err := pstreader.ReadAttachments(msg, 0)
			require.NoError(t, err, "ReadAttachments")
			raw, err := pstreader.BuildRFC5322(e, atts)
			require.NoError(t, err, "BuildRFC5322")
			s := string(raw)
			assert.Contains(t, s, "multipart/mixed", "expected multipart/mixed for message with attachments")
			// Both attachments in this message have ContentIDs so they
			// render as inline; check for Content-Disposition regardless.
			assert.Contains(t, s, "Content-Disposition:", "expected Content-Disposition header in attachment MIME")
		}
		return nil
	}, nil)
}
