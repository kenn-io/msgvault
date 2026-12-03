package store

import (
	"encoding/json"
	"fmt"
	"os"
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

	otherPIDs := make([]int64, 200)
	for i := range otherPIDs {
		var pid int64
		err = tx.QueryRowContext(ctx, st.Rebind(
			`INSERT INTO participants(email_address, display_name, domain) VALUES(?, ?, 'example.test') RETURNING id`,
		), fmt.Sprintf("peer-%03d@example.test", i), fmt.Sprintf("Peer %03d", i)).Scan(&pid)
		requirements.NoError(err)
		otherPIDs[i] = pid
	}

	// Unrelated email threads with non-empty 'from' envelopes (50% owner).
	for i := range 20 {
		var convID int64
		err = tx.QueryRowContext(ctx, st.Rebind(
			`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, ?, 'email_thread', ?) RETURNING id`,
		), emailSrc.ID, fmt.Sprintf("email-conv-%02d", i), fmt.Sprintf("Email %02d", i)).Scan(&convID)
		requirements.NoError(err)
		for j := range 50 {
			sender := otherPIDs[(i*50+j)%len(otherPIDs)]
			addr := fmt.Sprintf("peer-%03d@example.test", (i*50+j)%len(otherPIDs))
			fromMe := j%2 == 0
			if fromMe {
				sender = ownerPID
				addr = "owner@example.test"
			}
			var msgID int64
			err = tx.QueryRowContext(ctx, st.Rebind(
				`INSERT INTO messages(source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me) VALUES(?, ?, ?, ?, 'email', ?, ?) RETURNING id`,
			), emailSrc.ID, fmt.Sprintf("em-%02d-%02d", i, j), convID, sender, now.Add(-time.Duration(i*50+j+1)*time.Minute), fromMe).Scan(&msgID)
			requirements.NoError(err)
			_, err = tx.ExecContext(ctx, st.Rebind(
				`INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address) VALUES(?, ?, 'from', ?)`,
			), msgID, sender, addr)
			requirements.NoError(err)
		}
	}

	// Unrelated Slack channels where the owner dominates 'from' and 'mention' rows.
	for i := range 10 {
		var convID int64
		err = tx.QueryRowContext(ctx, st.Rebind(
			`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, ?, 'channel', ?) RETURNING id`,
		), slackSrc.ID, fmt.Sprintf("C_BULK_%02d", i), fmt.Sprintf("bulk-%02d", i)).Scan(&convID)
		requirements.NoError(err)
		for j := range 150 {
			sender := otherPIDs[(i*150+j)%len(otherPIDs)]
			fromMe := j%2 == 0
			if fromMe {
				sender = ownerPID
			}
			var msgID int64
			err = tx.QueryRowContext(ctx, st.Rebind(
				`INSERT INTO messages(source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me) VALUES(?, ?, ?, ?, 'slack', ?, ?) RETURNING id`,
			), slackSrc.ID, fmt.Sprintf("sl-%02d-%03d", i, j), convID, sender, now.Add(-time.Duration(i*150+j+1)*time.Minute), fromMe).Scan(&msgID)
			requirements.NoError(err)
			_, err = tx.ExecContext(ctx, st.Rebind(
				`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'from')`,
			), msgID, sender)
			requirements.NoError(err)
			if !fromMe && j%5 == 0 {
				_, err = tx.ExecContext(ctx, st.Rebind(
					`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'mention')`,
				), msgID, ownerPID)
				requirements.NoError(err)
			}
		}
	}

	// Target small Slack room with 20 messages and 1 owner mention.
	var targetRoom int64
	err = tx.QueryRowContext(ctx, st.Rebind(
		`INSERT INTO conversations(source_id, source_conversation_id, conversation_type, title) VALUES(?, 'C_TARGET', 'channel', 'target') RETURNING id`,
	), slackSrc.ID).Scan(&targetRoom)
	requirements.NoError(err)
	for j := range 20 {
		var msgID int64
		err = tx.QueryRowContext(ctx, st.Rebind(
			`INSERT INTO messages(source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me) VALUES(?, ?, ?, ?, 'slack', ?, FALSE) RETURNING id`,
		), slackSrc.ID, fmt.Sprintf("target-%02d", j), targetRoom, otherPIDs[j%len(otherPIDs)], now.Add(-time.Duration(j+1)*time.Hour)).Scan(&msgID)
		requirements.NoError(err)
		_, err = tx.ExecContext(ctx, st.Rebind(
			`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'from')`,
		), msgID, otherPIDs[j%len(otherPIDs)])
		requirements.NoError(err)
		if j == 0 {
			_, err = tx.ExecContext(ctx, st.Rebind(
				`INSERT INTO message_recipients(message_id, participant_id, recipient_type) VALUES(?, ?, 'mention')`,
			), msgID, ownerPID)
			requirements.NoError(err)
		}
	}
	requirements.NoError(tx.Commit())

	_, err = st.db.ExecContext(ctx, `ANALYZE`)
	requirements.NoError(err)

	cases := []struct {
		name         string
		hasConfirmed bool
		selfIDs      []int64
	}{
		{name: "self-only-1", hasConfirmed: false, selfIDs: []int64{ownerPID}},
		{name: "self-only-3", hasConfirmed: false, selfIDs: []int64{ownerPID, altSelf1, altSelf2}},
		{name: "confirmed-and-self", hasConfirmed: true, selfIDs: []int64{ownerPID}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			query, args := st.conversationsLastActivityQuery(slackSrc.ID, []int64{targetRoom}, tc.hasConfirmed, tc.selfIDs, now)
			if st.IsPostgreSQL() {
				checkPostgresConversationPolicyActivityPlan(t, st, query, args)
			} else {
				checkSQLiteConversationPolicyActivityPlan(t, st, query, args)
			}
		})
	}
}

func checkSQLiteConversationPolicyActivityPlan(t *testing.T, st *Store, query string, args []any) {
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
	assertions.NotContains(joined, "SCAN m ", "must not sequentially scan messages:\n%s", joined)
	assertions.NotContains(joined, "SEARCH m USING INTEGER PRIMARY KEY", "must not probe messages_pkey across rooms:\n%s", joined)
	assertions.Contains(joined, "message_id=?", "message_recipients lookups must be keyed by message_id:\n%s", joined)
}

func checkPostgresConversationPolicyActivityPlan(t *testing.T, st *Store, query string, args []any) {
	t.Helper()
	requirements := require.New(t)

	rebound := st.Rebind(query)
	for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
		t.Run(mode, func(t *testing.T) {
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
				cond := indexCond
				if nodeType == "Bitmap Heap Scan" {
					cond = recheckCond
				}

				assertions.NotEqual("messages_pkey", indexName, "plan must not probe messages_pkey:\n%s", raw)
				assertions.NotEqual("idx_message_recipients_participant", indexName, "plan must not scan archive-wide owner participant rows:\n%s", raw)
				assertions.NotEqual("idx_message_recipients_email_from", indexName, "plan must not scan archive-wide email from rows:\n%s", raw)

				switch relation {
				case "messages":
					msgScans++
					assertions.NotEqual("Seq Scan", nodeType, "messages must not be sequentially scanned:\n%s", raw)
					assertions.Contains(cond, "conversation_id =", "messages scan must be scoped by conversation_id:\n%s", raw)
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
			assertions.Equal(1, msgScans, "messages should be scanned once into room_messages:\n%s", raw)
			assertions.Positive(mrScans, "message_recipients should be probed by target message_id:\n%s", raw)
		})
	}
}
