package query

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSenderSearch(t *testing.T) {
	requirements := require.New(t)
	env := newTestEnv(t)
	assert.NotContains(t, explainSearchPlan(t, env, search.Parse("from:me")), "SCAN ms")
	alex := env.AddParticipant(dbtest.ParticipantOpts{Email: new("alex@example.com"), DisplayName: new("Alex Kim")})
	bob := env.AddParticipant(dbtest.ParticipantOpts{Email: new("jimbob@example.com"), DisplayName: new("James Bob")})
	env.AddMessage(dbtest.MessageOpts{FromID: alex, ToIDs: []int64{alex}})
	for range 3 {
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
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET sender_id = ?, is_from_me = TRUE WHERE id = ?`, chat, chatID)
	requirements.NoError(err)
	for _, address := range []string{"root@localhost", "root@localhost.example"} {
		sender := env.AddParticipant(dbtest.ParticipantOpts{Email: &address})
		id := env.AddMessage(dbtest.MessageOpts{})
		_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET sender_id = ? WHERE id = ?`, sender, id)
		requirements.NoError(err)
	}
	toAlex := env.AddMessage(dbtest.MessageOpts{ToIDs: []int64{alex}})
	other := env.AddSource(dbtest.SourceOpts{Identifier: "work@example.org"})
	_, err = env.DB.ExecContext(t.Context(), "INSERT INTO account_identities(source_id, address) VALUES (?, 'alex@example.com')", other)
	requirements.NoError(err)
	cases := []struct {
		input string
		want  []int64
	}{
		{"from:me", []int64{100, 101, 102, 103, chatID}},
		{"to:me", []int64{100, toAlex}},
		{"-to:me from:kim", []int64{101, 102, 103}},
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
	b.AddMessage(parquettest.MessageOpt{SenderID: &chat, IsFromMe: true, Subject: "senderfixture"})
	b.AddOwnerParticipant(b.AddSource("work@example.org"), alex)
	engine := BuildEngine(b)
	for _, tc := range []struct {
		input string
		want  []int64
	}{
		{"from:李zoe", []int64{4, 5}}, {"from:élodie", []int64{4, 5}},
		{"from:álvaro", []int64{4}},
		{"from:chat", []int64{6}},
		{"from:me", []int64{1, 6}},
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
		condition, matching, args := search.SenderLookup(tc.term, (&store.SQLiteDialect{}).UnicodeLowerExpression, (&store.SQLiteDialect{}).FoldExpression, "messages", "message_recipients", "participants", "m", store.OwnerParticipantIDsSQL, nil)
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
 (14,'other@example.org','Other Person',NULL);
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id,subject,snippet,sent_at,sender_id) VALUES
 (10,1,1,'email','sender-10','participant name','x','2024-02-01',10),
 (11,1,1,'email','sender-11','header-only name','x','2024-02-02',14),
 (12,1,1,'email','sender-12','relayed header name','x','2024-02-03',11),
 (13,1,1,'email','sender-13','relayed participant name','x','2024-02-04',11),
 (14,1,1,'email','sender-14','relayed envelope','x','2024-02-05',11),
 (15,1,1,'email','sender-15','literal wildcard name','x','2024-02-06',12),
 (16,1,1,'email','sender-16','direct chat sender','x','2024-02-07',13),
 (17,1,1,'email','sender-17','envelope without relay','x','2024-02-08',14);
 INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name,email_address,is_relayed) VALUES
 (10,10,'from','Dana Quill','dana@example.org',FALSE),
 (11,14,'from','Éric Header Éx','other@example.org',FALSE),
 (12,11,'from','Via Gateway','gateway@relay.example',TRUE),
 (13,11,'from','','list@relay.example',TRUE),
 (14,11,'from','','quillpost@relay.example',TRUE),
 (15,12,'from','Lee_100%','lee@example.org',FALSE),
 (16,13,'from','','joséph@example.org',FALSE),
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
		{"from:\u0301ph", []int64{16}},
		{"from:ee", []int64{15}},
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
			if tc.query == "from:\u0301ph" || tc.query == "from:e\u0301x" || len([]rune(strings.TrimPrefix(tc.query, "from:"))) < 3 {
				assert.NotContains(plan, "recipients_metadata_fts")
				return
			}
			assert.Contains(plan, "recipients_metadata_fts VIRTUAL TABLE INDEX")
			assert.NotRegexp(`(?m)^SCAN (?:mr2|p2|participants)\b`, plan)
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

func TestSearchMessagesQueryMe(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()
	owner := f.EnsureParticipant("alex@example.com", "Alex", "example.com")
	james := f.EnsureParticipant("james.hall@example.com", "James Hall", "example.com")
	require.NoError(t, st.AddAccountIdentityContext(ctx, f.Source.ID, "alex@example.com", "manual"))
	sent := f.NewMessage().WithSourceMessageID("sent").WithIsFromMe(true).Create(t, st)
	received := f.CreateMessage("received")
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, sent, "from", []int64{owner}, []string{"Alex"}))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, sent, "to", []int64{james}, []string{"James Hall"}))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, received, "from", []int64{james}, []string{"James Hall"}))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, received, "to", []int64{owner}, []string{"Alex"}))
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET is_from_me = NULL WHERE id = ?"), received)
	require.NoError(t, err)

	check := func(query string, want ...int64) {
		t.Helper()
		rows, total, err := st.SearchMessagesQuery(search.ParseOR(query), 0, 50)
		require.NoError(t, err, query)
		var got []int64
		for _, row := range rows {
			got = append(got, row.ID)
		}
		assert.EqualValues(t, len(want), total, query)
		assert.ElementsMatch(t, want, got, query)
	}
	check("from:me", sent)
	check("to:me", received)
	check("-from:me", received)
	check("-to:me", sent)

	const phone = "+12025550100"
	id, err := st.EnsurePhoneParticipantContext(ctx, phone, "Alex")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentityContext(ctx, f.Source.ID, phone, "manual"))
	require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, received, "to", []int64{id}, []string{"Alex"}))
	check("to:me", received)

	// Both messages are archived here, but only the other account owns the relay.
	other, err := st.GetOrCreateSourceContext(ctx, "gmail", "work@example.com")
	require.NoError(t, err)
	const relay = "relay@example.com"
	require.NoError(t, st.AddAccountIdentityContext(ctx, other.ID, relay, "manual"))
	// A relayed From creates no participant; ingest makes one when the address
	// appears in To, Cc, Bcc or a direct From.
	_, err = st.EnsureParticipantsBatch(ctx, []mime.Address{{Email: relay, Domain: "example.com"}})
	require.NoError(t, err)
	relayed := func(id, address string, author int64) int64 {
		t.Helper()
		msg := f.NewMessage().WithSourceMessageID(id).Build()
		msg.SenderID = sql.NullInt64{Int64: author, Valid: true}
		messageID, err := st.UpsertMessageContext(ctx, msg)
		require.NoError(t, err)
		require.NoError(t, st.ReplaceMessageRecipientSetContext(ctx, messageID,
			store.RelayedFromRecipient(mime.Address{Email: address}, author)))
		return messageID
	}
	mine := relayed("owned-relay", relay, james)
	theirs := relayed("unowned-relay", "list@example.com", owner)

	check("from:"+relay, mine)
	check("from:me", sent, mine)
	check("-from:me", received, theirs)
}
