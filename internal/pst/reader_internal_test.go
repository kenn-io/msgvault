package pst

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWalkFoldersRecursive_SearchFolderRecord(t *testing.T) {
	t.Run("search folder is skipped", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		folder := pstlib.Folder{
			Identifier:   1827,
			Name:         "All Messages",
			MessageCount: 2178,
		}
		var got []FolderEntry

		err := walkFoldersRecursive(&folder, "ROOT_FOLDER/Search Root", func(entry FolderEntry, _ *pstlib.Folder) error {
			got = append(got, entry)
			return nil
		}, nil)
		require.NoError(err)
		assert.Empty(got)

		_, err = folder.GetMessageIterator()
		require.ErrorIs(err, pstlib.ErrMessagesNotFound)
	})

	t.Run("normal folder with same name and count is visited", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		folder := pstlib.Folder{
			Identifier:   1826,
			Name:         "All Messages",
			MessageCount: 2178,
		}
		var got []FolderEntry

		err := walkFoldersRecursive(&folder, "ROOT_FOLDER/Search Root", func(entry FolderEntry, _ *pstlib.Folder) error {
			got = append(got, entry)
			return nil
		}, nil)
		require.NoError(err)
		require.Len(got, 1)
		assert.Equal("ROOT_FOLDER/Search Root/All Messages", got[0].Path)
		assert.Equal(int32(2178), got[0].MsgCount)
	})
}

func TestWalkFolders_MatchesLibraryTraversalWithoutSearchFolders(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, err := Open(filepath.Join("testdata", "support.pst"))
	require.NoError(err, "Open")
	defer func() { _ = f.Close() }()

	var got []pstlib.Identifier
	err = f.WalkFolders(func(_ FolderEntry, folder *pstlib.Folder) error {
		got = append(got, folder.Identifier)
		return nil
	})
	require.NoError(err, "WalkFolders")

	var all, want []pstlib.Identifier
	err = f.pstFile.WalkFolders(func(folder *pstlib.Folder) error {
		all = append(all, folder.Identifier)
		if folder.Identifier.GetType() != pstlib.IdentifierTypeSearchFolder {
			want = append(want, folder.Identifier)
		}
		return nil
	})
	require.NoError(err, "go-pst WalkFolders")
	require.Less(len(want), len(all))
	assert.Equal(want, got)
}

func TestExtractMessage_ThreadingProperties(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	id, parent, refs := "<message@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"
	entry, err := ExtractMessage(&pstlib.Message{Identifier: 123, Properties: &properties.Message{InternetMessageId: &id, InReplyToId: &parent, InternetReferences: &refs}}, "Inbox", 0)
	require.NoError(err)
	require.NotNil(entry)
	assert.Equal(id, entry.MessageID)
	assert.Equal(parent, entry.InReplyTo)
	assert.Equal(refs, entry.References)
}

func TestCollectSubFoldersKeepsReadableSiblings(t *testing.T) {
	names := []string{"Inbox", "", "Sent Items", ""}
	folders, rowErrs := collectSubFolders(len(names), func(i int) (pstlib.Folder, error) {
		if names[i] == "" {
			return pstlib.Folder{}, errors.New("bad name property")
		}
		return pstlib.Folder{Name: names[i]}, nil
	})
	if len(rowErrs) != 2 || rowErrs[1] == nil || rowErrs[3] == nil {
		t.Fatalf("rowErrs = %v, want entries 1 and 3", rowErrs)
	}
	if len(folders) != 2 || folders[0].Name != "Inbox" || folders[1].Name != "Sent Items" {
		t.Fatalf("folders = %+v, want Inbox and Sent Items", folders)
	}
}

func TestCleanSubject(t *testing.T) {
	for _, tc := range []struct{ subject, want string }{
		{"\x01\x05FW: First email", "FW: First email"},
		{"\x01", ""},
		{"RE: Hello", "RE: Hello"},
	} {
		entry, err := ExtractMessage(&pstlib.Message{Identifier: 123, Properties: &properties.Message{Subject: &tc.subject}}, "Inbox", 0)
		require.NoError(t, err)
		require.NotNil(t, entry)
		assert.Equal(t, tc.want, entry.Subject, "%q", tc.subject)
	}
}

func TestCollectAttachments(t *testing.T) {
	link, broken, good := "Budget.xlsx", "broken.pdf", "good.txt"
	path := "https://example.test/Budget"
	method := int32(7)
	get := func(i int) (*properties.Attachment, io.WriterTo, error) {
		switch i {
		case 0:
			return &properties.Attachment{AttachMethod: &method, AttachLongFilename: &link, AttachLongPathname: &path}, nil, nil
		case 1:
			return nil, nil, errors.New("bad row")
		case 2:
			return &properties.Attachment{AttachMethod: &method}, nil, nil
		case 3:
			return &properties.Attachment{AttachFilename: &broken}, bufio.NewReader(iotest.ErrReader(errors.New("damaged"))), nil
		default:
			return &properties.Attachment{AttachFilename: &good}, strings.NewReader("hello"), nil
		}
	}
	files, err := collectAttachments(5, get, 100)
	require.ErrorContains(t, err, "bad row")
	require.ErrorContains(t, err, broken)
	require.Len(t, files, 3)
	assert.Equal(t, link+".link.txt", files[0].Filename)
	assert.Equal(t, path, string(files[0].Content))
	assert.Equal(t, "attachment.link.txt", files[1].Filename)
	assert.Contains(t, string(files[1].Content), "No address")
	assert.Equal(t, good, files[2].Filename)
	assert.Equal(t, "hello", string(files[2].Content))
}

// buildTestPropertyContext constructs a real Heap-on-Node block and
// PropertyContext so tests exercise go-pst's PropertyReader without mocking.
func buildTestPropertyContext(t *testing.T, items []struct {
	id   uint16
	typ  pstlib.PropertyType
	data []byte
}) *pstlib.PropertyContext {
	t.Helper()
	var payload bytes.Buffer
	// Heap-on-Node header: 8 bytes (pageMapOffset filled below, sig=0xEC, tableType=0xBC, userRoot=0).
	payload.Write([]byte{0, 0, 0xEC, 0xBC, 0, 0, 0, 0})

	var offsets []uint16
	var props []pstlib.Property
	allocIndex := 1
	for _, item := range items {
		if item.typ.GetDataSize() != -1 && item.typ.GetDataSize() <= 4 {
			props = append(props, pstlib.Property{ID: item.id, Type: item.typ, Data: item.data})
			continue
		}
		start := uint16(payload.Len()) // #nosec G115 -- Test fixture is small.
		payload.Write(item.data)
		offsets = append(offsets, start)
		hid := pstlib.Identifier(allocIndex << 5)
		allocIndex++
		props = append(props, pstlib.Property{ID: item.id, Type: item.typ, HNID: hid})
	}
	endOffset := uint16(payload.Len()) // #nosec G115 -- Test fixture is small.
	pageMapOffset := endOffset

	// HNPAGEMAP: cAlloc (uint16), cFree (uint16), rgibAlloc[cAlloc+1] (uint16 each).
	_ = binary.Write(&payload, binary.LittleEndian, uint16(len(offsets)))
	_ = binary.Write(&payload, binary.LittleEndian, uint16(0))
	for _, off := range offsets {
		_ = binary.Write(&payload, binary.LittleEndian, off)
	}
	_ = binary.Write(&payload, binary.LittleEndian, endOffset)

	raw := payload.Bytes()
	binary.LittleEndian.PutUint16(raw[0:2], pageMapOffset)

	sr := io.NewSectionReader(bytes.NewReader(raw), 0, int64(len(raw)))
	file := &pstlib.File{EncryptionType: pstlib.EncryptionTypeNone}
	hon := &pstlib.HeapOnNode{Reader: pstlib.NewHeapOnNodeReader(pstlib.EncryptionTypeNone, *sr)}
	return &pstlib.PropertyContext{Properties: props, HeapOnNode: hon, File: file}
}

func TestExtractMessage_ANSIString8Properties(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	cp1252 := binary.LittleEndian.AppendUint32(nil, 1252)
	pc := buildTestPropertyContext(t, []struct {
		id   uint16
		typ  pstlib.PropertyType
		data []byte
	}{
		{propIDMessageClass, pstlib.PropertyTypeString8, []byte("IPM.Note\x00")},
		{propIDMessageCodepage, pstlib.PropertyTypeInteger32, cp1252},
		{propIDSubject, pstlib.PropertyTypeString8, []byte("\x93Caf\xe9\x94 \x805\x00")},
		{propIDSenderName, pstlib.PropertyTypeString8, []byte("Ren\xe9\x00")},
		{propIDSenderEmailAddress, pstlib.PropertyTypeString8, []byte("rene@example.com\x00")},
		{propIDSenderAddressType, pstlib.PropertyTypeString8, []byte("SMTP\x00")},
		{propIDDisplayTo, pstlib.PropertyTypeString8, []byte("Alice <alice@example.com>\x00")},
		{propIDInternetMessageID, pstlib.PropertyTypeString8, []byte("<ansi-1@example.com>\x00")},
		{propIDInReplyToID, pstlib.PropertyTypeString8, []byte("<ansi-0@example.com>\x00")},
		{propIDInternetReferences, pstlib.PropertyTypeString8, []byte("<ansi-0@example.com>\x00")},
		{propIDBody, pstlib.PropertyTypeString8, []byte("Plain \x96 caf\xe9 \x805\x00")},
		{propIDHTML, pstlib.PropertyTypeString8, []byte("<p>HTML \x93caf\xe9\x94</p>\x00")},
	})

	// Simulate go-pst's Populate leaving all String8 fields empty on properties.Message.
	msg := &pstlib.Message{
		Identifier:      42,
		PropertyContext: pc,
		Properties:      &properties.Message{},
	}

	entry, err := ExtractMessage(msg, "Inbox", 0)
	require.NoError(err)
	assert.Equal("\u201cCafé\u201d \u20ac5", entry.Subject)
	assert.Equal("René", entry.SenderName)
	assert.Equal("rene@example.com", entry.SenderEmail)
	assert.Equal("SMTP", entry.SenderAddressType)
	assert.Equal("Alice <alice@example.com>", entry.DisplayTo)
	assert.Equal("<ansi-1@example.com>", entry.MessageID)
	assert.Equal("<ansi-0@example.com>", entry.InReplyTo)
	assert.Equal("<ansi-0@example.com>", entry.References)
	assert.Equal("Plain \u2013 café \u20ac5", entry.BodyText)
	assert.Equal("<p>HTML \u201ccafé\u201d</p>", entry.BodyHTML)

	// Non-email ANSI class must be skipped as ErrNotEmail.
	apptPC := buildTestPropertyContext(t, []struct {
		id   uint16
		typ  pstlib.PropertyType
		data []byte
	}{
		{propIDMessageClass, pstlib.PropertyTypeString8, []byte("IPM.Appointment\x00")},
		{propIDSubject, pstlib.PropertyTypeString8, []byte("Team sync\x00")},
	})
	_, err = ExtractMessage(&pstlib.Message{
		Identifier:      43,
		PropertyContext: apptPC,
		Properties:      &properties.Message{},
	}, "Calendar", 0)
	require.ErrorIs(err, ErrNotEmail)
}

func TestCollectAttachmentSources_EmbeddedMessageAndObjects(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	embeddedMethod := int32(5)
	oleMethod := int32(6)
	byValueMethod := int32(1)
	subject := "Q1/Q2: Budget Review"
	senderName := "Alice"
	senderEmail := "alice@example.com"
	body := "Attached email content.\n"
	msgID := "<embedded-1@example.com>"

	makeEmbedded := func() *pstlib.Message {
		return &pstlib.Message{
			Identifier: 100,
			Properties: &properties.Message{
				Subject:            &subject,
				SenderName:         &senderName,
				SenderEmailAddress: &senderEmail,
				Body:               &body,
				InternetMessageId:  &msgID,
			},
		}
	}

	t.Run("extracts embedded email as message/rfc822 with sanitized .eml name", func(t *testing.T) {
		atts, err := collectAttachmentSources(1, func(int) (attachmentSource, error) {
			return attachmentSource{
				props:       &properties.Attachment{AttachMethod: &embeddedMethod},
				displayName: subject,
				openEmbed:   func() (*pstlib.Message, error) { return makeEmbedded(), nil },
			}, nil
		}, 0, 0)
		require.NoError(err)
		require.Len(atts, 1)
		assert.Equal("Q1-Q2- Budget Review.eml", atts[0].Filename)
		assert.Equal("message/rfc822", atts[0].MIMEType)
		assert.Contains(string(atts[0].Content), "Message-Id: <embedded-1@example.com>")
		assert.Contains(string(atts[0].Content), "Attached email content.")
	})

	t.Run("non-email embedded item, OLE object, and raw PtypObject fail instead of returning 8-byte garbage", func(t *testing.T) {
		atts, err := collectAttachmentSources(3, func(i int) (attachmentSource, error) {
			switch i {
			case 0:
				return attachmentSource{
					props: &properties.Attachment{AttachMethod: &embeddedMethod},
					openEmbed: func() (*pstlib.Message, error) {
						return &pstlib.Message{Identifier: 101, Properties: &properties.Appointment{}}, nil
					},
				}, nil
			case 1:
				return attachmentSource{
					props:       &properties.Attachment{AttachMethod: &oleMethod},
					displayName: "embedded.ole",
				}, nil
			default:
				return attachmentSource{
					props:    &properties.Attachment{AttachMethod: &byValueMethod},
					isObject: true,
					data:     strings.NewReader("12345678"),
				}, nil
			}
		}, 0, 0)
		require.Error(err)
		require.ErrorContains(err, "not an email")
		require.ErrorContains(err, "unsupported embedded OLE object")
		require.ErrorContains(err, "unsupported object attachment")
		assert.Empty(atts)
	})

	t.Run("enforces maxBytes and nesting depth", func(t *testing.T) {
		_, err := collectAttachmentSources(1, func(int) (attachmentSource, error) {
			return attachmentSource{
				props:     &properties.Attachment{AttachMethod: &embeddedMethod},
				openEmbed: func() (*pstlib.Message, error) { return makeEmbedded(), nil },
			}, nil
		}, 32, 0)
		require.ErrorIs(err, ErrAttachmentsOverLimit)

		_, err = collectAttachmentSources(1, func(int) (attachmentSource, error) {
			return attachmentSource{
				props:     &properties.Attachment{AttachMethod: &embeddedMethod},
				openEmbed: func() (*pstlib.Message, error) { return makeEmbedded(), nil },
			}, nil
		}, 0, maxEmbeddedMessageDepth)
		require.ErrorContains(err, "maximum nesting depth")
	})

	t.Run("filename resolution priority", func(t *testing.T) {
		assert.Equal("explicit.eml", embeddedMessageFilename("explicit.eml", "Ignored", "Ignored"))
		assert.Equal("report.eml", embeddedMessageFilename("dir/report", "Ignored", "Ignored"))
		assert.Equal("From Display.eml", embeddedMessageFilename("", "From Display", "From Subject"))
		assert.Equal("From Subject.eml", embeddedMessageFilename("", "", "From Subject"))
		assert.Equal("attached-message.eml", embeddedMessageFilename("", "", ""))
	})

	t.Run("ANSI String8 attachment metadata and PtypObject detection", func(t *testing.T) {
		attPC := buildTestPropertyContext(t, []struct {
			id   uint16
			typ  pstlib.PropertyType
			data []byte
		}{
			{propIDAttachLongFilename, pstlib.PropertyTypeString8, []byte("r\xe9sum\xe9.pdf\x00")},
			{propIDAttachMimeTag, pstlib.PropertyTypeString8, []byte("application/pdf\x00")},
			{propIDAttachContentID, pstlib.PropertyTypeString8, []byte("cid-1@example.com\x00")},
			{propIDDisplayName, pstlib.PropertyTypeString8, []byte("R\xe9sum\xe9\x00")},
			{propIDAttachDataObject, pstlib.PropertyTypeObject, []byte{0x44, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}},
		})
		att := &pstlib.Attachment{PropertyContext: attPC}
		att.AttachMethod = &embeddedMethod
		src := newAttachmentSource(attPC.File, att, 1252)
		assert.Equal("résumé.pdf", src.filename)
		assert.Equal("application/pdf", src.mimeType)
		assert.Equal("cid-1@example.com", src.contentID)
		assert.Equal("Résumé", src.displayName)
		assert.True(src.isObject)
		// Missing local descriptor for nid=0x44 returns a structured error rather than panicking or dumping 8 bytes.
		_, openErr := src.openEmbed()
		require.ErrorContains(openErr, "find embedded message descriptor")
	})
}
