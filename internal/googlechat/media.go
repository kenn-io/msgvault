package googlechat

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
)

// openMedia keeps the containment boundary at the conversation, including when
// a path traverses a symlink. No filename-prefix or URL fallback is used.
func (r *exportReader) openMedia(ctx context.Context, group, name string) (file *os.File, retErr error) {
	defer func() {
		if retErr != nil && file != nil {
			retErr = errors.Join(retErr, file.Close())
			file = nil
		}
	}()
	for _, candidate := range r.groups[group] {
		if err := ctx.Err(); err != nil {
			return file, err
		}
		root, err := candidate.part.root.OpenRoot(candidate.dir)
		if err != nil {
			return file, err
		}
		info, statErr := root.Stat(name)
		if statErr == nil && !info.Mode().IsRegular() {
			statErr = &os.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
		}
		if statErr != nil {
			_ = root.Close()
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			return file, statErr
		}
		next, openErr := root.Open(name)
		closeErr := root.Close()
		if closeErr != nil {
			if next != nil {
				_ = next.Close()
			}
			return file, closeErr
		}
		if errors.Is(openErr, fs.ErrNotExist) {
			continue
		}
		if openErr != nil {
			return file, openErr
		}
		if file != nil {
			_ = next.Close()
			return file, fmt.Errorf("googlechat: ambiguous media %q in %s across supplied parts", name, group)
		}
		file = next
	}
	if file == nil {
		return nil, fs.ErrNotExist
	}
	return file, nil
}

// claimExportNames adds every name that record uses to names. It reads each
// reference separately, since a record that cannot be imported still owns its files.
func claimExportNames(names map[string]bool, record jsontext.Value) {
	var m struct {
		Files []jsontext.Value `json:"attached_files"`
	}
	if json.Unmarshal(record, &m) != nil {
		return
	}
	for _, raw := range m.Files {
		var file struct {
			Export string `json:"export_name"`
		}
		if json.Unmarshal(raw, &file) == nil {
			names[file.Export] = true
		}
	}
}

// repairName returns the name that holds an archived slot's file in the current
// export, or false when no match is certain. Takeout numbers colliding names per
// export, so a name archived for one message can later belong to another.
// exportNames holds every name the current export uses.
func repairName(archived, current []attachedFile, index int, exportNames map[string]bool) (string, bool) {
	att := archived[index]
	if !exportNames[att.Export] || slices.Equal(archived, current) {
		return att.Export, true
	}
	if att.Original == "" {
		return "", false // Two absent names do not identify the same file.
	}
	sameOriginal := func(files []attachedFile) []attachedFile {
		return slices.DeleteFunc(slices.Clone(files), func(file attachedFile) bool { return file.Original != att.Original })
	}
	match := sameOriginal(current)
	if len(match) != 1 || len(sameOriginal(archived)) != 1 {
		return "", false
	}
	return match[0].Export, true
}

// mediaWrites stores the files of m. When repairing an archived message, current
// and exportNames describe the export being read, whose names may have changed.
func mediaWrites(ctx context.Context, st *store.Store, reader *exportReader, group string, messageID int64, m *message, current []attachedFile, exportNames map[string]bool, opts ImportOptions, summary *ImportSummary) ([]store.AttachmentWrite, error) {
	if len(m.Files) == 0 {
		return nil, nil
	}
	var missing map[string]bool
	if messageID != 0 {
		var err error
		missing, err = st.MissingMIMEAttachmentSlotsContext(ctx, messageID)
		if err != nil {
			return nil, err
		}
	}
	var writes []store.AttachmentWrite
	for index, att := range m.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		key := "file:" + strconv.Itoa(index)
		if messageID != 0 && !missing[key] {
			continue
		}
		metadata, err := json.Marshal(att)
		if err != nil {
			return nil, err
		}
		write := store.AttachmentWrite{SkipReason: attachmentpolicy.SkipSourceUnavailable, SourcePartKey: key, Filename: att.Original, Metadata: string(metadata), Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics}
		if write.Filename == "" {
			write.Filename = filepath.Base(att.Export)
		}
		write.MIMEType = mime.TypeByExtension(strings.ToLower(filepath.Ext(write.Filename)))
		if write.MIMEType == "" {
			write.MIMEType = "application/octet-stream"
		}
		name, matched := repairName(m.Files, current, index, exportNames)
		if matched && !filepath.IsLocal(name) {
			summary.AttachmentsUnsupported++
		} else if matched && opts.AttachmentsDir != "" {
			file, err := reader.openMedia(ctx, group, name)
			if err == nil {
				info, statErr := file.Stat()
				if statErr != nil {
					_ = file.Close()
					return nil, statErr
				}
				switch {
				case info.Size() > attachmentpolicy.DefaultChatMaxBytes:
					summary.AttachmentsOversized++
					write.SkipReason = attachmentpolicy.SkipSizeCap
				default:
					write.StoragePath, write.ContentHash, write.Size, err = export.StoreAttachmentStream(ctx, opts.AttachmentsDir, file, attachmentpolicy.DefaultChatMaxBytes)
					if errors.Is(err, export.ErrAttachmentTooLarge) {
						summary.AttachmentsOversized++
						write.SkipReason = attachmentpolicy.SkipSizeCap
						err = nil
					}
				}
				err = errors.Join(err, file.Close())
				if err != nil {
					return nil, fmt.Errorf("googlechat: store media %q: %w", name, err)
				}
			} else {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(err, fs.ErrInvalid) {
					summary.AttachmentsUnsupported++
				}
				// Source path failures are missing media; ambiguity is a fatal choice of
				// bytes. Storage failures above always stop the import.
				if _, ok := errors.AsType[*os.PathError](err); !ok && !errors.Is(err, fs.ErrNotExist) {
					return nil, err
				}
			}
		}
		if write.ContentHash == "" {
			summary.AttachmentsMissing++
			write.State = attachmentpolicy.StateFailed
			if write.SkipReason == attachmentpolicy.SkipSizeCap {
				write.State = attachmentpolicy.StateSkipped
			}
			if messageID != 0 {
				continue
			}
		} else {
			write.SkipReason = ""
		}
		writes = append(writes, write)
	}
	return writes, nil
}
