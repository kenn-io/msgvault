// Package importcmd imports local exports into an open archive and reports the
// result to the person who asked for the import.
package importcmd

import (
	"context"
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
	// Migrate gives a new mail source the addresses of a legacy [identity]
	// setting, which the daemon's own migration could not do before it existed.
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

// runImport calls one importer that starts one sync run. If the importer
// panics, its run is recorded as failed.
func runImport[T any](ctx context.Context, a Archive, run func(context.Context) (T, error)) (summary T, err error) {
	err = a.Store.OwnImport(ctx, func(ctx context.Context) error {
		var err error
		summary, err = run(ctx)
		return err
	})
	return summary, err
}

func (a Archive) path(name string) string { return CallerPath(a.Dir, name) }

// CallerPath resolves name as a shell in dir would. It does not clean the result,
// because "link/.." names a different directory after cleaning.
func CallerPath(dir, name string) string {
	if name == "" || dir == "" || filepath.IsAbs(name) {
		return name
	}
	if drive := filepath.VolumeName(name); drive != "" {
		// "C:file" is relative to the caller's directory on that drive, which is
		// known only for the drive the caller is on.
		if !strings.EqualFold(drive, filepath.VolumeName(dir)) {
			return name
		}
		return dir + string(filepath.Separator) + name[len(drive):]
	}
	if os.IsPathSeparator(name[0]) {
		return filepath.VolumeName(dir) + name // A rooted Windows path without a drive.
	}
	return dir + string(filepath.Separator) + name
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

// confirmSource records the source's own identifier as its default identity. A
// zero sourceID means the import created no source. An interrupted import has
// already created it, so a stop request does not skip this.
func (a Archive) confirmSource(ctx context.Context, sourceID int64, noDefaultIdentity bool) error {
	if sourceID == 0 || noDefaultIdentity {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	source, err := a.Store.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return fmt.Errorf("read import source: %w", err)
	}
	identityops.ConfirmDefaultIdentity(ctx, a.Out, a.Store, source.ID, source.Identifier, source.Identifier, "account-identifier", a.Logger)
	return nil
}
