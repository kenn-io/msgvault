package googlechat

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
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

// siblingOrdinal reports whether diskName is baseName (ordinal 0) or a Takeout
// numbered sibling of baseName such as "<stem>(1)<ext>" (ordinal >= 1).
func siblingOrdinal(baseName, diskName string) (int, bool) {
	if diskName == baseName {
		return 0, true
	}
	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)
	if !strings.HasPrefix(diskName, stem+"(") || !strings.HasSuffix(diskName, ")"+ext) {
		return 0, false
	}
	inner := diskName[len(stem)+1 : len(diskName)-len(ext)-1]
	if inner == "" || inner[0] == '0' {
		return 0, false
	}
	n, err := strconv.Atoi(inner)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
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

// listRegularMediaNames lists all regular file names in the top level of group
// across all supplied parts, without failing on unused symlinks or duplicates.
func (r *exportReader) listRegularMediaNames(ctx context.Context, group string) (map[string]bool, error) {
	names := map[string]bool{}
	for _, candidate := range r.groups[group] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root, err := candidate.part.root.OpenRoot(candidate.dir)
		if err != nil {
			return nil, err
		}
		dir, err := root.Open(".")
		if err != nil {
			_ = root.Close()
			return nil, err
		}
		var readErr error
		for {
			entries, err := dir.ReadDir(256)
			for _, entry := range entries {
				if ctx.Err() != nil {
					readErr = ctx.Err()
					break
				}
				name := entry.Name()
				if name == "messages.json" || name == "group_info.json" {
					continue
				}
				info, statErr := root.Stat(name)
				if statErr == nil && info.Mode().IsRegular() {
					names[name] = true
				}
			}
			if readErr != nil || errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				readErr = err
				break
			}
		}
		closeErr := errors.Join(dir.Close(), root.Close())
		if readErr != nil {
			return nil, readErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
	}
	return names, nil
}

type slotKey struct {
	recordIdx int
	fileIdx   int
}

type slotResolution struct {
	diskName    string
	ambiguous   bool
	unsupported bool
	missing     bool
	err         error
}

type duplicateResolution struct {
	resolved  []string
	ambiguous bool
	missing   bool
}

type conversationMediaPlan struct {
	exportNames     map[string]int
	sanitizedNames  map[string]map[string]bool // sanitized name -> distinct raw export_names that map to it
	ordinals        map[slotKey]int
	duplicateGroups map[string]duplicateResolution
	diskFiles       map[string]bool
	diskFilesLoaded bool
	reservations    map[slotKey]slotResolution
	missingByMsg    map[int64]map[string]bool
}

// buildConversationMediaPlan tracks every export_name claimed in a conversation's
// messages.json (including unreadable and conflicting duplicate records), then
// pre-resolves and reserves disk paths across all active slots before any
// attachment is written so colliding or replayed slots never share a file.
func buildConversationMediaPlan(
	ctx context.Context,
	st *store.Store,
	reader *exportReader,
	group string,
	conversationID int64,
	records []jsontext.Value,
	existing map[string]store.StoredMessage,
	opts ImportOptions,
) (*conversationMediaPlan, error) {
	plan := &conversationMediaPlan{
		exportNames:     map[string]int{},
		sanitizedNames:  map[string]map[string]bool{},
		ordinals:        map[slotKey]int{},
		duplicateGroups: map[string]duplicateResolution{},
		reservations:    map[slotKey]slotResolution{},
		missingByMsg:    map[int64]map[string]bool{},
	}
	recordClaim := func(exportName string, recIdx, fileIdx int) {
		ord := plan.exportNames[exportName]
		plan.exportNames[exportName] = ord + 1
		plan.ordinals[slotKey{recordIdx: recIdx, fileIdx: fileIdx}] = ord
		sanitized := sanitizeTakeoutExportName(exportName)
		if plan.sanitizedNames[sanitized] == nil {
			plan.sanitizedNames[sanitized] = map[string]bool{}
		}
		plan.sanitizedNames[sanitized][exportName] = true
	}

	seenExact := map[string]jsontext.Value{}
	for recIdx, record := range records {
		var header struct {
			ID string `json:"message_id"`
		}
		if json.Unmarshal(record, &header) == nil && header.ID != "" {
			if prev, ok := seenExact[header.ID]; ok {
				if bytes.Equal(prev, record) {
					// Identical duplicate of the same record: do not double-count.
					continue
				}
				// Conflicting duplicate record is skipped as unsupported, but its
				// export_name claims still occupy those filenames.
			} else {
				seenExact[header.ID] = record
			}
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
			recordClaim(file.Export, recIdx, fileIdx)
		}
	}

	if opts.AttachmentsDir == "" {
		return plan, nil
	}

	diskClaims := map[string][]slotKey{}
	seenValid := map[string]jsontext.Value{}
	for recIdx, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var m message
		if err := json.Unmarshal(record, &m); err != nil || m.ID == "" {
			continue
		}
		if prev, ok := seenValid[m.ID]; ok {
			// Both identical and conflicting duplicates of an earlier record are
			// handled/skipped; only the first record owns active attachment slots.
			_ = prev
			continue
		}
		seenValid[m.ID] = record

		stored := existing[m.ID]
		if stored.ID != 0 {
			if stored.ConversationID != conversationID || len(stored.Raw) == 0 {
				continue
			}
			var archived message
			if json.Unmarshal(stored.Raw, &archived) != nil || len(archived.Files) == 0 {
				continue
			}
			missing, err := st.MissingMIMEAttachmentSlotsContext(ctx, stored.ID)
			if err != nil {
				return nil, err
			}
			plan.missingByMsg[stored.ID] = missing
			for fileIdx := range archived.Files {
				if !missing["file:"+strconv.Itoa(fileIdx)] {
					continue
				}
				name, curIdx, matched := repairSlot(archived.Files, m.Files, fileIdx, plan.exportNames)
				sk := slotKey{recordIdx: recIdx, fileIdx: fileIdx}
				if !matched {
					plan.reservations[sk] = slotResolution{missing: true}
					continue
				}
				res := plan.resolveSlotCandidate(ctx, reader, group, recIdx, curIdx, name)
				plan.reservations[sk] = res
				if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing {
					diskClaims[res.diskName] = append(diskClaims[res.diskName], sk)
				}
			}
			continue
		}

		for fileIdx, att := range m.Files {
			sk := slotKey{recordIdx: recIdx, fileIdx: fileIdx}
			res := plan.resolveSlotCandidate(ctx, reader, group, recIdx, fileIdx, att.Export)
			plan.reservations[sk] = res
			if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing {
				diskClaims[res.diskName] = append(diskClaims[res.diskName], sk)
			}
		}
	}

	// Reject any resolved on-disk path claimed by more than one active slot
	// across new messages and replay repairs.
	for _, claimants := range diskClaims {
		if len(claimants) <= 1 {
			continue
		}
		for _, sk := range claimants {
			plan.reservations[sk] = slotResolution{ambiguous: true}
		}
	}
	return plan, nil
}

func (p *conversationMediaPlan) ensureDiskFiles(ctx context.Context, reader *exportReader, group string) error {
	if p.diskFilesLoaded {
		return nil
	}
	files, err := reader.listRegularMediaNames(ctx, group)
	if err != nil {
		return err
	}
	p.diskFiles = files
	p.diskFilesLoaded = true
	return nil
}

func (p *conversationMediaPlan) resolveSlotCandidate(ctx context.Context, reader *exportReader, group string, recIdx, curFileIdx int, name string) slotResolution {
	if !filepath.IsLocal(name) {
		return slotResolution{unsupported: true}
	}
	if p.exportNames[name] > 1 {
		if curFileIdx < 0 {
			return slotResolution{ambiguous: true}
		}
		dupRes, err := p.resolveDuplicateGroup(ctx, reader, group, name)
		if err != nil {
			return slotResolution{err: err}
		}
		switch {
		case dupRes.ambiguous:
			return slotResolution{ambiguous: true}
		case dupRes.missing:
			return slotResolution{missing: true}
		default:
			ord, ok := p.ordinals[slotKey{recordIdx: recIdx, fileIdx: curFileIdx}]
			if !ok || ord >= len(dupRes.resolved) || dupRes.resolved[ord] == "" {
				return slotResolution{ambiguous: true}
			}
			return slotResolution{diskName: dupRes.resolved[ord]}
		}
	}

	disk, found, ambiguous, err := p.resolveSingleDiskName(ctx, reader, group, name)
	if err != nil {
		return slotResolution{err: err}
	}
	if ambiguous {
		return slotResolution{ambiguous: true}
	}
	if !found {
		return slotResolution{missing: true}
	}
	return slotResolution{diskName: disk}
}

// resolveSingleDiskName tries the exact Takeout filename first, then falls back
// to replacing ? and ' with _ when Takeout sanitized the on-disk name and no
// other distinct export_name maps to that sanitized name.
func (p *conversationMediaPlan) resolveSingleDiskName(ctx context.Context, reader *exportReader, group, candidate string) (string, bool, bool, error) {
	if !filepath.IsLocal(candidate) {
		return "", false, false, nil
	}
	exists, err := reader.statMedia(ctx, group, candidate)
	if err != nil {
		return "", false, false, err
	}
	if exists {
		return candidate, true, false, nil
	}
	sanitized := sanitizeTakeoutExportName(candidate)
	if sanitized != candidate && filepath.IsLocal(sanitized) {
		// If another message explicitly claims the sanitized filename, do not
		// fall back to it; treat candidate as missing so the explicit claimant
		// keeps its file.
		if p.exportNames[sanitized] > 0 {
			return "", false, false, nil
		}
		exists, err = reader.statMedia(ctx, group, sanitized)
		if err != nil {
			return "", false, false, err
		}
		if exists {
			// If multiple distinct raw export_names (such as img?1.jpg and
			// img'1.jpg) sanitize to the same on-disk file, mark ambiguous.
			if len(p.sanitizedNames[sanitized]) > 1 {
				return "", false, true, nil
			}
			return sanitized, true, false, nil
		}
	}
	return "", false, false, nil
}

func (p *conversationMediaPlan) resolveDuplicateGroup(ctx context.Context, reader *exportReader, group, name string) (duplicateResolution, error) {
	if cached, ok := p.duplicateGroups[name]; ok {
		return cached, nil
	}
	if err := p.ensureDiskFiles(ctx, reader, group); err != nil {
		return duplicateResolution{}, err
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

	// Check all numbered siblings on disk (including non-contiguous ones such
	// as (3) when only 2 references exist) so unexpected extra files flag ambiguity.
	extraFound := false
	sanitizedBase := sanitizeTakeoutExportName(name)
	for diskFile := range p.diskFiles {
		if p.exportNames[diskFile] > 0 {
			continue
		}
		ord, ok := siblingOrdinal(name, diskFile)
		if !ok && sanitizedBase != name {
			ord, ok = siblingOrdinal(sanitizedBase, diskFile)
		}
		if ok && ord >= count {
			extraFound = true
			break
		}
	}

	resolved := make([]string, count)
	foundCount := 0
	anyAmbiguous := false
	for k := 0; k < count; k++ {
		disk, found, amb, err := p.resolveSingleDiskName(ctx, reader, group, numberedExportName(name, k))
		if err != nil {
			if ctx.Err() != nil {
				return duplicateResolution{}, err
			}
			if _, ok := errors.AsType[*os.PathError](err); !ok && !errors.Is(err, fs.ErrNotExist) {
				return duplicateResolution{}, err
			}
			continue
		}
		if amb {
			anyAmbiguous = true
			continue
		}
		if found {
			resolved[k] = disk
			foundCount++
		}
	}

	var res duplicateResolution
	switch {
	case anyAmbiguous || extraFound:
		res = duplicateResolution{ambiguous: true}
	case foundCount == count:
		res = duplicateResolution{resolved: resolved}
	case foundCount > 0:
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

// mediaWrites stores the files of m using the conversation's pre-reserved disk
// paths so competing slots never share a file.
func mediaWrites(ctx context.Context, st *store.Store, reader *exportReader, group string, messageID int64, recordIdx int, m *message, current []attachedFile, plan *conversationMediaPlan, opts ImportOptions, summary *ImportSummary) ([]store.AttachmentWrite, error) {
	if len(m.Files) == 0 {
		return nil, nil
	}
	var missing map[string]bool
	if messageID != 0 {
		if plan != nil && plan.missingByMsg[messageID] != nil {
			missing = plan.missingByMsg[messageID]
		} else {
			var err error
			missing, err = st.MissingMIMEAttachmentSlotsContext(ctx, messageID)
			if err != nil {
				return nil, err
			}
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
		matched := true
		if messageID != 0 {
			name, _, matched = repairSlot(m.Files, current, index, plan.exportNames)
		}
		if matched && !filepath.IsLocal(name) {
			summary.AttachmentsUnsupported++
		} else if matched && opts.AttachmentsDir != "" {
			res := plan.reservations[slotKey{recordIdx: recordIdx, fileIdx: index}]
			if res.err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if errors.Is(res.err, fs.ErrInvalid) {
					summary.AttachmentsUnsupported++
				}
				if _, ok := errors.AsType[*os.PathError](res.err); !ok && !errors.Is(res.err, fs.ErrNotExist) {
					return nil, res.err
				}
			} else if res.unsupported {
				summary.AttachmentsUnsupported++
			} else if res.ambiguous {
				summary.AttachmentsAmbiguous++
				meta.Ambiguous = true
			} else if !res.missing && res.diskName != "" {
				file, err := reader.openMedia(ctx, group, res.diskName)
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
						return nil, fmt.Errorf("googlechat: store media %q: %w", res.diskName, err)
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
