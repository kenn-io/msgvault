package pst

import (
	"errors"
	"path/filepath"
	"testing"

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
	entry := ExtractMessage(&pstlib.Message{Identifier: 123, Properties: &properties.Message{InternetMessageId: &id, InReplyToId: &parent, InternetReferences: &refs}}, "Inbox")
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

func TestDecodeHTMLBody(t *testing.T) {
	const text = "<p>Grüße, café</p>"
	for _, tc := range []struct {
		name     string
		codepage int32
		data     string
		want     string
	}{
		{"UTF-8", 65001, text, text},
		{"Windows-1252", 1252, "<p>Gr\xfc\xdfe, caf\xe9</p>", text},
		{"Cyrillic", 1251, "<p>\xcf\xf0\xe8\xe2\xe5\xf2</p>", "<p>Привет</p>"},
		{"Shift_JIS under code page 932", 932, "<p>\x93\xfa\x96\x7b</p>", "<p>日本</p>"},
		{"ISO-2022-JP", 50220, "<p>\x1b$BF|K\\\x1b(B</p>", "<p>日本</p>"},
		{"ASCII label on UTF-8 bytes", 20127, text, text},
		{"no code page", 0, text, text},
		{"unknown code page", 12345, "<p>Gr\xfc\xdfe, caf\xe9</p>", text},
		{"trailing NUL", 65001, "<p>Body</p>\x00", "<p>Body</p>"},
		{"trailing NUL in a code page", 1252, "<p>caf\xe9</p>\x00", "<p>café</p>"},
		{"UTF-16LE", 1200, "<\x00p\x00>\x00\xe9\x00", "<p>é"},
		{"UTF-16LE with trailing NUL", 1200, "<\x00p\x00>\x00\x00\x00", "<p>"},
		{"UTF-16LE ending in a zero low byte", 1200, "<\x00p\x00>\x00\x00\x4e", "<p>\u4e00"},
		{"UTF-16BE", 1201, "\x00<\x00p\x00>\x4e\x00", "<p>\u4e00"},
		{"UTF-16BE with trailing NUL", 1201, "\x00<\x00p\x00>\x00\x00", "<p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, decodeHTMLBody([]byte(tc.data), tc.codepage))
		})
	}
}
