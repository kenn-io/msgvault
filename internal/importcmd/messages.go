package importcmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/messageimport"
)

// MessagesOptions selects a JSON Lines file of message import requests. An empty
// AttachmentsRoot means the file's own directory.
type MessagesOptions struct{ Path, AttachmentsRoot string }

// Messages imports a file of message import API requests.
func (a Archive) Messages(ctx context.Context, opts MessagesOptions) error {
	path, root := a.path(opts.Path), a.path(opts.AttachmentsRoot)
	if root == "" {
		root = filepath.Dir(path)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open messages file: %w", err)
	}
	defer func() { _ = f.Close() }()

	importer := messageimport.NewImporter(a.Store, messageimport.Hooks{
		AfterSourceSetup: func() error {
			// The source is already created; a stop request must not skip
			// its migrations.
			return a.Migrate(context.WithoutCancel(ctx))
		},
	}).WithLogger(a.Logger)
	total, importErr := importer.ImportFile(ctx, f, messageimport.FileOptions{
		AttachmentsDir:  a.Config.AttachmentsDir(),
		AttachmentsRoot: root,
		Skipped: func(line int, err error) {
			a.warnf("line %d: %v\n", line, err)
		},
		SourceDone: func(source messageimport.MessageImportSource, r messageimport.BatchResult) {
			a.printf("%s: %d created, %d updated, %d unchanged\n", source.Identifier, r.Created, r.Updated, r.Unchanged)
		},
	})
	a.noteInterrupt(ctx, "Re-run to finish the import.")
	a.printf("Messages: %d created, %d updated, %d unchanged, %d %s skipped\n",
		total.Created, total.Updated, total.Unchanged, total.Invalid, clioutput.Plural(int64(total.Invalid), "line", "lines"))
	if total.AttachmentsStored+total.AttachmentsSkipped > 0 {
		a.printf("Attachments: %d stored, %d not stored\n", total.AttachmentsStored, total.AttachmentsSkipped)
	}
	if importErr == nil && total.Invalid > 0 {
		importErr = fmt.Errorf("%d %s not imported", total.Invalid, clioutput.Plural(int64(total.Invalid), "line was", "lines were"))
	}
	// Refresh even when no message changed: confirming an account address
	// changes which messages count as sent. The refresh skips a current cache,
	// and it must reach messages committed before a cancellation or failure.
	return errors.Join(importErr, a.RefreshCache(ctx))
}
