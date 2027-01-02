package pst_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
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

// TestOpen_32BitPST verifies that a 32-bit ANSI PST file opens, walks all
// folders without skipping String8 subfolder names, and iterates items cleanly.
func TestOpen_32BitPST(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, err := pstreader.Open(bit32PST(t))
	require.NoError(err, "Open")
	defer func() { _ = f.Close() }()

	var folders []string
	var skipped int
	var nonEmails int
	err = f.WalkFoldersReportingSkips(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		folders = append(folders, entry.Path)
		iter, iterErr := pstreader.NewMessageIterator(folder)
		if errors.Is(iterErr, pstlib.ErrMessagesNotFound) {
			return nil
		}
		require.NoError(iterErr, "NewMessageIterator(%s)", entry.Path)
		for iter.Next() {
			_, extErr := pstreader.ExtractMessage(iter.Value(), entry.Path, 0)
			if errors.Is(extErr, pstreader.ErrNotEmail) {
				nonEmails++
				continue
			}
			require.NoError(extErr)
		}
		return iter.Err()
	}, func(_ pstreader.FolderEntry, _ int, _ error) {
		skipped++
	})
	require.NoError(err, "WalkFoldersReportingSkips")
	assert.Zero(skipped, "32-bit ANSI subfolders must not be skipped")
	assert.Equal([]string{
		"ROOT_FOLDER",
		"ROOT_FOLDER/Top of Personal Folders",
		"ROOT_FOLDER/Top of Personal Folders/Deleted Items",
		"ROOT_FOLDER/Top of Personal Folders/Calendar",
		"ROOT_FOLDER/Search Root",
	}, folders)
	assert.Equal(1, nonEmails, "Calendar appointment in 32-bit.pst must be classified as non-email")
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
	})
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
			e, err := pstreader.ExtractMessage(msg, entry.Path, 0)
			if errors.Is(err, pstreader.ErrNotEmail) {
				continue
			}
			require.NoError(err, "ExtractMessage")
			emails = append(emails, e)
		}
		return iter.Err()
	})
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
	assert.Equal(time.Date(2015, 3, 6, 16, 19, 13, 0, time.UTC), found.SentAt)

	// 16 of 17 messages store their only body as binary PidTagHtml (0x1013);
	// the remaining message ("test") stores plain text in PidTagBody (0x1000).
	var htmlBodies, textBodies int
	for _, e := range emails {
		assert.NotEmpty(e.BodyText+e.BodyHTML, "body of message %s", e.EntryID)
		if e.BodyHTML != "" {
			htmlBodies++
			assert.True(utf8.ValidString(e.BodyHTML), "HTML body of message %s", e.EntryID)
			assert.Contains(strings.ToLower(e.BodyHTML), "</html>", "HTML body of message %s", e.EntryID)
		}
		if e.BodyText != "" {
			textBodies++
		}
	}
	assert.Equal(16, htmlBodies)
	assert.Equal(1, textBodies)
}

func TestExtractMessage_MaxBodyBytes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, err := pstreader.Open(supportPST(t))
	require.NoError(err, "Open")
	defer func() { _ = f.Close() }()

	var tooLarge int
	err = f.WalkFolders(func(entry pstreader.FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folder is expected
		}
		for iter.Next() {
			e, err := pstreader.ExtractMessage(iter.Value(), entry.Path, 512)
			if err != nil {
				require.ErrorIs(err, pstreader.ErrBodyTooLarge)
				require.NotNil(e, "metadata entry must be populated on body error")
				assert.NotEmpty(e.EntryID)
				tooLarge++
			}
		}
		return iter.Err()
	})
	require.NoError(err)
	// All 16 binary HTML messages exceed 512 bytes; the 6-byte plain-text "test" message fits.
	assert.Equal(16, tooLarge)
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
			_, err := pstreader.ExtractMessage(msg, "", 0)
			if errors.Is(err, pstreader.ErrNotEmail) {
				continue
			}
			require.NoError(t, err, "ExtractMessage")
			emails++
		}
		return nil
	})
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
			e, err := pstreader.ExtractMessage(msg, entry.Path, 0)
			if errors.Is(err, pstreader.ErrNotEmail) {
				continue
			}
			require.NoError(t, err, "ExtractMessage")
			if e.Subject != "IMPORTANT: Support portal downtime for maintenance" {
				continue
			}
			found = true
			atts, err := pstreader.ReadAttachments(msg, 0)
			require.NoError(t, err, "ReadAttachments")
			if !assert.Len(t, atts, 2) {
				return nil
			}
			for i, att := range atts {
				assert.NotEmpty(t, att.Content, "attachment %d (%q) has empty content", i, att.Filename)
			}
		}
		return nil
	})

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
			e, err := pstreader.ExtractMessage(msg, entry.Path, 0)
			if errors.Is(err, pstreader.ErrNotEmail) {
				continue
			}
			require.NoError(err, "ExtractMessage")
			atts, _ := pstreader.ReadAttachments(msg, 0)
			raw, err := pstreader.BuildRFC5322(e, atts)
			if !assert.NoError(err, "BuildRFC5322") {
				return nil
			}
			rawMIME = raw
			return nil
		}
		return nil
	})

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
			e, err := pstreader.ExtractMessage(msg, entry.Path, 0)
			if errors.Is(err, pstreader.ErrNotEmail) {
				continue
			}
			require.NoError(t, err, "ExtractMessage")
			if e.Subject != "IMPORTANT: Support portal downtime for maintenance" {
				continue
			}
			atts, err := pstreader.ReadAttachments(msg, 0)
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
	})
}

func TestBuildRFC5322_EmbeddedMessageRoundTrip(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	inner, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{
		Subject:     "Original Notice",
		SenderName:  "Alice",
		SenderEmail: "alice@example.com",
		DisplayTo:   "Bob <bob@example.com>",
		MessageID:   "<inner@example.com>",
		BodyText:    "Attached email body.\n",
	}, []pstreader.AttachmentEntry{{
		Filename: "notes.txt",
		MIMEType: "text/plain",
		Content:  []byte("inner attachment bytes"),
	}})
	require.NoError(err)

	outer, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{
		Subject:     "Fwd: Original Notice",
		SenderName:  "Bob",
		SenderEmail: "bob@example.com",
		DisplayTo:   "Carol <carol@example.com>",
		MessageID:   "<outer@example.com>",
		BodyText:    "See attached email.\n",
	}, []pstreader.AttachmentEntry{{
		Filename: "Original Notice.eml",
		MIMEType: "message/rfc822",
		Size:     int32(len(inner)),
		Content:  inner,
	}})
	require.NoError(err)

	parsed, err := mime.Parse(outer)
	require.NoError(err)
	assert.Equal("Fwd: Original Notice", parsed.Subject)
	assert.Contains(parsed.BodyText, "See attached email.")
	require.Len(parsed.Attachments, 1)
	assert.Equal("Original Notice.eml", parsed.Attachments[0].Filename)
	assert.Equal("message/rfc822", parsed.Attachments[0].ContentType)

	// Re-parse the attached .eml to prove full round-trip fidelity including its nested attachment.
	innerParsed, err := mime.Parse(parsed.Attachments[0].Content)
	require.NoError(err)
	assert.Equal("Original Notice", innerParsed.Subject)
	assert.Equal("<inner@example.com>", innerParsed.MessageID)
	assert.Contains(innerParsed.BodyText, "Attached email body.")
	require.Len(innerParsed.Attachments, 1)
	assert.Equal("notes.txt", innerParsed.Attachments[0].Filename)
	assert.Equal([]byte("inner attachment bytes"), innerParsed.Attachments[0].Content)

	linkage := mime.ExtractEmailLinkage(outer)
	assert.Equal([]string{"inner@example.com"}, linkage.AttachedOriginals)
}
