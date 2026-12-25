package synctechsms

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type emptyDriveClient struct{}

func (emptyDriveClient) ListBackupFiles(context.Context, string) ([]DriveFile, error) {
	return nil, nil
}

func (emptyDriveClient) DownloadToFile(context.Context, string, string) error { return nil }

func TestImportDriveFolderCallsOnlyRunKeepsMessagesBehind(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	lastSuccess := func(opts ImportOptions) time.Time {
		_, err := NewImporter(f.Store, opts).ImportDriveFolder(t.Context(), emptyDriveClient{}, f.Source.ID, "folder", "1h", t.TempDir())
		require.NoError(err)
		syncs, err := f.Store.LastSourceSyncsContext(t.Context())
		require.NoError(err)
		require.Contains(syncs, f.Source.ID)
		return syncs[f.Source.ID].LastSuccessAt
	}
	assert.True(lastSuccess(ImportOptions{IncludeCalls: true}).IsZero(), "calls alone must not make messages current")
	assert.False(lastSuccess(ImportOptions{IncludeSMS: true}).IsZero(), "an SMS poll counts even without new files")
}

func TestImportPathCallsOnlyRunKeepsMessagesBehind(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	opts := ImportOptions{OwnerPhone: "+15550000001", IncludeCalls: true}
	_, err := NewImporter(f.Store, opts).ImportPath(t.Context(), t.TempDir())
	require.NoError(err)
	src, err := f.Store.GetOrCreateSource(SourceType, opts.OwnerPhone)
	require.NoError(err)
	syncs, err := f.Store.LastSourceSyncsContext(t.Context())
	require.NoError(err)
	require.Contains(syncs, src.ID)
	assert.True(t, syncs[src.ID].LastSuccessAt.IsZero(), "calls alone must not make messages current")
}
