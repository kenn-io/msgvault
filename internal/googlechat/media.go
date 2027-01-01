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

var takeoutFilenameReplacer = strings.NewReplacer("?", "_", "'", "_")

func sanitizeTakeoutExportName(name string) string {
	return takeoutFilenameReplacer.Replace(name)
}

func numberedExportName(name string, ordinal int) string {
	if ordinal <= 0 {
		return name
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	return fmt.Sprintf("%s(%d)%s", base, ordinal, ext)
}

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

// statMedia checks whether name exists uniquely as a regular file inside group.
func (r *exportReader) statMedia(ctx context.Context, group, name string) (bool, error) {
	found := false
	for _, candidate := range r.groups[group] {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		root, err := candidate.part.root.OpenRoot(candidate.dir)
		if err != nil {
			return false, err
		}
		info, statErr := root.Stat(name)
		closeErr := root.Close()
		if closeErr != nil {
			return false, closeErr
		}
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				continue
			}
			return false, statErr
		}
		if !info.Mode().IsRegular() {
			return false, &os.PathError{Op: "stat", Path: name, Err: fs.ErrInvalid}
		}
		if found {
			return false, fmt.Errorf("googlechat: ambiguous media %q in %s across supplied parts", name, group)
		}
		found = true
	}
	return found, nil
}

type slotKey struct {
	recordIdx int
	fileIdx   int
}

type duplicateResolution struct {
	resolved  []string
	ambiguous bool
	missing   bool
}

type conversationMediaPlan struct {
	exportNames     map[string]int
	ordinals        map[slotKey]int
	duplicateGroups map[string]duplicateResolution
}

// buildConversationMediaPlan tracks every export_name claimed in a conversation's
// messages.json, including unreadable records, and records ordinal positions for
// colliding names so Takeout's (1), (2) numbered files can be matched only when
// the on-disk file count matches 1-to-1.
func buildConversationMediaPlan(records []jsontext.Value) *conversationMediaPlan {
	plan := &conversationMediaPlan{
		exportNames:     map[string]int{},
		ordinals:        map[slotKey]int{},
		duplicateGroups: map[string]duplicateResolution{},
	}
	seenIDs := map[string]jsontext.Value{}
	for recIdx, record := range records {
		var header struct {
			ID string `json:"message_id"`
		}
		if json.Unmarshal(record, &header) == nil && header.ID != "" {
			if _, ok := seenIDs[header.ID]; ok {
				// Exact and conflicting duplicates of an earlier message_id are
				// skipped or merged with the first record; do not count them twice.
				continue
			}
			seenIDs[header.ID] = record
		}
		var m struct {
			Files []jsontext.Value `json:"attached_files"`
		}
		if json.Unmarshal(record, &m) != nil {
			continue
		}
		for fileIdx, raw := range m.Files {
			var file struct {
				Export string `json:"export_name"`
			}
			if json.Unmarshal(raw, &file) != nil {
				continue
			}
			ord := plan.exportNames[file.Export]
			plan.exportNames[file.Export] = ord + 1
			plan.ordinals[slotKey{recordIdx: recIdx, fileIdx: fileIdx}] = ord
		}
	}
	return plan
}

// resolveSingleDiskName tries the exact Takeout filename first, then falls back
// to replacing ? and ' with _ when Takeout sanitized the on-disk name and no
// other attachment explicitly claims that sanitized name.
func (p *conversationMediaPlan) resolveSingleDiskName(ctx context.Context, reader *exportReader, group, candidate string) (string, bool, error) {
	if !filepath.IsLocal(candidate) {
		return "", false, nil
	}
	exists, err := reader.statMedia(ctx, group, candidate)
	if err != nil {
		return "", false, err
	}
	if exists {
		return candidate, true, nil
	}
	sanitized := sanitizeTakeoutExportName(candidate)
	if sanitized != candidate && filepath.IsLocal(sanitized) && p.exportNames[sanitized] == 0 {
		exists, err = reader.statMedia(ctx, group, sanitized)
		if err != nil {
			return "", false, err
		}
		if exists {
			return sanitized, true, nil
		}
	}
	return "", false, nil
}

func (p *conversationMediaPlan) resolveDuplicateGroup(ctx context.Context, reader *exportReader, group, name string) (duplicateResolution, error) {
	if cached, ok := p.duplicateGroups[name]; ok {
		return cached, nil
	}
	count := p.exportNames[name]
	claimedConflict := false
	for k := 1; k < count; k++ {
		numbered := numberedExportName(name, k)
		sanitized := sanitizeTakeoutExportName(numbered)
		if p.exportNames[numbered] > 0 || (sanitized != numbered && p.exportNames[sanitized] > 0) {
			claimedConflict = true
			break
		}
	}
	if claimedConflict {
		res := duplicateResolution{ambiguous: true}
		p.duplicateGroups[name] = res
		return res, nil
	}

	resolved := make([]string, count)
	foundCount := 0
	for k := 0; k < count; k++ {
		disk, found, err := p.resolveSingleDiskName(ctx, reader, group, numberedExportName(name, k))
		if err != nil {
			if ctx.Err() != nil {
				return duplicateResolution{}, err
			}
			// Propagate non-path errors such as cross-part ambiguity.
			if _, ok := errors.AsType[*os.PathError](err); !ok && !errors.Is(err, fs.ErrNotExist) {
				return duplicateResolution{}, err
			}
			continue
		}
		if found {
			resolved[k] = disk
			foundCount++
		}
	}

	extraFound := false
	extraName := numberedExportName(name, count)
	extraSanitized := sanitizeTakeoutExportName(extraName)
	if p.exportNames[extraName] == 0 && (extraSanitized == extraName || p.exportNames[extraSanitized] == 0) {
		_, found, err := p.resolveSingleDiskName(ctx, reader, group, extraName)
		if err != nil {
			if ctx.Err() != nil {
				return duplicateResolution{}, err
			}
			if _, ok := errors.AsType[*os.PathError](err); !ok && !errors.Is(err, fs.ErrNotExist) {
				return duplicateResolution{}, err
			}
		}
		extraFound = found
	}

	var res duplicateResolution
	switch {
	case foundCount == count && !extraFound:
		res = duplicateResolution{resolved: resolved}
	case foundCount > 0 || extraFound:
		res = duplicateResolution{ambiguous: true}
	default:
		res = duplicateResolution{missing: true}
	}
	p.duplicateGroups[name] = res
	return res, nil
}

// repairSlot returns the export_name and optional current-export file index for
// an archived slot, or false when no match is certain. Takeout numbers colliding
// names per export, so a name archived for one message can later belong to
// another.
func repairSlot(archived, current []attachedFile, index int, exportNames map[string]int) (string, int, bool) {
	att := archived[index]
	if slices.Equal(archived, current) {
		return att.Export, index, true
	}
	if exportNames[att.Export] == 0 {
		return att.Export, -1, true
	}
	if att.Original == "" {
		return "", -1, false // Two absent names do not identify the same file.
	}
	sameOriginal := func(files []attachedFile) []int {
		var indices []int
		for i, file := range files {
			if file.Original == att.Original {
				indices = append(indices, i)
			}
		}
		return indices
	}
	match := sameOriginal(current)
	if len(match) != 1 || len(sameOriginal(archived)) != 1 {
		return "", -1, false
	}
	return current[match[0]].Export, match[0], true
}

type attachmentMetadata struct {
	Original  string `json:"original_name"`
	Export    string `json:"export_name"`
	Ambiguous bool   `json:"ambiguous,omitempty"`
}

// mediaWrites stores the files of m. When repairing an archived message, current
// and plan describe the export being read, whose names may have changed.
func mediaWrites(ctx context.Context, st *store.Store, reader *exportReader, group string, messageID int64, recordIdx int, m *message, current []attachedFile, plan *conversationMediaPlan, opts ImportOptions, summary *ImportSummary) ([]store.AttachmentWrite, error) {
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
		meta := attachmentMetadata{Original: att.Original, Export: att.Export}
		write := store.AttachmentWrite{SkipReason: attachmentpolicy.SkipSourceUnavailable, SourcePartKey: key, Filename: att.Original, Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics}
		if write.Filename == "" {
			write.Filename = filepath.Base(att.Export)
		}
		write.MIMEType = mime.TypeByExtension(strings.ToLower(filepath.Ext(write.Filename)))
		if write.MIMEType == "" {
			write.MIMEType = "application/octet-stream"
		}

		name := att.Export
		currentFileIdx := index
		matched := true
		if messageID != 0 {
			name, currentFileIdx, matched = repairSlot(m.Files, current, index, plan.exportNames)
		}
		if matched && !filepath.IsLocal(name) {
			summary.AttachmentsUnsupported++
		} else if matched && opts.AttachmentsDir != "" {
			diskName := name
			ambiguous := false
			skipOpen := false

			if plan != nil && currentFileIdx >= 0 && plan.exportNames[name] > 1 {
				dupRes, err := plan.resolveDuplicateGroup(ctx, reader, group, name)
				if err != nil {
					return nil, err
				}
				switch {
				case dupRes.ambiguous:
					ambiguous = true
					skipOpen = true
				case dupRes.missing:
					skipOpen = true
				default:
					ord, ok := plan.ordinals[slotKey{recordIdx: recordIdx, fileIdx: currentFileIdx}]
					if !ok || ord >= len(dupRes.resolved) || dupRes.resolved[ord] == "" {
						ambiguous = true
						skipOpen = true
					} else {
						diskName = dupRes.resolved[ord]
					}
				}
			} else if plan != nil {
				resolvedDisk, found, err := plan.resolveSingleDiskName(ctx, reader, group, name)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if errors.Is(err, fs.ErrInvalid) {
						summary.AttachmentsUnsupported++
					}
					if _, ok := errors.AsType[*os.PathError](err); !ok && !errors.Is(err, fs.ErrNotExist) {
						return nil, err
					}
					skipOpen = true
				} else if found {
					diskName = resolvedDisk
				} else {
					skipOpen = true
				}
			}

			if ambiguous {
				summary.AttachmentsAmbiguous++
				meta.Ambiguous = true
			}
			if !skipOpen {
				file, err := reader.openMedia(ctx, group, diskName)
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
						return nil, fmt.Errorf("googlechat: store media %q: %w", diskName, err)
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
		}
		metadata, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		write.Metadata = string(metadata)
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
