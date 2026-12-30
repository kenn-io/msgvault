// Package importcmd imports local exports into an open archive and reports the
// result to the person who asked for the import.
package importcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// Archive is an open archive and the request that is importing into it. Every
// field belongs to one import, except the store.
type Archive struct {
	Store *store.Store
	// Config holds the saved settings and the storage locations of Store.
	Config *config.Config
	// Dir is the caller's working directory. It resolves the relative paths in
	// the options. Empty means the process's own working directory.
	Dir      string
	Logger   *slog.Logger
	Out, Err io.Writer
	// RemoteImages fetches images for new mail. Nil leaves them out.
	RemoteImages *remoteimage.Fetcher
	// Migrate finishes work that needs the import's source to exist.
	Migrate func(context.Context) error
	// RefreshCache makes committed messages visible to analytics. It must
	// finish even if ctx is canceled.
	RefreshCache func(context.Context) error
	// RebuildCache re-exports messages and conversations that RefreshCache
	// cannot see as changed. It must finish even if ctx is canceled.
	RebuildCache func(context.Context) error
	// SettlePolicy applies the conversation policy to newly imported rooms.
	SettlePolicy func(context.Context) error
}

// path resolves name as the caller's shell would. It does not clean the result,
// because "link/.." names a different directory after cleaning.
func (a Archive) path(name string) string {
	if name == "" || a.Dir == "" || filepath.IsAbs(name) {
		return name
	}
	if drive := filepath.VolumeName(name); drive != "" {
		// "C:file" is relative to the caller's directory on that drive, which is
		// known only for the drive the caller is on.
		if !strings.EqualFold(drive, filepath.VolumeName(a.Dir)) {
			return name
		}
		return a.Dir + string(filepath.Separator) + name[len(drive):]
	}
	if os.IsPathSeparator(name[0]) {
		return filepath.VolumeName(a.Dir) + name // A rooted Windows path without a drive.
	}
	return a.Dir + string(filepath.Separator) + name
}

func (a Archive) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.Out, format, args...)
}

func (a Archive) warnf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.Err, format, args...)
}

func (a Archive) refreshUnless(ctx context.Context, skip bool) error {
	if skip {
		return nil
	}
	return a.RefreshCache(ctx)
}

// noteInterrupt tells a caller that is still connected what a canceled import
// left behind.
func (a Archive) noteInterrupt(ctx context.Context, note string) {
	if ctx.Err() != nil {
		a.warnf("\nInterrupted. %s\n", note)
	}
}

func (a Archive) finishSource(ctx context.Context, sourceID int64, noDefaultIdentity bool) error {
	return FinishSource(ctx, a.Out, a.Store, sourceID, noDefaultIdentity, a.Logger, a.Migrate)
}

// FinishSource records the source's own identifier as its default identity and
// then runs migrate. A zero sourceID means the import created no source.
func FinishSource(
	ctx context.Context, out io.Writer, st *store.Store, sourceID int64, noDefaultIdentity bool,
	logger *slog.Logger, migrate func(context.Context) error,
) error {
	if sourceID == 0 {
		return nil
	}
	// An interrupted import has already created the source and committed
	// messages, so the identity and migration steps run on an uncancelled
	// context.
	ctx = context.WithoutCancel(ctx)
	var identityErr error
	if !noDefaultIdentity {
		source, err := st.GetSourceByIDContext(ctx, sourceID)
		if err != nil {
			identityErr = fmt.Errorf("read import source: %w", err)
		} else {
			identityops.ConfirmDefaultIdentity(
				ctx,
				out, st, source.ID,
				source.Identifier, source.Identifier, "account-identifier",
				logger,
			)
		}
	}
	migrationErr := migrate(ctx)
	if migrationErr != nil {
		migrationErr = fmt.Errorf("post-source-create migrations: %w", migrationErr)
	}
	return errors.Join(identityErr, migrationErr)
}
