package notionmeetings

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/meetingidentity"
	"go.kenn.io/msgvault/internal/store"
)

const (
	syncStateVersion           = 2
	transcriptRetryCadence     = 6 * time.Hour
	transcriptRetryWindow      = 7 * 24 * time.Hour
	unknownTranscriptRetrySpan = 48 * time.Hour
)

// Source is the read-only Notion surface required by a sync run.
type Source interface {
	hydrationSource
	QueryMeetingNotes(ctx context.Context, limit int) (*QueryResult, error)
}

type Importer struct {
	users  UserSource
	store  *store.Store
	client Source
	now    func() time.Time
	// location is the time zone for the date in an untitled meeting's name.
	location *time.Location
}

func NewImporter(st *store.Store, client Source) *Importer {
	return &Importer{store: st, client: client, now: time.Now, location: time.Local}
}

// WithLocation sets the time zone for the date in an untitled meeting's name.
// The default is the computer's.
func (imp *Importer) WithLocation(loc *time.Location) *Importer {
	imp.location = loc
	return imp
}

// WithUserSource resolves attendees with a separate workspace users token.
func (imp *Importer) WithUserSource(users UserSource) *Importer {
	imp.users = users
	return imp
}

type ImportOptions struct {
	Identifier   string
	AccountEmail string
	Full         bool
	Limit        int
	CreatedAfter time.Time
	Progress     func(string)
}

type ImportSummary struct {
	SourceID           int64
	MeetingsProcessed  int64
	MeetingsAdded      int64
	MeetingsUpdated    int64
	MaintenanceRetries int64
	Errors             int64
	PartialCoverage    bool
	Duration           time.Duration
}

type knownMeeting struct {
	LastEditedTime  string `json:"last_edited_time"`
	SnapshotSHA256  string `json:"snapshot_sha256,omitempty"`
	SnapshotVersion int    `json:"snapshot_version"`
}

type pendingTranscript struct {
	BlockID       string `json:"block_id"`
	NextAttemptAt string `json:"next_attempt_at"`
	RetryUntil    string `json:"retry_until"`
	Incomplete    bool   `json:"incomplete,omitempty"`
}

type Coverage struct {
	HasMore    bool   `json:"has_more"`
	Returned   int    `json:"returned"`
	OldestEdit string `json:"oldest_edit,omitempty"`
	NewestEdit string `json:"newest_edit,omitempty"`
	Limited    bool   `json:"limited,omitzero"`
}

type syncState struct {
	Version              int                     `json:"version"`
	LastQueryAt          string                  `json:"last_query_at"`
	Known                map[string]knownMeeting `json:"known"`
	Pending              []pendingTranscript     `json:"pending,omitempty"`
	TranscriptRetryUntil map[string]string       `json:"transcript_retry_until,omitempty"`
	Coverage             Coverage                `json:"coverage"`
	Rescan               bool                    `json:"rescan,omitempty"`
}

func (s syncState) marshal() (string, error) {
	sort.Slice(s.Pending, func(i, j int) bool { return s.Pending[i].BlockID < s.Pending[j].BlockID })
	encoded, err := json.Marshal(s, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("marshal Notion sync cursor: %w", err)
	}
	return string(encoded), nil
}

func (s syncState) validate() error {
	if s.Version != syncStateVersion {
		return fmt.Errorf("unsupported Notion sync cursor version %d", s.Version)
	}
	seen := make(map[string]struct{}, len(s.Pending))
	for index, pending := range s.Pending {
		if strings.TrimSpace(pending.BlockID) == "" {
			return fmt.Errorf("pending[%d] has a blank block_id", index)
		}
		if _, duplicate := seen[pending.BlockID]; duplicate {
			return fmt.Errorf("pending contains duplicate block_id %q", pending.BlockID)
		}
		seen[pending.BlockID] = struct{}{}
		if _, err := time.Parse(time.RFC3339, pending.NextAttemptAt); err != nil {
			return fmt.Errorf("pending %q has invalid next_attempt_at: %w", pending.BlockID, err)
		}
		if _, err := time.Parse(time.RFC3339, pending.RetryUntil); err != nil {
			return fmt.Errorf("pending %q has invalid retry_until: %w", pending.BlockID, err)
		}
	}
	deadlineIDs := make([]string, 0, len(s.TranscriptRetryUntil))
	for id := range s.TranscriptRetryUntil {
		deadlineIDs = append(deadlineIDs, id)
	}
	sort.Strings(deadlineIDs)
	for _, id := range deadlineIDs {
		if strings.TrimSpace(id) == "" {
			return errors.New("transcript retry deadline has a blank block ID")
		}
		if _, err := time.Parse(time.RFC3339, s.TranscriptRetryUntil[id]); err != nil {
			return fmt.Errorf("transcript retry deadline %q is invalid: %w", id, err)
		}
	}
	return nil
}

func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, retErr error) {
	if imp == nil || imp.store == nil || imp.client == nil {
		return nil, errors.New("notion meeting importer is unavailable")
	}
	started := imp.now().UTC()
	source, err := imp.store.GetSourceByTypeAndIdentifier(ctx, SourceType, strings.TrimSpace(opts.Identifier))
	if err != nil {
		return nil, err
	}
	sum = &ImportSummary{SourceID: source.ID}
	if strings.TrimSpace(opts.AccountEmail) != "" {
		if err := imp.store.AddAccountIdentityContext(ctx, source.ID, opts.AccountEmail, "account-email"); err != nil {
			return sum, fmt.Errorf("confirm Notion account identity: %w", err)
		}
	}

	state := syncState{Version: syncStateVersion, Known: map[string]knownMeeting{}}
	rescan := false
	previous, err := imp.store.GetLastSuccessfulSyncContext(ctx, source.ID)
	if err == nil && previous.CursorAfter.Valid && previous.CursorAfter.String != "" {
		if err := json.Unmarshal([]byte(previous.CursorAfter.String), &state); err != nil {
			return sum, fmt.Errorf("decode previous Notion sync cursor: %w", err)
		}
		if state.Version == 1 {
			state.Pending = nil
			state.TranscriptRetryUntil = nil
			rescan = true
		} else if err := state.validate(); err != nil {
			return sum, fmt.Errorf("validate previous Notion sync cursor: %w", err)
		}
	} else if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return sum, fmt.Errorf("load previous Notion sync cursor: %w", err)
	}
	state.Version = syncStateVersion
	if state.Known == nil {
		state.Known = map[string]knownMeeting{}
	}
	if state.TranscriptRetryUntil == nil {
		state.TranscriptRetryUntil = map[string]string{}
	}
	checkpointPage, checkpointRescan, err := imp.loadPendingState(ctx, source.ID, &state)
	if err != nil {
		return sum, err
	}
	rescan = rescan || checkpointRescan
	if rescan {
		opts = rescanOptions(opts)
	}

	syncID, err := imp.store.StartSync(source.ID, SourceType)
	if err != nil {
		return sum, err
	}
	scopedStore := imp.store.ScopedToSync(source.ID, syncID)
	defer func() {
		if retErr != nil {
			_ = scopedStore.FailSyncWithCheckpoint(syncID, retErr.Error(), sum.checkpoint(checkpointPage))
		}
	}()

	result, err := imp.client.QueryMeetingNotes(ctx, maxQueryResults)
	if err != nil {
		sum.Errors++
		return sum, fmt.Errorf("query Notion meeting notes: %w", err)
	}
	if result == nil {
		sum.Errors++
		return sum, errors.New("query Notion meeting notes returned no response")
	}

	progress := opts.Progress
	if progress == nil {
		progress = func(string) {}
	}
	next := syncState{
		Version:              syncStateVersion,
		LastQueryAt:          imp.now().UTC().Format(time.RFC3339),
		Known:                map[string]knownMeeting{},
		TranscriptRetryUntil: make(map[string]string, len(state.TranscriptRetryUntil)),
		Coverage:             coverageFor(result, opts.Limit > 0),
	}
	maps.Copy(next.TranscriptRetryUntil, state.TranscriptRetryUntil)
	sum.PartialCoverage = result.HasMore
	if result.HasMore {
		progress(fmt.Sprintf("Notion discovery is partial: %d meetings returned and more are unavailable through pagination", len(result.Results)))
	}

	pendingByID := make(map[string]pendingTranscript, len(state.Pending))
	for _, pending := range state.Pending {
		next.TranscriptRetryUntil[pending.BlockID] = pending.RetryUntil
		pendingByID[pending.BlockID] = pending
		if known, ok := state.Known[pending.BlockID]; ok {
			next.Known[pending.BlockID] = known
		}
	}

	visible := make(map[string]MeetingNote, len(result.Results))
	work := make(map[string]MeetingNote)
	workOrder := make([]string, 0, len(result.Results)+len(state.Pending))
	due := make(map[string]bool)
	seen := make(map[string]struct{}, len(result.Results))
	for _, meeting := range result.Results {
		id := strings.TrimSpace(meeting.ID)
		if id == "" {
			sum.Errors++
			return sum, errors.New("notion discovery returned a meeting without an ID")
		}
		if _, duplicate := seen[id]; duplicate {
			sum.Errors++
			return sum, fmt.Errorf("notion discovery returned duplicate meeting ID %q", id)
		}
		seen[id] = struct{}{}
		visible[id] = meeting
		if known, ok := state.Known[id]; ok {
			next.Known[id] = known
		}
	}
	now := imp.now().UTC()
	var hardErrors []error
	for id, pending := range pendingByID {
		if pendingExpired(pending, now) && !pending.Incomplete {
			delete(pendingByID, id)
			continue
		}
		if !pendingDue(pending, now) {
			continue
		}
		due[id] = true
		if meeting, ok := visible[id]; ok {
			work[id] = meeting
			workOrder = append(workOrder, id)
			continue
		}
		meeting, loadErr := imp.retrieveMeeting(ctx, id)
		if loadErr != nil {
			sum.Errors++
			if ctx.Err() != nil || errors.Is(loadErr, ErrUnauthorized) {
				return sum, fmt.Errorf("load pending Notion meeting %s: %w", id, loadErr)
			}
			// Any other failure concerns this meeting only.
			if errors.Is(loadErr, ErrProvider) || !transcriptTemporarilyUnavailable(loadErr) {
				hardErrors = append(hardErrors, fmt.Errorf("load pending Notion meeting %s: %w", id, loadErr))
			}
			pending.NextAttemptAt = now.Add(transcriptRetryCadence).Format(time.RFC3339)
			pendingByID[id] = pending
			next.TranscriptRetryUntil[id] = pending.RetryUntil
			progress("pending Notion meeting " + id + ": load failed; retry deferred")
			continue
		}
		work[id] = meeting
		workOrder = append(workOrder, id)
	}
	sum.MaintenanceRetries = int64(len(due))
	remaining := max(opts.Limit, 0)
	for _, meeting := range result.Results {
		id := meeting.ID
		if due[id] {
			continue
		}
		if !opts.CreatedAfter.IsZero() && candidateTime(meeting).Before(opts.CreatedAfter) {
			continue
		}
		if opts.Limit > 0 && remaining == 0 {
			continue
		}
		if opts.Limit > 0 {
			remaining--
		}
		work[id] = meeting
		workOrder = append(workOrder, id)
	}
	hydrator := NewHydrator(imp.client).WithUserSource(imp.users)
	archiver := meetingarchive.New(scopedStore)
	for _, id := range workOrder {
		if err := ctx.Err(); err != nil {
			hardErrors = append(hardErrors, err)
			break
		}
		meeting := work[id]
		sum.MeetingsProcessed++
		hydrated, hydrateErr := hydrator.Hydrate(ctx, meeting)
		queueIncomplete := func() {
			if hydrated != nil && len(hydrated.Incomplete) > 0 {
				previous, exists := pendingByID[id]
				if retained := next.TranscriptRetryUntil[id]; retained != "" {
					previous.RetryUntil = retained
					exists = true
				}
				pending, keep := schedulePending(hydrated, now, previous, exists, true)
				if keep {
					pendingByID[id] = pending
					next.TranscriptRetryUntil[id] = pending.RetryUntil
				}
			}
		}
		if hydrateErr != nil {
			queueIncomplete()
			sum.Errors++
			hardErrors = append(hardErrors, fmt.Errorf("meeting %s: %w", id, hydrateErr))
			progress(fmt.Sprintf("meeting %s: hydration failed", id))
			continue
		}
		archived, recoverErr := imp.archivedState(ctx, source.ID, id)
		if recoverErr != nil {
			if _, newer := errors.AsType[*NewerEvidenceError](recoverErr); newer {
				for _, pending := range state.Pending {
					if pending.BlockID == id && !pendingExpired(pending, now) {
						pendingByID[id] = pending
						break
					}
				}
			} else {
				queueIncomplete()
			}
			sum.Errors++
			hardErrors = append(hardErrors, fmt.Errorf("meeting %s: recover archived evidence: %w", id, recoverErr))
			continue
		}
		if cannotPreserveIncomplete(archived, hydrated) {
			queueIncomplete()
			sum.Errors++
			hardErrors = append(hardErrors, fmt.Errorf("meeting %s: cannot preserve incomplete sections without archived evidence", id))
			continue
		}
		previousPending, hasPrevious := pendingByID[id]
		if retained := next.TranscriptRetryUntil[id]; retained != "" {
			previousPending.RetryUntil = retained
			hasPrevious = true
		}
		providerTranscriptMissing := strings.TrimSpace(hydrated.Transcript) == ""
		if providerTranscriptMissing && strings.TrimSpace(meeting.MeetingNotes.Children.TranscriptBlockID) == "" &&
			(strings.TrimSpace(archived.Evidence.Canonical.Transcript) != "" || transcriptFromArchivedBody(archived.Body) != "") &&
			!slices.Contains(hydrated.Incomplete, sectionTranscript) {
			hydrated.markIncomplete(sectionTranscript, "provider omitted the transcript")
		}
		if previous, exists := pendingByID[id]; exists && !providerTranscriptMissing {
			pending, _ := schedulePending(hydrated, now, previous, true, true)
			pendingByID[id] = pending
			next.TranscriptRetryUntil[id] = pending.RetryUntil
		}
		terminal := terminalStatus(meeting.MeetingNotes.Status)
		if len(hydrated.Incomplete) > 0 {
			sum.PartialCoverage = true
		}
		var pending pendingTranscript
		keep := false
		if len(hydrated.Incomplete) > 0 || (providerTranscriptMissing && !terminal) {
			pending, keep = schedulePending(hydrated, now, previousPending, hasPrevious, len(hydrated.Incomplete) > 0)
			// Keep incomplete retries alive until recovered content and links are saved.
			if keep && (!previousPending.Incomplete || pending.Incomplete) {
				pendingByID[id] = pending
				next.TranscriptRetryUntil[id] = pending.RetryUntil
			}
		}
		finishPending := func() {
			if keep {
				pendingByID[id] = pending
				next.TranscriptRetryUntil[id] = pending.RetryUntil
				return
			}
			delete(pendingByID, id)
			if len(hydrated.Incomplete) == 0 && (!providerTranscriptMissing || terminal) {
				delete(next.TranscriptRetryUntil, id)
			}
		}
		hydrated.keptRawTrees = map[string]jsontext.Value{}
		var oldDiscovery MeetingNote
		if archived.HasEvidence {
			_ = json.Unmarshal(archived.Evidence.Discovery, &oldDiscovery)
		}
		sections := []struct {
			name    string
			text    *string
			oldText string
		}{
			{"summary", &hydrated.Summary, archived.Evidence.Canonical.Summary},
			{"notes", &hydrated.Notes, archived.Evidence.Canonical.Notes},
			{sectionTranscript, &hydrated.Transcript, archived.Evidence.Canonical.Transcript},
		}
		for _, section := range sections {
			if !slices.Contains(hydrated.Incomplete, section.name) {
				continue
			}
			oldText := section.oldText
			if section.name == sectionTranscript && strings.TrimSpace(oldText) == "" {
				oldText = transcriptFromArchivedBody(archived.Body)
			}
			if oldText == "" && len(archived.RawTrees[section.name]) == 0 {
				continue
			}
			*section.text = oldText
			if section.name == sectionTranscript {
				providerTranscriptMissing = true
				hydrated.PageMarkdown = nil
				hydrated.MarkdownTranscriptFallback = false
			}
			if archived.HasEvidence {
				if rawTree := archived.RawTrees[section.name]; len(rawTree) > 0 {
					hydrated.keptRawTrees[section.name] = append(jsontext.Value(nil), rawTree...)
					oldChildren := oldDiscovery.MeetingNotes.Children
					switch section.name {
					case "summary":
						hydrated.Discovery.MeetingNotes.Children.SummaryBlockID = oldChildren.SummaryBlockID
					case "notes":
						hydrated.Discovery.MeetingNotes.Children.NotesBlockID = oldChildren.NotesBlockID
					case sectionTranscript:
						hydrated.Discovery.MeetingNotes.Children.TranscriptBlockID = oldChildren.TranscriptBlockID
					}
				}
				markdownPresent := len(archived.Evidence.PageMarkdown) > 0 && string(archived.Evidence.PageMarkdown) != "null"
				if section.name == sectionTranscript && markdownPresent {
					hydrated.keptMarkdown = append(jsontext.Value(nil), archived.Evidence.PageMarkdown...)
				}
				if section.name == sectionTranscript && archived.MarkdownFallback {
					hydrated.MarkdownTranscriptFallback = true
				}
			}
			hydrated.Warnings = append(hydrated.Warnings, "provider temporarily omitted the "+section.name+"; preserved the archived "+section.name)
		}
		if len(hydrated.keptRawTrees) > 0 {
			var discovery map[string]jsontext.Value
			var notes map[string]jsontext.Value
			var children map[string]jsontext.Value
			if json.Unmarshal(hydrated.Discovery.Raw, &discovery) == nil && json.Unmarshal(discovery["meeting_notes"], &notes) == nil && json.Unmarshal(notes["children"], &children) == nil {
				for name := range hydrated.keptRawTrees {
					var id string
					switch name {
					case "summary":
						id = hydrated.Discovery.MeetingNotes.Children.SummaryBlockID
					case "notes":
						id = hydrated.Discovery.MeetingNotes.Children.NotesBlockID
					case sectionTranscript:
						id = hydrated.Discovery.MeetingNotes.Children.TranscriptBlockID
					}
					children[name+"_block_id"], _ = json.Marshal(id)
				}
				notes["children"], _ = json.Marshal(children, json.Deterministic(true))
				discovery["meeting_notes"], _ = json.Marshal(notes, json.Deterministic(true))
				hydrated.Discovery.Raw, _ = json.Marshal(discovery, json.Deterministic(true))
			}
		}
		if hydrated.AttendeeResolutionDegraded {
			preserveArchivedAttendees(hydrated, archived.ResolvedUsers)
			if archived.MessageID != 0 {
				recipients, recipientErr := imp.store.GetMessageRecipientsContext(ctx, archived.MessageID, "to")
				if recipientErr != nil {
					sum.Errors++
					hardErrors = append(hardErrors, fmt.Errorf("meeting %s: recover archived attendees: %w", id, recipientErr))
					continue
				}
				preserveArchivedAttendeeRelationships(hydrated, recipients, archived.ResolvedUsers)
			}
		}

		snapshot, snapshotErr := hydrated.ArchiveSnapshot(source.ID, opts.Identifier, opts.AccountEmail, imp.location)
		if snapshotErr != nil {
			sum.Errors++
			hardErrors = append(hardErrors, fmt.Errorf("meeting %s: build archive snapshot: %w", id, snapshotErr))
			continue
		}
		if len(snapshot.Raw) > meetingcontent.MaxRawBytes {
			sum.PartialCoverage = true
			progress("meeting " + id + ": evidence exceeds reader limit; skipped")
			continue
		}
		checksum := checksumBytes(snapshot.Raw)
		known, exists := state.Known[id]
		if archived.HasEvidence && exists && !opts.Full && known.SnapshotVersion == notionSnapshotVersion &&
			known.SnapshotSHA256 == checksum {
			// The archived meeting is current, but attendee linking may not
			// have finished before an earlier run stopped.
			if _, linkErr := archiver.LinkIdentities(ctx, source.ID, snapshot.Attendees); linkErr != nil {
				sum.Errors++
				hardErrors = append(hardErrors, fmt.Errorf("meeting %s: link attendee identities: %w", id, linkErr))
				continue
			}
			next.Known[id] = knownMeeting{
				LastEditedTime:  meeting.LastEditedTime,
				SnapshotSHA256:  checksum,
				SnapshotVersion: notionSnapshotVersion,
			}
			finishPending()
			progress("verified Notion meeting " + id)
			continue
		}
		archiveResult, archiveErr := archiver.Upsert(ctx, snapshot, meetingarchive.UpsertOptions{
			Force: opts.Full,
		})
		if archiveResult.Created {
			sum.MeetingsAdded++
		} else if archiveResult.Changed {
			sum.MeetingsUpdated++
		}
		if archiveErr != nil {
			sum.Errors++
			hardErrors = append(hardErrors, fmt.Errorf("meeting %s: archive: %w", id, archiveErr))
			continue
		}
		next.Known[id] = knownMeeting{
			LastEditedTime:  meeting.LastEditedTime,
			SnapshotSHA256:  checksum,
			SnapshotVersion: notionSnapshotVersion,
		}
		finishPending()
		progress("imported Notion meeting " + id)
	}

	for id, pending := range pendingByID {
		if pending.Incomplete {
			sum.PartialCoverage = true
		}
		next.Pending = append(next.Pending, pending)
		if known, ok := state.Known[id]; ok {
			if _, exists := next.Known[id]; !exists {
				next.Known[id] = known
			}
		}
	}
	if len(hardErrors) > 0 {
		state.Rescan = rescan
		state.Pending = next.Pending
		state.TranscriptRetryUntil = next.TranscriptRetryUntil
		checkpointPage, err = state.marshal()
		if err != nil {
			return sum, errors.Join(errors.Join(hardErrors...), err)
		}
		if err := scopedStore.UpdateSyncCheckpoint(syncID, sum.checkpoint(checkpointPage)); err != nil {
			return sum, errors.Join(errors.Join(hardErrors...), err)
		}
		return sum, errors.Join(hardErrors...)
	}
	for id := range next.Known {
		if _, inWindow := visible[id]; inWindow {
			continue
		}
		if _, pending := pendingByID[id]; !pending {
			delete(next.Known, id)
		}
	}
	cursor, err := next.marshal()
	if err != nil {
		return sum, err
	}
	checkpointPage = cursor
	if err := scopedStore.UpdateSyncCheckpoint(syncID, sum.checkpoint(checkpointPage)); err != nil {
		return sum, err
	}
	if err := scopedStore.CompleteSync(syncID, cursor); err != nil {
		return sum, err
	}
	sum.Duration = imp.now().UTC().Sub(started)
	return sum, nil
}

func (s *ImportSummary) checkpoint(pageToken string) *store.Checkpoint {
	return &store.Checkpoint{
		PageToken:         pageToken,
		MessagesProcessed: s.MeetingsProcessed,
		MessagesAdded:     s.MeetingsAdded,
		MessagesUpdated:   s.MeetingsUpdated,
		ErrorsCount:       s.Errors,
	}
}

// cannotPreserveIncomplete reports whether an incomplete summary or notes
// section would overwrite an archived meeting that has no evidence to keep.
func cannotPreserveIncomplete(archived archivedMeetingState, hydrated *HydratedMeeting) bool {
	return archived.MessageID != 0 && !archived.HasEvidence &&
		(slices.Contains(hydrated.Incomplete, "summary") || slices.Contains(hydrated.Incomplete, "notes"))
}

// rescanOptions widens opts to the full visible window and reports through
// opts.Progress each filter it overrides.
func rescanOptions(opts ImportOptions) ImportOptions {
	notice := func(flag string) {
		if opts.Progress != nil {
			opts.Progress("Notion rescan is incomplete; ignoring " + flag + " to cover every visible meeting")
		}
	}
	if opts.Limit > 0 {
		notice("--limit")
	}
	if !opts.CreatedAfter.IsZero() {
		notice("--after")
	}
	opts.Full = true
	opts.Limit = 0
	opts.CreatedAfter = time.Time{}
	return opts
}

// loadPendingState restores retry state from the latest checkpointed sync and
// returns that checkpoint's cursor so a failed run can carry it forward.
func (imp *Importer) loadPendingState(ctx context.Context, sourceID int64, state *syncState) (string, bool, error) {
	previous, err := imp.store.GetLatestCheckpointedSyncByType(ctx, sourceID, SourceType)
	if errors.Is(err, store.ErrSyncRunNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	page := previous.CursorBefore.String
	var pending syncState
	if err := json.Unmarshal([]byte(page), &pending); err != nil {
		return "", false, fmt.Errorf("decode pending Notion sync state: %w", err)
	}
	if pending.Version == 1 {
		state.Pending = nil
		state.TranscriptRetryUntil = nil
		return page, true, nil
	}
	if err := pending.validate(); err != nil {
		return "", false, fmt.Errorf("validate pending Notion sync state: %w", err)
	}
	state.Pending = pending.Pending
	state.TranscriptRetryUntil = pending.TranscriptRetryUntil
	return page, pending.Rescan, nil
}

func (imp *Importer) retrieveMeeting(ctx context.Context, id string) (MeetingNote, error) {
	block, err := imp.client.RetrieveBlock(ctx, id)
	if err != nil {
		return MeetingNote{}, err
	}
	var meeting MeetingNote
	if err := json.Unmarshal(block.Raw, &meeting); err != nil {
		return MeetingNote{}, fmt.Errorf("decode meeting-note block: %w", err)
	}
	if meeting.ID != id || meeting.Type != "meeting_notes" {
		return MeetingNote{}, errors.New("retrieved block has unexpected ID or type")
	}
	return meeting, nil
}

type archivedMeetingState struct {
	Evidence         rawEvidence
	HasEvidence      bool
	Body             string
	MessageID        int64
	ResolvedUsers    []resolvedUser
	MarkdownFallback bool
	RawTrees         map[string]jsontext.Value
}

func (imp *Importer) archivedState(ctx context.Context, sourceID int64, id string) (archivedMeetingState, error) {
	existing, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{id})
	if err != nil {
		return archivedMeetingState{}, err
	}
	messageID, ok := existing[id]
	if !ok {
		return archivedMeetingState{}, nil
	}
	body, err := imp.store.GetMessageBodyText(ctx, messageID)
	if err != nil {
		return archivedMeetingState{}, err
	}
	archived := archivedMeetingState{Body: body, MessageID: messageID}
	metadata, err := imp.store.GetMessageMetadataContext(ctx, messageID)
	if err != nil {
		return archivedMeetingState{}, err
	}
	if metadata.Valid {
		var decoded meetingMetadata
		if json.Unmarshal([]byte(metadata.String), &decoded) == nil {
			archived.ResolvedUsers = decoded.ResolvedUsers
			archived.MarkdownFallback = decoded.MarkdownTranscriptFallback
		}
	}
	raw, err := imp.store.GetMessageRawContext(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrInvalidMessageRaw) {
		return archived, nil
	}
	if err != nil {
		return archivedMeetingState{}, err
	}
	evidence, fields, ok, err := decodeArchivedEvidence(raw, id)
	if err != nil {
		return archivedMeetingState{}, err
	}
	archived.Evidence = evidence
	archived.HasEvidence = ok
	if ok {
		archived.RawTrees = fields
		archived.ResolvedUsers = evidence.ResolvedUsers
	}
	return archived, nil
}

type NewerEvidenceError struct {
	MeetingID string
	Found     int64
	Supported int64
}

func (e *NewerEvidenceError) Error() string {
	return fmt.Sprintf("notion meeting %s evidence schema version %d is newer than supported version %d", e.MeetingID, e.Found, e.Supported)
}

//nolint:nilerr // Invalid old evidence is treated as unavailable; newer versions must stop the import.
func decodeArchivedEvidence(raw []byte, expectedID string) (rawEvidence, map[string]jsontext.Value, bool, error) {
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return rawEvidence{}, nil, false, nil
	}
	version, err := strconv.ParseInt(string(fields["schema_version"]), 10, 64)
	if err != nil {
		return rawEvidence{}, nil, false, nil
	}
	if version > notionSnapshotVersion {
		return rawEvidence{}, nil, false, &NewerEvidenceError{MeetingID: expectedID, Found: version, Supported: notionSnapshotVersion}
	}
	var evidence rawEvidence
	if json.Unmarshal(raw, &evidence) != nil {
		return rawEvidence{}, nil, false, nil
	}
	for _, section := range []jsontext.Value{evidence.Summary, evidence.Notes, evidence.Transcript} {
		var tree rawBlockTree
		if len(section) > 0 && json.Unmarshal(section, &tree) != nil {
			return rawEvidence{}, nil, false, nil
		}
	}
	if evidence.SchemaVersion < 1 {
		return rawEvidence{}, nil, false, nil
	}
	var discovery MeetingNote
	if json.Unmarshal(evidence.Discovery, &discovery) != nil ||
		discovery.ID != expectedID || discovery.Type != "meeting_notes" {
		return rawEvidence{}, nil, false, nil
	}
	var meetingBlock Block
	if json.Unmarshal(evidence.MeetingBlock, &meetingBlock) != nil ||
		meetingBlock.ID != expectedID || meetingBlock.Type != "meeting_notes" {
		return rawEvidence{}, nil, false, nil
	}
	var markdown MarkdownPage
	if len(evidence.PageMarkdown) > 0 && string(evidence.PageMarkdown) != "null" && (json.Unmarshal(evidence.PageMarkdown, &markdown) != nil ||
		markdown.Object != "page_markdown" || strings.TrimSpace(markdown.ID) == "") {
		return rawEvidence{}, nil, false, nil
	}
	return evidence, fields, true, nil
}

func transcriptFromArchivedBody(body string) string {
	const marker = "\n\nTranscript:\n"
	_, transcript, ok := strings.Cut(body, marker)
	if !ok {
		return ""
	}
	return strings.TrimSpace(transcript)
}

func preserveArchivedAttendees(meeting *HydratedMeeting, archived []resolvedUser) {
	if meeting == nil || len(archived) == 0 {
		return
	}

	archivedByID := make(map[string]resolvedUser, len(archived))
	for _, user := range archived {
		id := strings.TrimSpace(user.ID)
		email := meetingidentity.Normalize(user.Email)
		if id == "" || email == "" || !user.EmailVerified {
			continue
		}
		user.ID = id
		user.Name = strings.TrimSpace(user.Name)
		user.Email = email
		archivedByID[id] = user
	}
	if len(archivedByID) == 0 {
		return
	}

	currentByID := make(map[string]resolvedUser, len(meeting.ResolvedUsers))
	for _, user := range meeting.ResolvedUsers {
		currentByID[user.ID] = user
	}
	unresolved := make(map[string]struct{}, len(meeting.UnresolvedAttendeeIDs))
	for _, id := range meeting.UnresolvedAttendeeIDs {
		unresolved[id] = struct{}{}
	}

	attendeeIDs := meeting.Discovery.MeetingNotes.CalendarEvent.Attendees
	labels := make([]string, 0, len(attendeeIDs))
	attendees := make([]meetingarchive.Person, 0, len(attendeeIDs))
	resolved := make([]resolvedUser, 0, len(attendeeIDs))
	seenEmails := make(map[string]struct{}, len(attendeeIDs))
	seenResolvedIDs := make(map[string]struct{}, len(attendeeIDs))
	restored := 0
	for index, id := range attendeeIDs {
		label := id
		if index < len(meeting.AttendeeLabels) && strings.TrimSpace(meeting.AttendeeLabels[index]) != "" {
			label = strings.TrimSpace(meeting.AttendeeLabels[index])
		}

		user, ok := currentByID[id]
		if !ok {
			if _, isUnresolved := unresolved[id]; isUnresolved &&
				(meeting.failedAttendeeIDs == nil || meeting.failedAttendeeIDs[id]) {
				user, ok = archivedByID[id]
				if ok {
					restored++
					delete(unresolved, id)
				}
			}
		}
		if !ok {
			labels = append(labels, label)
			continue
		}

		user.ID = strings.TrimSpace(user.ID)
		user.Name = strings.TrimSpace(user.Name)
		user.Email = meetingidentity.Normalize(user.Email)
		if user.Name != "" {
			label = user.Name
		}
		labels = append(labels, label)
		if user.Email == "" || !user.EmailVerified {
			continue
		}
		if _, seen := seenResolvedIDs[user.ID]; !seen {
			resolved = append(resolved, user)
			seenResolvedIDs[user.ID] = struct{}{}
		}
		if _, seen := seenEmails[user.Email]; seen {
			continue
		}
		attendees = append(attendees, meetingarchive.Person{
			Name: user.Name, Email: user.Email, Anchor: userAnchor(user.ID),
		})
		seenEmails[user.Email] = struct{}{}
	}
	if restored == 0 {
		return
	}

	remainingUnresolved := make([]string, 0, len(meeting.UnresolvedAttendeeIDs))
	for _, id := range meeting.UnresolvedAttendeeIDs {
		if _, remains := unresolved[id]; remains {
			remainingUnresolved = append(remainingUnresolved, id)
		}
	}
	meeting.AttendeeLabels = labels
	meeting.Attendees = attendees
	meeting.ResolvedUsers = resolved
	meeting.UnresolvedAttendeeIDs = remainingUnresolved
	meeting.Warnings = append(meeting.Warnings, "user directory lookup failed; preserved previously verified attendees from archived evidence")
}

func preserveArchivedAttendeeRelationships(
	meeting *HydratedMeeting,
	archived []store.MessageRecipient,
	archivedUsers []resolvedUser,
) {
	if meeting == nil || len(archived) == 0 {
		return
	}
	currentByID := make(map[string]int, len(meeting.ResolvedUsers))
	emailUsers := make(map[string]map[int]struct{}, len(meeting.ResolvedUsers))
	addEmailUser := func(email string, userIndex int) {
		email = meetingidentity.Normalize(email)
		if email == "" {
			return
		}
		users := emailUsers[email]
		if users == nil {
			users = make(map[int]struct{})
			emailUsers[email] = users
		}
		users[userIndex] = struct{}{}
	}
	addAlias := func(userIndex int, email string) {
		email = meetingidentity.Normalize(email)
		user := &meeting.ResolvedUsers[userIndex]
		if email == "" || email == meetingidentity.Normalize(user.Email) {
			return
		}
		for _, alias := range user.EmailAliases {
			if strings.EqualFold(strings.TrimSpace(alias), email) {
				return
			}
		}
		user.EmailAliases = append(user.EmailAliases, email)
	}
	for index := range meeting.ResolvedUsers {
		user := &meeting.ResolvedUsers[index]
		id := strings.TrimSpace(user.ID)
		email := meetingidentity.Normalize(user.Email)
		if id == "" || email == "" || !user.EmailVerified {
			continue
		}
		user.ID = id
		user.Email = email
		currentByID[id] = index
		addEmailUser(email, index)
		for _, alias := range user.EmailAliases {
			addEmailUser(alias, index)
		}
	}
	for _, user := range archivedUsers {
		index, current := currentByID[strings.TrimSpace(user.ID)]
		if !current || !user.EmailVerified {
			continue
		}
		for _, email := range append([]string{user.Email}, user.EmailAliases...) {
			addEmailUser(email, index)
			addAlias(index, email)
		}
	}
	if len(emailUsers) == 0 {
		return
	}
	currentParticipants := make(map[int64]map[int]struct{}, len(emailUsers))
	for _, recipient := range archived {
		email := meetingidentity.Normalize(recipient.EmailAddress)
		users := emailUsers[email]
		if len(users) == 0 {
			continue
		}
		participantUsers := currentParticipants[recipient.ParticipantID]
		if participantUsers == nil {
			participantUsers = make(map[int]struct{})
			currentParticipants[recipient.ParticipantID] = participantUsers
		}
		for index := range users {
			participantUsers[index] = struct{}{}
		}
	}
	seen := make(map[string]struct{}, len(meeting.Attendees)+len(archived))
	for _, attendee := range meeting.Attendees {
		email := meetingidentity.Normalize(attendee.Email)
		if email != "" {
			seen[email] = struct{}{}
		}
	}
	restored := 0
	for _, recipient := range archived {
		users := currentParticipants[recipient.ParticipantID]
		if len(users) == 0 {
			continue
		}
		email := meetingidentity.Normalize(recipient.EmailAddress)
		if email == "" {
			continue
		}
		for index := range users {
			addAlias(index, email)
		}
		if _, ok := seen[email]; ok {
			continue
		}
		meeting.Attendees = append(meeting.Attendees, meetingarchive.Person{
			Name: strings.TrimSpace(recipient.DisplayName), Email: email,
		})
		seen[email] = struct{}{}
		restored++
	}
	if restored > 0 {
		meeting.Warnings = append(meeting.Warnings,
			"user directory lookup failed; preserved previously verified attendees from archived relationships")
	}
}

func coverageFor(result *QueryResult, limited bool) Coverage {
	coverage := Coverage{HasMore: result.HasMore, Returned: len(result.Results), Limited: limited}
	for _, meeting := range result.Results {
		value := meeting.LastEditedTime
		if value == "" {
			continue
		}
		if coverage.OldestEdit == "" || value < coverage.OldestEdit {
			coverage.OldestEdit = value
		}
		if coverage.NewestEdit == "" || value > coverage.NewestEdit {
			coverage.NewestEdit = value
		}
	}
	return coverage
}

func candidateTime(meeting MeetingNote) time.Time {
	for _, value := range []string{
		meeting.MeetingNotes.CalendarEvent.StartTime,
		meeting.MeetingNotes.Recording.StartTime,
		meeting.CreatedTime,
	} {
		if parsed := parseNotionTime(value); !parsed.IsZero() {
			return parsed
		}
	}
	return time.Time{}
}

func schedulePending(meeting *HydratedMeeting, now time.Time, previous pendingTranscript, hasPrevious, incomplete bool) (pendingTranscript, bool) {
	_, endedAt := meeting.times()
	retryUntil := time.Time{}
	if hasPrevious {
		retryUntil, _ = time.Parse(time.RFC3339, previous.RetryUntil)
	}
	if deadline := endedAt.Add(transcriptRetryWindow); !endedAt.IsZero() && deadline.After(retryUntil) {
		retryUntil = deadline
	}
	if retryUntil.IsZero() && endedAt.IsZero() && !hasPrevious {
		retryUntil = now.Add(unknownTranscriptRetrySpan)
	}
	if !retryUntil.After(now) {
		if !incomplete {
			return pendingTranscript{}, false
		}
		retryUntil = now.Add(unknownTranscriptRetrySpan)
	}
	next := now.Add(transcriptRetryCadence)
	if next.After(retryUntil) {
		next = retryUntil
	}
	return pendingTranscript{
		BlockID:       meeting.Discovery.ID,
		NextAttemptAt: next.UTC().Format(time.RFC3339),
		RetryUntil:    retryUntil.UTC().Format(time.RFC3339),
		Incomplete:    incomplete,
	}, true
}

func pendingDue(pending pendingTranscript, now time.Time) bool {
	next, err := time.Parse(time.RFC3339, pending.NextAttemptAt)
	return err != nil || !next.After(now)
}

func pendingExpired(pending pendingTranscript, now time.Time) bool {
	until, err := time.Parse(time.RFC3339, pending.RetryUntil)
	return err == nil && !until.After(now)
}

func terminalStatus(status string) bool {
	normalized := strings.ToLower(strings.TrimSpace(status))
	return strings.Contains(normalized, "fail") || strings.Contains(normalized, "delete")
}

func checksumBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}
