package matrix

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"
)

type matrixSelectionFixture struct {
	store        *store.Store
	sourceID     int64
	client       *mautrix.Client
	syncHandler  func(since string) map[string]any
	createStates map[string]map[string]any
	joinedRooms  []string
	joinedCalls  int
}

func newMatrixSelectionFixture(t *testing.T) *matrixSelectionFixture {
	t.Helper()
	req := require.New(t)
	f := &matrixSelectionFixture{
		store:        testutil.NewTestStore(t),
		createStates: map[string]map[string]any{},
	}
	source, err := f.store.GetOrCreateSource(SourceType, "@archive:example.org")
	req.NoError(err)
	f.sourceID = source.ID

	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		raw, err := json.Marshal(f.syncHandler(r.URL.Query().Get("since")))
		if assert.NoError(t, err) {
			_, _ = w.Write(raw)
		}
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/messages", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"chunk":[],"end":""}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.create/", func(w http.ResponseWriter, r *http.Request) {
		content, ok := f.createStates[r.PathValue("room")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"not found"}`))
			return
		}
		raw, err := json.Marshal(content)
		if assert.NoError(t, err) {
			_, _ = w.Write(raw)
		}
	})
	mux.HandleFunc("GET /_matrix/client/v3/joined_rooms", func(w http.ResponseWriter, _ *http.Request) {
		f.joinedCalls++
		raw, err := json.Marshal(map[string]any{"joined_rooms": f.joinedRooms})
		if assert.NoError(t, err) {
			_, _ = w.Write(raw)
		}
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	req.NoError(err)
	f.client = client
	return f
}

func matrixMsgEvent(eventID, body string, ts int64) map[string]any {
	return map[string]any{
		"type":             "m.room.message",
		"event_id":         eventID,
		"sender":           "@member:example.org",
		"origin_server_ts": ts,
		"content":          map[string]any{"msgtype": "m.text", "body": body},
	}
}

func matrixCreateEvent(predecessor string) map[string]any {
	content := map[string]any{"room_version": "11"}
	if predecessor != "" {
		content["predecessor"] = map[string]any{"room_id": predecessor, "event_id": "$tombstone"}
	}
	return map[string]any{
		"type":      "m.room.create",
		"state_key": "",
		"event_id":  "$create",
		"sender":    "@admin:example.org",
		"content":   content,
	}
}

func matrixTombstoneEvent(replacement string) map[string]any {
	return map[string]any{
		"type":      "m.room.tombstone",
		"state_key": "",
		"event_id":  "$tombstone",
		"sender":    "@admin:example.org",
		"content":   map[string]any{"body": "Room upgraded", "replacement_room": replacement},
	}
}

func TestExcludedMatrixRoomStaysExcludedAfterUpgrade(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"create_predecessor", "tombstone", "state_event_lookup"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			req, check := require.New(t), assert.New(t)
			f := newMatrixSelectionFixture(t)
			phase := 0
			f.syncHandler = func(string) map[string]any {
				if phase == 0 {
					return map[string]any{
						"next_batch": "b1",
						"rooms": map[string]any{
							"join": map[string]any{
								"!public:example.org":  map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$pub1", "public", 1000)}}},
								"!private:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$priv1", "secret", 1000)}}},
							},
						},
					}
				}
				join := map[string]any{
					"!public:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$pub2", "public 2", 2000)}}},
				}
				newRoom := map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$priv2", "upgraded secret", 2000)}}}
				switch mode {
				case "create_predecessor":
					newRoom["state"] = map[string]any{"events": []any{matrixCreateEvent("!private:example.org")}}
				case "tombstone":
					join["!private:example.org"] = map[string]any{"timeline": map[string]any{"events": []any{matrixTombstoneEvent("!private-v2:example.org")}}}
				case "state_event_lookup":
					f.createStates["!private-v2:example.org"] = map[string]any{
						"room_version": "11",
						"predecessor":  map[string]any{"room_id": "!private:example.org"},
					}
				}
				join["!private-v2:example.org"] = newRoom
				return map[string]any{"next_batch": "b2", "rooms": map[string]any{"join": join}}
			}

			opts := ImportOptions{
				UserID:       "@archive:example.org",
				NoMedia:      true,
				ExcludeRooms: []string{"!private:example.org"},
			}
			_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
			req.NoError(err)

			phase = 1
			_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
			req.NoError(err)

			ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$pub1", "$pub2", "$priv1", "$priv2"})
			req.NoError(err)
			check.Contains(ids, "$pub1")
			check.Contains(ids, "$pub2")
			check.NotContains(ids, "$priv1")
			check.NotContains(ids, "$priv2", "upgraded replacement of excluded room must not be archived")
		})
	}
}

func TestExcludedMatrixRoomMultiHopUpgradePersistsAcrossFullSync(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := newMatrixSelectionFixture(t)
	phase := 0
	f.syncHandler = func(string) map[string]any {
		switch phase {
		case 0:
			return map[string]any{
				"next_batch": "b1",
				"rooms": map[string]any{
					"join": map[string]any{
						"!public:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$pub1", "public", 1000)}}},
						"!v1:example.org":     map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$s1", "s1", 1000)}}},
					},
				},
			}
		case 1:
			return map[string]any{
				"next_batch": "b2",
				"rooms": map[string]any{
					"join": map[string]any{
						"!v2:example.org": map[string]any{
							"state":    map[string]any{"events": []any{matrixCreateEvent("!v1:example.org")}},
							"timeline": map[string]any{"events": []any{matrixMsgEvent("$s2", "s2", 2000)}},
						},
					},
				},
			}
		default:
			// User left !v1 and !v2; only !v3 (pointing to !v2) and !public remain joined.
			return map[string]any{
				"next_batch": "b3",
				"rooms": map[string]any{
					"join": map[string]any{
						"!public:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$pub3", "public 3", 3000)}}},
						"!v3:example.org": map[string]any{
							"state":    map[string]any{"events": []any{matrixCreateEvent("!v2:example.org")}},
							"timeline": map[string]any{"events": []any{matrixMsgEvent("$s3", "s3", 3000)}},
						},
					},
				},
			}
		}
	}

	opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, ExcludeRooms: []string{"!v1:example.org"}}
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	phase = 1
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	phase = 2
	opts.Full = true
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$pub1", "$pub3", "$s1", "$s2", "$s3"})
	req.NoError(err)
	check.Contains(ids, "$pub1")
	check.Contains(ids, "$pub3")
	check.NotContains(ids, "$s1")
	check.NotContains(ids, "$s2")
	check.NotContains(ids, "$s3", "multi-hop upgraded excluded room must stay excluded across --full")
}

func TestSelectedMatrixRoomKeepsSyncingAfterUpgradeAndHonorsExplicitExclude(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := newMatrixSelectionFixture(t)
	phase := 0
	f.syncHandler = func(string) map[string]any {
		switch phase {
		case 0:
			return map[string]any{
				"next_batch": "b1",
				"rooms": map[string]any{
					"join": map[string]any{
						"!work:example.org":  map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$w1", "work 1", 1000)}}},
						"!other:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$o1", "other 1", 1000)}}},
					},
				},
			}
		case 1:
			return map[string]any{
				"next_batch": "b2",
				"rooms": map[string]any{
					"join": map[string]any{
						"!work-v2:example.org": map[string]any{
							"state":    map[string]any{"events": []any{matrixCreateEvent("!work:example.org")}},
							"timeline": map[string]any{"events": []any{matrixMsgEvent("$w2", "work 2", 2000)}},
						},
						"!other:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$o2", "other 2", 2000)}}},
					},
				},
			}
		case 2:
			// Incremental sync omits m.room.create; persisted upgrade link keeps !work-v2 selected.
			return map[string]any{
				"next_batch": "b3",
				"rooms": map[string]any{
					"join": map[string]any{
						"!work-v2:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$w3", "work 3", 3000)}}},
					},
				},
			}
		default:
			return map[string]any{
				"next_batch": "b4",
				"rooms": map[string]any{
					"join": map[string]any{
						"!work-v2:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$w4", "excluded after override", 4000)}}},
					},
				},
			}
		}
	}

	opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, Rooms: []string{"!work:example.org"}}
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	phase = 1
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	phase = 2
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	phase = 3
	opts.ExcludeRooms = []string{"!work-v2:example.org"}
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$w1", "$w2", "$w3", "$w4", "$o1", "$o2"})
	req.NoError(err)
	check.Contains(ids, "$w1")
	check.Contains(ids, "$w2")
	check.Contains(ids, "$w3")
	check.NotContains(ids, "$w4", "explicit exclude_rooms on upgraded room must override inherited rooms")
	check.NotContains(ids, "$o1")
	check.NotContains(ids, "$o2")
}

func TestExcludedMatrixRoomUpgradedTwiceBeforeFullSync(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := newMatrixSelectionFixture(t)
	room := func(events ...any) map[string]any {
		return map[string]any{"timeline": map[string]any{"events": events}}
	}
	join := map[string]any{"!v1:example.org": room(matrixMsgEvent("$s1", "s1", 1000)), "!public:example.org": room(matrixMsgEvent("$pub", "public", 1000))}
	f.syncHandler = func(string) map[string]any {
		return map[string]any{"next_batch": "b1", "rooms": map[string]any{"join": join}}
	}
	opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, ExcludeRooms: []string{"!v1:example.org"}}
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	// The account left !v1 and !v2 before the next sync.
	delete(join, "!v1:example.org")
	join["!v3:example.org"] = room(matrixCreateEvent("!v2:example.org"), matrixMsgEvent("$s3", "s3", 3000))
	f.createStates["!v2:example.org"] = map[string]any{"room_version": "11", "predecessor": map[string]any{"room_id": "!v1:example.org", "event_id": "$t"}}
	opts.Full = true
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$pub", "$s1", "$s3"})
	req.NoError(err)
	check.Contains(ids, "$pub")
	check.NotContains(ids, "$s1")
	check.NotContains(ids, "$s3")
}

func TestSelectedMatrixRoomUpgradedTwiceBetweenSyncs(t *testing.T) {
	t.Parallel()
	for name, full := range map[string]bool{"next sync": false, "full sync": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMatrixSelectionFixture(t)
			join := map[string]any{"!v1:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$s1", "s1", 1000)}}}}
			f.syncHandler = func(string) map[string]any {
				return map[string]any{"next_batch": "b1", "rooms": map[string]any{"join": join}}
			}
			opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, Rooms: []string{"!v1:example.org"}}
			_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
			require.NoError(t, err)

			delete(join, "!v1:example.org")
			join["!v3:example.org"] = map[string]any{"timeline": map[string]any{"events": []any{matrixCreateEvent("!v2:example.org"), matrixMsgEvent("$s3", "s3", 3000)}}}
			f.createStates["!v2:example.org"] = map[string]any{"room_version": "11", "predecessor": map[string]any{"room_id": "!v1:example.org", "event_id": "$t"}}
			opts.Full = full
			_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
			require.NoError(t, err)

			ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$s3"})
			require.NoError(t, err)
			assert.Contains(t, ids, "$s3")
		})
	}
}

// The account selects a room it has left. Only the list of joined rooms shows
// the room that replaced it, which has no new messages.
func TestSelectedMatrixRoomBringsItsQuietReplacement(t *testing.T) {
	t.Parallel()
	req := require.New(t)
	f := newMatrixSelectionFixture(t)
	room := func(events ...any) map[string]any {
		return map[string]any{"timeline": map[string]any{"events": events}}
	}
	var answers []map[string]any
	f.syncHandler = func(string) map[string]any {
		join := answers[0]
		answers = answers[1:]
		return map[string]any{"next_batch": "b1", "rooms": map[string]any{"join": join}}
	}
	opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, Rooms: []string{"!public:example.org"}}
	answers = []map[string]any{{"!public:example.org": room(matrixMsgEvent("$pub", "public", 1000))}}
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	f.joinedRooms = []string{"!public:example.org", "!v2:example.org"}
	f.createStates["!v2:example.org"] = map[string]any{"room_version": "11", "predecessor": map[string]any{"room_id": "!v1:example.org", "event_id": "$t"}}
	opts.Rooms = append(opts.Rooms, "!v1:example.org")
	// The selected rooms, the changes since the last sync, and the replacement.
	answers = []map[string]any{{}, {}, {"!v2:example.org": room(matrixMsgEvent("$s2", "s2", 2000))}}
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$s2"})
	req.NoError(err)
	assert.Contains(t, ids, "$s2")
}

// A selected room upgraded twice between syncs still brings its quiet joined
// replacement when the intermediate room's creation record is readable.
func TestSelectedMatrixRoomBringsQuietTwoHopReplacement(t *testing.T) {
	t.Parallel()
	req := require.New(t)
	f := newMatrixSelectionFixture(t)
	room := func(events ...any) map[string]any {
		return map[string]any{"timeline": map[string]any{"events": events}}
	}
	var answers []map[string]any
	f.syncHandler = func(string) map[string]any {
		join := answers[0]
		answers = answers[1:]
		return map[string]any{"next_batch": "b1", "rooms": map[string]any{"join": join}}
	}
	opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, Rooms: []string{"!public:example.org"}}
	answers = []map[string]any{{"!public:example.org": room(matrixMsgEvent("$pub", "public", 1000))}}
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	f.joinedRooms = []string{"!public:example.org", "!v3:example.org"}
	f.createStates["!v3:example.org"] = map[string]any{"room_version": "11", "predecessor": map[string]any{"room_id": "!v2:example.org", "event_id": "$t2"}}
	f.createStates["!v2:example.org"] = map[string]any{"room_version": "11", "predecessor": map[string]any{"room_id": "!v1:example.org", "event_id": "$t1"}}
	opts.Rooms = append(opts.Rooms, "!v1:example.org")
	answers = []map[string]any{{}, {}, {"!v3:example.org": room(matrixMsgEvent("$s3", "s3", 2000))}}
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$s3"})
	req.NoError(err)
	assert.Contains(t, ids, "$s3")
}

// Saved sync progress from before upgrade discovery already recognizes an
// archived room, but still discovers and imports its quiet joined replacement.
func TestLegacySyncStateDiscoversQuietReplacementForArchivedRoom(t *testing.T) {
	t.Parallel()
	req := require.New(t)
	f := newMatrixSelectionFixture(t)
	room := func(events ...any) map[string]any {
		return map[string]any{"timeline": map[string]any{"events": events}}
	}
	syncID, err := f.store.StartSync(f.sourceID, SourceType)
	req.NoError(err)
	_, err = f.store.EnsureConversationWithType(f.sourceID, "!v1:example.org", "channel", "v1")
	req.NoError(err)
	req.NoError(f.store.CompleteSync(syncID, `{"next_batch":"b1","rooms":{"!v1:example.org":{"backfill_done":true}},"selection":{"rooms":["!v1:example.org"]}}`))

	f.joinedRooms = []string{"!v2:example.org"}
	f.createStates["!v2:example.org"] = map[string]any{"room_version": "11", "predecessor": map[string]any{"room_id": "!v1:example.org", "event_id": "$t1"}}
	answers := []map[string]any{{}, {"!v2:example.org": room(matrixMsgEvent("$s2", "s2", 2000))}}
	f.syncHandler = func(string) map[string]any {
		join := answers[0]
		answers = answers[1:]
		return map[string]any{"next_batch": "b2", "rooms": map[string]any{"join": join}}
	}
	opts := ImportOptions{UserID: "@archive:example.org", NoMedia: true, Rooms: []string{"!v1:example.org"}}
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), opts)
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$s2"})
	req.NoError(err)
	assert.Contains(t, ids, "$s2")
}

func TestMatrixRoomOfAnotherAccountDoesNotStopSync(t *testing.T) {
	t.Parallel()
	for name, room := range map[string]string{"room elsewhere": "!elsewhere:example.org", "empty entry": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newMatrixSelectionFixture(t)
			_, err := f.store.GetOrCreateSource(SourceType, "@other:example.org")
			require.NoError(t, err)
			f.syncHandler = func(string) map[string]any {
				return map[string]any{"next_batch": "b1", "rooms": map[string]any{"join": map[string]any{
					"!general:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixCreateEvent("!older:example.org"), matrixMsgEvent("$g1", "hello", 1000)}}},
					"!private:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$p1", "secret", 1000)}}},
				}}}
			}

			_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), ImportOptions{
				UserID: "@archive:example.org", NoMedia: true,
				Rooms: []string{room}, ExcludeRooms: []string{"!other-private:example.org"},
			})

			require.NoError(t, err)
			count, err := f.store.CountMessagesForSourceContext(t.Context(), f.sourceID)
			require.NoError(t, err)
			assert.Zero(t, count, "a selection that matches nothing here must not mean every room")
		})
	}
}

// An administrator of a selected room can name any room as its replacement.
func TestSelectedMatrixRoomCannotAddAnUnrelatedRoom(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := newMatrixSelectionFixture(t)
	f.syncHandler = func(string) map[string]any {
		return map[string]any{"next_batch": "b1", "rooms": map[string]any{"join": map[string]any{
			"!work:example.org":    map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$w1", "work", 1000), matrixTombstoneEvent("!private:example.org")}}},
			"!private:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixCreateEvent(""), matrixMsgEvent("$p1", "private", 1000)}}},
		}}}
	}
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), ImportOptions{
		UserID: "@archive:example.org", NoMedia: true, Rooms: []string{"!work:example.org"},
	})
	req.NoError(err)

	ids, err := f.store.MessageExistsBatch(f.sourceID, []string{"$w1", "$p1"})
	req.NoError(err)
	check.Contains(ids, "$w1")
	check.NotContains(ids, "$p1")
}

func TestUnknownMatrixRoomsFailBeforeArchiving(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		rooms        []string
		excludeRooms []string
		wantContains []string
	}{
		{
			name:         "typo in exclude_rooms",
			excludeRooms: []string{"!privae:example.org"},
			wantContains: []string{"exclude_rooms", `"!privae:example.org"`, `did you mean "!private:example.org"?`},
		},
		{
			name:         "typo in rooms",
			rooms:        []string{"!genral:example.org"},
			wantContains: []string{"rooms", `"!genral:example.org"`, `did you mean "!general:example.org"?`},
		},
		{
			name:         "multiple unknown entries across both lists",
			rooms:        []string{"!missing-a:example.org"},
			excludeRooms: []string{"!missing-b:example.org"},
			wantContains: []string{`"!missing-a:example.org"`, `"!missing-b:example.org"`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, check := require.New(t), assert.New(t)
			f := newMatrixSelectionFixture(t)
			f.syncHandler = func(string) map[string]any {
				return map[string]any{
					"next_batch": "b1",
					"rooms": map[string]any{
						"join": map[string]any{
							"!general:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$g1", "hello", 1000)}}},
							"!private:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$p1", "secret", 1000)}}},
						},
					},
				}
			}

			_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), ImportOptions{
				UserID:       "@archive:example.org",
				NoMedia:      true,
				Rooms:        tc.rooms,
				ExcludeRooms: tc.excludeRooms,
			})
			req.ErrorIs(err, ErrUnknownRoom)
			for _, want := range tc.wantContains {
				check.Contains(err.Error(), want)
			}
			count, err := f.store.CountMessagesForSourceContext(t.Context(), f.sourceID)
			req.NoError(err)
			check.Zero(count, "no messages may be archived when room selection has unknown room IDs")
		})
	}
}

func TestMatrixIncrementalSyncChecksJoinedRoomsAndIgnoresAbsentSkipRooms(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := newMatrixSelectionFixture(t)
	phase := 0
	f.syncHandler = func(string) map[string]any {
		if phase == 0 {
			return map[string]any{
				"next_batch": "b1",
				"rooms": map[string]any{
					"join": map[string]any{
						"!active:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$a1", "active 1", 1000)}}},
					},
				},
			}
		}
		return map[string]any{
			"next_batch": "b2",
			"rooms": map[string]any{
				"join": map[string]any{
					"!active:example.org": map[string]any{"timeline": map[string]any{"events": []any{matrixMsgEvent("$a2", "active 2", 2000)}}},
				},
			},
		}
	}
	f.joinedRooms = []string{"!active:example.org", "!quiet:example.org"}

	// Run 1 without filters (e.g. before user knew about !quiet or joined it later).
	_, err := NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), ImportOptions{
		UserID:    "@archive:example.org",
		NoMedia:   true,
		SkipRooms: []string{"!left-bridge-portal:example.org"},
	})
	req.NoError(err)

	// Run 2: incremental sync where !quiet is omitted from /sync, but /joined_rooms confirms it exists.
	phase = 1
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), ImportOptions{
		UserID:       "@archive:example.org",
		NoMedia:      true,
		ExcludeRooms: []string{"!quiet:example.org"},
		SkipRooms:    []string{"!left-bridge-portal:example.org"},
	})
	req.NoError(err)
	check.Equal(1, f.joinedCalls)

	// Run 3: adding an actual typo to exclude_rooms fails via /joined_rooms without archiving.
	_, err = NewImporter(f.store, &Runtime{Client: f.client}).Import(t.Context(), ImportOptions{
		UserID:       "@archive:example.org",
		NoMedia:      true,
		ExcludeRooms: []string{"!typo:example.org"},
	})
	req.ErrorIs(err, ErrUnknownRoom)
	check.Contains(err.Error(), `"!typo:example.org"`)
}
