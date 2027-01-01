package plaud

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/store"
)

// SourceType identifies Plaud accounts in the archive.
const SourceType = "plaud"

// ImportOptions controls one sync of a registered Plaud account.
type ImportOptions struct {
	Identifier   string
	AccountEmail string
	Full         bool
	Limit        int
	CreatedAfter *time.Time
	Progress     func(current, total int, title string)
}

// ImportSummary reports committed changes and errors from a sync.
type ImportSummary struct {
	SourceID          int64
	MeetingsProcessed int64
	MeetingsAdded     int64
	MeetingsUpdated   int64
	Errors            int64
	Duration          time.Duration
}

// Importer archives recording metadata, transcripts, and notes from Plaud.
type Importer struct {
	store  *store.Store
	client Source
	now    func() time.Time
	// location is the time zone for the date in an untitled meeting's name.
	location *time.Location
}

func NewImporter(st *store.Store, src Source) *Importer {
	return &Importer{store: st, client: src, now: time.Now, location: time.Local}
}

// WithLocation sets the time zone for the date in an untitled meeting's name.
// The default is the computer's.
func (imp *Importer) WithLocation(loc *time.Location) *Importer {
	imp.location = loc
	return imp
}

type syncState struct {
	Version     int                  `json:"version"`
	LastChecked map[string]time.Time `json:"last_checked"`
}

func normalizeEmail(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	a, err := mail.ParseAddress(email)
	if err != nil || a.Address != email {
		return "", errors.New("plaud account_email must be an explicit email address")
	}
	return email, nil
}

func ValidateOwner(src *store.Source, email string) error {
	email, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	var v struct {
		Email string `json:"account_email"`
	}
	if src == nil || !src.SyncConfig.Valid || json.Unmarshal([]byte(src.SyncConfig.String), &v) != nil || v.Email != email {
		return errors.New("plaud source owner differs or is unconfirmed; use a new identifier for another account")
	}
	return nil
}

func RegisterSource(ctx context.Context, st *store.Store, identifier, email string) (*store.Source, error) {
	email, err := normalizeEmail(email)
	if err != nil {
		return nil, err
	}
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return nil, errors.New("plaud identifier is required")
	}
	src, err := st.GetOrCreateSourceContext(ctx, SourceType, identifier)
	if errors.Is(err, store.ErrSourceSettingsInvalid) {
		// A selector conflict should not hide an exact existing provider source
		// during reauthorization. Keep its old display name if the refresh below
		// is still blocked.
		existing, lookupErr := st.GetSourceByTypeAndIdentifier(ctx, SourceType, identifier)
		if lookupErr == nil {
			if existing.MergedIntoSourceID != 0 {
				return nil, fmt.Errorf("plaud source %d: %w", existing.ID, store.ErrSourceRetired)
			}
			src = existing
			err = nil
		} else if !errors.Is(lookupErr, store.ErrSourceNotFound) {
			return nil, fmt.Errorf("look up existing Plaud source after selector conflict: %w", lookupErr)
		}
	}
	if err != nil {
		return nil, err
	}
	// The local identifier can outlive configuration edits. Reauthorization
	// must not reassign its archive to another account.
	if err := st.BindMeetingSourceOwner(ctx, src.ID, email); err != nil {
		return nil, err
	}
	if err := st.UpdateSourceDisplayNameContext(ctx, src.ID, identifier); err != nil {
		if !errors.Is(err, store.ErrSourceSettingsInvalid) {
			return nil, err
		}
		logging.FromContext(ctx).Warn("Plaud source display name conflicts with another source selector; keeping current name",
			"source_id", src.ID,
		)
	}
	if err := st.AddAccountIdentityContext(ctx, src.ID, email, "account-email"); err != nil {
		return nil, err
	}
	return st.GetSourceByTypeAndIdentifier(ctx, SourceType, identifier)
}

func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, retErr error) {
	if opts.Limit < 0 {
		return nil, errors.New("plaud limit cannot be negative")
	}
	src, err := imp.store.GetSourceByTypeAndIdentifier(ctx, SourceType, opts.Identifier)
	if err != nil {
		return nil, fmt.Errorf("plaud source is not registered; run msgvault add-plaud %s: %w", opts.Identifier, err)
	}
	if err := ValidateOwner(src, opts.AccountEmail); err != nil {
		return nil, err
	}
	email, err := imp.client.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}
	if err := ValidateOwner(src, email); err != nil {
		return nil, fmt.Errorf("confirm live plaud account: %w", err)
	}
	started := imp.now().UTC()
	sum = &ImportSummary{SourceID: src.ID}
	run, err := imp.store.StartSyncContext(ctx, src.ID, SourceType)
	if err != nil {
		return sum, err
	}
	scoped := imp.store.ScopedToSync(src.ID, run)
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
		sum.Duration = imp.now().UTC().Sub(started)
		if retErr != nil {
			cleanup, cancel := meetingarchive.CheckpointContext(ctx)
			defer cancel()
			retErr = errors.Join(retErr, scoped.FailSyncWithCheckpointContext(cleanup, run, retErr.Error(), checkpoint()))
		}
	}()
	// Read the current rotation state after acquiring this source's sync run.
	current, err := scoped.GetSourceByIDContext(ctx, src.ID)
	if err != nil {
		return sum, err
	}
	state := syncState{Version: 1, LastChecked: map[string]time.Time{}}
	if current.SyncCursor.String != "" {
		if json.Unmarshal([]byte(current.SyncCursor.String), &state) != nil ||
			state.Version != 1 || state.LastChecked == nil {
			return sum, errors.New("invalid plaud sync state")
		}
	}
	files, err := imp.enumerate(ctx)
	if err != nil {
		sum.Errors++
		return sum, err
	}
	sort.Slice(files, func(i, j int) bool {
		a, b := state.LastChecked[files[i].ID], state.LastChecked[files[j].ID]
		if !a.Equal(b) {
			return a.Before(b)
		}
		fileDateI, fileDateJ := recordingDate(files[i]), recordingDate(files[j])
		if !fileDateI.Equal(fileDateJ) {
			return fileDateI.After(fileDateJ)
		}
		return files[i].ID < files[j].ID
	})
	candidates := make([]File, 0, len(files))
	for _, f := range files {
		date := recordingDate(f)
		if opts.CreatedAfter != nil && (date.IsZero() || date.Before(*opts.CreatedAfter)) {
			continue
		}
		candidates = append(candidates, f)
	}
	if opts.Limit > 0 && len(candidates) > opts.Limit {
		candidates = candidates[:opts.Limit]
	}
	archiver := meetingarchive.New(scoped)
	var failures []error
	for index, f := range candidates {
		if err := ctx.Err(); err != nil {
			sum.Errors++
			failures = append(failures, err)
			break
		}
		sum.MeetingsProcessed++
		// A failed recording must not hold every later limited run in place.
		state.LastChecked[f.ID] = started
		rec, err := imp.client.Recording(ctx, f.ID)
		if err == nil && rec.File.ID != f.ID {
			err = fmt.Errorf("%w: detail file identity mismatch", ErrContract)
		}
		if err != nil {
			sum.Errors++
			failures = append(failures, fmt.Errorf("plaud recording %s: %w", f.ID, err))
			continue
		}
		e := normalized(rec)
		existing, err := scoped.MessageExistsBatchContext(ctx, src.ID, []string{f.ID})
		if err == nil && existing[f.ID] != 0 {
			var raw []byte
			raw, err = scoped.GetMessageRawContext(ctx, existing[f.ID])
			if err == nil {
				var old evidence
				if json.Unmarshal(raw, &old) != nil || old.Version != 1 || old.FileID != f.ID {
					err = errors.New("invalid archived plaud evidence")
				} else {
					e.preserve(old)
				}
			}
		}
		if err != nil {
			sum.Errors++
			failures = append(failures, err)
			continue
		}
		snapshot, err := e.snapshot(src.ID, email, imp.location)
		if err == nil {
			var result meetingarchive.Result
			result, err = archiver.Upsert(ctx, snapshot, meetingarchive.UpsertOptions{Force: opts.Full})
			if result.Created {
				sum.MeetingsAdded++
			} else if result.Changed {
				sum.MeetingsUpdated++
			}
		}
		if err != nil {
			sum.Errors++
			failures = append(failures, err)
			continue
		}
		if opts.Progress != nil {
			opts.Progress(index+1, len(candidates), f.Name)
		}
	}
	raw, err := json.Marshal(state, json.Deterministic(true))
	if err != nil {
		return sum, errors.Join(errors.Join(failures...), err)
	}
	// Rotation is current source state, not a snapshot to retain in every run.
	if err := scoped.UpdateSourceSyncState(ctx, src.ID, string(raw)); err != nil {
		return sum, errors.Join(errors.Join(failures...), err)
	}
	if len(failures) > 0 {
		return sum, errors.Join(failures...)
	}
	if err := ctx.Err(); err != nil {
		sum.Errors++
		return sum, err
	}
	if err := scoped.UpdateSyncCheckpointContext(ctx, run, checkpoint()); err != nil {
		return sum, err
	}
	return sum, scoped.CompleteSyncContext(ctx, run, "")
}

func recordingDate(file File) time.Time {
	if !file.StartedAt.IsZero() {
		return file.StartedAt
	}
	return file.CreatedAt
}

func (imp *Importer) enumerate(ctx context.Context) ([]File, error) {
	var files []File
	seen := map[string]bool{}
	total := -1
	for page := 1; ; page++ {
		p, err := imp.client.ListFiles(ctx, page, 100)
		if err != nil {
			return nil, err
		}
		if p.Complete != nil && !*p.Complete {
			return nil, fmt.Errorf("%w: incomplete recording list", ErrContract)
		}
		if p.Total != nil {
			if *p.Total < 0 || total >= 0 && total != *p.Total {
				return nil, fmt.Errorf("%w: inconsistent recording total", ErrContract)
			}
			total = *p.Total
		}
		for _, f := range p.Files {
			if strings.TrimSpace(f.ID) == "" || seen[f.ID] {
				return nil, fmt.Errorf("%w: blank or repeated file id", ErrContract)
			}
			seen[f.ID] = true
			files = append(files, f)
		}
		if total >= 0 && len(files) > total {
			return nil, fmt.Errorf("%w: recording count exceeds total", ErrContract)
		}
		terminal := len(p.Files) == 0 || p.HasMore != nil && !*p.HasMore
		if len(p.Files) == 0 && p.HasMore != nil && *p.HasMore {
			return nil, fmt.Errorf("%w: empty nonterminal recording page", ErrContract)
		}
		if terminal {
			if total >= 0 && len(files) != total {
				return nil, fmt.Errorf("%w: recording list ended before total", ErrContract)
			}
			return files, nil
		}
	}
}
