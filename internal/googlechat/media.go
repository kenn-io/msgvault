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
	"path"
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
// numbered sibling of baseName in the same directory such as "<dir>/<stem>(1)<ext>"
// (ordinal >= 1).
func siblingOrdinal(baseName, diskName string) (int, bool) {
	baseNorm := path.Clean(filepath.ToSlash(baseName))
	diskNorm := path.Clean(filepath.ToSlash(diskName))
	if diskNorm == baseNorm {
		return 0, true
	}
	if path.Dir(baseNorm) != path.Dir(diskNorm) {
		return 0, false
	}
	baseLeaf := path.Base(baseNorm)
	diskLeaf := path.Base(diskNorm)
	ext := path.Ext(baseLeaf)
	stem := strings.TrimSuffix(baseLeaf, ext)
	if !strings.HasPrefix(diskLeaf, stem+"(") || !strings.HasSuffix(diskLeaf, ")"+ext) {
		return 0, false
	}
	inner := diskLeaf[len(stem)+1 : len(diskLeaf)-len(ext)-1]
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

type dirEntryInfo struct {
	regularCount int
	nonRegular   bool
}

// listDirEntries lists entries directly inside relDir under group across all
// supplied parts, returning slash-normalized paths relative to the group
// directory. Using directory listings rather than calling Stat on raw
// export_name strings avoids Windows invalid-filename errors on characters
// such as '?' before falling back to Takeout's sanitized '_' name.
func (r *exportReader) listDirEntries(ctx context.Context, group, relDir string) (map[string]dirEntryInfo, error) {
	entriesByPath := map[string]dirEntryInfo{}
	cleanDir := path.Clean(filepath.ToSlash(relDir))
	osDir := filepath.FromSlash(cleanDir)
	if !filepath.IsLocal(osDir) && osDir != "." {
		return entriesByPath, nil
	}
	for _, candidate := range r.groups[group] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		root, err := candidate.part.root.OpenRoot(candidate.dir)
		if err != nil {
			return nil, err
		}
		dir, err := root.Open(osDir)
		if errors.Is(err, fs.ErrNotExist) {
			_ = root.Close()
			continue
		}
		if err != nil {
			_ = root.Close()
			// A non-directory or invalid path means no regular siblings there.
			if _, ok := errors.AsType[*os.PathError](err); ok {
				continue
			}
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
				if cleanDir == "." && (name == "messages.json" || name == "group_info.json") {
					continue
				}
				rel := name
				if cleanDir != "." {
					rel = cleanDir + "/" + name
				}
				cur := entriesByPath[rel]
				info, statErr := root.Stat(filepath.FromSlash(rel))
				if statErr == nil && info.Mode().IsRegular() {
					cur.regularCount++
				} else {
					cur.nonRegular = true
				}
				entriesByPath[rel] = cur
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
	return entriesByPath, nil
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
	ordinals        map[slotKey]int
	duplicateGroups map[string]duplicateResolution
	dirFiles        map[string]map[string]dirEntryInfo
	reservations    map[slotKey]slotResolution
	missingByMsg    map[int64]map[string]bool
}

func loadArchivedStoredAttachmentOwners(
	ctx context.Context,
	st *store.Store,
	sourceID, conversationID int64,
	archivedStoredOwners map[string]map[string]bool,
) error {
	addStoredOwner := func(exportName, msgID string) {
		if exportName == "" || !filepath.IsLocal(exportName) {
			return
		}
		norm := path.Clean(filepath.ToSlash(exportName))
		if archivedStoredOwners[norm] == nil {
			archivedStoredOwners[norm] = map[string]bool{}
		}
		archivedStoredOwners[norm][msgID] = true
		if sanitized := sanitizeTakeoutExportName(exportName); sanitized != exportName && filepath.IsLocal(sanitized) {
			normSan := path.Clean(filepath.ToSlash(sanitized))
			if archivedStoredOwners[normSan] == nil {
				archivedStoredOwners[normSan] = map[string]bool{}
			}
			archivedStoredOwners[normSan][msgID] = true
		}
	}
	rows, err := st.DB().QueryContext(
		ctx,
		st.Rebind(`
			SELECT m.source_message_id, COALESCE(CAST(a.attachment_metadata AS TEXT), '')
			FROM attachments a
			JOIN messages m ON m.id = a.message_id
			WHERE m.source_id = ? AND m.conversation_id = ? AND a.storage_path != ''
		`),
		sourceID, conversationID,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var msgID, metaText string
		if err := rows.Scan(&msgID, &metaText); err != nil {
			return err
		}
		if metaText == "" {
			continue
		}
		var meta attachmentMetadata
		if json.Unmarshal([]byte(metaText), &meta) == nil {
			addStoredOwner(meta.Export, msgID)
			addStoredOwner(meta.DiskName, msgID)
		}
	}
	return rows.Err()
}

// buildConversationMediaPlan tracks every export_name claimed in a conversation's
// messages.json (including unreadable, conflicting duplicate, and already-filled
// records), then pre-resolves and reserves disk paths across all active and
// passive slots before any attachment is written so colliding or replayed slots
// never share a file.
func buildConversationMediaPlan(
	ctx context.Context,
	st *store.Store,
	reader *exportReader,
	sourceID int64,
	group string,
	conversationID int64,
	records []jsontext.Value,
	existing map[string]store.StoredMessage,
	opts ImportOptions,
) (*conversationMediaPlan, error) {
	plan := &conversationMediaPlan{
		exportNames:     map[string]int{},
		ordinals:        map[slotKey]int{},
		duplicateGroups: map[string]duplicateResolution{},
		dirFiles:        map[string]map[string]dirEntryInfo{},
		reservations:    map[slotKey]slotResolution{},
		missingByMsg:    map[int64]map[string]bool{},
	}
	recordClaim := func(exportName string, recIdx, fileIdx int) {
		ord := plan.exportNames[exportName]
		plan.exportNames[exportName] = ord + 1
		plan.ordinals[slotKey{recordIdx: recIdx, fileIdx: fileIdx}] = ord
	}

	type rawSlotClaim struct {
		recIdx  int
		fileIdx int
		export  string
	}
	var allRawClaims []rawSlotClaim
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
			allRawClaims = append(allRawClaims, rawSlotClaim{recIdx: recIdx, fileIdx: fileIdx, export: file.Export})
		}
	}

	if opts.AttachmentsDir == "" {
		return plan, nil
	}

	// Track filenames already archived (stored on disk) for messages in this
	// conversation so a later or partial export can never assign another
	// message's archived filename to a new or missing slot.
	archivedStoredOwners := map[string]map[string]bool{}
	if conversationID != 0 {
		if err := loadArchivedStoredAttachmentOwners(ctx, st, sourceID, conversationID, archivedStoredOwners); err != nil {
			return nil, err
		}
	}

	// Track which (recordIdx, currentFileIdx) entries belong to active slots
	// vs passive slots (already-filled, conflicting duplicate, unreadable, or
	// cross-conversation records). Passive slots still occupy their disk path so
	// an active missing slot cannot steal a file belonging to them.
	activeCurrentSlots := map[slotKey]bool{}
	diskActiveClaimants := map[string][]slotKey{}
	diskPassiveCount := map[string]int{}
	archivedForOtherMsg := func(diskName, msgID string) bool {
		owners := archivedStoredOwners[path.Clean(filepath.ToSlash(diskName))]
		for ownerID := range owners {
			if ownerID != msgID {
				return true
			}
		}
		return false
	}

	seenValid := map[string]jsontext.Value{}
	for recIdx, record := range records {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var m message
		if err := json.Unmarshal(record, &m); err != nil || m.ID == "" {
			continue
		}
		if _, ok := seenValid[m.ID]; ok {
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
				if curIdx >= 0 {
					activeCurrentSlots[slotKey{recordIdx: recIdx, fileIdx: curIdx}] = true
				}
				res := plan.resolveSlotCandidate(ctx, reader, group, recIdx, curIdx, name)
				if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing && archivedForOtherMsg(res.diskName, m.ID) {
					res = slotResolution{ambiguous: true}
				}
				plan.reservations[sk] = res
				if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing {
					norm := path.Clean(filepath.ToSlash(res.diskName))
					diskActiveClaimants[norm] = append(diskActiveClaimants[norm], sk)
				}
			}
			continue
		}

		for fileIdx, att := range m.Files {
			sk := slotKey{recordIdx: recIdx, fileIdx: fileIdx}
			activeCurrentSlots[sk] = true
			res := plan.resolveSlotCandidate(ctx, reader, group, recIdx, fileIdx, att.Export)
			if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing && archivedForOtherMsg(res.diskName, m.ID) {
				res = slotResolution{ambiguous: true}
			}
			plan.reservations[sk] = res
			if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing {
				norm := path.Clean(filepath.ToSlash(res.diskName))
				diskActiveClaimants[norm] = append(diskActiveClaimants[norm], sk)
			}
		}
	}

	// Reserve disk paths occupied by passive slots (already-filled attachments,
	// conflicting duplicate records, unreadable records, cross-conversation rows).
	for _, claim := range allRawClaims {
		sk := slotKey{recordIdx: claim.recIdx, fileIdx: claim.fileIdx}
		if activeCurrentSlots[sk] {
			continue
		}
		if !filepath.IsLocal(claim.export) {
			continue
		}
		res := plan.resolveSlotCandidate(ctx, reader, group, claim.recIdx, claim.fileIdx, claim.export)
		if res.diskName != "" && res.err == nil && !res.ambiguous && !res.unsupported && !res.missing {
			norm := path.Clean(filepath.ToSlash(res.diskName))
			diskPassiveCount[norm]++
		}
		// Also reserve the sanitized disk name directly when this passive claim
		// would sanitize to an existing file (even if another distinct name also
		// maps to it so resolveSlotCandidate returned ambiguous).
		if res.ambiguous {
			sanitized := sanitizeTakeoutExportName(claim.export)
			if sanitized != claim.export && filepath.IsLocal(sanitized) {
				if entries, err := plan.dirFilesFor(ctx, reader, group, sanitized); err == nil {
					norm := path.Clean(filepath.ToSlash(sanitized))
					if info, ok := entries[norm]; ok && info.regularCount > 0 {
						diskPassiveCount[norm]++
					}
				}
			}
		}
	}

	// Reject any resolved on-disk path claimed by more than one slot (whether
	// two active slots, or an active slot colliding with a passive slot).
	for diskPath, claimants := range diskActiveClaimants {
		if len(claimants)+diskPassiveCount[diskPath] <= 1 {
			continue
		}
		for _, sk := range claimants {
			plan.reservations[sk] = slotResolution{ambiguous: true}
		}
	}
	return plan, nil
}

func (p *conversationMediaPlan) dirFilesFor(ctx context.Context, reader *exportReader, group, name string) (map[string]dirEntryInfo, error) {
	relDir := path.Dir(path.Clean(filepath.ToSlash(name)))
	if cached, ok := p.dirFiles[relDir]; ok {
		return cached, nil
	}
	files, err := reader.listDirEntries(ctx, group, relDir)
	if err != nil {
		return nil, err
	}
	p.dirFiles[relDir] = files
	return files, nil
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

	disk, found, ambiguous, unsupported, err := p.resolveSingleDiskName(ctx, reader, group, name)
	if err != nil {
		return slotResolution{err: err}
	}
	if unsupported {
		return slotResolution{unsupported: true}
	}
	if ambiguous {
		return slotResolution{ambiguous: true}
	}
	if !found {
		return slotResolution{missing: true}
	}
	return slotResolution{diskName: disk}
}

func (p *conversationMediaPlan) hasUnclaimedNumberedSibling(ctx context.Context, reader *exportReader, group, base string) (bool, error) {
	entries, err := p.dirFilesFor(ctx, reader, group, base)
	if err != nil {
		return false, err
	}
	normBase := path.Clean(filepath.ToSlash(base))
	for diskFile, info := range entries {
		if info.regularCount == 0 || diskFile == normBase {
			continue
		}
		if p.exportNames[diskFile] > 0 {
			continue
		}
		if ord, ok := siblingOrdinal(base, diskFile); ok && ord > 0 {
			return true, nil
		}
	}
	return false, nil
}

// resolveSingleDiskName checks the directory listing for the exact Takeout
// filename. When '?' or '\” was sanitized to '_' on disk and the exact name is
// absent, it reports the file as ambiguous instead of guessing which message
// owns the sanitized disk file. Checking directory entries avoids calling Stat
// on invalid Windows filenames such as '?'.
func (p *conversationMediaPlan) resolveSingleDiskName(ctx context.Context, reader *exportReader, group, candidate string) (disk string, found, ambiguous, unsupported bool, err error) {
	if !filepath.IsLocal(candidate) {
		return "", false, false, true, nil
	}
	check := func(name string) (ok, nonRegular bool, checkErr error) {
		entries, listErr := p.dirFilesFor(ctx, reader, group, name)
		if listErr != nil {
			return false, false, listErr
		}
		norm := path.Clean(filepath.ToSlash(name))
		entry, present := entries[norm]
		if !present {
			return false, false, nil
		}
		if entry.nonRegular {
			return false, true, nil
		}
		if entry.regularCount > 1 {
			return false, false, fmt.Errorf("googlechat: ambiguous media %q in %s across supplied parts", name, group)
		}
		return entry.regularCount == 1, false, nil
	}

	exists, nonReg, err := check(candidate)
	if err != nil {
		return "", false, false, false, err
	}
	if nonReg {
		return "", false, false, true, nil
	}
	if exists {
		return candidate, true, false, false, nil
	}
	sanitized := sanitizeTakeoutExportName(candidate)
	if sanitized != candidate && filepath.IsLocal(sanitized) {
		// If another message explicitly claims the sanitized filename, treat
		// candidate as missing so the explicit claimant keeps its file.
		if p.exportNames[sanitized] > 0 {
			return "", false, false, false, nil
		}
		exists, nonReg, err = check(sanitized)
		if err != nil {
			return "", false, false, false, err
		}
		if nonReg {
			return "", false, false, true, nil
		}
		if exists {
			return "", false, true, false, nil
		}
		hasSibling, err := p.hasUnclaimedNumberedSibling(ctx, reader, group, sanitized)
		if err != nil {
			return "", false, false, false, err
		}
		if hasSibling {
			return "", false, true, false, nil
		}
	}
	return "", false, false, false, nil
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

	// Inventory all regular files in name's directory (and sanitized directory
	// if distinct) so nested numbered siblings like sub/file(3).jpg and extra
	// exact+sanitized siblings sharing an ordinal are all counted.
	dirFiles, err := p.dirFilesFor(ctx, reader, group, name)
	if err != nil {
		return duplicateResolution{}, err
	}
	sanitizedBase := sanitizeTakeoutExportName(name)
	allDirFiles := map[string]bool{}
	for f, info := range dirFiles {
		if info.regularCount > 0 {
			allDirFiles[f] = true
		}
	}
	if sanitizedBase != name && path.Dir(path.Clean(filepath.ToSlash(sanitizedBase))) != path.Dir(path.Clean(filepath.ToSlash(name))) {
		sanFiles, err := p.dirFilesFor(ctx, reader, group, sanitizedBase)
		if err != nil {
			return duplicateResolution{}, err
		}
		for f, info := range sanFiles {
			if info.regularCount > 0 {
				allDirFiles[f] = true
			}
		}
	}

	normName := path.Clean(filepath.ToSlash(name))
	extraFound := false
	matchingDiskFiles := 0
	for diskFile := range allDirFiles {
		// Ignore files explicitly claimed by a DIFFERENT export_name.
		if diskFile != normName && p.exportNames[diskFile] > 0 {
			continue
		}
		ord, ok := siblingOrdinal(name, diskFile)
		if !ok && sanitizedBase != name {
			ord, ok = siblingOrdinal(sanitizedBase, diskFile)
		}
		if !ok {
			continue
		}
		matchingDiskFiles++
		if ord >= count {
			extraFound = true
		}
	}

	resolved := make([]string, count)
	foundCount := 0
	anyAmbiguous := false
	for k := range count {
		disk, found, amb, unsup, err := p.resolveSingleDiskName(ctx, reader, group, numberedExportName(name, k))
		if err != nil {
			if ctx.Err() != nil {
				return duplicateResolution{}, err
			}
			if _, ok := errors.AsType[*os.PathError](err); !ok && !errors.Is(err, fs.ErrNotExist) {
				return duplicateResolution{}, err
			}
			continue
		}
		if unsup {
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
	case anyAmbiguous || extraFound || (matchingDiskFiles > count):
		res = duplicateResolution{ambiguous: true}
	case foundCount == count && matchingDiskFiles == count:
		res = duplicateResolution{resolved: resolved}
	case foundCount > 0 || matchingDiskFiles > 0:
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
	DiskName  string `json:"disk_name,omitempty"`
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
						} else if err == nil && res.diskName != att.Export {
							meta.DiskName = res.diskName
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
