package packcatalog_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
)

// Stop Kit after sealing, either before publication or after SQL committed
// but before the maintainer can remove the previous copy.
type interruptedCatalog struct {
	packstore.Catalog

	afterCommit bool
	sealed      string
}

func (c *interruptedCatalog) RecordPack(ctx context.Context, record packstore.PackRecord, entries []packstore.Adoption) error {
	c.sealed = record.PackID
	if c.afterCommit {
		if err := c.Catalog.RecordPack(ctx, record, entries); err != nil {
			return fmt.Errorf("record sealed pack: %w", err)
		}
	}
	return context.Canceled
}

func (c *interruptedCatalog) CommitRepack(ctx context.Context, ids []string, records []packstore.PackRecord, moves []packstore.RepackMove) error {
	c.sealed = records[0].PackID
	if c.afterCommit {
		if err := c.Catalog.CommitRepack(ctx, ids, records, moves); err != nil {
			return fmt.Errorf("commit replacement pack: %w", err)
		}
	}
	return context.Canceled
}

func TestPackPublicationRecovery(t *testing.T) {
	for _, tc := range []struct {
		name                string
		repack, afterCommit bool
	}{
		{"sealed before record", false, false},
		{"recorded before loose removal", false, true},
		{"repacked before swap", true, false},
		{"swapped before retirement", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			must := require.New(t)
			st := testutil.NewTestStore(t)
			f := newPackAttachmentFixture(t, st)
			root := t.TempDir()
			layout, err := packstore.NewLayout(root, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
			must.NoError(err)
			catalog := packcatalog.NewMaintenance(st, root)
			open := func(c packstore.Catalog) *packstore.Maintainer {
				m, err := packstore.NewMaintainer(c, layout, packstore.MaintainerOptions{})
				must.NoError(err)
				return m
			}
			write := func(data []byte) string {
				hash := pack.ComputeBlobID(data).String()
				path := filepath.Join(root, hash[:2], hash)
				must.NoError(os.MkdirAll(filepath.Dir(path), 0o700))
				must.NoError(os.WriteFile(path, data, 0o600))
				f.addAttachment(hash, hash[:2]+"/"+hash, len(data))
				return hash
			}
			data := []byte("still referenced")
			hash := write(data)
			loose := filepath.Join(root, hash[:2], hash)
			options := packstore.RepackOptions{Now: time.Now().Add(48 * time.Hour), Selection: packstore.RepackSelection{MinDeadStored: 1}}
			var oldID string
			if tc.repack {
				write([]byte("removed one"))
				write([]byte("removed two"))
				m := open(catalog)
				_, err = m.Pack(t.Context(), packstore.PackOptions{})
				must.NoError(m.Close())
				must.NoError(err)
				must.NoFileExists(loose)
				old, err := catalog.GetAttachmentPackEntry(t.Context(), hash)
				must.NoError(err)
				must.NotNil(old)
				oldID = old.PackID
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM attachments WHERE message_id = ? AND content_hash != ?`), f.msgID, hash)
				must.NoError(err)
			}

			stop := &interruptedCatalog{Catalog: catalog, afterCommit: tc.afterCommit}
			m := open(stop)
			if tc.repack {
				_, err = m.Repack(t.Context(), options)
			} else {
				_, err = m.Pack(t.Context(), packstore.PackOptions{})
			}
			must.NoError(m.Close())
			must.ErrorIs(err, context.Canceled)
			must.NotEmpty(stop.sealed)
			must.FileExists(layout.PackPath(stop.sealed))
			if tc.repack {
				must.FileExists(layout.PackPath(oldID))
			} else {
				must.FileExists(loose)
			}
			current, err := catalog.GetAttachmentPackEntry(t.Context(), hash)
			must.NoError(err)
			if tc.afterCommit {
				must.NotNil(current)
				must.Equal(stop.sealed, current.PackID)
			} else if tc.repack {
				must.NotNil(current)
				must.Equal(oldID, current.PackID)
			} else {
				must.Nil(current)
			}

			restarted := open(packcatalog.NewMaintenance(st, root))
			t.Cleanup(func() { must.NoError(restarted.Close()) })
			check := func() {
				got, _, err := restarted.Store().ReadBounded(t.Context(), packstore.Hash(hash), int64(len(data)))
				must.NoError(err)
				must.Equal(data, got)
			}
			check()
			_, err = restarted.Pack(t.Context(), packstore.PackOptions{})
			must.NoError(err)
			if tc.repack {
				_, err = restarted.Repack(t.Context(), options)
				must.NoError(err)
				must.NoFileExists(layout.PackPath(oldID))
			}
			must.NoFileExists(loose)
			check()
		})
	}
}
