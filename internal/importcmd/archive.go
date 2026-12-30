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

	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
)

// Archive is an open archive and the request that is importing into it. Every
// field belongs to one import, except the store.
type Archive struct {
	Store          *store.Store
	AttachmentsDir string
	// Dir is the caller's working directory. It resolves the relative paths in
	// the options. Empty means the process's own working directory.
	Dir      string
	Logger   *slog.Logger
	Out, Err io.Writer
	// RefreshCache makes committed messages visible to analytics. It must
	// finish even if ctx is canceled.
	RefreshCache func(context.Context) error
}

// path resolves name as the caller's shell would. It does not clean the result,
// because "link/.." names a different directory after cleaning.
func (a Archive) path(name string) string {
	if name == "" || a.Dir == "" || filepath.IsAbs(name) {
		return name
	}
	if os.IsPathSeparator(name[0]) {
		return filepath.VolumeName(a.Dir) + name // A rooted Windows path without a drive.
	}
	return a.Dir + string(filepath.Separator) + name
}

func (a Archive) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.Out, format, args...)
}

// noteInterrupt tells a caller that is still connected what a canceled import
// left behind.
func (a Archive) noteInterrupt(ctx context.Context, note string) {
	if ctx.Err() != nil {
		_, _ = fmt.Fprintln(a.Err, "\nInterrupted. "+note)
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
