package pst

import (
	"bufio"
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
