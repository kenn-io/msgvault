package store

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConversationPolicyActivityQueryPlansStayRoomBounded inspects the planner
// output of conversationsLastActivityQuery on both SQLite and PostgreSQL (under
// both custom and forced-generic plan modes). Every messages and
// message_recipients access must stay bounded to the target rooms and their
// message IDs instead of scanning archive-wide participant, email, or full
// message_recipients tables.
func TestConversationPolicyActivityQueryPlansStayRoomBounded(t *testing.T) {
	requirements := require.New(t)
	ctx := t.Context()

	var st *Store
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
	} else {
		st = openTestStore(t)
	}

	now := time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC)
	emailSrc, err := st.GetOrCreateSource("gmail", "owner@example.test")
	requirements.NoError(err)
	slackSrc, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	requirements.NoError(err)
	ownerPID, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	requirements.NoError(err)
	altSelf1, err := st.EnsureParticipant("owner-alt1@example.test", "Owner Alt 1", "example.test")
	requirements.NoError(err)
	altSelf2, err := st.EnsureParticipant("owner-alt2@example.test", "Owner Alt 2", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.AddAccountIdentity(slackSrc.ID, "owner@example.test", "manual"))

	// Seed 200 distinct participants so n_distinct on message_recipients is large
	// enough for PostgreSQL's generic plan to underestimate participant_id=$N.
	tx, err := st.db.BeginTx(ctx, nil)
	requirements.NoError(err)
	defer func() { _ = tx.Rollback() }()

	// Many rows per statement: each execution pays for the message triggers.
	insert := func(into string, rows [][]any) {
		t.Helper()
		for chunk := range slices.Chunk(rows, 250) {
			var args []any
			for _, row := range chunk {
				args = append(args, row...)
			}
			group := "(?" + strings.Repeat(", ?", len(chunk[0])-1) + ")"
			_, err := tx.ExecContext(ctx, st.Rebind(`INSERT INTO `+into+` VALUES `+group+strings.Repeat(", "+group, len(chunk)-1)), args...)
			requirements.NoError(err)
		}
	}
	conversation := func(sourceID int64, key, kind string) (id int64) {
		t.Helper()
		requirements.NoError(tx.QueryRowContext(ctx, st.Rebind(
			`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, ?, ?, ?) RETURNING id`,
		), sourceID, key, kind, key).Scan(&id))
		return id
	}

	var peers [][]any
	for i := range 200 {
		peers = append(peers, []any{fmt.Sprintf("peer-%03d@example.test", i), fmt.Sprintf("Peer %03d", i), "example.test"})
	}
	insert(`participants(email_address, display_name, domain)`, peers)
	var otherPIDs []int64
	peerRows, err := tx.QueryContext(ctx, `SELECT id FROM participants WHERE email_address LIKE 'peer-%' ORDER BY email_address`)
	requirements.NoError(err)
	for peerRows.Next() {
		var id int64
		requirements.NoError(peerRows.Scan(&id))
		otherPIDs = append(otherPIDs, id)
	}
	requirements.NoError(peerRows.Err())
	requirements.NoError(peerRows.Close())
	requirements.Len(otherPIDs, len(peers))

	// Unrelated email threads with non-empty 'from' envelopes (50% owner), and
	// unrelated Slack channels where the owner dominates 'from' and 'mention' rows.
	var messages [][]any
	for _, bulk := range []struct {
		sourceID                     int64
		conversations, perRoom       int
		key, conversationType, mtype string
	}{
		{emailSrc.ID, 20, 50, "em", "email_thread", "email"},
		{slackSrc.ID, 10, 150, "sl", "channel", "slack"},
	} {
		for i := range bulk.conversations {
			convID := conversation(bulk.sourceID, fmt.Sprintf("%s-conv-%02d", bulk.key, i), bulk.conversationType)
			for j := range bulk.perRoom {
				n := i*bulk.perRoom + j
				sender, fromMe := otherPIDs[n%len(otherPIDs)], j%2 == 0
				if fromMe {
					sender = ownerPID
				}
				messages = append(messages, []any{
					bulk.sourceID, fmt.Sprintf("%s-%02d-%03d", bulk.key, i, j), convID, sender, bulk.mtype,
					now.Add(-time.Duration(n+1) * time.Minute), fromMe,
				})
			}
		}
	}
	insert(`messages(source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me)`, messages)
	_, err = tx.ExecContext(ctx, `INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address)
		SELECT m.id, m.sender_id, 'from', CASE WHEN m.message_type = 'email' THEN p.email_address END
		FROM messages m JOIN participants p ON p.id = m.sender_id`)
	requirements.NoError(err)
	_, err = tx.ExecContext(ctx, st.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type)
		SELECT id, CAST(? AS BIGINT), 'mention' FROM messages WHERE message_type = 'slack' AND NOT source_is_from_me AND source_message_id LIKE '%5'`), ownerPID)
	requirements.NoError(err)

	// Target small Slack room with 20 messages, 1 owner message, 1 reply, and 1 owner mention.
	var targetRoom, secondTargetRoom int64
	err = tx.QueryRowContext(ctx, st.Rebind(
		`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, 'C_TARGET', 'channel', 'target') RETURNING id`,
	), slackSrc.ID).Scan(&targetRoom)
	requirements.NoError(err)
	err = tx.QueryRowContext(ctx, st.Rebind(
		`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, 'C_TARGET_2', 'channel', 'target-2') RETURNING id`,
	), slackSrc.ID).Scan(&secondTargetRoom)
	requirements.NoError(err)

	var firstTargetMsgID, deltaSinceID int64
	for j := range 20 {
		var msgID int64
		fromMe := j == 10
		var replyTo any
		if j == 1 {
			replyTo = firstTargetMsgID
		}
		err = tx.QueryRowContext(ctx, st.Rebind(
			`INSERT INTO messages(source_id, source_message_id, conversation_id, sender_id, reply_to_message_id, message_type, sent_at, source_is_from_me) VALUES(?, ?, ?, ?, ?, 'slack', ?, ?) RETURNING id`,
		), slackSrc.ID, fmt.Sprintf("target-%02d", j), targetRoom, otherPIDs[j%len(otherPIDs)], replyTo, now.Add(-time.Duration(20-j)*time.Hour), fromMe).Scan(&msgID)
		requirements.NoError(err)
		if j == 0 {
			firstTargetMsgID = msgID
		}
		if j == 15 {
			deltaSinceID = msgID
		}
		_, err = tx.ExecContext(ctx, st.Rebind(
			`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'from')`,
		), msgID, otherPIDs[j%len(otherPIDs)])
		requirements.NoError(err)
		if j == 19 {
			_, err = tx.ExecContext(ctx, st.Rebind(
				`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'mention')`,
			), msgID, ownerPID)
			requirements.NoError(err)
		}
	}
	requirements.NoError(tx.Commit())

	_, err = st.db.ExecContext(ctx, `ANALYZE`)
	requirements.NoError(err)

	manySelfIDs := make([]int64, 0, 210)
	manySelfIDs = append(manySelfIDs, ownerPID, altSelf1, altSelf2)
	for i := range 207 {
		manySelfIDs = append(manySelfIDs, otherPIDs[i%len(otherPIDs)]+100000+int64(i))
	}

	cases := []struct {
		name         string
		rooms        []int64
		hasConfirmed bool
		selfIDs      []int64
		sinceID      int64
	}{
		{name: "self-only-1", rooms: []int64{targetRoom}, hasConfirmed: false, selfIDs: []int64{ownerPID}},
		{name: "self-only-3", rooms: []int64{targetRoom}, hasConfirmed: false, selfIDs: []int64{ownerPID, altSelf1, altSelf2}},
		{name: "self-only-210", rooms: []int64{targetRoom}, hasConfirmed: false, selfIDs: manySelfIDs},
		{name: "confirmed-only", rooms: []int64{targetRoom}, hasConfirmed: true, selfIDs: nil},
		{name: "confirmed-and-self", rooms: []int64{targetRoom}, hasConfirmed: true, selfIDs: []int64{ownerPID}},
		{name: "multi-room-chunk", rooms: []int64{targetRoom, secondTargetRoom}, hasConfirmed: true, selfIDs: []int64{ownerPID}},
		{name: "delta-since-id", rooms: []int64{targetRoom}, hasConfirmed: true, selfIDs: []int64{ownerPID}, sinceID: deltaSinceID},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			query, args := st.conversationsLastActivityQuery(slackSrc.ID, tc.rooms, tc.hasConfirmed, tc.selfIDs, now, tc.sinceID)
			if st.IsPostgreSQL() {
				checkPostgresConversationPolicyActivityPlan(t, st, query, args, tc.sinceID > 0)
			} else {
				checkSQLiteConversationPolicyActivityPlan(t, st, query, args, tc.sinceID > 0)
			}
		})
	}
}

func checkSQLiteConversationPolicyActivityPlan(t *testing.T, st *Store, query string, args []any, isDelta bool) {
	t.Helper()
	requirements := require.New(t)
	assertions := assert.New(t)

	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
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

	assertions.NotContains(joined, "idx_message_recipients_participant", "must not scan owner rows archive-wide:\n%s", joined)
	assertions.NotContains(joined, "idx_message_recipients_email_from", "must not scan archive-wide email from-envelopes:\n%s", joined)
	assertions.NotContains(joined, "SCAN mr", "must not sequentially scan message_recipients:\n%s", joined)
	// SQLite prints a bare "SCAN m" for a full scan and adds detail after a space
	// otherwise; a substring match would also hit other m-prefixed aliases.
	scansMessages := slices.ContainsFunc(plan, func(detail string) bool {
		return detail == "SCAN m" || strings.HasPrefix(detail, "SCAN m ")
	})
	assertions.False(scansMessages, "must not sequentially scan messages:\n%s", joined)
	if !isDelta {
		assertions.NotContains(joined, "SEARCH m USING INTEGER PRIMARY KEY", "must not probe messages_pkey across rooms:\n%s", joined)
	}
	assertions.Contains(joined, "message_id=?", "message_recipients lookups must be keyed by message_id:\n%s", joined)
}

func checkPostgresConversationPolicyActivityPlan(t *testing.T, st *Store, query string, args []any, isDelta bool) {
	t.Helper()

	rebound := st.Rebind(query)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		t.Run(mode, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			tx, err := st.db.BeginTx(t.Context(), nil)
			requirements.NoError(err)
			defer func() { _ = tx.Rollback() }()

			_, err = tx.ExecContext(t.Context(), "SET LOCAL plan_cache_mode = "+mode)
			requirements.NoError(err)

			// Execute through PREPARE + EXPLAIN EXECUTE so force_generic_plan
			// actually builds a parameterized generic plan rather than a
			// one-shot custom plan with inlined literals.
			paramTypes := make([]string, len(args))
			execParams := make([]string, len(args))
			for i, arg := range args {
				switch v := arg.(type) {
				case int64:
					paramTypes[i] = "bigint"
					execParams[i] = strconv.FormatInt(v, 10)
				case []int64:
					paramTypes[i] = "bigint[]"
					elems := make([]string, len(v))
					for j, id := range v {
						elems[j] = strconv.FormatInt(id, 10)
					}
					execParams[i] = fmt.Sprintf("ARRAY[%s]::bigint[]", strings.Join(elems, ","))
				case time.Time:
					paramTypes[i] = "timestamptz"
					execParams[i] = fmt.Sprintf("'%s'::timestamptz", v.UTC().Format(time.RFC3339Nano))
				default:
					requirements.FailNowf("unsupported arg type", "arg[%d] has unexpected type %T", i, arg)
				}
			}
			prepSQL := fmt.Sprintf("PREPARE activity_plan_probe(%s) AS %s", strings.Join(paramTypes, ","), rebound)
			_, err = tx.ExecContext(t.Context(), prepSQL)
			requirements.NoError(err)
			defer func() { _, _ = tx.ExecContext(t.Context(), "DEALLOCATE activity_plan_probe") }()

			var raw string
			err = tx.QueryRowContext(t.Context(),
				fmt.Sprintf("EXPLAIN (FORMAT JSON) EXECUTE activity_plan_probe(%s)", strings.Join(execParams, ",")),
			).Scan(&raw)
			requirements.NoError(err)

			var parsed []struct {
				Plan map[string]any `json:"Plan"`
			}
			requirements.NoError(json.Unmarshal([]byte(raw), &parsed))
			requirements.Len(parsed, 1)

			var msgScans, mrScans int
			var walk func(map[string]any)
			walk = func(node map[string]any) {
				nodeType, _ := node["Node Type"].(string)
				relation, _ := node["Relation Name"].(string)
				indexName, _ := node["Index Name"].(string)
				indexCond, _ := node["Index Cond"].(string)
				recheckCond, _ := node["Recheck Cond"].(string)
				cteName, _ := node["CTE Name"].(string)
				parentRel, _ := node["Parent Relationship"].(string)
				cond := indexCond
				if nodeType == "Bitmap Heap Scan" {
					cond = recheckCond
				}

				if !isDelta {
					assertions.NotEqual("messages_pkey", indexName, "full-room plan must not probe messages_pkey:\n%s", raw)
				}
				assertions.NotEqual("idx_messages_deleted", indexName, "plan must not scan source-wide idx_messages_deleted:\n%s", raw)
				assertions.NotEqual("idx_messages_source", indexName, "plan must not scan source-wide idx_messages_source:\n%s", raw)
				assertions.NotEqual("idx_message_recipients_participant", indexName, "plan must not scan archive-wide owner participant rows:\n%s", raw)
				if indexName == "idx_message_recipients_email_from" {
					assertions.Contains(cond, "message_id =", "email_from index probe must be bound by message_id:\n%s", raw)
				}
				if parentRel == "SubPlan" && cteName == "active_reply_parents" {
					assertions.Fail("active_reply_parents must not be scanned via a correlated SubPlan", "plan:\n%s", raw)
				}
				if nodeType == "Values Scan" {
					assertions.Fail("PostgreSQL plan must not rely on a VALUES scan for self_participants", "plan:\n%s", raw)
				}

				switch relation {
				case "messages":
					msgScans++
					assertions.NotEqual("Seq Scan", nodeType, "messages must not be sequentially scanned:\n%s", raw)
					if isDelta && indexName == "messages_pkey" {
						assertions.Contains(cond, "id =", "delta parent fetch via messages_pkey must be keyed by id:\n%s", raw)
					} else {
						assertions.Contains(cond, "conversation_id =", "messages scan must be scoped by conversation_id:\n%s", raw)
					}
				case "message_recipients":
					mrScans++
					assertions.NotEqual("Seq Scan", nodeType, "message_recipients must not be sequentially scanned:\n%s", raw)
					assertions.Contains(cond, "message_id =", "message_recipients lookup must be keyed by message_id:\n%s", raw)
				}
				if children, ok := node["Plans"].([]any); ok {
					for _, child := range children {
						childNode, ok := child.(map[string]any)
						requirements.True(ok)
						walk(childNode)
					}
				}
			}
			walk(parsed[0].Plan)
			if isDelta {
				assertions.GreaterOrEqual(msgScans, 1, "delta query should scan messages at least once:\n%s", raw)
				assertions.LessOrEqual(msgScans, 2, "delta query should scan only delta_messages and direct parents:\n%s", raw)
			} else {
				assertions.Equal(1, msgScans, "messages should be scanned once into room_messages:\n%s", raw)
			}
			assertions.Positive(mrScans, "message_recipients should be probed by target message_id:\n%s", raw)
		})
	}
}
