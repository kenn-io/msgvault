package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConversationPolicyRoomParticipantsStartFromTargetRooms checks which
// members, senders, recipients and observation owners
// conversationPolicyRoomParticipantsTx returns, and that SQLite reaches each
// of their tables from the target rooms instead of reading it whole.
func TestConversationPolicyRoomParticipantsStartFromTargetRooms(t *testing.T) {
	requirements := require.New(t)
	ctx := t.Context()

	var st *Store
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
	} else {
		st = openTestStore(t)
	}

	src, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	requirements.NoError(err)
	tx, err := st.db.BeginTx(ctx, nil)
	requirements.NoError(err)
	defer func() { _ = tx.Rollback() }()
	insert := func(query string, args ...any) int64 {
		var id int64
		requirements.NoError(tx.QueryRowContext(ctx, st.Rebind(query+` RETURNING id`), args...).Scan(&id))
		return id
	}
	link := func(query string, args ...any) {
		_, err := tx.ExecContext(ctx, st.Rebind(query), args...)
		requirements.NoError(err)
	}
	participant := func(name string) int64 {
		return insert(`INSERT INTO participants(email_address, display_name, domain) VALUES(?, ?, 'example.test')`,
			name+"@example.test", name)
	}
	room := func(name string) int64 {
		return insert(`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, ?, 'channel', ?)`,
			src.ID, name, name)
	}
	member := func(roomID, participantID int64) {
		link(`INSERT INTO conversation_participants(conversation_id, participant_id) VALUES(?, ?)`, roomID, participantID)
	}
	messages := 0
	// A zero sender stores a NULL sender_id.
	message := func(roomID, sender int64, recipients ...int64) {
		messages++
		var senderID any
		if sender != 0 {
			senderID = sender
		}
		id := insert(`INSERT INTO messages(source_id, source_message_id, conversation_id, sender_id, message_type) VALUES(?, ?, ?, ?, 'slack')`,
			src.ID, fmt.Sprintf("message-%04d", messages), roomID, senderID)
		for _, recipient := range recipients {
			link(`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'mention')`, id, recipient)
		}
	}
	observations := 0
	// An observation with no rooms is supported by none.
	observation := func(owner int64, rooms ...int64) {
		observations++
		value := fmt.Sprintf("observed-%04d@example.test", observations)
		id := insert(`INSERT INTO participant_contact_observations
			(participant_id, source_id, address_kind, original_value, normalized_value, source)
			VALUES(?, ?, 'email', ?, ?, ?)`, owner, src.ID, value, value, ProvenanceArchiveObservation)
		for _, roomID := range rooms {
			link(`INSERT INTO participant_contact_observation_conversations(observation_id, conversation_id) VALUES(?, ?)`, id, roomID)
		}
	}

	memberOnly := participant("member")
	senderOnly := participant("sender")
	recipientOnly := participant("recipient")
	senderlessRecipient := participant("senderless-recipient")
	observedOnly := participant("observed")
	everyRole := participant("every-role")
	secondSender := participant("second-sender")
	outsiderMember := participant("outsider-member")
	outsiderSender := participant("outsider-sender")
	outsiderRecipient := participant("outsider-recipient")
	outsiderObserved := participant("outsider-observed")
	participant("in-no-room")

	first := room("first")
	second := room("second")
	empty := room("empty")
	other := room("other")

	member(first, memberOnly)
	member(first, everyRole)
	message(first, senderOnly, recipientOnly)
	message(first, 0, senderlessRecipient)
	message(first, everyRole)
	observation(observedOnly, first)

	message(second, secondSender, everyRole)
	observation(everyRole, second)

	member(other, outsiderMember)
	message(other, outsiderSender, outsiderRecipient)
	observation(outsiderObserved, other)
	observation(outsiderObserved)

	var lastRoom int64
	requirements.NoError(tx.QueryRowContext(ctx, `SELECT MAX(id) FROM conversations`).Scan(&lastRoom))
	requirements.NoError(tx.Commit())
	missing := lastRoom + 1000
	// queryInChunksContext binds 500 IDs per statement, so the two rooms with
	// participants fall in different statements.
	twoChunks := make([]int64, 0, 600)
	twoChunks = append(twoChunks, first)
	for i := range int64(598) {
		twoChunks = append(twoChunks, missing+i)
	}
	twoChunks = append(twoChunks, second)

	sorted := func(ids ...int64) []int64 {
		slices.Sort(ids)
		return ids
	}
	firstRoom := []int64{memberOnly, senderOnly, recipientOnly, senderlessRecipient, observedOnly, everyRole}
	bothRooms := append(slices.Clone(firstRoom), secondSender)
	cases := []struct {
		name  string
		rooms []int64
		want  []int64
	}{
		{name: "one room", rooms: []int64{first}, want: sorted(firstRoom...)},
		{name: "room with no rows", rooms: []int64{empty}, want: []int64{}},
		{name: "room that does not exist", rooms: []int64{missing}, want: []int64{}},
		{name: "several rooms", rooms: []int64{second, empty, missing, first}, want: sorted(bothRooms...)},
		{name: "repeated room", rooms: []int64{second, second}, want: sorted(everyRole, secondSender)},
		{name: "rooms in two chunks", rooms: twoChunks, want: sorted(bothRooms...)},
		{name: "other room", rooms: []int64{other}, want: sorted(outsiderMember, outsiderSender, outsiderRecipient, outsiderObserved)},
		{name: "no rooms", want: []int64{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got []int64
			require.NoError(t, st.withTxContext(t.Context(), func(tx *loggedTx) error {
				var err error
				got, err = st.conversationPolicyRoomParticipantsTx(t.Context(), tx, tc.rooms)
				return err
			}))
			assert.Equal(t, tc.want, got)
		})
	}

	// The plan check reads SQLite's EXPLAIN QUERY PLAN output.
	if st.IsPostgreSQL() {
		return
	}
	// One connection keeps the statistics each state loads visible to EXPLAIN.
	conn, err := st.db.Conn(ctx)
	requirements.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	states := []struct {
		name  string
		setup string
	}{
		{"without statistics", ""},
		// Statistics for a handful of messages make SQLite read messages in
		// sender order instead of by room, which costs nothing at that size.
		// Multiplying every row count describes an archive in which one room
		// is a small part of each table, without inserting that archive.
		{"archive statistics", `ANALYZE;
			UPDATE sqlite_stat1
			SET stat = (CAST(stat AS INTEGER) * 1000000) ||
				CASE WHEN instr(stat, ' ') > 0 THEN substr(stat, instr(stat, ' ')) ELSE '' END
			WHERE tbl IN ('conversations', 'conversation_participants', 'messages', 'message_recipients',
				'participant_contact_observations', 'participant_contact_observation_conversations');
			ANALYZE sqlite_schema`},
	}
	for _, state := range states {
		if state.setup != "" {
			_, err := conn.ExecContext(ctx, state.setup)
			requirements.NoError(err, state.name)
		}
		for _, rooms := range [][]int64{{first}, {first, second, empty}} {
			t.Run(fmt.Sprintf("plan %s rooms=%d", state.name, len(rooms)), func(t *testing.T) {
				placeholders := strings.TrimSuffix(strings.Repeat("?,", len(rooms)), ",")
				args := make([]any, len(rooms))
				for i, roomID := range rooms {
					args[i] = roomID
				}
				checkSQLiteConversationPolicyRoomParticipantsPlan(t, conn,
					fmt.Sprintf(conversationPolicyRoomParticipantsSQL, placeholders), args)
			})
		}
	}
}

func checkSQLiteConversationPolicyRoomParticipantsPlan(t *testing.T, conn *sql.Conn, query string, args []any) {
	t.Helper()
	requirements := require.New(t)
	assertions := assert.New(t)

	rows, err := conn.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	requirements.NoError(err)
	defer func() { _ = rows.Close() }()

	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		requirements.NoError(rows.Scan(&id, &parent, &notUsed, &detail))
		plan = append(plan, detail)
	}
	requirements.NoError(rows.Err())
	joined := strings.Join(plan, "\n")

	// SQLite prints "SCAN <alias>" for a read of a whole table or index and
	// "SEARCH <alias> USING ... (<key>=?)" for a lookup by that key. Every read
	// of an archive table must be a lookup by the key that ties it to a target
	// room.
	for _, table := range []struct{ alias, key string }{
		{alias: "cp", key: "conversation_id"},
		{alias: "m", key: "conversation_id"},
		{alias: "mr", key: "message_id"},
		{alias: "edge", key: "conversation_id"},
		{alias: "o", key: "rowid"},
	} {
		reads := 0
		for _, detail := range plan {
			if _, rest, found := strings.Cut(detail, " "); !found ||
				(rest != table.alias && !strings.HasPrefix(rest, table.alias+" ")) {
				continue
			}
			reads++
			assertions.True(strings.HasPrefix(detail, "SEARCH "+table.alias+" USING ") &&
				strings.HasSuffix(detail, "("+table.key+"=?)"),
				"%s must be found by %s, got %q in:\n%s", table.alias, table.key, detail, joined)
		}
		assertions.Positive(reads, "%s is read:\n%s", table.alias, joined)
	}
}

// BenchmarkConversationPolicyRoomParticipants lists the participants of one
// room in a SQLite archive of 2,000 rooms, 100,000 messages and 200,000
// recipients, as a tier change and the people refresh after it do.
func BenchmarkConversationPolicyRoomParticipants(b *testing.B) {
	const rooms, roomMessages, participants = 2000, 50, 500
	ctx := b.Context()
	st, err := OpenForTest(ctx, filepath.Join(b.TempDir(), "bench.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, st.Close()) })
	require.NoError(b, st.InitSchema())
	src, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(b, err)

	// room and message number the rooms from 1 and each room's messages from 0.
	// The room after the last has no rows, like a room a sync has just created.
	const series = `WITH RECURSIVE room(c) AS (SELECT 1 UNION ALL SELECT c + 1 FROM room WHERE c < ?),
		message(j) AS (SELECT 0 UNION ALL SELECT j + 1 FROM message WHERE j < ? - 1) `
	for _, seed := range []struct {
		insert string
		args   []any
	}{
		{`INSERT INTO participants(id, email_address, display_name, domain)
			SELECT c, 'peer-' || c || '@example.test', 'Peer ' || c, 'example.test' FROM room`,
			[]any{participants, 1}},
		{`INSERT INTO conversations(id, source_id, source_conversation_id, conversation_type, title)
			SELECT c, ?, 'room-' || c, 'channel', 'room-' || c FROM room`,
			[]any{rooms + 1, 1, src.ID}},
		{`INSERT INTO conversation_participants(conversation_id, participant_id)
			SELECT c, (c * 7 + j * 13) % ? + 1 FROM room, message`,
			[]any{rooms, 4, participants}},
		{`INSERT INTO messages(id, source_id, source_message_id, conversation_id, sender_id, message_type)
			SELECT (c - 1) * ? + j + 1, ?, 'message-' || c || '-' || j, c, (c * 11 + j * 3) % ? + 1, 'slack'
			FROM room, message`,
			[]any{rooms, roomMessages, roomMessages, src.ID, participants}},
		{`INSERT INTO message_recipients(message_id, participant_id, recipient_type)
			SELECT (c - 1) * ? + j + 1, (c * 17 + j * 5 + k * 31) % ? + 1, 'mention'
			FROM room, message, (SELECT 0 AS k UNION ALL SELECT 1)`,
			[]any{rooms, roomMessages, roomMessages, participants}},
		{`INSERT INTO participant_contact_observations
			(id, participant_id, source_id, address_kind, original_value, normalized_value, source)
			SELECT c, (c * 29) % ? + 1, ?, 'email', 'observed-' || c || '@example.test',
			       'observed-' || c || '@example.test', ? FROM room`,
			[]any{rooms, 1, participants, src.ID, ProvenanceArchiveObservation}},
		{`INSERT INTO participant_contact_observation_conversations(observation_id, conversation_id)
			SELECT c, c FROM room`,
			[]any{rooms, 1}},
	} {
		_, err := st.db.ExecContext(ctx, series+seed.insert, seed.args...)
		require.NoError(b, err)
	}
	_, err = st.db.ExecContext(ctx, `ANALYZE`)
	require.NoError(b, err)

	for _, bc := range []struct {
		name string
		room int64
	}{
		{name: "room with messages", room: rooms / 2},
		{name: "new room", room: rooms + 1},
	} {
		b.Run(bc.name, func(b *testing.B) {
			for b.Loop() {
				require.NoError(b, st.withTxContext(b.Context(), func(tx *loggedTx) error {
					_, err := st.conversationPolicyRoomParticipantsTx(b.Context(), tx, []int64{bc.room})
					return err
				}))
			}
		})
	}
}
