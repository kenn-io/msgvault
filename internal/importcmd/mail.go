package importcmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"syscall"

	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/textutil"
)

// MailInterrupted tells the caller how to continue a stopped mail import.
const MailInterrupted = "Import interrupted. Run again to resume."

// mailInterrupt tells the caller how to resume an import that was stopped before
// it could print its summary.
func (a Archive) mailInterrupt(ctx context.Context, summarized bool, err error) error {
	if summarized || ctx.Err() == nil || !importer.OnlyErrorsOf(err, context.Canceled) {
		return err
	}
	a.printf("%s\n", MailInterrupted)
	return context.Canceled
}

func (a Archive) attachmentsDirUnless(skip bool) string {
	if skip {
		return ""
	}
	return a.Config.AttachmentsDir()
}

// printImportResult writes the line the Web UI reads for its import notice (web/src/lib/sources/mail-file.ts importSummary).
// It must come right after the summary header, before any text taken from the imported file, so it is the first match.
// The file name is percent-encoded so it stays on one ASCII line whatever bytes it holds.
func (a Archive) printImportResult(path string, added int64, withErrors bool) {
	a.printf("Result: added=%d with_errors=%t file=%s\n", added, withErrors, url.PathEscape(filepath.Base(path)))
}

// InputNotFoundError reports err as "file not found" when the failed call was
// looking for the input file itself, and returns any other err unchanged.
func InputNotFoundError(path string, err error) error {
	if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return err
	}
	pathErr, ok := errors.AsType[*fs.PathError](err)
	if !ok {
		return err
	}
	if abs, absErr := filepath.Abs(path); pathErr.Path != path && (absErr != nil || pathErr.Path != abs) {
		return err
	}
	// JSON quoting keeps a name with a newline on one line.
	return fmt.Errorf("file not found: %s: %w", textutil.JSONString(filepath.Base(path)), err)
}
