package muesli

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/store"
)

const (
	syncStateVersion   = 1
	checkpointInterval = 50
)

// Importer archives the meetings in one Muesli database.
type Importer struct {
	store *store.Store
	now   func() time.Time
	// location is the time zone for the date in an untitled meeting's name.
	location *time.Location
}

func NewImporter(st *store.Store) *Importer {
	return &Importer{store: st, now: time.Now, location: time.Local}
}

// WithLocation sets the time zone for the date in an untitled meeting's name.
// The default is the computer's.
func (imp *Importer) WithLocation(loc *time.Location) *Importer {
	imp.location = loc
	return imp
}

type ImportOptions struct {
	Recordings        bool
	RecordingMaxBytes int64
	AttachmentsDir    string
	// SendRecording streams a prepared, immutable recording to the remote daemon.
	SendRecording func(context.Context, RecordingUpload, *Recording) error
	Identifier    string
	AccountEmail  string
	DBPath        string
	// Full rewrites every archived meeting even when its evidence matches,
	// which refreshes attribution after identity changes.
	Full bool
	// Limit caps the eligible meetings processed; 0 means all.
	Limit int
	// StartedAfter keeps meetings that start on or after this time.
	StartedAfter time.Time
	// ContactsEnabled resolves attendees through the Mac's Contacts stores
	// under ContactsPath. PhoneCountryCode converts national-format phones.
	ContactsEnabled  bool
	ContactsPath     string
	PhoneCountryCode string
	Progress         func(string)
	// MeetingID restricts a completion-hook pass to one local row.
	MeetingID int64
	// LockDir holds a remote scan's source lock and upload record.
	LockDir string
	// RemoteTarget names the daemon a remote scan uploads to. It scopes the
	// record of acknowledged meetings.
	RemoteTarget string
}

type ImportSummary struct {
	RecordingsStored  int64
	RecordingsSkipped int64
	SourceID          int64
	MeetingsProcessed int64
	MeetingsAdded     int64
	MeetingsUpdated   int64
	SkippedDeleted    int64
	SkippedInProgress int64
	SkippedEmpty      int64
	Errors            int64
	// ContactsState is how much of the Mac's Contacts the sync could read.
	ContactsState ContactsState
	Duration      time.Duration
}

// syncState is recorded for diagnostics only. Every run rescans the whole
// database because Muesli does not bump updated_at for participant or folder
// edits; the archiver skips meetings whose evidence is unchanged.
type syncState struct {
	Version   int    `json:"version"`
	ScannedAt string `json:"scanned_at"`
}

// Import runs one sync of the Muesli database at opts.DBPath into the
// registered source opts.Identifier.
func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, retErr error) {
	if imp == nil || imp.store == nil {
		return nil, errors.New("muesli importer is unavailable")
	}
	started := imp.now()
	identifier := strings.TrimSpace(opts.Identifier)
	source, err := imp.store.GetSourceByTypeAndIdentifier(ctx, SourceType, identifier)
	if err != nil {
		if errors.Is(err, store.ErrSourceNotFound) {
			return nil, fmt.Errorf("muesli source %q is not registered; run msgvault add-muesli %s first",
				identifier, identifier)
		}
		return nil, fmt.Errorf("look up Muesli source %q: %w", identifier, err)
	}
	sum = &ImportSummary{SourceID: source.ID}
	if strings.TrimSpace(opts.AccountEmail) != "" {
		if err := imp.store.AddAccountIdentityContext(ctx, source.ID, opts.AccountEmail, "account-email"); err != nil {
			return sum, fmt.Errorf("confirm Muesli account identity: %w", err)
		}
	}

	syncID, err := imp.store.StartSyncContext(ctx, source.ID, SourceType)
	if err != nil {
		return sum, err
	}
	// A superseded or failed run must not keep writing, so every write below
	// goes through the sync-scoped store.
	scoped := imp.store.ScopedToSync(source.ID, syncID)
	checkpoint := func() *store.Checkpoint {
		return &store.Checkpoint{
			MessagesProcessed: sum.MeetingsProcessed,
			MessagesAdded:     sum.MeetingsAdded,
			MessagesUpdated:   sum.MeetingsUpdated,
			ErrorsCount:       sum.Errors,
		}
	}
	defer func() {
		// Release the source lock through the normal failure checkpoint.
		if recover() != nil {
			retErr = errors.New("unexpected internal failure")
		}
		sum.Duration = imp.now().Sub(started)
		if retErr != nil {
			cleanup, cancel := meetingarchive.CheckpointContext(ctx)
			defer cancel()
			_ = scoped.FailSyncWithCheckpointContext(cleanup, syncID, withoutPath(retErr.Error(), opts.DBPath), checkpoint())
		}
	}()

	reader, err := Open(ctx, opts.DBPath)
	if err != nil {
		sum.Errors++
		return sum, err
	}
	defer func() { _ = reader.Close() }()

	contacts := DisabledContacts()
	if opts.ContactsEnabled {
		contacts, err = OpenContacts(ctx, opts.ContactsPath)
		if err != nil {
			return sum, err
		}
	}
	sum.ContactsState = contacts.State()
	sharedAddresses := contacts.sharedAddresses(opts.PhoneCountryCode)

	meetings, err := reader.listMeetings(ctx, opts.MeetingID)
	if err != nil {
		sum.Errors++
		return sum, err
	}
	progress := opts.Progress
	if progress == nil {
		progress = func(string) {}
	}
	archiver := meetingarchive.New(scoped)
	var meetingErrors []error
	for _, meeting := range meetings {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		switch meeting.Eligibility() {
		case SkipDeleted:
			sum.SkippedDeleted++
			continue
		case SkipInProgress:
			sum.SkippedInProgress++
			continue
		case SkipEmpty:
			sum.SkippedEmpty++
			continue
		}
		if !opts.StartedAfter.IsZero() {
			startedAt, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(meeting.StartTime))
			if parseErr == nil && startedAt.Before(opts.StartedAfter) {
				continue
			}
		}
		if opts.Limit > 0 && sum.MeetingsProcessed >= int64(opts.Limit) {
			break
		}
		sum.MeetingsProcessed++

		if err := imp.resolveParticipants(ctx, source.ID, &meeting, contacts, opts.PhoneCountryCode, sharedAddresses); err != nil {
			return sum, err
		}
		snapshot, err := meeting.ArchiveSnapshot(source.ID, identifier, opts.AccountEmail, imp.location)
		if err != nil {
			sum.Errors++
			meetingErrors = append(meetingErrors, fmt.Errorf("muesli meeting %d: %w", meeting.ID, err))
			continue
		}
		result, err := archiver.Upsert(ctx, snapshot, meetingarchive.UpsertOptions{Force: opts.Full})
		// Upsert can commit and then fail conversation-stat maintenance, so
		// count the write before looking at the error.
		switch {
		case result.Created:
			sum.MeetingsAdded++
			progress(fmt.Sprintf("added Muesli meeting %d", meeting.ID))
		case result.Changed || result.Links.Linked > 0:
			sum.MeetingsUpdated++
			progress(fmt.Sprintf("updated Muesli meeting %d", meeting.ID))
		}
		if err != nil {
			sum.Errors++
			meetingErrors = append(meetingErrors, fmt.Errorf("muesli meeting %d: %w", meeting.ID, err))
			continue
		}
		if err := imp.recordContactReviewCandidates(ctx, source.ID, meeting); err != nil {
			return sum, err
		}
		if opts.Recordings {
			recording, err := PrepareRecording(ctx, opts.DBPath, meeting.SavedRecordingPath, opts.RecordingMaxBytes)
			if recording != nil {
				changed, archiveErr := NewImporter(scoped).storeRecording(ctx, result.MessageID, opts.AttachmentsDir, recording)
				err = archiveErr
				_ = recording.Close()
				if archiveErr == nil {
					sum.RecordingsStored++
					if changed && !result.Created && !result.Changed {
						sum.MeetingsUpdated++
					}
				}
			} else if meeting.SavedRecordingPath != "" {
				sum.RecordingsSkipped++
			}
			if err != nil {
				sum.Errors++
				meetingErrors = append(meetingErrors, fmt.Errorf("muesli meeting %d recording: %w", meeting.ID, err))
			}
		}
		if sum.MeetingsProcessed%checkpointInterval == 0 {
			if err := scoped.UpdateSyncCheckpointContext(ctx, syncID, checkpoint()); err != nil {
				return sum, err
			}
		}
	}
	if len(meetingErrors) > 0 {
		return sum, errors.Join(meetingErrors...)
	}

	if err := scoped.UpdateSyncCheckpointContext(ctx, syncID, checkpoint()); err != nil {
		return sum, err
	}
	cursor, err := json.Marshal(syncState{
		Version:   syncStateVersion,
		ScannedAt: imp.now().UTC().Format(time.RFC3339),
	}, json.Deterministic(true))
	if err != nil {
		return sum, fmt.Errorf("marshal Muesli sync cursor: %w", err)
	}
	if err := scoped.CompleteSyncContext(ctx, syncID, string(cursor)); err != nil {
		return sum, err
	}
	return sum, nil
}

// withoutPath keeps the database location, which names the local user and
// folder layout, out of the sync history stored in the archive. The error
// returned to the caller still names it.
func withoutPath(message, dbPath string) string {
	if abs, err := filepath.Abs(dbPath); err == nil && abs != "" {
		message = strings.ReplaceAll(message, abs, "<db_path>")
	}
	if dbPath != "" {
		message = strings.ReplaceAll(message, dbPath, "<db_path>")
	}
	return message
}
