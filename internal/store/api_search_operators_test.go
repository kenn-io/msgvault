package store_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSearchOperatorsPreserveResults(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "Alice", "example.com")
	bob := f.EnsureParticipant("bob@example.com", "Bob", "example.com")
	carol := f.EnsureParticipant("carol@example.com", "Carol", "example.com")
	literal := f.EnsureParticipant("a_lice%tag@example.com", "Literal", "example.com")
	decoy := f.EnsureParticipant("axliceZtag@example.com", "Decoy", "example.com")
	alex := f.EnsureParticipant("alex@example.com", "Alex Kim", "example.com")
	header := f.EnsureParticipant("quinn@example.net", "Quinn", "example.net")
	ids := f.CreateMessages(40)
	for i, sender := range []int64{alice, bob, literal, decoy} {
		requirements.NoError(f.Store.ReplaceMessageRecipients(ids[i], "from", []int64{sender}, nil))
	}
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[0], "to", []int64{bob, carol}, nil))
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[1], "to", []int64{carol}, nil))
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[1], "cc", []int64{bob}, nil))
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[0], "bcc", []int64{carol}, nil))
	labels := f.EnsureLabels(map[string]string{"work": "Work", "literal": "work_100%", "decoy": "workX100Z", "summer": "Été"}, "user")
	requirements.NoError(f.Store.AddMessageLabels(t.Context(), ids[2], []int64{labels["summer"]}))
	requirements.NoError(f.Store.AddMessageLabels(t.Context(), ids[0], []int64{labels["work"], labels["literal"]}))
	requirements.NoError(f.Store.AddMessageLabels(t.Context(), ids[1], []int64{labels["decoy"]}))

	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[4], "from", []int64{alex}, nil))
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[10], "from", []int64{header}, []string{`Álvaro Header_%\name`}))
	chat, err := f.Store.EnsurePhoneParticipantContext(t.Context(), "+12025550999", "Alex Chat")
	requirements.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), chat, ids[11])
	requirements.NoError(err)
	ann := f.EnsureParticipant("ann@example.org", "Ann", "example.org")
	joann := f.EnsureParticipant("joann@example.org", "Joann", "example.org")
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[20], "to", []int64{ann}, nil))
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[21], "to", []int64{joann}, nil))
	for i, id := range []int64{chat, decoy} {
		requirements.NoError(f.Store.ReplaceMessageRecipientSetContext(t.Context(), ids[22+i], store.RecipientSet{Type: "to", ParticipantIDs: []int64{id}, EmailAddresses: []string{"phone@stored.test"}}))
	}
	uk := f.EnsureParticipant("other@example.org.uk", "Other", "example.org.uk")
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[24], "to", []int64{uk}, nil))
	for i, address := range []string{" chat@example.org ", "chat@example.org.uk"} {
		requirements.NoError(f.Store.ReplaceMessageRecipientSetContext(t.Context(), ids[31+i], store.RecipientSet{Type: "to", ParticipantIDs: []int64{chat}, EmailAddresses: []string{address}}))
	}
	for i, email := range []string{"wei.wu@elsewhere.test", "x.wei.wu@elsewhere.test", "sam@wei.wu", "sam@mail.wei.wu", "hans@MÜLLER.de", "sam@wei.wu.com"} {
		_, domain, _ := strings.Cut(email, "@")
		pid := f.EnsureParticipant(email, "", domain)
		for _, kind := range []string{"from", "to"} {
			requirements.NoError(f.Store.ReplaceMessageRecipients(ids[25+i], kind, []int64{pid}, nil))
		}
	}
	for i, email := range []string{" wei.wu@stored.test ", "sam@x.wei.wu"} {
		for _, kind := range []string{"from", "to"} {
			requirements.NoError(f.Store.ReplaceMessageRecipientSetContext(t.Context(), ids[33+i], store.RecipientSet{Type: kind, ParticipantIDs: []int64{chat}, EmailAddresses: []string{email}}))
		}
	}
	zoe := f.EnsureParticipant("test@bücher.example", "Zoë", "bücher.example")
	requirements.NoError(f.Store.ReplaceMessageRecipients(ids[12], "from", []int64{zoe}, nil))
	requirements.NoError(f.Store.ReplaceMessageRecipientSetContext(t.Context(), ids[12], store.RecipientSet{Type: "to", ParticipantIDs: []int64{chat}, EmailAddresses: []string{"chat@bücher.example"}}))
	accent := f.EnsureLabels(map[string]string{"office": "Büro"}, "user")
	requirements.NoError(f.Store.AddMessageLabels(t.Context(), ids[12], []int64{accent["office"]}))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET subject='Café が 각' WHERE id=?`), ids[12])
	requirements.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash,filename) VALUES (?, '', 'hash', 'Résumé.pdf')`), ids[12])
	requirements.NoError(err)
	except := func(skip ...int64) []int64 {
		return slices.DeleteFunc(slices.Clone(ids), func(id int64) bool { return slices.Contains(skip, id) })
	}
	// A leading smaller: condition keeps adaptive search from replacing the
	// recipient EXISTS predicate with an operator lookup.
	for _, tc := range []struct {
		input string
		want  []int64
	}{
		{"to:phone@stored.test", []int64{ids[22]}},
		{"to:phon", []int64{ids[22]}},
		{"smaller:2K to:phone@stored.test", []int64{ids[22]}},
		{"-to:phone@stored.test", except(ids[22])},
		{"from:müller.de", []int64{ids[29]}}, {"-from:müller.de", except(ids[29])}, {"to:müller.de", []int64{ids[29]}},
		{"to:@wei.wu", []int64{ids[27]}}, {"-to:@wei.wu", except(ids[27])},
		{"from:wei.wu", []int64{ids[25], ids[27], ids[33]}}, {"to:wei.wu", []int64{ids[25], ids[27], ids[33]}},
		{"-from:wei.wu", except(ids[25], ids[27], ids[33])}, {"-to:wei.wu", except(ids[25], ids[27], ids[33])},
		{"subject:か", nil},
		{"subject:가", nil},
		{"from:zoe", []int64{ids[12]}},
		{"-from:zoe", except(ids[12])},
		{"-subject:cafe", except(ids[12])},
		{"filename:resume", []int64{ids[12]}},
		{"-filename:resume", except(ids[12])},
		{"label:buro", []int64{ids[12]}},
		{"-label:buro", except(ids[12])},
		{"from:@bucher.example", []int64{}},
		{"to:@bücher.example", []int64{ids[12]}},
		{"to:@bucher.example", []int64{}},
		{"from:alex", []int64{ids[4], ids[11], ids[33], ids[34]}},
		{"from:álvaro", []int64{ids[10]}},
		{"from:alice", []int64{ids[0]}},
		{"from:ALICE@EXAMPLE.COM", []int64{ids[0]}},
		{"to:bob", []int64{ids[0]}},
		{"to:bob to:carol", []int64{ids[0]}},
		{"cc:bob", []int64{ids[1]}},
		{"bcc:carol", []int64{ids[0]}},
		{"from:alice | from:bob", []int64{ids[0], ids[1]}},
		{"label:wor", []int64{ids[0], ids[1]}},
		{"label:été", []int64{ids[2]}},
		{"smaller:2K label:Été", []int64{ids[2]}},
		{"-label:été", except(ids[2])},
		{"from:a_lice", []int64{ids[2]}},
		{"from:lice%tag", []int64{ids[2]}},
		{"label:work_", []int64{ids[0]}},
		{"label:100%", []int64{ids[0]}},
		{"to:absent", []int64{}},
		{"to:@example.org", []int64{ids[20], ids[21], ids[31]}},
		{"-to:@example.org", except(ids[20], ids[21], ids[31])},
		{"to:ann@example.org", []int64{ids[20]}},
		{"to:Ann@Example.org", []int64{ids[20]}},
		{"to:ann", []int64{ids[20], ids[21]}},
		{"smaller:2K to:Ann@Example.org", []int64{ids[20]}},
		{"smaller:2K to:ann", []int64{ids[20], ids[21]}},
		{"-to:ann@example.org", except(ids[20])},
		{"-to:ann", except(ids[20], ids[21])},
	} {
		t.Run(tc.input, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			q := search.ParseOR(tc.input)
			rows, total, err := f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 50)
			require.NoError(err)
			got := make([]int64, 0, len(rows))
			for _, row := range rows {
				got = append(got, row.ID)
			}
			assert.ElementsMatch(tc.want, got)
			assert.Equal(int64(len(tc.want)), total)
			candidates, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), q, 50)
			require.NoError(err)
			assert.ElementsMatch(tc.want, candidates)
			assert.Equal(int64(len(tc.want)), total)
		})
	}
}

// A recipient filter must stay plannable from the rare participant on PostgreSQL.
func TestSearchOperatorsRecipientPlan(t *testing.T) {
	f := storetest.NewPostgresRecipientPlan(t)
	where, args := f.Store.MessageSearchWhereForTest(t.Context(), search.Parse("to:p7@example.org"))
	query := "SELECT COUNT(*) FROM messages m WHERE " + where
	// Without statistics, a semi-join can choose a costly nested loop.
	assert.NotContains(t, f.ExplainPostgres(query, args...), "Nested Loop Semi Join")
	_, err := f.Store.DB().ExecContext(t.Context(), "ANALYZE messages, participants, message_recipients")
	require.NoError(t, err)
	assert.NotContains(t, f.ExplainPostgres(query, args...), "Seq Scan on messages m")
}
