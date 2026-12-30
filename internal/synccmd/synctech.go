package synccmd

import (
	"context"
	"fmt"
	"io"
	"path/filepath"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/textimport"
)

// OpenDrive signs in to the Google account that holds a source's backups.
type OpenDrive func(context.Context, config.SynctechSMSSource) (synctechsms.DriveClient, error)

// Synctech imports new backups of one configured phone.
func (e SourceEnv) Synctech(ctx context.Context, src config.SynctechSMSSource, open OpenDrive) (synctechsms.ImportSummary, error) {
	summary, err := e.synctech(ctx, src, open)
	return summary, e.record(ctx, synctechsms.SourceType, src.OwnerPhone, err)
}

func (e SourceEnv) synctech(ctx context.Context, src config.SynctechSMSSource, open OpenDrive) (summary synctechsms.ImportSummary, err error) {
	if src.OwnerPhone == "" {
		return summary, fmt.Errorf("synctech-sms source %q owner_phone is required", src.Name)
	}
	importer := synctechsms.NewImporter(e.Store, synctechsms.ImportOptions{
		OwnerPhone:         src.OwnerPhone,
		AttachmentsDir:     e.Config.AttachmentsDir(),
		IncludeSMS:         src.IncludeSMS,
		IncludeMMS:         src.IncludeMMS,
		IncludeCalls:       src.IncludeCalls,
		IncludeAttachments: src.IncludeAttachments,
	})
	switch src.Backend {
	case "", "local":
		if src.Path == "" {
			return summary, fmt.Errorf("synctech-sms source %q path is required for local backend", src.Name)
		}
		if _, err := e.ensureSynctechSource(ctx, src); err != nil {
			return summary, err
		}
		return importer.ImportPath(ctx, src.Path)
	case "drive":
		// Report a missing setting before it surfaces as a sign-in failure.
		if src.GoogleAccount == "" {
			return summary, fmt.Errorf("synctech-sms source %q google_account is required", src.Name)
		}
		if src.FolderID == "" {
			return summary, fmt.Errorf("synctech-sms source %q folder_id is required", src.Name)
		}
		client, err := open(ctx, src)
		if err != nil {
			return summary, err
		}
		source, err := e.ensureSynctechSource(ctx, src)
		if err != nil {
			return summary, err
		}
		stagingDir := filepath.Join(e.Config.Data.DataDir, "imports", "synctech-sms", src.Name)
		return importer.ImportDriveFolder(ctx, client, source.ID, src.FolderID, src.StableAfter, stagingDir)
	default:
		return summary, fmt.Errorf("unsupported synctech-sms backend %q", src.Backend)
	}
}

func (e SourceEnv) ensureSynctechSource(ctx context.Context, src config.SynctechSMSSource) (*store.Source, error) {
	source, err := e.Store.GetOrCreateSourceContext(context.WithoutCancel(ctx), synctechsms.SourceType, src.OwnerPhone)
	if err != nil {
		return nil, fmt.Errorf("get source: %w", err)
	}
	if phone, err := textimport.NormalizePhone(src.OwnerPhone); err == nil {
		identityops.ConfirmDefaultIdentity(ctx, io.Discard, e.Store, source.ID, src.Name, phone, "phone-e164", e.Logger)
	}
	if err := e.Migrate(ctx); err != nil {
		return nil, fmt.Errorf("post-source-create migrations: %w", err)
	}
	return source, nil
}
