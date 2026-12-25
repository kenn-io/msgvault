package query

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSenderSearch(t *testing.T) {
	requirements := require.New(t)
	env := newTestEnv(t)
	alex := env.AddParticipant(dbtest.ParticipantOpts{Email: new("alex@example.com"), DisplayName: new("Alex Kim")})
	bob := env.AddParticipant(dbtest.ParticipantOpts{Email: new("jimbob@example.com"), DisplayName: new("Jim Bob")})
	for range 4 {
		env.AddMessage(dbtest.MessageOpts{FromID: alex})
	}
	env.AddMessage(dbtest.MessageOpts{FromID: bob})
	decoy := env.AddParticipant(dbtest.ParticipantOpts{Email: new("alex@example.company")})
	env.AddMessage(dbtest.MessageOpts{FromID: decoy})
	header := env.AddParticipant(dbtest.ParticipantOpts{Email: new("other@elsewhere.test"), DisplayName: new("Élodie Participant 李Zoë")})
	id := env.AddMessage(dbtest.MessageOpts{FromID: header})
	env.SetFromName(id, `Álvaro Header_%\name`)
	env.AddMessage(dbtest.MessageOpts{FromID: header})
	phone := env.AddParticipant(dbtest.ParticipantOpts{Phone: new("+12025550123")})
	env.AddMessage(dbtest.MessageOpts{FromID: phone})
	chat := env.AddParticipant(dbtest.ParticipantOpts{Phone: new("+12025550999"), DisplayName: new("Alex Chat")})
	chatID := env.AddMessage(dbtest.MessageOpts{})
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET sender_id = ? WHERE id = ?`, chat, chatID)
	requirements.NoError(err)
	for _, address := range []string{"root@localhost", "root@localhost.example"} {
		sender := env.AddParticipant(dbtest.ParticipantOpts{Email: &address})
		id := env.AddMessage(dbtest.MessageOpts{})
		_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET sender_id = ? WHERE id = ?`, sender, id)
		requirements.NoError(err)
	}
	cases := []struct {
		input string
		want  []int64
	}{
		{"from:alex", []int64{100, 101, 102, 103, 105, 109}},
		{"from:kim", []int64{100, 101, 102, 103}},
		{"from:李zoe", []int64{106, 107}}, {"from:élodie", []int64{106, 107}}, {"from:álvaro", []int64{106}},
		{"from:alex@", []int64{100, 101, 102, 103, 105}},
		{"from:alex@exam", nil},
		{"from:alex@example.com from:jimbob@example.com", nil},
		{"from:alex@example.com", []int64{100, 101, 102, 103}},
		{"from:bob@example.com", nil},
		{"from:example.com", []int64{1, 2, 3, 100, 101, 102, 103, 104}},
		{"from:@example.com", []int64{1, 2, 3, 100, 101, 102, 103, 104}},
		{"from:participant", []int64{106, 107}},
		{`from:header_%\name`, []int64{106}},
		{"from:5550123", []int64{108}},
		{"from:chat", []int64{109}}, {"from:5550999", []int64{109}},
		{"from:root@localhost", []int64{110}},
	}
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			rows, err := env.Engine.Search(t.Context(), search.Parse(tc.input), 100, 0)
			require.NoError(err)
			ids := make([]int64, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			assert.ElementsMatch(tc.want, ids)
		})
	}
	fast, err := env.Engine.SearchFastWithStats(t.Context(), search.Parse("from:alex"), "from:alex", MessageFilter{}, ViewNoStats, 100, 0)
	requirements.NoError(err)
	assert.Equal(t, int64(6), fast.TotalCount)
}

func TestDuckDBSenderSearch(t *testing.T) {
	b := parquettest.NewBuilder(t)
	b.AddSource("reader@example.org")
	alex := b.AddParticipant("alex@example.com", "example.com", "Alex Kim")
	bob := b.AddParticipant("jimbob@example.com", "example.com", "Jim Bob")
	decoy := b.AddParticipant("alex@example.company", "example.company", "Decoy")
	header := b.AddParticipant("other@elsewhere.test", "elsewhere.test", "Élodie Participant 李Zoë")
	for i, sender := range []int64{alex, bob, decoy, header, header} {
		id := b.AddMessage(parquettest.MessageOpt{Subject: "senderfixture"})
		name := ""
		if i == 3 {
			name = "Álvaro Header"
		}
		b.AddFrom(id, sender, name)
	}
	chat := b.AddPhoneParticipant("+12025550999", "Alex Chat")
	b.AddMessage(parquettest.MessageOpt{SenderID: &chat, Subject: "senderfixture"})
	messages := b.AddSourceWithType("local", "apple_messages")
	unnamed := b.AddPhoneParticipant("+15550100001", "")
	b.PersonDisplayNames = append(b.PersonDisplayNames, fmt.Sprintf("(%d::BIGINT, 1::BIGINT, 'Ann Lee')", unnamed))
	chatMessage := b.AddMessage(parquettest.MessageOpt{
		SenderID: &unnamed, Subject: "savedfixture", SourceID: messages, MessageType: "imessage",
		ConversationType: "direct_chat", ConversationTitle: "+15550100001",
	})
	b.AddConversationParticipant(b.Conversations[len(b.Conversations)-1].ID, unnamed)
	// A member's own name keeps the title; another source's chat takes the saved name.
	nan := b.AddPhoneParticipant("+15550100002", "Nan")
	b.PersonDisplayNames = append(b.PersonDisplayNames, fmt.Sprintf("(%d::BIGINT, 2::BIGINT, 'Other Name')", nan))
	for _, other := range []struct {
		member, source int64
		title          string
	}{{nan, messages, "+15550100002"}, {unnamed, 1, "+15550100001"}} {
		b.AddMessage(parquettest.MessageOpt{
			Subject: "titlefixture", SourceID: other.source, MessageType: "imessage",
			ConversationType: "direct_chat", ConversationTitle: other.title,
		})
		b.AddConversationParticipant(b.Conversations[len(b.Conversations)-1].ID, other.member)
	}
	engine := BuildEngine(b)
	titles, err := engine.db.QueryContext(t.Context(), "WITH "+engine.parquetCTEs()+
		" SELECT title FROM conv WHERE conversation_type = 'direct_chat' ORDER BY id")
	require.NoError(t, err)
	defer func() { require.NoError(t, titles.Close()) }()
	var got []string
	for titles.Next() {
		var title string
		require.NoError(t, titles.Scan(&title))
		got = append(got, title)
	}
	require.NoError(t, titles.Err())
	assert.Equal(t, []string{"Ann Lee", "+15550100002", "Ann Lee"}, got)
	for _, tc := range []struct {
		input string
		want  []int64
	}{
		{"from:李zoe", []int64{4, 5}}, {"from:élodie", []int64{4, 5}},
		{"from:álvaro", []int64{4}},
		{"from:chat", []int64{6}},
		{"from:ann", []int64{chatMessage}},
		{"from:bob@example.com", nil},
		{"from:example.com", []int64{1, 2}},
	} {
		t.Run(tc.input, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			rows, err := engine.SearchFast(t.Context(), search.Parse(tc.input), MessageFilter{}, 100, 0)
			require.NoError(err)
			ids := make([]int64, 0, len(rows))
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			assert.ElementsMatch(tc.want, ids)
			if tc.input == "from:ann" {
				require.Len(rows, 1)
				assert.Equal("Ann Lee", rows[0].FromName)
				assert.Equal("Ann Lee", rows[0].ConversationTitle)
			}
			if tc.input == "from:chat" {
				conditions, args := engine.buildNonTextSearchConditions(search.Parse(tc.input))
				rows2, err := engine.db.QueryContext(t.Context(), "WITH "+engine.parquetCTEs()+" SELECT msg.id FROM msg WHERE "+strings.Join(conditions, " AND "), args...)
				require.NoError(err)
				defer func() { require.NoError(rows2.Close()) }()
				ids = ids[:0]
				for rows2.Next() {
					var id int64
					require.NoError(rows2.Scan(&id))
					ids = append(ids, id)
				}
				require.NoError(rows2.Err())
				assert.ElementsMatch(tc.want, ids)
			}
		})
	}
}

// A handle imported without a name takes the saved person's name in results,
// chat titles, and from:.
func TestSavedPersonNameSender(t *testing.T) {
	require := require.New(t)
	env := newTestEnv(t)
	const number = "+15550100001"
	exec := func(statement string, args ...any) {
		_, err := env.DB.ExecContext(t.Context(), statement, args...)
		require.NoError(err)
	}
	phone := env.AddParticipant(dbtest.ParticipantOpts{Phone: new(number)})
	named := env.AddParticipant(dbtest.ParticipantOpts{Phone: new("+15550100002"), DisplayName: new("Nan")})
	source := env.AddSource(dbtest.SourceOpts{Type: "apple_messages", Identifier: "local"})
	chat := func(title string, member int64) int64 {
		conversation := env.AddConversation(dbtest.ConversationOpts{SourceID: source, Title: title})
		exec(`UPDATE conversations SET conversation_type = 'direct_chat' WHERE id = ?`, conversation)
		exec(`INSERT INTO conversation_participants (conversation_id, participant_id) VALUES (?, ?)`, conversation, member)
		id := env.AddMessage(dbtest.MessageOpts{Subject: "savedname"})
		exec(`UPDATE messages SET sender_id = ?, conversation_id = ?, source_id = ?, message_type = 'imessage' WHERE id = ?`,
			member, conversation, source, id)
		return id
	}
	unnamedID := chat(number, phone)
	namedID := chat("+15550100002", named)
	exec(`INSERT INTO persons (id, vcard_uid, display_name) VALUES (1, 'ann', 'Ann Lee'), (2, 'other', 'Ann Marie')`)
	exec(`INSERT INTO person_participants (person_id, participant_id) VALUES (1, ?), (2, ?)`, phone, named)

	found := func(input string) []int64 {
		rows, err := env.Engine.Search(t.Context(), search.Parse(input), 100, 0)
		require.NoError(err)
		ids := make([]int64, 0, len(rows))
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		return ids
	}
	labels := func(id int64) (sender, title string) {
		detail, err := env.Engine.GetMessage(t.Context(), id)
		require.NoError(err)
		require.Len(detail.From, 1)
		rows, err := env.Engine.ListMessages(t.Context(), MessageFilter{ConversationID: &detail.ConversationID})
		require.NoError(err)
		require.Len(rows, 1)
		assert.Equal(t, detail.From[0].Name, rows[0].FromName)
		assert.Equal(t, detail.ConversationTitle, rows[0].ConversationTitle)
		return detail.From[0].Name, detail.ConversationTitle
	}
	expect := func(id int64, wantSender, wantTitle string) {
		sender, title := labels(id)
		assert.Equal(t, wantSender, sender)
		assert.Equal(t, wantTitle, title)
	}

	assert.Equal(t, []int64{unnamedID}, found("from:Ann"))
	assert.NotContains(t, found("savedname -from:Ann"), unnamedID)
	expect(unnamedID, "Ann Lee", "Ann Lee")
	// A participant's own name stays.
	expect(namedID, "Nan", "+15550100002")
	assert.Equal(t, []int64{namedID}, found("from:Nan"))

	exec(`UPDATE persons SET display_name = 'Bea Park' WHERE id = 1`)
	assert.Equal(t, []int64{unnamedID}, found("from:Bea"))
	assert.Empty(t, found("from:Lee"))
	expect(unnamedID, "Bea Park", "Bea Park")

	exec(`DELETE FROM person_participants WHERE participant_id = ?`, phone)
	assert.Empty(t, found("from:Bea"))
	expect(unnamedID, number, number)
}

func TestSenderSearchWithinExactScope(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	env := newTestEnv(t)
	for _, number := range []string{"+12025550999", "+120255509990"} {
		participant := env.AddParticipant(dbtest.ParticipantOpts{Phone: &number, DisplayName: new("Alex Chat")})
		id := env.AddMessage(dbtest.MessageOpts{Subject: "scopefixture"})
		_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET sender_id = ? WHERE id = ?`, participant, id)
		require.NoError(err)
	}
	filter := MessageFilter{Sender: "+12025550999"}
	q := search.Parse("from:alex")
	fast, err := env.Engine.SearchFastWithStats(t.Context(), q, "from:alex", filter, ViewNoStats, 100, 0)
	require.NoError(err)
	require.Len(fast.Messages, 1)
	assert.Equal(int64(100), fast.Messages[0].ID)
	assert.Equal(int64(1), fast.TotalCount)
	deep, err := env.Engine.SearchDeepWithStats(t.Context(), q, filter, 100, 0)
	require.NoError(err)
	require.Len(deep.Messages, 1)
	assert.Equal(int64(100), deep.Messages[0].ID)
	assert.Equal(int64(1), deep.TotalCount)
}

func TestRelayedSenderNameSearch(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	env := newTestEnv(t)
	author := env.AddParticipant(dbtest.ParticipantOpts{DisplayName: new("Relay Author")})
	first := env.AddMessage(dbtest.MessageOpts{FromID: author})
	second := env.AddMessage(dbtest.MessageOpts{FromID: author})
	third := env.AddMessage(dbtest.MessageOpts{FromID: author})
	_, err := env.DB.ExecContext(t.Context(), `UPDATE message_recipients SET is_relayed = TRUE, email_address = 'relay@example.test', display_name = CASE WHEN message_id = ? THEN 'Relay Author' WHEN message_id = ? THEN 'New Name' ELSE '' END WHERE message_id IN (?, ?, ?) AND recipient_type = 'from'`, first, second, first, second, third)
	requirements.NoError(err)
	for _, tc := range []struct {
		term string
		want []int64
	}{{"Relay Author", []int64{first, second, third}}, {"New Name", []int64{second}}} {
		condition, matching, args := search.SenderLookup(tc.term, (&store.SQLiteDialect{}).UnicodeLowerExpression, (&store.SQLiteDialect{}).FoldExpression, "messages", "message_recipients", "participants", "m", "", nil)
		for _, query := range []string{"SELECT m.id FROM messages m WHERE " + condition, matching} {
			func() {
				rows, err := env.DB.QueryContext(t.Context(), query, args...)
				requirements.NoError(err)
				defer func() { requirements.NoError(rows.Close()) }()
				var ids []int64
				for rows.Next() {
					var id int64
					requirements.NoError(rows.Scan(&id))
					ids = append(ids, id)
				}
				requirements.NoError(rows.Err())
				assertions.ElementsMatch(tc.want, ids)
			}()
		}
	}
}

// Name fragments read From rows and participants through the metadata
// trigram indexes; results must equal a full comparison of every row.
func TestSenderSearchIndexedFragments(t *testing.T) {
	t.Parallel()
	db := metadataSearchDB(t)
	_, err := db.ExecContext(t.Context(), `INSERT INTO participants(id,email_address,display_name,phone_number) VALUES
 (10,'dana@example.org','Dana Quill',NULL),
 (11,'author@example.org','Relay Writer',NULL),
 (12,'lee@example.org','Lee',NULL),
 (13,NULL,'Chat Friend','+15550002222'),
 (14,'other@example.org','Other Person',NULL),
 (15,NULL,NULL,'+15550003333');
 INSERT INTO persons(id,vcard_uid,display_name) VALUES (1,'saved','Saved Zelda');
 INSERT INTO person_participants(person_id,participant_id) VALUES (1,15);
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id,subject,snippet,sent_at,sender_id) VALUES
 (10,1,1,'email','sender-10','participant name','x','2024-02-01',10),
 (11,1,1,'email','sender-11','header-only name','x','2024-02-02',14),
 (12,1,1,'email','sender-12','relayed header name','x','2024-02-03',11),
 (13,1,1,'email','sender-13','relayed participant name','x','2024-02-04',11),
 (14,1,1,'email','sender-14','relayed envelope','x','2024-02-05',11),
 (15,1,1,'email','sender-15','literal wildcard name','x','2024-02-06',12),
 (16,1,1,'email','sender-16','direct chat sender','x','2024-02-07',13),
 (17,1,1,'email','sender-17','envelope without relay','x','2024-02-08',14),
 (18,1,1,'email','sender-18','saved name','x','2024-02-09',15);
 INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name,email_address,is_relayed) VALUES
 (10,10,'from','Dana Quill','dana@example.org',FALSE),
 (11,14,'from','Éric Header Éx','other@example.org',FALSE),
 (12,11,'from','Via Gateway','gateway@relay.example',TRUE),
 (13,11,'from','','list@relay.example',TRUE),
 (14,11,'from','','quillpost@relay.example',TRUE),
 (15,12,'from','Lee_100%','lee@example.org',FALSE),
 (17,14,'from','Other Person','quillmail@example.org',FALSE),
 (10,14,'to','Dana Recipient','other@example.org',FALSE);`)
	require.NoError(t, err)
	indexed := NewSQLiteEngine(db)
	scan := NewEngineWithDialect(db, metadataScanDialect{})
	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"from:e\u0301x", []int64{11}}, {"from:eric", []int64{11}}, {"from:quill", []int64{10, 14}},
		{`from:"dana quill"`, []int64{10}},
		{"from:ÉRIC", []int64{11}},
		{"from:gateway", []int64{12}},
		{"from:writer", []int64{12, 13, 14}},
		{`from:e_100%`, []int64{15}},
		{"from:e_1", []int64{15}},
		{"from:0002222", []int64{16}},
		{"from:friend", []int64{16}},
		{"from:ee", []int64{15}},
		{"from:zelda", []int64{18}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			q := search.Parse(tc.query)
			for _, engine := range []*SQLiteEngine{indexed, scan} {
				rows, err := engine.Search(t.Context(), q, 100, 0)
				require.NoError(err)
				ids := make([]int64, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				assert.ElementsMatch(tc.want, ids)
			}
			conditions, args, join := indexed.buildSearchQueryParts(t.Context(), q)
			plan := dbtest.ExplainQueryPlan(t, db, searchResultsSQL(join, strings.Join(conditions, " AND ")), append(args, 50, 0)...)
			if tc.query == "from:e\u0301x" || len([]rune(strings.TrimPrefix(tc.query, "from:"))) < 3 {
				assert.NotContains(plan, "recipients_metadata_fts")
				return
			}
			assert.Contains(plan, "recipients_metadata_fts VIRTUAL TABLE INDEX")
			assert.NotRegexp(`(?m)^SCAN (?:mr2|p2)\b`, plan)
		})
	}
}

func TestDottedAddressSearch(t *testing.T) {
	f := storetest.New(t)
	engine := NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	ids := f.CreateMessages(4)
	b := parquettest.NewBuilder(t)
	b.AddSource("reader@example.org")
	for i, email := range []string{"wei.wu@example.org", "x.wei.wu@example.org", "bob@wei.wu", "bob@mail.wei.wu"} {
		pid := f.EnsureParticipant(email, "", strings.Split(email, "@")[1])
		for _, kind := range []string{"from", "to"} {
			require.NoError(t, f.Store.ReplaceMessageRecipients(ids[i], kind, []int64{pid}, nil))
		}
		pid = b.AddParticipant(email, strings.Split(email, "@")[1], "")
		id := b.AddMessage(parquettest.MessageOpt{Subject: "dottedfixture"})
		b.AddFrom(id, pid, "")
		b.AddTo(id, pid, "")
	}
	duck := BuildEngine(b)
	for _, op := range []string{"from", "to", "-from", "-to"} {
		q := search.Parse(op + ":wei.wu")
		rows, err := engine.Search(t.Context(), q, 10, 0)
		require.NoError(t, err)
		other, err := duck.SearchFast(t.Context(), q, MessageFilter{}, 10, 0)
		require.NoError(t, err)
		start := int64(1)
		if strings.HasPrefix(op, "-") {
			start++
		}
		require.Len(t, rows, 2, op)
		require.Len(t, other, 2, op)
		assert.ElementsMatch(t, []int64{ids[start-1], ids[start+1]}, []int64{rows[0].ID, rows[1].ID}, op)
		assert.ElementsMatch(t, []int64{start, start + 2}, []int64{other[0].ID, other[1].ID}, op)
	}
}
