// Package packfixture creates real loose and packed archives for maintenance and daemon tests.
package packfixture

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type maintainer interface {
	io.Closer
	Pack(ctx context.Context, maxBytes int64) (packstore.PackStats, error)
}

type Fixture[M maintainer] struct {
	t           *testing.T
	Store       *store.Store
	Dir         string
	Logger      *slog.Logger
	Maintenance M
	Logs        *bytes.Buffer
	MessageID   int64
	sequence    int
}

func New[M maintainer](t *testing.T, open func(*store.Store, string, *slog.Logger, bool) (M, error), enabled bool) *Fixture[M] {
	t.Helper()
	storeFixture := storetest.New(t)
	dir := t.TempDir()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	maintenance, err := open(storeFixture.Store, dir, logger, enabled)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, maintenance.Close(), "close attachment maintenance") })
	return &Fixture[M]{
		t:           t,
		Store:       storeFixture.Store,
		Dir:         dir,
		Logger:      logger,
		Logs:        logs,
		MessageID:   storeFixture.CreateMessage("attachment-maintenance"),
		Maintenance: maintenance,
	}
}

func Failing[M io.Closer](t *testing.T, open func(*store.Store, string, *slog.Logger, bool) (M, error)) (M, *bytes.Buffer, *store.Store) {
	t.Helper()
	storeFixture := storetest.New(t)
	attachmentsPath := filepath.Join(t.TempDir(), "attachments")
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	maintenance, err := open(storeFixture.Store, attachmentsPath, logger, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, maintenance.Close(), "close attachment maintenance") })
	require.NoError(t, storeFixture.Store.Close(), "close catalog to inject maintenance failure")
	return maintenance, logs, storeFixture.Store
}

func (f *Fixture[M]) AddLoose(content []byte) string {
	f.t.Helper()
	f.sequence++
	hash := f.WriteLoose(content)
	rel := hash[:2] + "/" + hash
	require.NoError(f.t, f.Store.UpsertAttachment(
		f.t.Context(),
		f.MessageID,
		fmt.Sprintf("attachment-%d.bin", f.sequence),
		"application/octet-stream",
		rel,
		hash,
		len(content),
	), "record loose attachment")
	return hash
}

func (f *Fixture[M]) WriteLoose(content []byte) string {
	f.t.Helper()
	require := require.New(f.t)
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])
	full := filepath.Join(f.Dir, hash[:2], hash)
	require.NoError(os.MkdirAll(filepath.Dir(full), 0o700), "create loose blob directory")
	require.NoError(os.WriteFile(full, content, 0o600), "write loose blob")
	return hash
}

func (f *Fixture[M]) PackedEntry(hash string) *packcatalog.PackIndexEntry {
	f.t.Helper()
	entry, err := packcatalog.New(f.Store).GetAttachmentPackEntry(f.t.Context(), hash)
	require.NoError(f.t, err, "GetAttachmentPackEntry(%s)", hash)
	return entry
}

func (f *Fixture[M]) MakeZeroLivePack(content []byte) string {
	f.t.Helper()
	hash := f.AddLoose(content)
	_, err := f.Maintenance.Pack(f.t.Context(), 0)
	require.NoError(f.t, err, "pack zero-live fixture")
	entry := f.PackedEntry(hash)
	require.NotNil(f.t, entry)
	_, err = f.Store.DB().ExecContext(f.t.Context(), f.Store.Rebind(
		`DELETE FROM attachments WHERE content_hash = ? OR thumbnail_hash = ?`), hash, hash)
	require.NoError(f.t, err, "logically delete packed fixture")
	return entry.PackID
}

func (f *Fixture[M]) MakeSparsePack(live []byte, createdAt time.Time) (string, string) {
	f.t.Helper()
	liveHash := f.AddLoose(live)
	dead := make([]byte, (8<<20)+(256<<10))
	_, err := crand.Read(dead)
	require.NoError(f.t, err, "fill incompressible dead attachment")
	deadHash := f.AddLoose(dead)
	deadSmallHash := f.AddLoose(fmt.Appendf(nil,
		"second dead entry %d makes the source pack sparse", f.sequence))
	_, err = f.Maintenance.Pack(f.t.Context(), 0)
	require.NoError(f.t, err, "pack sparse fixture")
	entry := f.PackedEntry(liveHash)
	require.NotNil(f.t, entry)
	_, err = f.Store.DB().ExecContext(f.t.Context(), f.Store.Rebind(
		`DELETE FROM attachments WHERE content_hash IN (?, ?)`), deadHash, deadSmallHash)
	require.NoError(f.t, err, "delete sparse fixture entries")
	_, err = f.Store.DB().ExecContext(f.t.Context(), f.Store.Rebind(
		`UPDATE attachment_packs SET created_at = ? WHERE pack_id = ?`),
		createdAt.UTC().Format(time.RFC3339), entry.PackID)
	require.NoError(f.t, err, "age sparse fixture pack")
	return liveHash, entry.PackID
}

func (f *Fixture[M]) IngestLoose(ctx context.Context, content []byte) string {
	f.t.Helper()
	f.sequence++
	rel, err := export.StoreAttachmentFile(f.Dir, &mime.Attachment{Content: content})
	require.NoError(f.t, err, "store ingested blob")
	hash := path.Base(rel)
	require.NoError(f.t, f.Store.UpsertAttachment(
		ctx,
		f.MessageID,
		fmt.Sprintf("ingested-%d.bin", f.sequence),
		"application/octet-stream",
		rel,
		hash,
		len(content),
	), "record ingested attachment")
	return hash
}
