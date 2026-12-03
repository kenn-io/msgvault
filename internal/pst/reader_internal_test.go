package pst

import (
	"io"
	"path/filepath"
	"slices"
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
	}, nil)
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

func TestWalkFolders_ReportsUnreadableSubfolders(t *testing.T) {
	f, err := Open(filepath.Join("testdata", "support.pst"))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	var expected, visited []string
	var readable []string
	require.NoError(t, f.WalkFolders(func(entry FolderEntry, _ *pstlib.Folder) error {
		expected = append(expected, entry.Path)
		return nil
	}, nil))
	var unreadable []FolderEntry
	corrupted := false
	err = f.WalkFolders(func(entry FolderEntry, folder *pstlib.Folder) error {
		visited = append(visited, entry.Path)
		if !corrupted && !folder.HasSubFolders {
			corrupted = true
			folder.HasSubFolders = true
			folder.Identifier = 0x7fffffe2
		}
		return nil
	}, func(entry FolderEntry, err error) {
		if err == nil {
			readable = append(readable, entry.Path)
		} else {
			unreadable = append(unreadable, entry)
		}
	})
	require.NoError(t, err)
	require.Len(t, unreadable, 1)
	assert.Contains(t, visited, unreadable[0].Path)
	assert.Equal(t, expected, visited)
	assert.NotEmpty(t, readable)
	assert.NotContains(t, readable, unreadable[0].Path)
}

// failPSTRead lets the fixture's first attachment load and fails a content
// block belonging to its second attachment.
type failPSTRead struct {
	pstlib.Reader

	offsets []int64
	failAt  int64
}

func (r *failPSTRead) ReadAt(p []byte, off int64) (int, error) {
	r.offsets = append(r.offsets, off)
	if off == r.failAt {
		return 0, io.ErrUnexpectedEOF
	}
	return r.Reader.ReadAt(p, off)
}

func TestReadAttachments_ReportsOmissionsAndReadErrors(t *testing.T) {
	f, err := Open(filepath.Join("testdata", "support.pst"))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	reader := &failPSTRead{Reader: f.pstFile.Reader, failAt: -1}
	f.pstFile.Reader = reader

	found := false
	err = f.WalkFolders(func(entry FolderEntry, folder *pstlib.Folder) error {
		iter, err := folder.GetMessageIterator()
		if err != nil {
			return nil //nolint:nilerr // empty folders have no message iterator
		}
		for iter.Next() {
			msg := iter.Value()
			message := ExtractMessage(msg, entry.Path)
			if message == nil || message.Subject != "IMPORTANT: Support portal downtime for maintenance" {
				continue
			}
			found = true
			want, omitted, err := ReadAttachments(msg, 0)
			require.NoError(t, err)
			require.Empty(t, omitted)
			require.Len(t, want, 2)
			for i, att := range want {
				assert.NotEmpty(t, att.Content, "attachment %d (%q) has empty content", i, att.Filename)
			}
			limited, omitted, err := ReadAttachments(msg, 1)
			require.NoError(t, err)
			assert.Empty(t, limited)
			require.Len(t, omitted, len(want))
			for i, att := range want {
				assert.Equal(t, att.Filename, omitted[i].Filename)
				assert.Equal(t, att.Size, omitted[i].Size)
				assert.Equal(t, i+1, omitted[i].Index)
			}
			limited, omitted, err = ReadAttachments(msg, want[1].Size)
			require.NoError(t, err)
			require.Empty(t, limited)
			require.Len(t, omitted, 2)
			assert.Equal(t, 1, omitted[0].Index)
			assert.Equal(t, 2, omitted[1].Index)
			require.NoError(t, omitted[0].Error)
			var offsets [2][]int64
			for i := range offsets {
				attachment, err := msg.GetAttachment(i)
				require.NoError(t, err)
				reader.offsets = nil
				_, err = attachment.WriteTo(io.Discard)
				require.NoError(t, err)
				offsets[i] = append([]int64(nil), reader.offsets...)
			}
			for _, tc := range []struct {
				name  string
				index int
			}{{"first read fails", 0}, {"second read fails", 1}} {
				t.Run(tc.name, func(t *testing.T) {
					reader.failAt = -1
					for i := len(offsets[tc.index]) - 1; i >= 0; i-- {
						offset := offsets[tc.index][i]
						if !slices.Contains(offsets[1-tc.index], offset) {
							reader.failAt = offset
							break
						}
					}
					require.NotEqual(t, int64(-1), reader.failAt)
					got, omitted, err := ReadAttachments(msg, 0)
					require.NoError(t, err)
					require.Len(t, got, 1)
					assert.Equal(t, want[1-tc.index], got[0])
					require.Len(t, omitted, 1)
					assert.Equal(t, tc.index+1, omitted[0].Index)
					require.Error(t, omitted[0].Error)
				})
			}
			reader.failAt = -1

			table, err := msg.GetAttachmentTableContext()
			require.NoError(t, err)
			table.Properties[0] = nil
			_, _, err = ReadAttachments(msg, 0)
			var iteratorErr *AttachmentIteratorError
			require.ErrorAs(t, err, &iteratorErr)
			assert.Equal(t, 1, iteratorErr.First)
			assert.Equal(t, 2, iteratorErr.Last)
		}
		return iter.Err()
	}, nil)
	require.NoError(t, err)
	require.True(t, found)
}
