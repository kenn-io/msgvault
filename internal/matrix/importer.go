package matrix

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/namematch"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	SourceType           = "matrix"
	rawFormat            = "matrix_json"
	encryptedPlaceholder = store.MatrixEncryptedPlaceholder
	pageSize             = 100
)

var errRelationTargetMissing = errors.New("matrix relation target is not archived yet")
var errRoomRefused = errors.New("matrix room refused")

// ErrUnknownRoom reports that a configured Matrix room ID in rooms or
// exclude_rooms does not match any known room or room upgrade.
var ErrUnknownRoom = errors.New("unknown Matrix room")

// isRoomRefusal reports whether a room request failed with M_FORBIDDEN, or
// with M_UNKNOWN on HTTP 403, which some homeservers send for refused rooms.
// A bare 403 or another errcode, such as M_USER_ACCOUNT_SUSPENDED, is not one.
func isRoomRefusal(err error) bool {
	var httpErr mautrix.HTTPError
	return errors.Is(err, mautrix.MForbidden) ||
		errors.As(err, &httpErr) &&
			httpErr.IsStatus(http.StatusForbidden) &&
			httpErr.RespError != nil &&
			httpErr.RespError.ErrCode == mautrix.MUnknown.ErrCode
}

func roomRequestError(err error) error {
	if isRoomRefusal(err) {
		return fmt.Errorf("%w: %w", errRoomRefused, err)
	}
	return err
}

type RoomState struct {
	PendingTitle *string `json:"pending_title,omitzero"`
	Backfilled   bool    `json:"backfilled,omitzero"`
	PrevBatch    string  `json:"prev_batch,omitempty"`
	// SyncedTo is the /sync next_batch through which this room's timeline is
	// archived; it stops the next gap walk.
	SyncedTo string `json:"synced_to,omitempty"`
	// GapFrom and GapTo hold an interrupted gap walk: the next page to read
	// and the next_batch of the run that stopped, archived from the gap onward.
	GapFrom           string   `json:"gap_from,omitempty"`
	GapTo             string   `json:"gap_to,omitempty"`
	DeferredRelations []string `json:"deferred_relations,omitempty"`
}

const mediaDiscoveryVersion = 1

type SyncState struct {
	MediaDiscoveryVersion    int                   `json:"media_discovery_version,omitzero"`
	MediaDiscoveryScope      string                `json:"media_discovery_scope,omitempty"`
	MediaDiscoveryAfter      int64                 `json:"media_discovery_after,omitzero"`
	MediaDiscoveryIncomplete bool                  `json:"media_discovery_incomplete,omitzero"`
	NextBatch                string                `json:"next_batch,omitempty"`
	Rooms                    map[string]*RoomState `json:"rooms"`
	Selection                *roomSelection        `json:"selection,omitzero"`
	// RoomUpgrades maps an older room ID to newer room IDs that replaced it
	// (from m.room.tombstone replacement_room and m.room.create predecessor).
	RoomUpgrades map[string][]string `json:"room_upgrades,omitempty"`
	// ConfirmedUpgrades holds the part of RoomUpgrades that the newer room itself
	// names. Only these add a room to the archive: an administrator of the older
	// room can name any room as its replacement.
	ConfirmedUpgrades map[string][]string `json:"confirmed_upgrades,omitempty"`
	// KnownRooms records room IDs seen for this account so incremental /sync
	// responses that omit quiet rooms still recognize valid filter entries.
	KnownRooms []string `json:"known_rooms,omitempty"`
	// KnownExcluded records exclude_rooms entries that previously matched a
	// room, so leaving an excluded room later does not block future syncs.
	KnownExcluded []string `json:"known_excluded,omitempty"`
	// CheckedCreate records room IDs whose m.room.create state has already
	// been inspected, avoiding repeated state lookups on incremental syncs.
	CheckedCreate []string `json:"checked_create,omitempty"`
	// RoomUpgradesInitialized records that upgrade discovery has already
	// inspected joined rooms for configured room filters.
	RoomUpgradesInitialized bool `json:"room_upgrades_initialized,omitempty"`
}

type roomSelection struct {
	Rooms        []string `json:"rooms,omitempty"`
	ExcludeRooms []string `json:"exclude_rooms,omitempty"`
}

// newlyIncluded returns the Matrix filter for rooms outside the previous selection.
func newlyIncluded(old, current roomSelection) (roomSelection, bool) {
	if len(current.Rooms) > 0 {
		var rooms []string
		for _, room := range current.Rooms {
			if roomIncluded(room, current.Rooms, current.ExcludeRooms) && !roomIncluded(room, old.Rooms, old.ExcludeRooms) {
				rooms = append(rooms, room)
			}
		}
		return roomSelection{Rooms: rooms}, len(rooms) > 0
	}
	if len(old.Rooms) == 0 {
		var rooms []string
		for _, room := range old.ExcludeRooms {
			if roomIncluded(room, current.Rooms, current.ExcludeRooms) {
				rooms = append(rooms, room)
			}
		}
		return roomSelection{Rooms: rooms}, len(rooms) > 0
	}
	excluded := slices.Clone(current.ExcludeRooms)
	for _, room := range old.Rooms {
		if roomIncluded(room, old.Rooms, old.ExcludeRooms) {
			excluded = append(excluded, room)
		}
	}
	return roomSelection{ExcludeRooms: excluded}, true
}

func newSyncState() *SyncState {
	return &SyncState{Rooms: map[string]*RoomState{}}
}

func loadSyncState(blob string) (*SyncState, error) {
	state := newSyncState()
	if blob != "" {
		if err := json.Unmarshal([]byte(blob), state); err != nil {
			return nil, fmt.Errorf("decode Matrix sync state: %w", err)
		}
		if state.MediaDiscoveryVersion > mediaDiscoveryVersion {
			return nil, fmt.Errorf("unsupported Matrix media discovery version %d", state.MediaDiscoveryVersion)
		}
	}
	if state.Rooms == nil {
		state.Rooms = map[string]*RoomState{}
	}
	return state, nil
}

func (s *SyncState) marshal() (string, error) {
	b, err := json.Marshal(s, json.Deterministic(true))
	return string(b), err
}

func (s *SyncState) adoptMediaScope(scope string) {
	if s.MediaDiscoveryScope != scope {
		s.MediaDiscoveryVersion = 0
		s.MediaDiscoveryScope = scope
		s.MediaDiscoveryAfter, s.MediaDiscoveryIncomplete = 0, false
	}
}

type ImportOptions struct {
	NoMedia        bool
	AttachmentsDir string
	MediaPolicy    attachmentpolicy.Policy
	MediaMutation  func(context.Context, func() error) error
	UserID         string
	Full           bool
	SkipKeyBackup  bool
	Rooms          []string
	ExcludeRooms   []string
	// SkipRooms lists rooms skipped automatically (such as WhatsApp bridge
	// portal rooms). Unlike ExcludeRooms, absent entries are ignored.
	SkipRooms []string
	Progress  func(string)
}

type ImportSummary struct {
	AttachmentsDownloaded int64
	AttachmentsPending    int64
	AttachmentsFailed     int64
	Recovered             int64 // Message rows replaced, excluding edits and reactions.
	BackupFailure         error
	RefusedRooms          []string
	PendingEncrypted      int64
	RoomsProcessed        int64
	MessagesProcessed     int64
	MessagesAdded         int64
	MessagesUpdated       int64
	ErrorsCount           int64
	EventsSkipped         int64
	RelationsUnresolved   int64
	// RoomsResolved reports that the room filters were matched with the account's
	// rooms. EffectiveRooms and EffectiveExcludeRooms are valid only then.
	RoomsResolved         bool
	EffectiveRooms        []string
	EffectiveExcludeRooms []string
}

type Importer struct {
	store       *store.Store
	runtime     *Runtime
	users       map[id.UserID]int64
	memberNames map[id.UserID]string
	// added holds placeholders this run archived, so recovering one does not count it twice.
	added                  map[int64]bool
	mediaAttempted         map[string]bool
	mediaUnavailable       *bool
	mediaTransientFailures *int
}

func NewImporter(s *store.Store, runtime *Runtime) *Importer {
	return &Importer{store: s, runtime: runtime, users: map[id.UserID]int64{}, added: map[int64]bool{}, mediaAttempted: map[string]bool{}, mediaUnavailable: new(bool), mediaTransientFailures: new(int)}
}

func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, err error) {
	if opts.UserID == "" {
		return nil, errors.New("matrix user ID required")
	}
	source, err := imp.store.GetSourceByTypeAndIdentifier(ctx, SourceType, opts.UserID)
	if err != nil {
		return nil, err
	}
	imp.runtime.backupState = backupState{key: imp.runtime.key, skipBackup: opts.SkipKeyBackup}
	state := newSyncState()
	var encoded string
	checkpoint, checkpointErr := imp.store.GetLatestCheckpointedSyncByType(ctx, source.ID, SourceType)
	if checkpointErr == nil && checkpoint.CursorBefore.Valid {
		encoded = checkpoint.CursorBefore.String
	} else if checkpointErr != nil && !errors.Is(checkpointErr, store.ErrSyncRunNotFound) {
		return nil, checkpointErr
	} else {
		prev, prevErr := imp.store.GetLastSuccessfulSyncByType(ctx, source.ID, SourceType)
		if prevErr == nil && prev.CursorAfter.Valid {
			encoded = prev.CursorAfter.String
		} else if prevErr != nil && !errors.Is(prevErr, store.ErrSyncRunNotFound) {
			return nil, prevErr
		}
	}
	if encoded != "" {
		loaded, loadErr := loadSyncState(encoded)
		if loadErr != nil {
			if !opts.Full {
				return nil, loadErr
			}
		} else if !opts.Full {
			state = loaded
		} else {
			// Preserve room upgrade history and previously matched exclusions
			// across --full so multi-hop upgrades and left excluded rooms stay
			// linked even if intermediate rooms were already left.
			state.RoomUpgrades = loaded.RoomUpgrades
			state.ConfirmedUpgrades = loaded.ConfirmedUpgrades
			state.KnownExcluded = loaded.KnownExcluded
		}
	}
	syncID, err := imp.store.StartSyncContext(ctx, source.ID, SourceType)
	if err != nil {
		return nil, err
	}
	scoped := imp.store.ScopedToSync(source.ID, syncID)
	imp = NewImporter(scoped, imp.runtime)
	defer scoped.FailSyncOnPanic(ctx, syncID)
	sum = &ImportSummary{}
	completed := false
	defer func() {
		if err != nil && !completed {
			_ = scoped.FailSyncContext(context.WithoutCancel(ctx), syncID, err.Error())
		}
	}()

	combinedExclude := combinedExcludeRooms(opts)
	selection := roomSelection{Rooms: opts.Rooms, ExcludeRooms: combinedExclude}
	var snapshot *mautrix.RespSync
	if state.NextBatch != "" && state.MediaDiscoveryScope != mediaDiscoveryScope(opts) {
		expandedCurrent := expandRoomSelection(selection, state)
		filter, needed := expandedCurrent, true
		if state.Selection != nil {
			filter, needed = newlyIncluded(expandRoomSelection(*state.Selection, state), expandedCurrent)
		}
		if needed {
			snapshot, err = imp.syncRooms(ctx, "", filter)
			if err != nil {
				return sum, err
			}
		}
	}
	resp, err := imp.syncRooms(ctx, state.NextBatch, roomSelection{})
	if err != nil {
		return sum, err
	}
	archivedRooms, err := imp.store.ListMatrixRoomIDsContext(ctx, source.ID)
	if err != nil {
		return sum, fmt.Errorf("list archived Matrix rooms: %w", err)
	}
	effectiveRooms, effectiveExclude, err := imp.resolveRoomSelection(ctx, snapshot, resp, archivedRooms, state, opts)
	if err != nil {
		return sum, err
	}
	if snapshot, err = imp.fetchReplacements(ctx, snapshot, resp, effectiveRooms, effectiveExclude, archivedRooms, state, opts); err != nil {
		return sum, err
	}
	sum.RoomsResolved = true
	sum.EffectiveRooms = effectiveRooms
	sum.EffectiveExcludeRooms = expandRoomUpgrades(opts.ExcludeRooms, state.RoomUpgrades)
	effectiveOpts := opts
	effectiveOpts.Rooms = effectiveRooms
	effectiveOpts.ExcludeRooms = effectiveExclude

	directRooms, err := imp.directRooms(ctx)
	if err != nil {
		return sum, err
	}
	if err = imp.reclassifyArchivedRooms(ctx, source.ID, archivedRooms, directRooms); err != nil {
		return sum, err
	}
	if err = imp.importSyncedRooms(ctx, source.ID, syncID, snapshot, resp, directRooms, state, effectiveOpts, sum); err != nil {
		return sum, err
	}
	recoveryErr := imp.recoverPlaceholders(ctx, source.ID, effectiveOpts, sum)
	if recoveryErr != nil || sum.BackupFailure != nil {
		sum.ErrorsCount++
	}
	scope := mediaDiscoveryScope(opts)
	if recoveryErr == nil {
		state.NextBatch = resp.NextBatch
		state.adoptMediaScope(scope)
		state.Selection = &selection
	}
	if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
		return sum, err
	}
	if ctx.Err() != nil {
		return sum, errors.Join(recoveryErr, ctx.Err())
	}
	state.NextBatch = resp.NextBatch
	state.adoptMediaScope(scope)
	state.Selection = &selection
	if state.MediaDiscoveryVersion < mediaDiscoveryVersion {
		complete, discoveryErr := imp.discoverLegacyMedia(ctx, source.ID, state, effectiveOpts)
		if discoveryErr != nil {
			return sum, discoveryErr
		}
		if complete {
			state.MediaDiscoveryVersion = mediaDiscoveryVersion
			state.MediaDiscoveryScope = scope
		}
		if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return sum, err
		}
	}
	if err = imp.retryArchivedMedia(ctx, source.ID, effectiveOpts, sum); err != nil {
		return sum, err
	}
	sum.AttachmentsPending, sum.AttachmentsFailed, err = scoped.MatrixOutstandingMedia(ctx, source.ID, effectiveRooms, effectiveExclude)
	if err != nil {
		return sum, fmt.Errorf("count outstanding Matrix media: %w", err)
	}
	if err = scoped.RecomputeConversationStatsContext(ctx, source.ID); err != nil {
		return sum, fmt.Errorf("recompute Matrix conversation stats: %w", err)
	}
	finalState, err := state.marshal()
	if err != nil {
		return sum, err
	}
	if err = scoped.CompleteSyncAndUpdateSourceCursor(syncID, source.ID, finalState); err != nil {
		return sum, err
	}
	completed = true
	return sum, recoveryErr
}

// importSyncedRooms imports the catch-up snapshot, then the ordinary response.
// A room in both is imported once, from the snapshot with the later events
// appended. A limited later response supplies the history boundary, so the walk
// covers the whole gap back to the room's saved cursor.
func (imp *Importer) importSyncedRooms(ctx context.Context, sourceID, syncID int64, snapshot, resp *mautrix.RespSync, directRooms map[id.RoomID]bool, state *SyncState, opts ImportOptions, sum *ImportSummary) error {
	if resp.Rooms.Join == nil {
		resp.Rooms.Join = make(map[id.RoomID]*mautrix.SyncJoinedRoom)
	}
	for roomID, rs := range state.Rooms {
		rid := id.RoomID(roomID)
		if rs != nil && (rs.GapFrom != "" || !rs.Backfilled) && resp.Rooms.Join[rid] == nil {
			resp.Rooms.Join[rid] = &mautrix.SyncJoinedRoom{}
		}
	}
	for _, response := range []*mautrix.RespSync{snapshot, resp} {
		if response == nil {
			continue
		}
		roomIDs := make([]id.RoomID, 0, len(response.Rooms.Join))
		for roomID := range response.Rooms.Join {
			if roomIncluded(roomID.String(), opts.Rooms, opts.ExcludeRooms) {
				roomIDs = append(roomIDs, roomID)
			}
		}
		slices.Sort(roomIDs)
		for _, roomID := range roomIDs {
			room, nextBatch := response.Rooms.Join[roomID], response.NextBatch
			if later := resp.Rooms.Join[roomID]; response == snapshot && later != nil {
				room.State.Events = append(room.State.Events, later.State.Events...)
				room.Timeline.Events = append(room.Timeline.Events, later.Timeline.Events...)
				if later.Timeline.Limited {
					// The incremental sync starts at the old account cursor, so its
					// gap reaches back past the snapshot's boundary.
					room.Timeline.Limited, room.Timeline.PrevBatch = true, later.Timeline.PrevBatch
				}
				nextBatch = resp.NextBatch
				delete(resp.Rooms.Join, roomID)
			}
			if err := imp.importRoom(ctx, sourceID, syncID, roomID, room, nextBatch, directRooms[roomID], state, opts, sum); err != nil {
				if !errors.Is(err, errRoomRefused) {
					return err
				}
				rs := state.Rooms[roomID.String()]
				if rs.GapFrom == "" {
					rs.GapFrom, rs.GapTo = nextBatch, nextBatch
				}
				// A fresh room may have stopped before its timeline was archived.
				if rs.SyncedTo == nextBatch {
					rs.SyncedTo = ""
				}
				if recordErr := imp.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: syncID, SourceMessageID: roomID.String(), Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "matrix_room_refused", ErrorMessage: textutil.SanitizeTerminal(err.Error())}); recordErr != nil {
					return recordErr
				}
				sum.ErrorsCount++
				sum.RefusedRooms = append(sum.RefusedRooms, textutil.SanitizeTerminal(err.Error()))
				if err := imp.checkpoint(ctx, syncID, state, sum); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// fetchReplacements adds rooms that replaced a selected room and were never
// archived. The selection may only now have learned about them, and a quiet room
// is in neither response.
func (imp *Importer) fetchReplacements(ctx context.Context, snapshot, resp *mautrix.RespSync, rooms, exclude, archived []string, state *SyncState, opts ImportOptions) (*mautrix.RespSync, error) {
	if state.NextBatch == "" {
		return snapshot, nil
	}
	var missing []string
	for _, room := range rooms {
		roomID := id.RoomID(room)
		fetched := resp.Rooms.Join[roomID] != nil || snapshot != nil && snapshot.Rooms.Join[roomID] != nil
		if !fetched && !slices.Contains(opts.Rooms, room) && !slices.Contains(exclude, room) && !slices.Contains(archived, room) && state.Rooms[room] == nil {
			missing = append(missing, room)
		}
	}
	if len(missing) == 0 {
		return snapshot, nil
	}
	replacements, err := imp.syncRooms(ctx, "", roomSelection{Rooms: missing})
	if err != nil || snapshot == nil {
		return replacements, err
	}
	if snapshot.Rooms.Join == nil {
		snapshot.Rooms.Join = map[id.RoomID]*mautrix.SyncJoinedRoom{}
	}
	maps.Copy(snapshot.Rooms.Join, replacements.Rooms.Join)
	return snapshot, nil
}

func (imp *Importer) syncRooms(ctx context.Context, since string, selection roomSelection) (*mautrix.RespSync, error) {
	filter := ""
	if len(selection.Rooms) > 0 || len(selection.ExcludeRooms) > 0 {
		roomFilter := &mautrix.RoomFilter{}
		for _, room := range selection.Rooms {
			roomFilter.Rooms = append(roomFilter.Rooms, id.RoomID(room))
		}
		for _, room := range selection.ExcludeRooms {
			roomFilter.NotRooms = append(roomFilter.NotRooms, id.RoomID(room))
		}
		encoded, err := json.Marshal(mautrix.Filter{Room: roomFilter})
		if err != nil {
			return nil, fmt.Errorf("encode Matrix room filter: %w", err)
		}
		filter = string(encoded)
	}
	// Offline leaves presence set by other clients untouched. Omitting this
	// parameter marks the client online, while unavailable marks it idle.
	resp, err := imp.runtime.Client.SyncRequest(ctx, 0, since, filter, since == "", event.Presence("offline"))
	if err != nil {
		return nil, fmt.Errorf("matrix sync: %w", err)
	}
	return resp, nil
}

func (imp *Importer) reclassifyArchivedRooms(ctx context.Context, sourceID int64, rooms []string, directRooms map[id.RoomID]bool) error {
	for _, roomID := range rooms {
		roomType := "group_chat"
		if directRooms[id.RoomID(roomID)] {
			roomType = "direct_chat"
		}
		if _, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, roomID, roomType, ""); err != nil {
			return fmt.Errorf("reclassify Matrix room %s: %w", roomID, err)
		}
	}
	return nil
}

func combinedExcludeRooms(opts ImportOptions) []string {
	if len(opts.SkipRooms) == 0 {
		return opts.ExcludeRooms
	}
	out := make([]string, 0, len(opts.ExcludeRooms)+len(opts.SkipRooms))
	out = append(out, opts.ExcludeRooms...)
	out = append(out, opts.SkipRooms...)
	return out
}

// recordUpgrade notes that newRoom replaced oldRoom. confirmed means that
// newRoom says so itself.
func (s *SyncState) recordUpgrade(oldRoom, newRoom string, confirmed bool) {
	if oldRoom == "" || newRoom == "" || oldRoom == newRoom {
		return
	}
	add := func(upgrades *map[string][]string) {
		if *upgrades == nil {
			*upgrades = map[string][]string{}
		}
		if !slices.Contains((*upgrades)[oldRoom], newRoom) {
			(*upgrades)[oldRoom] = append((*upgrades)[oldRoom], newRoom)
			slices.Sort((*upgrades)[oldRoom])
		}
	}
	add(&s.RoomUpgrades)
	if confirmed {
		add(&s.ConfirmedUpgrades)
	}
}

func expandRoomUpgrades(rooms []string, upgrades map[string][]string) []string {
	if len(rooms) == 0 {
		return nil
	}
	if len(upgrades) == 0 {
		return slices.Clone(rooms)
	}
	seen := make(map[string]bool, len(rooms))
	queue := make([]string, 0, len(rooms))
	for _, room := range rooms {
		// An empty entry stays: without it, the list could mean every room.
		if seen[room] {
			continue
		}
		seen[room] = true
		queue = append(queue, room)
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range upgrades[cur] {
			if next != "" && !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	out := slices.Collect(maps.Keys(seen))
	slices.Sort(out)
	return out
}

func expandRoomSelection(sel roomSelection, state *SyncState) roomSelection {
	return roomSelection{
		Rooms:        expandRoomUpgrades(sel.Rooms, state.ConfirmedUpgrades),
		ExcludeRooms: expandRoomUpgrades(sel.ExcludeRooms, state.RoomUpgrades),
	}
}

func isEmptyStateKey(evt *event.Event) bool {
	return evt.StateKey == nil || *evt.StateKey == ""
}

func collectRoomUpgrades(resp *mautrix.RespSync, upgrades *SyncState, knownRooms, checkedCreate map[string]bool) {
	if resp == nil {
		return
	}
	scanEvents := func(roomID id.RoomID, events []*event.Event) {
		for _, evt := range events {
			if evt == nil || !isEmptyStateKey(evt) {
				continue
			}
			switch evt.Type {
			case event.StateCreate:
				checkedCreate[roomID.String()] = true
				if parseContent(evt) {
					if pred := evt.Content.AsCreate().Predecessor; pred != nil && pred.RoomID != "" {
						upgrades.recordUpgrade(pred.RoomID.String(), roomID.String(), true)
					}
				}
			case event.StateTombstone:
				if parseContent(evt) {
					if repl := evt.Content.AsTombstone().ReplacementRoom; repl != "" {
						upgrades.recordUpgrade(roomID.String(), repl.String(), false)
					}
				}
			}
		}
	}
	for roomID, room := range resp.Rooms.Join {
		knownRooms[roomID.String()] = true
		if room == nil {
			continue
		}
		scanEvents(roomID, room.State.Events)
		scanEvents(roomID, room.Timeline.Events)
	}
	for roomID, room := range resp.Rooms.Leave {
		knownRooms[roomID.String()] = true
		if room == nil {
			continue
		}
		scanEvents(roomID, room.State.Events)
		scanEvents(roomID, room.Timeline.Events)
	}
}

func (imp *Importer) readRoomCreatePredecessor(ctx context.Context, roomID id.RoomID) (predecessor string, checked bool, err error) {
	var create event.CreateEventContent
	err = imp.runtime.Client.StateEvent(ctx, roomID, event.StateCreate, "", &create)
	var httpErr mautrix.HTTPError
	if errors.Is(err, mautrix.MNotFound) || (errors.As(err, &httpErr) && httpErr.IsStatus(http.StatusNotFound)) || isRoomRefusal(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read Matrix room %s m.room.create: %w", roomID, err)
	}
	if create.Predecessor != nil {
		return create.Predecessor.RoomID.String(), true, nil
	}
	return "", true, nil
}

func (imp *Importer) followPredecessors(ctx context.Context, state *SyncState, checkedCreate map[string]bool) error {
	// A room can be replaced twice between two syncs, and the account may have
	// left the rooms before the last one. Ask them for their own predecessors.
	// A server can refuse that; such a room is not asked again.
	older := slices.Sorted(maps.Keys(state.RoomUpgrades))
	for i := 0; i < len(older); i++ {
		room := older[i]
		if checkedCreate[room] {
			continue
		}
		checkedCreate[room] = true
		pred, _, readErr := imp.readRoomCreatePredecessor(ctx, id.RoomID(room))
		if readErr != nil {
			return readErr
		}
		if pred != "" {
			state.recordUpgrade(pred, room, true)
			older = append(older, pred)
		}
	}
	return nil
}

func roomMatchesKnown(room string, knownRooms map[string]bool, upgrades map[string][]string) bool {
	if room == "" {
		return false
	}
	for _, candidate := range expandRoomUpgrades([]string{room}, upgrades) {
		if knownRooms[candidate] {
			return true
		}
	}
	return false
}

func (imp *Importer) resolveRoomSelection(
	ctx context.Context,
	snapshot, resp *mautrix.RespSync,
	archivedRooms []string,
	state *SyncState,
	opts ImportOptions,
) (effectiveRooms, effectiveExclude []string, err error) {
	knownRooms := make(map[string]bool, len(state.KnownRooms)+len(state.Rooms)+len(archivedRooms))
	for _, r := range state.KnownRooms {
		if r != "" {
			knownRooms[r] = true
		}
	}
	for r := range state.Rooms {
		if r != "" {
			knownRooms[r] = true
		}
	}
	for _, r := range archivedRooms {
		if r != "" {
			knownRooms[r] = true
		}
	}
	for _, r := range opts.SkipRooms {
		if r != "" {
			knownRooms[r] = true
		}
	}
	checkedCreate := make(map[string]bool, len(state.CheckedCreate))
	for _, r := range state.CheckedCreate {
		if r != "" {
			checkedCreate[r] = true
		}
	}

	collectRoomUpgrades(snapshot, state, knownRooms, checkedCreate)
	collectRoomUpgrades(resp, state, knownRooms, checkedCreate)

	hasFilters := len(opts.Rooms) > 0 || len(opts.ExcludeRooms) > 0 || len(opts.SkipRooms) > 0
	if hasFilters {
		var inspect []id.RoomID
		for _, syncResp := range []*mautrix.RespSync{snapshot, resp} {
			if syncResp == nil {
				continue
			}
			for roomID := range syncResp.Rooms.Join {
				if !checkedCreate[roomID.String()] {
					inspect = append(inspect, roomID)
				}
			}
		}
		slices.Sort(inspect)
		inspect = slices.Compact(inspect)
		for _, roomID := range inspect {
			pred, checked, readErr := imp.readRoomCreatePredecessor(ctx, roomID)
			if readErr != nil {
				return nil, nil, readErr
			}
			if checked {
				checkedCreate[roomID.String()] = true
			}
			if pred != "" {
				state.recordUpgrade(pred, roomID.String(), true)
			}
		}
	}

	if hasFilters {
		if err := imp.followPredecessors(ctx, state, checkedCreate); err != nil {
			return nil, nil, err
		}
		if state.NextBatch == "" {
			state.RoomUpgradesInitialized = true
		}
	}

	hasUnmatchedConfigured := func() bool {
		for _, r := range opts.ExcludeRooms {
			if !roomMatchesKnown(r, knownRooms, state.RoomUpgrades) && !slices.Contains(state.KnownExcluded, r) {
				return true
			}
		}
		for _, r := range opts.Rooms {
			if !roomMatchesKnown(r, knownRooms, state.RoomUpgrades) {
				return true
			}
		}
		return false
	}

	// Incremental /sync omits quiet joined rooms. If a configured filter entry
	// is not in knownRooms yet, or saved sync progress predates upgrade
	// discovery, ask /joined_rooms before validating filters.
	if hasFilters && state.NextBatch != "" && (!state.RoomUpgradesInitialized || hasUnmatchedConfigured()) {
		joined, joinedErr := imp.runtime.Client.JoinedRooms(ctx)
		var httpErr mautrix.HTTPError
		switch {
		case joinedErr == nil:
			var unchecked []id.RoomID
			for _, roomID := range joined.JoinedRooms {
				knownRooms[roomID.String()] = true
				if !checkedCreate[roomID.String()] {
					unchecked = append(unchecked, roomID)
				}
			}
			if !state.RoomUpgradesInitialized || hasUnmatchedConfigured() {
				slices.Sort(unchecked)
				checkedAll := true
				for _, roomID := range unchecked {
					pred, checked, readErr := imp.readRoomCreatePredecessor(ctx, roomID)
					if readErr != nil {
						return nil, nil, readErr
					}
					if checked {
						checkedCreate[roomID.String()] = true
					}
					if pred != "" {
						state.recordUpgrade(pred, roomID.String(), true)
						if err := imp.followPredecessors(ctx, state, checkedCreate); err != nil {
							return nil, nil, err
						}
					}
					if state.RoomUpgradesInitialized && !hasUnmatchedConfigured() {
						checkedAll = false
						break
					}
				}
				if checkedAll {
					state.RoomUpgradesInitialized = true
				}
			} else {
				state.RoomUpgradesInitialized = true
			}
		case errors.Is(joinedErr, mautrix.MNotFound) || (errors.As(joinedErr, &httpErr) && httpErr.IsStatus(http.StatusNotFound)):
			// Minimal mock servers may not serve /joined_rooms.
		default:
			return nil, nil, fmt.Errorf("list Matrix joined rooms: %w", joinedErr)
		}
	}

	var unknownExclude, unknownInclude []string
	var nextKnownExcluded []string
	seenExclude := make(map[string]bool, len(opts.ExcludeRooms))
	for _, r := range opts.ExcludeRooms {
		if seenExclude[r] {
			continue
		}
		seenExclude[r] = true
		if roomMatchesKnown(r, knownRooms, state.RoomUpgrades) || slices.Contains(state.KnownExcluded, r) {
			nextKnownExcluded = append(nextKnownExcluded, r)
		} else {
			unknownExclude = append(unknownExclude, r)
		}
	}
	seenInclude := make(map[string]bool, len(opts.Rooms))
	for _, r := range opts.Rooms {
		if seenInclude[r] {
			continue
		}
		seenInclude[r] = true
		if !roomMatchesKnown(r, knownRooms, state.RoomUpgrades) {
			unknownInclude = append(unknownInclude, r)
		}
	}

	if len(unknownExclude) > 0 || len(unknownInclude) > 0 {
		available := slices.Collect(maps.Keys(knownRooms))
		slices.Sort(available)
		unknown := unknownMatrixRoomsError(unknownExclude, unknownInclude, available)
		// Accounts share the filters, so the room may belong to another one.
		severalAccounts, listErr := imp.store.HasSeveralAccounts(ctx, SourceType)
		if listErr != nil {
			return nil, nil, fmt.Errorf("list Matrix accounts: %w", listErr)
		}
		if !severalAccounts {
			return nil, nil, unknown
		}
		logging.FromContext(ctx).Warn("Matrix room filter matches nothing in this account", "account", opts.UserID, "error", unknown)
	}

	knownList := slices.Collect(maps.Keys(knownRooms))
	slices.Sort(knownList)
	state.KnownRooms = knownList
	slices.Sort(nextKnownExcluded)
	state.KnownExcluded = nextKnownExcluded
	checkedList := slices.Collect(maps.Keys(checkedCreate))
	slices.Sort(checkedList)
	state.CheckedCreate = checkedList

	effectiveRooms = expandRoomUpgrades(opts.Rooms, state.ConfirmedUpgrades)
	effectiveExclude = expandRoomUpgrades(combinedExcludeRooms(opts), state.RoomUpgrades)
	return effectiveRooms, effectiveExclude, nil
}

func unknownMatrixRoomsError(unknownExclude, unknownInclude, available []string) error {
	var parts []string
	if len(unknownExclude) > 0 {
		parts = append(parts, formatUnknownMatrixRooms("exclude_rooms", unknownExclude, available))
	}
	if len(unknownInclude) > 0 {
		parts = append(parts, formatUnknownMatrixRooms("rooms", unknownInclude, available))
	}
	return fmt.Errorf("%w: %s", ErrUnknownRoom, strings.Join(parts, "; "))
}

func formatUnknownMatrixRooms(setting string, missing, available []string) string {
	entries := make([]string, 0, len(missing))
	for _, roomID := range missing {
		suggestions := suggestMatrixRoomIDs(roomID, available)
		if len(suggestions) > 0 {
			entries = append(entries, fmt.Sprintf("%q (did you mean %s?)", roomID, strings.Join(suggestions, ", ")))
		} else {
			entries = append(entries, strconv.Quote(roomID))
		}
	}
	return fmt.Sprintf("in %s: %s", setting, strings.Join(entries, ", "))
}

func suggestMatrixRoomIDs(want string, available []string) []string {
	norm := strings.ToLower(strings.TrimSpace(want))
	if norm == "" {
		return nil
	}
	allowTypo := utf8.RuneCountInString(norm) > 1
	var suggestions []string
	for _, candidate := range available {
		lc := strings.ToLower(candidate)
		if lc == norm || (allowTypo && namematch.AtMostOne(lc, norm)) {
			suggestions = append(suggestions, strconv.Quote(candidate))
		}
	}
	return suggestions
}

func roomIncluded(roomID string, include, exclude []string) bool {
	if slices.Contains(exclude, roomID) {
		return false
	}
	return len(include) == 0 || slices.Contains(include, roomID)
}

func (imp *Importer) directRooms(ctx context.Context) (map[id.RoomID]bool, error) {
	var direct event.DirectChatsEventContent
	if err := imp.runtime.Client.GetAccountData(ctx, event.AccountDataDirectChats.Type, &direct); err != nil {
		if errors.Is(err, mautrix.MNotFound) {
			return map[id.RoomID]bool{}, nil
		}
		return nil, fmt.Errorf("load Matrix direct-chat map: %w", err)
	}
	out := map[id.RoomID]bool{}
	for _, rooms := range direct {
		for _, roomID := range rooms {
			out[roomID] = true
		}
	}
	return out, nil
}

func (imp *Importer) importRoom(ctx context.Context, sourceID, syncID int64, roomID id.RoomID, room *mautrix.SyncJoinedRoom, nextBatch string, direct bool, state *SyncState, opts ImportOptions, sum *ImportSummary) error {
	defer imp.runtime.releaseRoom(roomID)
	rs := state.Rooms[roomID.String()]
	hadRoomState := rs != nil && rs.SyncedTo != ""
	gapTo := ""
	newRoom := rs == nil || opts.Full
	if newRoom {
		rs = &RoomState{}
		state.Rooms[roomID.String()] = rs
	} else {
		gapTo = rs.SyncedTo
	}
	roomType := "group_chat"
	if direct {
		roomType = "direct_chat"
	}
	if name, changed := syncedRoomTitle(room); changed {
		rs.PendingTitle = &name
	}
	var title string
	if rs.PendingTitle != nil {
		if *rs.PendingTitle == "" {
			var err error
			*rs.PendingTitle, err = imp.roomTitle(ctx, roomID)
			if err != nil {
				return err
			}
		}
		title = *rs.PendingTitle
	}
	imp.memberNames = make(map[id.UserID]string)
	members, memberNames, err := imp.members(ctx, roomID)
	if err != nil {
		return err
	}
	// Keep the newest available name. State precedes the timeline.
	for _, evt := range slices.Backward(room.Timeline.Events) {
		if err := imp.rememberMember(ctx, evt); err != nil {
			return err
		}
	}
	for _, evt := range slices.Backward(room.State.Events) {
		if err := imp.rememberMember(ctx, evt); err != nil {
			return err
		}
	}
	if newRoom {
		// Save the first boundary before checkpointing any archived events.
		rs.PrevBatch, rs.SyncedTo = room.Timeline.PrevBatch, nextBatch
	}
	// Current membership makes a useful initial fallback title, but an
	// incremental /sync usually omits room state. Do not replace a previously
	// archived room name with the member list on every incremental run.
	if title == "" && (rs.PendingTitle != nil || !hadRoomState || opts.Full) {
		const maxNames = 5
		title = textutil.StripImportControlsLine(strings.Join(memberNames[:min(len(memberNames), maxNames)], ", "))
		if remaining := len(memberNames) - maxNames; remaining > 0 {
			title += fmt.Sprintf(" and %d other", remaining)
			if remaining > 1 {
				title += "s"
			}
		}
	}
	convID, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, roomID.String(), roomType, title)
	if err != nil {
		return fmt.Errorf("ensure Matrix room %s: %w", roomID, err)
	}
	if rs.PendingTitle != nil && title == "" {
		if err := imp.store.SetConversationTitle(ctx, sourceID, convID, ""); err != nil {
			return fmt.Errorf("clear Matrix room %s title: %w", roomID, err)
		}
	}
	rs.PendingTitle = nil
	if err := imp.store.ReplaceConversationParticipantsContext(ctx, convID, members); err != nil {
		return fmt.Errorf("replace Matrix room members: %w", err)
	}
	if err := imp.store.SetConversationMemberCountContext(ctx, convID, len(members)); err != nil {
		return err
	}
	conversation := attachmentpolicy.Conversation{Type: roomType, ParticipantCount: len(members)}
	deferred, err := decodeDeferredRelations(rs.DeferredRelations)
	if err != nil {
		return fmt.Errorf("decode deferred Matrix relations for room %s: %w", roomID, err)
	}
	deferredIDs := make(map[id.EventID]struct{}, len(deferred))
	for _, evt := range deferred {
		deferredIDs[evt.ID] = struct{}{}
	}
	rememberDeferred := func(evt *event.Event) error {
		if evt == nil || evt.ID == "" {
			return nil
		}
		evt.RoomID = roomID
		if _, exists := deferredIDs[evt.ID]; exists {
			return nil
		}
		raw, marshalErr := json.Marshal(evt, json.Deterministic(true))
		if marshalErr != nil {
			return fmt.Errorf("encode deferred Matrix relation %s: %w", evt.ID, marshalErr)
		}
		deferred = append(deferred, evt)
		deferredIDs[evt.ID] = struct{}{}
		rs.DeferredRelations = append(rs.DeferredRelations, string(raw))
		return nil
	}
	forgetDeferred := func(eventID id.EventID) error {
		if _, exists := deferredIDs[eventID]; !exists {
			return nil
		}
		delete(deferredIDs, eventID)
		kept := deferred[:0]
		for _, candidate := range deferred {
			if candidate.ID != eventID {
				kept = append(kept, candidate)
			}
		}
		deferred = kept
		rs.DeferredRelations = rs.DeferredRelations[:0]
		for _, candidate := range deferred {
			raw, err := json.Marshal(candidate, json.Deterministic(true))
			if err != nil {
				return fmt.Errorf("encode retained Matrix relation %s: %w", candidate.ID, err)
			}
			rs.DeferredRelations = append(rs.DeferredRelations, string(raw))
		}
		return nil
	}
	persist := func(evt *event.Event) error {
		if evt != nil {
			evt.RoomID = roomID
		}
		err := imp.persistEvent(ctx, sourceID, convID, evt, conversation, opts, sum)
		if errors.Is(err, errRelationTargetMissing) {
			return rememberDeferred(evt)
		}
		return err
	}
	ingest := func(evt *event.Event) error {
		if evt != nil && evt.Unsigned.RedactedBecause != nil {
			if err := forgetDeferred(evt.ID); err != nil {
				return err
			}
		}
		if shouldDeferRelation(evt) {
			return rememberDeferred(evt)
		}
		return persist(evt)
	}
	for _, evt := range room.Timeline.Events {
		if err := ingest(evt); err != nil {
			return err
		}
	}
	// Save relations before the first history request. A failed page fetch
	// must not advance past work that needs an older target.
	if err := imp.checkpoint(ctx, syncID, state, sum); err != nil {
		return err
	}
	saveProgress := func(string) error { return imp.checkpoint(ctx, syncID, state, sum) }
	saveGap := func(end string) error {
		if end != "" {
			rs.GapFrom = end
		}
		return saveProgress(end)
	}
	hadGap := rs.GapFrom != ""
	if hadGap {
		// An earlier run stopped inside this gap. Finish it from the saved page;
		// that run had archived everything after the gap, through GapTo.
		if err := imp.paginate(ctx, roomID, rs.GapFrom, gapTo, ingest, saveGap); err != nil {
			return err
		}
		gapTo, rs.SyncedTo, rs.GapFrom, rs.GapTo = rs.GapTo, rs.GapTo, "", ""
	}
	if gapTo != "" && (hadGap || room.Timeline.Limited) {
		// The previous sync token stops the walk where this room's archive ends.
		start := room.Timeline.PrevBatch
		if start == "" {
			start = nextBatch
		}
		rs.GapFrom, rs.GapTo = start, nextBatch
		if err := saveProgress(""); err != nil {
			return err
		}
		if err := imp.paginate(ctx, roomID, start, gapTo, ingest, saveGap); err != nil {
			return err
		}
	}
	rs.SyncedTo, rs.GapFrom, rs.GapTo = nextBatch, "", ""
	if err := imp.checkpoint(ctx, syncID, state, sum); err != nil {
		return err
	}
	if !rs.Backfilled {
		if err := imp.paginate(ctx, roomID, rs.PrevBatch, "", ingest, func(end string) error {
			rs.PrevBatch = end
			return saveProgress(end)
		}); err != nil {
			return err
		}
	}
	// /messages walks from new to old, so a relation may arrive before its
	// target. Replay all relations after the history is present, oldest first,
	// so neither an original body nor an older edit can overwrite the latest.
	slices.SortFunc(deferred, compareRelations)
	for _, evt := range deferred {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := imp.persistEvent(ctx, sourceID, convID, evt, conversation, opts, sum); err != nil {
			if errors.Is(err, errRelationTargetMissing) {
				sum.RelationsUnresolved++
				continue
			}
			return err
		}
	}
	if err := imp.resolvePendingReplies(ctx, sourceID, convID, sum); err != nil {
		return err
	}
	rs.Backfilled = true
	rs.DeferredRelations = nil
	sum.RoomsProcessed++
	if opts.Progress != nil {
		opts.Progress(fmt.Sprintf("%s: %d members", roomID, len(members)))
	}
	return imp.checkpoint(ctx, syncID, state, sum)
}

func compareRelations(a, b *event.Event) int {
	if priority := cmp.Compare(relationReplayPriority(a), relationReplayPriority(b)); priority != 0 {
		return priority
	}
	if a.Timestamp != b.Timestamp {
		return cmp.Compare(a.Timestamp, b.Timestamp)
	}
	return strings.Compare(a.ID.String(), b.ID.String())
}

func relationReplayPriority(evt *event.Event) int {
	if evt != nil && evt.Type == event.EventRedaction {
		return 1
	}
	return 0
}

func (imp *Importer) resolvePendingReplies(ctx context.Context, sourceID, convID int64, sum *ImportSummary) error {
	var afterID int64
	for {
		replies, err := imp.store.ListUnresolvedMessageRepliesAfterContext(ctx, sourceID, SourceType, afterID, pageSize, convID)
		if err != nil || len(replies) == 0 {
			return err
		}
		for _, reply := range replies {
			afterID = reply.MessageID
			var metadata struct {
				Target id.EventID `json:"referenced_message_id"`
			}
			if err := json.Unmarshal([]byte(reply.Metadata), &metadata); err != nil {
				return err
			}
			if metadata.Target == "" {
				continue
			}
			err = imp.resolveDeferredReply(ctx, sourceID, convID, &event.Event{ID: id.EventID(reply.SourceMessageID)}, metadata.Target)
			if errors.Is(err, errRelationTargetMissing) {
				sum.RelationsUnresolved++
			} else if err != nil {
				return err
			}
		}
	}
}

func (imp *Importer) resolveDeferredReply(ctx context.Context, sourceID, convID int64, evt *event.Event, target id.EventID) error {
	found, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{evt.ID.String(), target.String()})
	if err != nil {
		return err
	}
	messageID, targetID := found[evt.ID.String()], found[target.String()]
	if messageID == 0 || targetID == 0 {
		return errRelationTargetMissing
	}
	targetMessage, err := imp.store.GetMessageRelationTarget(ctx, targetID)
	if err != nil {
		return err
	}
	if targetMessage.ConversationID != convID {
		return nil
	}
	return imp.store.SetMessageReplyContext(ctx, messageID, targetID)
}

// paginate walks room history backward from `from`, stopping at `to` when set.
func (imp *Importer) paginate(ctx context.Context, roomID id.RoomID, from, to string, ingest func(*event.Event) error, saved func(end string) error) error {
	for from != "" {
		page, err := imp.runtime.Client.Messages(ctx, roomID, from, to, mautrix.DirectionBackward, nil, pageSize)
		if err != nil {
			return fmt.Errorf("read Matrix room %s history: %w", roomID, roomRequestError(err))
		}
		// Backward pagination already returns newest events first.
		for _, evt := range page.Chunk {
			if err := imp.rememberMember(ctx, evt); err != nil {
				return err
			}
		}
		for _, evt := range slices.Backward(page.Chunk) {
			if err := ingest(evt); err != nil {
				return err
			}
		}
		// An empty page with an end token can still precede older history.
		if page.End == "" || page.End == from {
			return saved("")
		}
		from = page.End
		if err := saved(from); err != nil {
			return err
		}
	}
	return nil
}

type pollText struct {
	event.MSC1767Message
}

func (p *pollText) message() *event.MessageEventContent {
	return &event.MessageEventContent{MsgType: event.MsgText, Body: strings.TrimSpace(p.GetText())}
}

// Keep the rendered message unexported so mautrix won't merge its fields
// into the original poll JSON when archiving or deferring an event.
type parsedPoll struct {
	message *event.MessageEventContent
}

func messageContent(evt *event.Event) *event.MessageEventContent {
	if evt.Type != event.EventUnstablePollStart {
		return evt.Content.AsMessage()
	}
	if poll, ok := evt.Content.Parsed.(*parsedPoll); ok {
		return poll.message
	}
	msg := decodePoll(evt)
	evt.Content.Parsed = &parsedPoll{message: msg}
	return msg
}

func decodePoll(evt *event.Event) *event.MessageEventContent {
	var poll struct {
		pollText

		RelatesTo  *event.RelatesTo `json:"m.relates_to"`
		NewContent *pollText        `json:"m.new_content"`
	}
	if json.Unmarshal(evt.Content.VeryRaw, &poll) != nil {
		return nil
	}
	msg := poll.message()
	msg.RelatesTo = poll.RelatesTo
	if msg.RelatesTo != nil && msg.RelatesTo.Type == event.RelReplace {
		if msg.RelatesTo.EventID == "" || poll.NewContent == nil {
			return nil
		}
		msg.NewContent = poll.NewContent.message()
		if msg.NewContent.Body == "" {
			return nil
		}
	} else if msg.Body == "" {
		return nil
	}
	return msg
}

// Skip unsupported or malformed payloads without stopping the sync.
func parseContent(evt *event.Event) bool {
	if evt.Type == event.EventUnstablePollStart {
		return messageContent(evt) != nil
	}
	if evt.Content.Parsed != nil {
		return true
	}
	if evt.Content.ParseRaw(evt.Type) != nil {
		// ParseRaw leaves a partial value behind on failure.
		evt.Content.Parsed = nil
		return false
	}
	return true
}

func shouldDeferRelation(evt *event.Event) bool {
	if evt == nil {
		return false
	}
	switch evt.Type {
	case event.EventReaction, event.EventRedaction:
		return true
	case event.EventMessage, event.EventSticker, event.EventUnstablePollStart:
		if !parseContent(evt) {
			return false
		}
		return messageContent(evt).RelatesTo.GetReplaceID() != ""
	default:
		return false
	}
}

func decodeDeferredRelations(rawEvents []string) ([]*event.Event, error) {
	events := make([]*event.Event, 0, len(rawEvents))
	for _, raw := range rawEvents {
		evt, err := decodeArchivedEvent([]byte(raw))
		if err != nil {
			return nil, err
		}
		events = append(events, evt)
	}
	return events, nil
}

// checkpoint also saves the progress of a run that was just canceled.
func (imp *Importer) checkpoint(ctx context.Context, syncID int64, state *SyncState, sum *ImportSummary) error {
	blob, err := state.marshal()
	if err != nil {
		return err
	}
	return imp.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &store.Checkpoint{
		PageToken: blob, MessagesProcessed: sum.MessagesProcessed, MessagesAdded: sum.MessagesAdded,
		MessagesUpdated: sum.MessagesUpdated, ErrorsCount: sum.ErrorsCount,
	})
}

// A name in the timeline supersedes state. An alias alone or a cleared
// name needs a state lookup because incremental sync omits unchanged fields.
func syncedRoomTitle(room *mautrix.SyncJoinedRoom) (string, bool) {
	aliasChanged := false
	for _, events := range [][]*event.Event{room.Timeline.Events, room.State.Events} {
		for _, evt := range slices.Backward(events) {
			switch evt.Type {
			case event.StateRoomName:
				if parseContent(evt) {
					return strings.TrimSpace(textutil.StripImportControlsLine(evt.Content.AsRoomName().Name)), true
				}
			case event.StateCanonicalAlias:
				aliasChanged = true
			}
		}
	}
	return "", aliasChanged
}

func (imp *Importer) readRoomState(ctx context.Context, roomID id.RoomID, kind event.Type) (content map[string]any, err error) {
	err = imp.runtime.Client.StateEvent(ctx, roomID, kind, "", &content)
	var httpErr mautrix.HTTPError
	if err == nil || errors.Is(err, mautrix.MNotFound) || (errors.As(err, &httpErr) && httpErr.IsStatus(http.StatusNotFound)) {
		return content, nil
	}
	return nil, fmt.Errorf("read Matrix room %s %s: %w", roomID, kind, roomRequestError(err))
}

func (imp *Importer) roomTitle(ctx context.Context, roomID id.RoomID) (string, error) {
	content, err := imp.readRoomState(ctx, roomID, event.StateRoomName)
	if err != nil {
		return "", err
	}
	name, _ := content["name"].(string)
	if title := strings.TrimSpace(textutil.StripImportControlsLine(name)); title != "" {
		return title, nil
	}
	content, err = imp.readRoomState(ctx, roomID, event.StateCanonicalAlias)
	alias, _ := content["alias"].(string)
	return strings.TrimSpace(textutil.StripImportControlsLine(alias)), err
}

func (imp *Importer) members(ctx context.Context, roomID id.RoomID) ([]store.ConversationParticipantRef, []string, error) {
	resp, err := imp.runtime.Client.JoinedMembers(ctx, roomID)
	if err != nil {
		return nil, nil, fmt.Errorf("list Matrix room %s members: %w", roomID, roomRequestError(err))
	}
	refs := make([]store.ConversationParticipantRef, 0, len(resp.Joined))
	names := make([]string, 0, len(resp.Joined))
	for userID, member := range resp.Joined {
		imp.memberNames[userID] = member.DisplayName
		pid, err := imp.participant(ctx, userID, member.DisplayName)
		if err != nil {
			return nil, nil, err
		}
		refs = append(refs, store.ConversationParticipantRef{ParticipantID: pid, Role: "member"})
		if userID != imp.runtime.Client.UserID {
			name := strings.TrimSpace(member.DisplayName)
			if name == "" {
				name = userID.String()
			}
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return refs, names, nil
}

// Invites and kicks can supply a name chosen by someone else.
func joinedName(member *event.MemberEventContent) string {
	if member.Membership != event.MembershipJoin {
		return ""
	}
	return strings.TrimSpace(textutil.StripImportControlsLine(member.Displayname))
}

func (imp *Importer) rememberMember(ctx context.Context, evt *event.Event) error {
	if evt == nil || evt.Type != event.StateMember || evt.StateKey == nil || *evt.StateKey == "" || evt.Unsigned.RedactedBecause != nil || !parseContent(evt) {
		return nil
	}
	name := joinedName(evt.Content.AsMember())
	if prev := evt.Unsigned.PrevContent; name == "" && prev != nil {
		if prev.Parsed != nil || prev.ParseRaw(event.StateMember) == nil {
			name = joinedName(prev.AsMember())
		}
	}
	userID := id.UserID(*evt.StateKey)
	if _, known := imp.memberNames[userID]; name == "" || known {
		return nil
	}
	imp.memberNames[userID] = name
	// A prior sync may already have archived this sender without a name.
	pid, _, err := imp.store.ParticipantByIdentifierContext(ctx, SourceType, userID.String())
	if err != nil || pid == 0 {
		return err
	}
	_, err = imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, userID.String(), name)
	return err
}

func (imp *Importer) participant(ctx context.Context, userID id.UserID, displayName string) (int64, error) {
	if pid := imp.users[userID]; pid != 0 {
		return pid, nil
	}
	pid, err := imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, userID.String(), displayName)
	if err != nil {
		return 0, fmt.Errorf("ensure Matrix participant %s: %w", userID, err)
	}
	imp.users[userID] = pid
	return pid, nil
}

func (imp *Importer) persistEvent(ctx context.Context, sourceID, convID int64, evt *event.Event, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	if evt == nil || evt.ID == "" {
		return nil
	}
	if evt.Unsigned.RedactedBecause != nil {
		target := evt.ID
		if evt.Type == event.EventRedaction {
			// Redacting a redaction does not undo it; apply the original target.
			redaction := *evt
			redaction.Unsigned.RedactedBecause = nil
			parseContent(&redaction)
			target = redaction.Redacts
			if target == "" {
				target = redaction.Content.AsRedaction().Redacts
			}
			if target == "" {
				return nil
			}
		}
		_, err := imp.redact(ctx, sourceID, convID, evt.RoomID, target, conversation, opts, sum)
		return err
	}
	if !parseContent(evt) {
		sum.EventsSkipped++
		return nil
	}
	raw, err := json.Marshal(evt, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode Matrix event %s: %w", evt.ID, err)
	}
	if evt.Type == event.EventEncrypted {
		return imp.persistMessage(ctx, sourceID, convID, evt, raw, encryptedPlaceholder, nil, conversation, opts, sum)
	}
	return imp.persistPlainEvent(ctx, sourceID, convID, evt, raw, conversation, opts, sum)
}

func (imp *Importer) persistPlainEvent(ctx context.Context, sourceID, convID int64, evt *event.Event, raw []byte, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	switch evt.Type {
	case event.EventMessage, event.EventSticker, event.EventUnstablePollStart:
		content := mediaContent(evt)
		if target := content.RelatesTo.GetReplaceID(); target != "" {
			if content.NewContent == nil {
				return nil
			}
			return imp.persistEdit(ctx, sourceID, convID, evt, target, content.NewContent, conversation, opts, sum)
		}
		return imp.persistMessage(ctx, sourceID, convID, evt, raw, messageBody(messageContent(evt)), content, conversation, opts, sum)
	case event.EventRedaction:
		target := evt.Redacts
		if target == "" {
			target = evt.Content.AsRedaction().Redacts
		}
		if target == "" {
			return nil
		}
		handled, err := imp.redact(ctx, sourceID, convID, evt.RoomID, target, conversation, opts, sum)
		if err == nil && !handled {
			return errRelationTargetMissing
		}
		return err
	case event.EventReaction:
		return imp.persistReaction(ctx, sourceID, convID, evt)
	}
	return nil
}

// redact applies a Matrix redaction to whatever archived item the event ID
// names in this room, and reports whether it found one.
func (imp *Importer) redact(ctx context.Context, sourceID, convID int64, roomID id.RoomID, target id.EventID, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) (bool, error) {
	deleted, err := imp.store.DeleteReactionBySourceID(ctx, sourceID, convID, target.String())
	if err != nil {
		return deleted, err
	}
	if !deleted {
		if deleted, err = imp.store.DeleteMatrixPendingEdit(ctx, convID, target.String()); err != nil {
			return false, err
		}
	}
	found, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{target.String()})
	if err != nil {
		return false, err
	}
	if messageID := found[target.String()]; messageID != 0 {
		message, err := imp.store.GetMessageRelationTarget(ctx, messageID)
		if err != nil || message.ConversationID != convID {
			return true, err
		}
		if err := imp.store.MarkMessageDeletedContext(ctx, sourceID, target.String()); err != nil {
			return true, err
		}
		deleted = true
	}
	messageID, err := imp.store.MessageIDByMetadataValue(ctx, convID, editEventKey, target.String())
	if err != nil || messageID == 0 {
		return deleted, err
	}
	return true, imp.restoreAfterEditRedaction(ctx, sourceID, roomID, messageID, target, conversation, opts, sum)
}

func messageBody(content *event.MessageEventContent) string {
	if content == nil {
		return ""
	}
	if content.RelatesTo.GetReplyTo() != "" {
		// A reply's quoted fallback belongs to the message it quotes.
		withoutFallback := *content
		withoutFallback.RemoveReplyFallback()
		withoutFallback.Body = event.TrimReplyFallbackText(withoutFallback.Body)
		content = &withoutFallback
	}
	if content.MsgType.IsText() {
		if content.Format == event.FormatHTML && content.FormattedBody != "" {
			return textutil.StripImportControls(formattedText(content.FormattedBody))
		}
		return textutil.StripImportControls(content.Body)
	}
	var label string
	switch content.MsgType {
	case event.MsgLocation:
		label = content.Body
		if uri := strings.TrimSpace(content.GeoURI); uri != "" && !slices.Contains(strings.Fields(label), uri) {
			label = strings.TrimSpace(label + " " + uri)
		}
		return textutil.StripImportControls(label)
	case event.MsgImage:
		label = "[image]"
	case event.MsgVideo:
		label = "[video]"
	case event.MsgAudio:
		label = "[audio]"
	case event.MsgFile:
		label = "[file: " + content.GetFileName() + "]"
	default:
		return textutil.StripImportControls(content.Body)
	}
	if caption := content.GetCaption(); caption != "" {
		label += " " + caption
	}
	return textutil.StripImportControls(label)
}

func (imp *Importer) persistMessage(ctx context.Context, sourceID, convID int64, evt *event.Event, raw []byte, body string, content *event.MessageEventContent, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	var replyToMessageID int64
	replyTargetMissing := false
	if content != nil && content.RelatesTo != nil {
		if reply := content.RelatesTo.GetReplyTo(); reply != "" {
			found, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{reply.String()})
			if err != nil {
				return err
			}
			replyToMessageID = found[reply.String()]
			if replyToMessageID == 0 {
				replyTargetMissing = true
			} else {
				target, err := imp.store.GetMessageRelationTarget(ctx, replyToMessageID)
				if err != nil {
					return err
				}
				if target.ConversationID != convID {
					replyToMessageID = 0
				}
			}
		}
	}
	existing, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{evt.ID.String()})
	if err != nil {
		return err
	}
	if existingID := existing[evt.ID.String()]; existingID != 0 && !evt.Mautrix.WasEncrypted {
		// Matrix events never change, so only a reply link or the media an
		// interrupted run did not record may still be missing.
		if content != nil && content.MsgType.IsMedia() {
			if err := imp.recordMissingMedia(ctx, existingID, conversation, opts, sum); err != nil {
				return err
			}
		}
		if replyToMessageID != 0 {
			return imp.store.SetMessageReplyContext(ctx, existingID, replyToMessageID)
		}
		if replyTargetMissing {
			return imp.rememberPendingReply(ctx, existingID, content.RelatesTo.GetReplyTo())
		}
		return nil
	}
	senderID, err := imp.participant(ctx, evt.Sender, imp.memberNames[evt.Sender])
	if err != nil {
		return err
	}
	when, dated := eventTime(evt)
	msg := &store.Message{
		ConversationID: convID, SourceID: sourceID, SourceMessageID: evt.ID.String(), MessageType: SourceType,
		SentAt: sql.NullTime{Time: when, Valid: dated}, ReceivedAt: sql.NullTime{Time: when, Valid: dated},
		SenderID: sql.NullInt64{Int64: senderID, Valid: senderID != 0}, IsFromMe: evt.Sender == imp.runtime.Client.UserID,
		Snippet: sql.NullString{String: snippet(body), Valid: body != ""}, SizeEstimate: int64(len(body)),
	}
	existingID := existing[evt.ID.String()]
	var matrix store.MatrixPersist
	if evt.Mautrix.WasEncrypted {
		// Decrypted content only ever replaces its own placeholder.
		if existingID == 0 {
			return store.ErrMatrixPlaceholderGone
		}
		matrix.Placeholder = existingID
	} else if evt.Type == event.EventEncrypted {
		matrix.SessionID = evt.Content.AsEncrypted().SessionID.String()
	}
	messageID, err := imp.store.PersistMatrixMessageContext(ctx, &store.MessagePersistData{
		Message: msg, BodyText: sql.NullString{String: body, Valid: body != ""}, RawMIME: raw, RawFormat: rawFormat,
		IndexStoredFTS: true, PreserveLabels: true,
	}, matrix)
	if err != nil {
		return fmt.Errorf("persist Matrix event %s: %w", evt.ID, err)
	}
	if evt.Type == event.EventEncrypted && existingID == 0 {
		imp.added[messageID] = true
	}
	// The message is written first; an interrupted run records its media when the event is read again.
	if content != nil && content.MsgType.IsMedia() {
		if err := imp.persistMedia(ctx, messageID, content, evt.Type, conversation, opts, sum); err != nil {
			return fmt.Errorf("persist Matrix media %s: %w", evt.ID, err)
		}
	}
	if replyToMessageID != 0 {
		if err := imp.store.SetMessageReplyContext(ctx, messageID, replyToMessageID); err != nil {
			return err
		}
	} else if replyTargetMissing {
		if err := imp.rememberPendingReply(ctx, messageID, content.RelatesTo.GetReplyTo()); err != nil {
			return err
		}
	}
	if !evt.Mautrix.WasEncrypted || !imp.added[existingID] {
		sum.MessagesProcessed++
	}
	if evt.Mautrix.WasEncrypted {
		sum.Recovered++
		if existingID != 0 {
			sum.MessagesUpdated++
		}
	} else {
		sum.MessagesAdded++
	}
	return nil
}

func (imp *Importer) rememberPendingReply(ctx context.Context, messageID int64, target id.EventID) error {
	metadata, err := imp.mergedMetadata(ctx, messageID, map[string]any{"referenced_message_id": target.String()})
	if err != nil {
		return err
	}
	return imp.store.SetMessageMetadataContext(ctx, messageID, sql.NullString{String: string(metadata), Valid: true})
}

// editEventKey names the message metadata field holding the applied edit, so
// a later redaction of that edit can find its message.
const editEventKey = "matrix_edit_event_id"

const editTSKey = "matrix_edit_ts"

// Keep recent edits while a message's key is missing, without growing its metadata indefinitely.
const maxPendingEdits = 32

type appliedEdit struct {
	EventID string `json:"matrix_edit_event_id"`
	TS      int64  `json:"matrix_edit_ts"`
}

func (e appliedEdit) olderThan(evt *event.Event) bool {
	return e.EventID == "" || e.TS < evt.Timestamp || (e.TS == evt.Timestamp && e.EventID < evt.ID.String())
}

func (imp *Importer) persistEdit(ctx context.Context, sourceID, convID int64, evt *event.Event, target id.EventID, content *event.MessageEventContent, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	messageID, original, err := imp.editTarget(ctx, sourceID, convID, target)
	if err != nil {
		return err
	}
	if messageID == 0 {
		return errRelationTargetMissing
	}
	if !editAllowed(original, evt) {
		return nil
	}
	if original.Type == event.EventEncrypted {
		raw, err := json.Marshal(evt, json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("encode Matrix edit %s: %w", evt.ID, err)
		}
		if err := imp.store.QueueMatrixPendingEdit(ctx, messageID, evt.ID.String(), evt.Timestamp, raw, maxPendingEdits); err != nil {
			return err
		}
		return errRelationTargetMissing
	}
	current, err := imp.appliedEdit(ctx, messageID)
	if err != nil || !current.olderThan(evt) {
		return err
	}
	return imp.applyEdit(ctx, messageID, editedBody(original, messageContent(evt).NewContent), content, original.Type, appliedEdit{EventID: evt.ID.String(), TS: evt.Timestamp}, conversation, opts, sum)
}

func (imp *Importer) editTarget(ctx context.Context, sourceID, convID int64, target id.EventID) (int64, *event.Event, error) {
	found, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{target.String()})
	if err != nil {
		return 0, nil, err
	}
	messageID := found[target.String()]
	if messageID == 0 {
		return 0, nil, nil
	}
	targetMessage, err := imp.store.GetMessageRelationTarget(ctx, messageID)
	if err != nil {
		return 0, nil, err
	}
	if targetMessage.ConversationID != convID {
		return messageID, nil, nil
	}
	original, err := imp.archivedEvent(ctx, messageID)
	if err != nil {
		return 0, nil, err
	}
	return messageID, original, nil
}

// editAllowed reports whether persistEdit would apply or queue edit. An
// encrypted target can only be checked for sender until it is recovered.
func editAllowed(original, edit *event.Event) bool {
	if original == nil || original.Type == event.EventEncrypted {
		return original != nil && original.Sender == edit.Sender
	}
	return validReplacement(original, edit)
}

// validReplacement applies Matrix's replacement rules: same sender and event
// type, no state events, no edit of an edit.
func validReplacement(original, edit *event.Event) bool {
	if original.Sender != edit.Sender || original.Type != edit.Type || original.StateKey != nil || edit.StateKey != nil {
		return false
	}
	return messageContent(original).RelatesTo.GetReplaceID() == ""
}

// editedBody renders an edit's new content with the original's relation,
// which Matrix keeps for replacements, so a reply's quoted fallback stays out.
func editedBody(original *event.Event, content *event.MessageEventContent) string {
	withRelation := *content
	withRelation.RelatesTo = messageContent(original).RelatesTo
	return messageBody(&withRelation)
}

func decodeArchivedEvent(raw []byte) (*event.Event, error) {
	var evt event.Event
	if err := json.Unmarshal(raw, &evt); err != nil {
		return nil, err
	}
	return &evt, nil
}

var errReadArchivedEvent = errors.New("read archived Matrix event")

func (imp *Importer) archivedEvent(ctx context.Context, messageID int64) (*event.Event, error) {
	raw, err := imp.store.GetMessageRawContext(ctx, messageID)
	if err != nil {
		return nil, fmt.Errorf("%w %d: %w", errReadArchivedEvent, messageID, err)
	}
	original, err := decodeArchivedEvent(raw)
	if err != nil {
		return nil, fmt.Errorf("decode archived Matrix event %d: %w", messageID, err)
	}
	if _, supported := event.TypeMap[original.Type]; supported && !parseContent(original) {
		return nil, fmt.Errorf("parse archived Matrix event %s: invalid content", original.ID)
	}
	return original, nil
}

func (imp *Importer) appliedEdit(ctx context.Context, messageID int64) (appliedEdit, error) {
	var edit appliedEdit
	metadata, err := imp.store.GetMessageMetadataContext(ctx, messageID)
	if err != nil || !metadata.Valid {
		return edit, err
	}
	if err := json.Unmarshal([]byte(metadata.String), &edit); err != nil {
		return edit, fmt.Errorf("decode Matrix edit metadata for message %d: %w", messageID, err)
	}
	return edit, nil
}

func (imp *Importer) applyEdit(ctx context.Context, messageID int64, body string, content *event.MessageEventContent, eventType event.Type, edit appliedEdit, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	var selected any = content
	if !content.MsgType.IsMedia() {
		selected = map[string]any{"msgtype": content.MsgType}
	}
	metadata, err := imp.mergedMetadata(ctx, messageID, map[string]any{editEventKey: edit.EventID, editTSKey: edit.TS, "matrix_media_content": selected, "matrix_media_content_version": 1})
	if err != nil {
		return err
	}
	return imp.selectMediaVersion(ctx, messageID, body, content, eventType, metadata, true, conversation, opts, sum)
}

// replayPendingEdits applies the edits queued while a recovered message was encrypted.
func (imp *Importer) replayPendingEdits(ctx context.Context, sourceID, convID, messageID int64, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	edits, err := imp.store.MatrixPendingEdits(ctx, messageID)
	if err != nil {
		return err
	}
	for _, raw := range edits {
		evt, err := decodeArchivedEvent(raw)
		if err != nil {
			return fmt.Errorf("decode pending Matrix edit for message %d: %w", messageID, err)
		}
		if err := imp.persistEvent(ctx, sourceID, convID, evt, conversation, opts, sum); err != nil {
			return err
		}
	}
	return nil
}

// restoreAfterEditRedaction asks the homeserver for the original's surviving
// edits and shows the newest one, or the original text when none is left.
func (imp *Importer) restoreAfterEditRedaction(ctx context.Context, sourceID int64, roomID id.RoomID, messageID int64, redacted id.EventID, conversation attachmentpolicy.Conversation, opts ImportOptions, sum *ImportSummary) error {
	original, err := imp.archivedEvent(ctx, messageID)
	if err != nil {
		return err
	}
	var newest *event.Event
	var newestContent *event.MessageEventContent
	from := ""
	for {
		page, err := imp.runtime.Client.GetRelations(ctx, roomID, original.ID, &mautrix.ReqGetRelations{RelationType: event.RelReplace, From: from})
		if err != nil {
			return fmt.Errorf("list Matrix room %s edits of %s: %w", roomID, original.ID, roomRequestError(err))
		}
		type candidate struct {
			event      *event.Event
			content    *event.MessageEventContent
			claim      *megolmIndex
			ciphertext rollbackCiphertext
		}
		var prepared []candidate
		candidates := make(map[rollbackCiphertext]*event.Event)
		var conversationID int64
		for _, edit := range page.Chunk {
			var claim *megolmIndex
			var ciphertext rollbackCiphertext
			if edit == nil || edit.ID == redacted {
				continue
			}
			if edit.Type == event.EventEncrypted {
				edit.RoomID = roomID
				target, err := imp.store.GetMessageRelationTarget(ctx, messageID)
				if err != nil {
					return err
				}
				plain, index, decryptErr := imp.runtime.decryptWithIndex(ctx, edit)
				if decryptErr != nil {
					if err := imp.persistEvent(ctx, sourceID, target.ConversationID, edit, conversation, opts, &ImportSummary{}); err != nil {
						return err
					}
					continue
				}
				claim = &megolmIndex{session: edit.Content.AsEncrypted().SessionID, index: index}
				conversationID = target.ConversationID
				ciphertext, _ = rollbackCiphertextKey(edit)
				edit = plain
			}
			if !parseContent(edit) {
				continue
			}
			content := mediaContent(edit)
			if content.NewContent == nil || content.RelatesTo.GetReplaceID() != original.ID || !validReplacement(original, edit) {
				continue
			}
			if claim != nil {
				holder, err := imp.store.MatrixMegolmClaim(ctx, conversationID, claim.session.String(), claim.index)
				if err != nil {
					return err
				}
				if holder == "" {
					if last := candidates[ciphertext]; last == nil || compareRelations(last, edit) < 0 {
						candidates[ciphertext] = edit
					}
				}
			}
			prepared = append(prepared, candidate{edit, content, claim, ciphertext})
		}
		owners, err := imp.earlierRollbackCopies(ctx, sourceID, conversationID, roomID, candidates)
		if err != nil {
			return err
		}
		for _, item := range prepared {
			edit, content := item.event, item.content
			if item.claim != nil {
				if first := owners[item.ciphertext]; first != nil && compareRelations(first, edit) < 0 {
					continue
				}
				allowed, err := imp.claim(ctx, conversationID, *item.claim, edit.ID)
				if err != nil {
					return err
				}
				if !allowed {
					continue
				}
			}
			if newest == nil || (appliedEdit{EventID: newest.ID.String(), TS: newest.Timestamp}).olderThan(edit) {
				newest, newestContent = edit, content.NewContent
			}
		}
		if page.NextBatch == "" || page.NextBatch == from {
			break
		}
		from = page.NextBatch
	}
	if newest != nil {
		return imp.applyEdit(ctx, messageID, editedBody(original, messageContent(newest).NewContent), newestContent, original.Type, appliedEdit{EventID: newest.ID.String(), TS: newest.Timestamp}, conversation, opts, sum)
	}
	metadata, err := imp.mergedMetadata(ctx, messageID, map[string]any{editEventKey: nil, editTSKey: nil, "matrix_media_content": nil, "matrix_media_content_version": nil})
	if err != nil {
		return err
	}
	return imp.selectMediaVersion(ctx, messageID, messageBody(messageContent(original)), mediaContent(original), original.Type, metadata, false, conversation, opts, sum)
}

func (imp *Importer) persistReaction(ctx context.Context, sourceID, convID int64, evt *event.Event) error {
	relation := evt.Content.AsReaction().RelatesTo
	found, err := imp.store.MessageExistsBatchContext(ctx, sourceID, []string{relation.EventID.String()})
	if err != nil {
		return err
	}
	messageID := found[relation.EventID.String()]
	if messageID == 0 {
		return errRelationTargetMissing
	}
	target, err := imp.store.GetMessageRelationTarget(ctx, messageID)
	if err != nil {
		return err
	}
	if target.ConversationID != convID {
		return nil
	}
	participantID, err := imp.participant(ctx, evt.Sender, imp.memberNames[evt.Sender])
	if err != nil {
		return err
	}
	when, dated := eventTime(evt)
	if !dated {
		when = time.Now().UTC()
	}
	return imp.store.UpsertReactionWithSourceID(
		ctx,
		messageID, participantID, "emoji", reactionValue(relation.Key), evt.ID.String(), when,
	)
}

// maxReactionRunes is far above any emoji or bridge shortcode. Reactions are
// indexed by value, and PostgreSQL refuses an index entry of several kilobytes.
const maxReactionRunes = 256

func reactionValue(key string) string {
	return textcut.PrefixRunes(key, maxReactionRunes)
}

// eventTime returns the time an event claims, and whether to believe it. The
// sender's server sets it, and a year no calendar can hold would fail every
// later cache build.
func eventTime(evt *event.Event) (time.Time, bool) {
	when := time.UnixMilli(evt.Timestamp).UTC()
	_, latest := mime.PlausibleDateBounds(time.Now())
	return when, evt.Timestamp > 0 && !when.After(latest)
}

func snippet(body string) string {
	return textcut.PrefixRunes(body, 100)
}

func (imp *Importer) mergedMetadata(ctx context.Context, messageID int64, values map[string]any) ([]byte, error) {
	stored, err := imp.store.GetMessageMetadataContext(ctx, messageID)
	if err != nil {
		return nil, err
	}
	metadata := map[string]any{}
	if stored.Valid {
		if err := checkMediaContentVersion([]byte(stored.String)); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(stored.String), &metadata); err != nil {
			return nil, err
		}
	}
	for key, value := range values {
		if value == nil {
			delete(metadata, key)
		} else {
			metadata[key] = value
		}
	}
	return json.Marshal(metadata, json.Deterministic(true))
}
