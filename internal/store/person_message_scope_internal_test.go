package store

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
)

// personProvenanceFixture seeds one selected message per provenance branch
// among thousands of unrelated messages. The person also belongs to a large
// group chat, so a plan that starts from their memberships walks every message
// in it. ANALYZE gives the planner the statistics a real archive has. The
// fixture uses PostgreSQL when MSGVAULT_TEST_DB names one.
type personProvenanceFixture struct {
	store                                       *Store
	person, other                               int64
	envelope, sender, direct, group, unselected int64
	selected                                    []int64
}

func newPersonProvenanceFixture(t *testing.T) personProvenanceFixture {
	t.Helper()
	require := require.New(t)
	ctx := t.Context()
	var st *Store
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
	} else {
		st = openTestStore(t)
	}
	source, err := st.GetOrCreateSource("imap", "fixture@example.test")
	require.NoError(err)
	person, err := st.EnsureParticipant("person@example.test", "Person Example", "example.test")
	require.NoError(err)
	other, err := st.EnsureParticipant("other@example.test", "Other Example", "example.test")
	require.NoError(err)

	tx, err := st.db.BeginTx(ctx, nil)
	require.NoError(err)
	conversation := func(name, kind string) int64 {
		var id int64
		require.NoError(tx.QueryRowContext(ctx, st.Rebind(`INSERT INTO conversations(source_id,source_conversation_id,conversation_type) VALUES(?,?,?) RETURNING id`), source.ID, name, kind).Scan(&id))
		return id
	}
	message := func(conv int64, name string, sender any) int64 {
		var id int64
		require.NoError(tx.QueryRowContext(ctx, st.Rebind(`INSERT INTO messages(source_id,conversation_id,source_message_id,message_type,sender_id) VALUES(?,?,?,'email',?) RETURNING id`), source.ID, conv, name, sender).Scan(&id))
		return id
	}
	recipient := func(msg, participant int64, role string) {
		_, err := tx.ExecContext(ctx, st.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address) VALUES(?,?,?,'fixture@example.test')`), msg, participant, role)
		require.NoError(err)
	}
	member := func(conv, participant int64) {
		_, err := tx.ExecContext(ctx, st.Rebind(`INSERT INTO conversation_participants(conversation_id,participant_id) VALUES(?,?)`), conv, participant)
		require.NoError(err)
	}

	f := personProvenanceFixture{store: st, person: person, other: other}
	thread := conversation("thread", "email_thread")
	member(thread, person)
	f.envelope = message(thread, "envelope", other)
	recipient(f.envelope, person, "cc")
	f.sender = message(thread, "sender", person)
	direct := conversation("direct", "direct_chat")
	member(direct, person)
	member(direct, other)
	f.direct = message(direct, "direct", other)
	group := conversation("group", "group_chat")
	member(group, person)
	member(group, other)
	f.group = message(group, "group", other)
	f.unselected = message(group, "unselected", other)
	recipient(f.unselected, person, "to")
	bulk := func(statement string, args ...any) {
		_, err := tx.ExecContext(ctx, st.Rebind(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 3000) `+statement), args...) //nolint:kennlint // benchtest: query plans need a realistic row count
		require.NoError(err)
	}
	bulk(`INSERT INTO messages(source_id,conversation_id,source_message_id,message_type,sender_id) SELECT ?, ?, 'group-' || i, 'email', ? FROM n`, source.ID, group, other)
	bulk(`INSERT INTO conversations(source_id,source_conversation_id,conversation_type) SELECT ?, 'unrelated-' || i, 'email_thread' FROM n`, source.ID)
	_, err = tx.ExecContext(ctx, st.Rebind(`INSERT INTO messages(source_id,conversation_id,source_message_id,message_type,sender_id)
		SELECT ?, id, source_conversation_id, 'email', ? FROM conversations WHERE source_conversation_id LIKE 'unrelated-%'`), source.ID, other)
	require.NoError(err)
	_, err = tx.ExecContext(ctx, st.Rebind(`INSERT INTO conversation_participants(conversation_id,participant_id)
		SELECT id, ? FROM conversations WHERE source_conversation_id LIKE 'unrelated-%'`), other)
	require.NoError(err)
	_, err = tx.ExecContext(ctx, st.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address)
		SELECT id, ?, CASE WHEN source_message_id LIKE 'group-%' THEN 'from' ELSE 'to' END, 'fixture@example.test'
		FROM messages WHERE source_message_id LIKE 'group-%' OR source_message_id LIKE 'unrelated-%'`), other)
	require.NoError(err)
	require.NoError(tx.Commit())
	_, err = st.db.ExecContext(ctx, `ANALYZE`)
	require.NoError(err)
	f.selected = []int64{f.envelope, f.sender, f.direct, f.group}
	return f
}

// TestPersonProvenanceQueryProbesSelectedMessages asks the planner about the
// exact statement PersonProvenanceForMessages runs. Every branch must loop
// over the bound message and participant IDs and probe the archive tables by
// key. Scanning messages or recipients, or walking every message in the
// person's conversations, makes each call cost the size of the archive
// instead of the number of IDs.
func TestPersonProvenanceQueryProbesSelectedMessages(t *testing.T) {
	f := newPersonProvenanceFixture(t)
	for _, unclassified := range []bool{false, true} {
		t.Run(fmt.Sprintf("unclassified=%t", unclassified), func(t *testing.T) {
			scope := personscope.Scope{ParticipantIDs: []int64{f.person}, IncludeUnclassifiedRosterRows: unclassified}
			query, args := f.store.personProvenanceQuery(f.selected, scope)
			if f.store.IsPostgreSQL() {
				checkPostgresPersonProvenancePlan(t, f.store, query, args)
			} else {
				checkSQLitePersonProvenancePlan(t, f.store, query, args)
			}
		})
	}
}

func checkSQLitePersonProvenancePlan(t *testing.T, st *Store, query string, args []any) {
	t.Helper()
	require := require.New(t)
	checks := assert.New(t)
	rows, err := st.db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(rows.Scan(&id, &parent, &notUsed, &detail))
		plan = append(plan, detail)
	}
	require.NoError(rows.Err())

	joined := strings.Join(plan, "\n")
	membershipProbes := 0
	for _, step := range plan {
		// VALUES lists materialize as "SCAN n CONSTANT ROWS".
		if strings.HasPrefix(step, "SCAN ") && !strings.Contains(step, "CONSTANT ROW") {
			checks.Contains([]string{"SCAN sm", "SCAN p", "SCAN sender_person"}, step,
				"only the bound ID lists may be scanned:\n%s", joined)
		}
		checks.NotContains(step, "AUTOMATIC", "no index may be built per call:\n%s", joined)
		checks.NotContains(step, "TEMP B-TREE", "no sort is needed:\n%s", joined)
		if strings.HasPrefix(step, "SEARCH cp ") {
			membershipProbes++
			checks.True(strings.Contains(step, "conversation_id=?") && strings.Contains(step, "participant_id=?"),
				"membership is probed by conversation and participant:\n%s", joined)
		}
	}
	checks.Contains(joined, "SEARCH mr USING COVERING INDEX idx_message_recipients_envelope (message_id=? AND participant_id=?)",
		"recipient edges are probed by message and participant:\n%s", joined)
	checks.Equal(2, membershipProbes, "both roster branches probe membership:\n%s", joined)
	checks.Equal(3, strings.Count(joined, "SEARCH m USING INTEGER PRIMARY KEY (rowid=?)"),
		"sender, direct, and roster branches probe messages by key:\n%s", joined)
}

func checkPostgresPersonProvenancePlan(t *testing.T, st *Store, query string, args []any) {
	t.Helper()
	require := require.New(t)
	checks := assert.New(t)
	var raw string
	require.NoError(st.db.QueryRowContext(t.Context(), "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&raw))
	var plan []struct {
		Plan map[string]any `json:"Plan"`
	}
	require.NoError(json.Unmarshal([]byte(raw), &plan))
	require.Len(plan, 1)

	// Each archive table may only be read through an index condition on the
	// key the bound IDs supply.
	keys := map[string][]string{
		"messages":                  {"(id = "},
		"conversations":             {"(id = "},
		"message_recipients":        {"(message_id = "},
		"conversation_participants": {"(conversation_id = ", "(participant_id = "},
	}
	probes := map[string]int{}
	var inspect func(map[string]any)
	inspect = func(node map[string]any) {
		kind, _ := node["Node Type"].(string)
		relation, _ := node["Relation Name"].(string)
		if want, ok := keys[relation]; ok {
			probes[relation]++
			condition, _ := node["Index Cond"].(string)
			checks.Contains(kind, "Index", "%s is read by index:\n%s", relation, raw)
			for _, key := range want {
				checks.Contains(condition, key, "%s is probed by key:\n%s", relation, raw)
			}
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			childNode, ok := child.(map[string]any)
			require.True(ok)
			inspect(childNode)
		}
	}
	inspect(plan[0].Plan)
	for relation := range keys {
		checks.Positive(probes[relation], "%s is probed:\n%s", relation, raw)
	}
}

// TestPersonProvenanceForMessagesReportsEachBranch pins the provenance that
// each query branch contributes, among unrelated archive rows.
func TestPersonProvenanceForMessagesReportsEachBranch(t *testing.T) {
	f := newPersonProvenanceFixture(t)
	edge := func(roles []personscope.Role, directions ...personscope.Direction) *personscope.Provenance {
		return &personscope.Provenance{ParticipantIDs: []int64{f.person}, Roles: roles, Directions: directions}
	}
	member := edge([]personscope.Role{personscope.RoleConversationMember}, personscope.Group)
	for _, tc := range []struct {
		name         string
		unclassified bool
		want         map[int64]*personscope.Provenance
	}{
		{name: "classified", want: map[int64]*personscope.Provenance{
			f.envelope: edge([]personscope.Role{personscope.RoleCC}, personscope.ToPerson),
			f.sender:   edge([]personscope.Role{personscope.RoleFrom}, personscope.FromPerson),
			f.direct:   edge([]personscope.Role{personscope.RoleTo}, personscope.ToPerson),
			f.group:    member,
		}},
		{name: "unclassified", unclassified: true, want: map[int64]*personscope.Provenance{
			// The email thread roster counts only when unclassified rows do.
			f.envelope: edge([]personscope.Role{personscope.RoleCC, personscope.RoleConversationMember}, personscope.ToPerson, personscope.Group),
			f.sender:   edge([]personscope.Role{personscope.RoleFrom, personscope.RoleConversationMember}, personscope.FromPerson, personscope.Group),
			f.direct:   edge([]personscope.Role{personscope.RoleTo}, personscope.ToPerson),
			f.group:    member,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scope := personscope.Scope{ParticipantIDs: []int64{f.person}, IncludeUnclassifiedRosterRows: tc.unclassified}
			// Duplicates and order in the request do not change the result.
			got, err := f.store.PersonProvenanceForMessages(t.Context(),
				[]int64{f.group, f.direct, f.sender, f.envelope, f.group}, scope)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
