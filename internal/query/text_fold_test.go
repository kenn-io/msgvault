package query_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/filenamediscovery"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/textfold"
	"golang.org/x/text/unicode/norm"
)

// TestTextFoldExamples runs the shared examples through the SQL that filters
// use: the selected test store's and DuckDB's.
func TestTextFoldExamples(t *testing.T) {
	t.Parallel()
	// Beyond the shared examples: matches that start or end inside one stored
	// character, marks between letters, and letters a pattern could read as syntax.
	examples := append(textmatchtest.Examples(),
		textmatchtest.Example{Query: "as", Text: "aß", Match: true},
		textmatchtest.Example{Query: "sa", Text: "ßa", Match: true},
		textmatchtest.Example{Query: "sss", Text: "ßſ", Match: true},
		textmatchtest.Example{Query: "fi", Text: "ﬁle", Match: true},
		textmatchtest.Example{Query: "eee", Text: norm.NFD.String("ÉÉÉ"), Match: true},
		textmatchtest.Example{Query: "^-]\\", Text: "a^-]\\b", Match: true},
		textmatchtest.Example{Query: "a한", Text: "A한", Match: true},
		textmatchtest.Example{Query: "Pat's plan", Text: "Pat\u2019s plan", Match: true},
		textmatchtest.Example{Query: "O\u2019Neil", Text: "Pat O'Neil", Match: true},
		textmatchtest.Example{Query: "O'Neil", Text: "Pat O\u2018Neil", Match: true},
		textmatchtest.Example{Query: "O'Neil", Text: "Pat O\u02bcNeil", Match: true},
	)

	st := testutil.NewTestStore(t)
	var dialect store.Dialect = &store.SQLiteDialect{}
	if st.IsPostgreSQL() {
		dialect = &store.PostgreSQLDialect{}
	}

	duck, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, duck.Close()) })
	duck.SetMaxOpenConns(1)
	require.NoError(t, duckdbutil.RegisterFold(t.Context(), duck))

	for _, backend := range []struct {
		name   string
		db     *sql.DB
		rebind func(string) string
		fold   func(string) string
	}{
		{"store", st.DB(), st.Rebind, dialect.FoldExpression},
		{"duckdb", duck, func(q string) string { return q }, parquetviews.FoldExpression},
	} {
		t.Run(backend.name, func(t *testing.T) {
			_, err := backend.db.ExecContext(t.Context(), `CREATE TABLE fold_examples (id INTEGER, body TEXT)`)
			require.NoError(t, err)
			for i, e := range examples {
				_, err := backend.db.ExecContext(t.Context(),
					backend.rebind(`INSERT INTO fold_examples (id, body) VALUES (?, ?)`), i, e.Text)
				require.NoError(t, err)
			}
			match := `SELECT COUNT(*) FROM fold_examples WHERE id = ? AND ` +
				backend.fold("body") + ` LIKE ` + backend.fold("?") + ` ESCAPE '\'`
			like := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
			for i, e := range examples {
				var count int
				require.NoError(t, backend.db.QueryRowContext(t.Context(), backend.rebind(match), i, "%"+like.Replace(e.Query)+"%").Scan(&count))
				assert.Equal(t, e.Match, count == 1, "%q in %q", e.Query, e.Text)
			}
		})
	}
}

// A database whose LC_CTYPE is C lowercases only ASCII letters by itself.
func TestPostgreSQLFoldInCLocaleDatabase(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL only")
	}
	require := require.New(t)
	ctx := t.Context()
	var name string
	require.NoError(st.DB().QueryRowContext(ctx,
		`SELECT 'msgvault_c_' || substr(md5(random()::text), 1, 12)`).Scan(&name))
	_, err := st.DB().ExecContext(ctx,
		`CREATE DATABASE `+name+` ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`)
	require.NoError(err)
	t.Cleanup(func() {
		_, err := st.DB().ExecContext(context.WithoutCancel(ctx), `DROP DATABASE `+name+` WITH (FORCE)`)
		assert.NoError(t, err)
	})
	target, err := url.Parse(os.Getenv("MSGVAULT_TEST_DB"))
	require.NoError(err)
	target.Path = "/" + name
	db, err := sql.Open("pgx", target.String())
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	require.NoError(store.EnsurePostgresFoldFunction(ctx, db))

	dialect := &store.PostgreSQLDialect{}
	stmt := `SELECT ` + dialect.FoldExpression("body") + ` FROM (SELECT $1::text AS body) AS input`
	for _, text := range []string{"ОТЧЁТ", "Отчет", "Øyvind", "ΑΘΉΝΑ", "Pat\u2019s", "O\u2018Neil"} {
		var folded string
		require.NoError(db.QueryRowContext(ctx, stmt, text).Scan(&folded))
		assert.Equal(t, textfold.Fold(text), folded, "%q", text)
	}
}

// A non-UTF8 PostgreSQL database upgrades without failing and keeps case-only
// matching.
func TestPostgreSQLUpgradeSQLASCII(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL only")
	}
	require := require.New(t)
	ctx := t.Context()
	var name string
	require.NoError(st.DB().QueryRowContext(ctx,
		`SELECT 'msgvault_ascii_' || substr(md5(random()::text), 1, 12)`).Scan(&name))
	_, err := st.DB().ExecContext(ctx,
		`CREATE DATABASE `+name+` ENCODING 'SQL_ASCII' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`)
	require.NoError(err)
	t.Cleanup(func() {
		_, err := st.DB().ExecContext(context.WithoutCancel(ctx), `DROP DATABASE `+name+` WITH (FORCE)`)
		assert.NoError(t, err)
	})
	target, err := url.Parse(os.Getenv("MSGVAULT_TEST_DB"))
	require.NoError(err)
	target.Path = "/" + name

	asciiStore, err := store.OpenPostgresContext(ctx, target.String())
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(t, asciiStore.Close()) })
	require.NoError(asciiStore.InitSchemaContext(ctx))

	source, err := asciiStore.GetOrCreateSource("gmail", "archive@example.test")
	require.NoError(err)
	convID, err := asciiStore.EnsureConversation(ctx, source.ID, "thread-1", "Thread")
	require.NoError(err)
	msgID, err := asciiStore.UpsertMessage(&store.Message{
		ConversationID: convID, SourceID: source.ID, SourceMessageID: "ascii-1",
		MessageType: "email", Subject: sql.NullString{String: "Müller", Valid: true},
	})
	require.NoError(err)

	engine := query.NewEngine(asciiStore.DB(), true)
	rows, err := engine.SearchFast(ctx, search.Parse("subject:ller"), query.MessageFilter{}, 10, 0)
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(t, msgID, rows[0].ID)
}

// A Turkish name column must not hide "Iris" from a suggestion for "iris".
func TestPersonCompletionUnderTurkishCasing(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL only")
	}
	require := require.New(t)
	createNamedPerson(t, st, "Iris")
	_, err := st.DB().ExecContext(t.Context(), `ALTER TABLE person_names
		ALTER COLUMN formatted TYPE text COLLATE "tr-x-icu",
		ALTER COLUMN original_value TYPE text COLLATE "tr-x-icu"`)
	require.NoError(err)
	rows, err := st.CompletePersonProfilesContext(t.Context(), store.PersonCompletionQuery{Query: "iris", Limit: 8})
	require.NoError(err)
	// The person's organization is named Iris too, so look for the name itself.
	names := []string{}
	for _, row := range rows {
		if row.Kind == "name" {
			names = append(names, row.MatchValue)
		}
	}
	assert.Equal(t, []string{"iris"}, names)
}

// TestTextFoldFilters gives each field its own message, so every filter has to
// find the text where it is.
func TestTextFoldFilters(t *testing.T) {
	t.Parallel()
	// The other fields and the addresses hold no example query.
	const filler, address = "zz", "x@z.zz"
	// One accent in the stored text, one in the typed text.
	for _, tc := range []struct{ Query, Text string }{{"отчет", "ОТЧЁТ"}, {"Müller", "Muller"}} {
		t.Run(tc.Query, func(t *testing.T) {
			t.Parallel()
			f := storetest.New(t)
			message := func(field, subject, snippet string) int64 {
				return f.NewMessage().WithSourceMessageID(field).
					WithSubject(subject).WithSnippet(snippet).Create(t, f.Store)
			}
			subject := message("subject", tc.Text, filler)
			preview := message("preview", filler, tc.Text)
			sender := message("sender", filler, filler)
			require.NoError(t, f.Store.ReplaceMessageRecipients(sender, "from",
				[]int64{f.EnsureParticipant(address, tc.Text, "z.zz")}, []string{tc.Text}))
			label := message("label", filler, filler)
			labelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "Label_1", tc.Text, "user")
			require.NoError(t, err)
			require.NoError(t, f.Store.ReplaceMessageLabels(label, []int64{labelID}))
			file := message("file", filler, filler)
			require.NoError(t, f.Store.UpsertAttachment(t.Context(), file, tc.Text+".pdf", "application/pdf", "ab/file", "ab", 1))
			t.Run("store", func(t *testing.T) {
				assertTextFoldFilters(t, query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()),
					tc.Query, tc.Text, [5]int64{subject, preview, sender, label, file}, f.Store.IsPostgreSQL())
			})

			t.Run("duckdb", func(t *testing.T) {
				b := parquettest.NewBuilder(t)
				b.AddSource("archive@example.test")
				ids := [5]int64{}
				for n := range ids {
					opt := parquettest.MessageOpt{Subject: filler, Snippet: filler}
					switch n {
					case 0:
						opt.Subject = tc.Text
					case 1:
						opt.Snippet = tc.Text
					}
					ids[n] = b.AddMessage(opt)
				}
				b.AddFrom(ids[2], b.AddParticipant(address, "z.zz", tc.Text), tc.Text)
				b.AddMessageLabel(ids[3], b.AddLabel(tc.Text))
				b.AddAttachment(ids[4], 1, tc.Text+".pdf")
				assertTextFoldFilters(t, query.BuildEngine(b), tc.Query, tc.Text, ids, false)
			})
		})
	}
}

// assertTextFoldFilters checks ids holding the text in, in order, the subject,
// preview, sender name, label and file name. On PostgreSQL, bare-term quick
// search matches by case only while structured filters and grouped views fold.
func assertTextFoldFilters(t *testing.T, engine query.Engine, term, text string, ids [5]int64, pg bool) {
	t.Helper()
	subject, preview, sender, label, file := ids[0], ids[1], ids[2], ids[3], ids[4]
	filters := map[string][]int64{
		term:               {subject, preview, sender},
		"subject:" + term:  {subject},
		"from:" + term:     {sender},
		"label:" + term:    {label},
		"filename:" + term: {file},
	}
	if pg {
		filters[term] = []int64{}
		filters[strings.ToLower(text)] = []int64{subject, preview, sender}
	}
	for filter, holders := range filters {
		others := []int64{}
		for _, id := range ids {
			found := false
			for _, holder := range holders {
				found = found || holder == id
			}
			if !found {
				others = append(others, id)
			}
		}
		for expr, want := range map[string][]int64{filter: holders, "-" + filter: others} {
			rows, err := engine.SearchFast(t.Context(), search.Parse(expr), query.MessageFilter{}, 10, 0)
			require.NoError(t, err, expr)
			got := []int64{}
			for _, row := range rows {
				got = append(got, row.ID)
			}
			assert.ElementsMatch(t, want, got, expr)
		}
	}
	for view, search := range map[query.ViewType]string{query.ViewLabels: term, query.ViewSenderNames: term} {
		rows, err := engine.Aggregate(t.Context(), view, query.AggregateOptions{SearchQuery: search, Limit: 10})
		require.NoError(t, err)
		keys := []string{}
		for _, row := range rows {
			keys = append(keys, row.Key)
		}
		assert.Contains(t, keys, text, "view %v", view)
	}
}

// Category and organization filters take a whole name, and organization lookup
// the start of one.
func TestPeopleFiltersFoldText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query, text string
	}{
		{"еж", "ЁЖ"},
		{"Müller", "Muller"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			person := createNamedPerson(t, st, tc.text)
			want := []int64{person.ID}

			page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Query: tc.query})
			require.NoError(err)
			assert.ElementsMatch(t, want, directoryIDs(page), "directory")

			candidates, err := st.FindContactCandidatesContext(ctx, store.ContactCandidateQuery{Query: tc.query})
			require.NoError(err)
			assert.Len(t, candidates.Candidates, len(want), "contact candidates")

			timeline, err := st.ResolveTimelinePersonContext(ctx, "name", tc.query, 10)
			require.NoError(err)
			assert.Len(t, timeline, len(want), "timeline name")

			completions, err := st.CompletePersonProfilesContext(ctx, store.PersonCompletionQuery{Query: tc.query, Limit: 8})
			require.NoError(err)
			assert.NotEmpty(t, completions, "completion")

			for name, filter := range map[string]store.DirectoryPeopleQuery{
				"category":     {Category: tc.query},
				"organization": {Organization: tc.query},
			} {
				page, err := st.DirectoryPeoplePageContext(ctx, filter)
				require.NoError(err, name)
				assert.ElementsMatch(t, want, directoryIDs(page), name)
			}

			organizations, err := st.ListOrganizationsContext(ctx, store.OrganizationFilter{Query: tc.query})
			require.NoError(err)
			assert.Len(t, organizations, len(want), "organizations")
		})
	}
}

func directoryIDs(page *store.DirectoryPeoplePage) []int64 {
	ids := []int64{}
	for _, found := range page.People {
		ids = append(ids, found.ID)
	}
	return ids
}

// createNamedPerson files a person whose name, category and organization are all
// text.
func createNamedPerson(t *testing.T, st *store.Store, text string) *store.Person {
	t.Helper()
	require := require.New(t)
	ctx := t.Context()
	participantID, err := st.EnsureParticipantByIdentifier("email", "x@z.zz", text)
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, participantID)
	require.NoError(err)
	person, err = st.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, &text)
	require.NoError(err)
	_, err = st.AddPersonNameContext(ctx, person.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: &text, OriginalValue: text,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	_, err = st.AddPersonCategoryContext(ctx, person.ID, store.PersonCategoryInput{
		OriginalValue: text, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	organization, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{
		Name: text, Kind: store.OrganizationKindCompany,
	})
	require.NoError(err)
	_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
	})
	require.NoError(err)
	return person
}

// Stored folded text is only as current as TextFoldVersion.
func TestTextFoldResultsMatchStoredVersion(t *testing.T) {
	hash := sha256.New()
	for r := range rune(0x10000) {
		hash.Write([]byte(textfold.Fold(string(r))))
		hash.Write([]byte{0})
	}
	assert.Equal(t, "6e5f7be1a7cf8785eb3f0db0a75486c916be763e6088da7866bdcbd47fdcdc71", hex.EncodeToString(hash.Sum(nil)),
		"textfold.Fold changed its results: raise TextFoldVersion and SchemaVersion, then update this hash")
}

// An archive written under the previous folding kept ё in stored filenames.
func TestTextFoldUpgradeRebuildsStoredNames(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)

	source, err := st.GetOrCreateSource("gmail", "archive@example.test")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(ctx, source.ID, "thread", "Thread")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{ConversationID: conversationID, SourceID: source.ID, SourceMessageID: "one", MessageType: "email"})
	require.NoError(err)
	require.NoError(st.UpsertAttachment(ctx, messageID, "ОТЧЁТ.pdf", "application/pdf", "ab/file", "ab", 1))
	drain := func() {
		for range 20 {
			batch, err := st.FilenameDiscoveryBatchContext(ctx)
			require.NoError(err)
			if batch.Status.Phase == "ready" {
				return
			}
		}
		require.FailNow("filename suggestions never became ready")
	}
	drain()
	query, err := filenamediscovery.ParseQuery("отчет")
	require.NoError(err)

	for _, statement := range []string{
		`UPDATE filename_discovery_tokens SET token_key = '` + hex.EncodeToString([]byte("отчёт")) + `' WHERE token_key = '` + hex.EncodeToString([]byte("отчет")) + `'`,
		`UPDATE filename_discovery_entries SET normalized_name = 'отчёт.pdf'`,
		`DELETE FROM applied_migrations WHERE name = 'filename_discovery_text_fold'`,
	} {
		result, err := st.DB().ExecContext(ctx, statement)
		require.NoError(err, statement)
		changed, err := result.RowsAffected()
		require.NoError(err, statement)
		require.Positive(changed, statement)
	}
	require.NoError(st.InitSchema())

	status, err := st.FilenameDiscoveryStatusContext(ctx)
	require.NoError(err)
	assert.Equal(t, "bootstrap", status.Phase)
	drain()
	candidates, err := st.FilenameCandidatesContext(ctx, query, store.FilenameSuggestionScope{})
	require.NoError(err)
	assert.Len(t, candidates.IDs, 1)
}

// ViewRecipients search matches a recipient by folded display name in both
// grouped rows and totals, even when the address and message text do not match.
func TestViewRecipientsSearchMatchesFoldedDisplayName(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()

	matched := f.NewMessage().WithSourceMessageID("matched").
		WithSubject("zz").WithSnippet("zz").Create(t, f.Store)
	require.NoError(t, f.Store.ReplaceMessageRecipients(matched, "to",
		[]int64{f.EnsureParticipant("x@example.test", "Müller", "example.test")}, []string{"Müller"}))

	other := f.NewMessage().WithSourceMessageID("other").
		WithSubject("zz").WithSnippet("zz").Create(t, f.Store)
	require.NoError(t, f.Store.ReplaceMessageRecipients(other, "to",
		[]int64{f.EnsureParticipant("y@example.test", "Other", "example.test")}, []string{"Other"}))

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())

	rows, err := engine.Aggregate(ctx, query.ViewRecipients, query.AggregateOptions{
		SearchQuery: "muller",
		Limit:       10,
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "x@example.test", rows[0].Key)
	assert.Equal(t, int64(1), rows[0].Count)

	stats, err := engine.GetTotalStats(ctx, query.StatsOptions{
		GroupBy:     query.ViewRecipients,
		SearchQuery: "muller",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.MessageCount)
}

// ViewRecipients search matches the saved participant name rather than
// per-message header display names, keeping grouped rows and totals aligned
// when a participant's header name differs or repeats across To and Cc.
func TestViewRecipientsSearchUsesParticipantName(t *testing.T) {
	t.Parallel()

	t.Run("participant name differs from header name", func(t *testing.T) {
		t.Parallel()
		f := storetest.New(t)
		ctx := t.Context()

		msg := f.NewMessage().WithSourceMessageID("header-diff").
			WithSubject("zz").WithSnippet("zz").Create(t, f.Store)
		participant := f.EnsureParticipant("x@example.test", "Müller", "example.test")
		require.NoError(t, f.Store.ReplaceMessageRecipients(msg, "to", []int64{participant}, []string{"Accounts"}))

		engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())

		rows, err := engine.Aggregate(ctx, query.ViewRecipients, query.AggregateOptions{
			SearchQuery: "muller",
			Limit:       10,
		})
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, "x@example.test", rows[0].Key)
		assert.Equal(t, int64(1), rows[0].Count)

		stats, err := engine.GetTotalStats(ctx, query.StatsOptions{
			GroupBy:     query.ViewRecipients,
			SearchQuery: "muller",
		})
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.MessageCount)
	})

	for _, tc := range []struct {
		name            string
		participantName string
		wantCount       int64
	}{
		{name: "duplicate recipient saved as Other", participantName: "Other", wantCount: 0},
		{name: "duplicate recipient saved as Müller", participantName: "Müller", wantCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := storetest.New(t)
			ctx := t.Context()

			msg := f.NewMessage().WithSourceMessageID("dup-recip").
				WithSubject("zz").WithSnippet("zz").Create(t, f.Store)
			participant := f.EnsureParticipant("x@example.test", tc.participantName, "example.test")
			require.NoError(t, f.Store.ReplaceMessageRecipients(msg, "to", []int64{participant}, []string{"Other"}))
			require.NoError(t, f.Store.ReplaceMessageRecipients(msg, "cc", []int64{participant}, []string{"Müller"}))

			engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())

			rows, err := engine.Aggregate(ctx, query.ViewRecipients, query.AggregateOptions{
				SearchQuery: "muller",
				Limit:       10,
			})
			require.NoError(t, err)
			require.Len(t, rows, int(tc.wantCount))
			if tc.wantCount == 1 {
				assert.Equal(t, "x@example.test", rows[0].Key)
				assert.Equal(t, int64(1), rows[0].Count)
			}

			stats, err := engine.GetTotalStats(ctx, query.StatsOptions{
				GroupBy:     query.ViewRecipients,
				SearchQuery: "muller",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantCount, stats.MessageCount)
		})
	}
}

// ViewRecipients totals must exclude phone-only recipients that cannot produce
// a grouped row, while ViewRecipientNames keeps matching them.
func TestViewRecipientsSearchExcludesPhoneOnlyParticipant(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()

	msg, err := f.Store.UpsertMessage(&store.Message{
		ConversationID:  f.ConvID,
		SourceID:        f.Source.ID,
		SourceMessageID: "phone-only-imessage",
		MessageType:     "imessage",
		Subject:         sql.NullString{String: "zz", Valid: true},
		Snippet:         sql.NullString{String: "zz", Valid: true},
	})
	require.NoError(t, err)
	phoneRecipient, err := f.Store.EnsureParticipantByIdentifier("phone", "+15551234567", "Müller")
	require.NoError(t, err)
	require.NoError(t, f.Store.ReplaceMessageRecipients(msg, "to", []int64{phoneRecipient}, []string{"Müller"}))

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())

	rows, err := engine.Aggregate(ctx, query.ViewRecipients, query.AggregateOptions{
		SearchQuery: "message_type:imessage muller",
		Limit:       10,
	})
	require.NoError(t, err)
	assert.Empty(t, rows)

	stats, err := engine.GetTotalStats(ctx, query.StatsOptions{
		GroupBy:     query.ViewRecipients,
		SearchQuery: "message_type:imessage muller",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(0), stats.MessageCount)

	nameRows, err := engine.Aggregate(ctx, query.ViewRecipientNames, query.AggregateOptions{
		SearchQuery: "message_type:imessage muller",
		Limit:       10,
	})
	require.NoError(t, err)
	require.Len(t, nameRows, 1)
	assert.Equal(t, "Müller", nameRows[0].Key)
	assert.Equal(t, int64(1), nameRows[0].Count)

	nameStats, err := engine.GetTotalStats(ctx, query.StatsOptions{
		GroupBy:     query.ViewRecipientNames,
		SearchQuery: "message_type:imessage muller",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), nameStats.MessageCount)
}

func TestViewRecipientsExcludedNameWithPhoneRecipient(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	msg, err := f.Store.UpsertMessage(&store.Message{
		ConversationID:  f.ConvID,
		SourceID:        f.Source.ID,
		SourceMessageID: "mixed-recipients",
		MessageType:     "imessage",
		Subject:         sql.NullString{String: "zz", Valid: true},
		Snippet:         sql.NullString{String: "zz", Valid: true},
	})
	require.NoError(t, err)
	email := f.EnsureParticipant("x@example.test", "Müller", "example.test")
	phone, err := f.Store.EnsureParticipantByIdentifier("phone", "+15551234567", "Smith")
	require.NoError(t, err)
	require.NoError(t, f.Store.ReplaceMessageRecipients(msg, "to", []int64{email, phone}, []string{"Müller", "Smith"}))

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	const search = "message_type:imessage -muller"
	rows, err := engine.Aggregate(t.Context(), query.ViewRecipients, query.AggregateOptions{SearchQuery: search})
	require.NoError(t, err)
	assert.Empty(t, rows)
	stats, err := engine.GetTotalStats(t.Context(), query.StatsOptions{GroupBy: query.ViewRecipients, SearchQuery: search})
	require.NoError(t, err)
	assert.Zero(t, stats.MessageCount)
}

// ViewRecipients search matches a folded recipient email address independently
// of its saved display name in both grouped rows and totals.
func TestViewRecipientsSearchMatchesFoldedEmailAddress(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()

	msg := f.NewMessage().WithSourceMessageID("folded-email").
		WithSubject("zz").WithSnippet("zz").Create(t, f.Store)
	participant := f.EnsureParticipant("müller@example.test", "Accounts", "example.test")
	require.NoError(t, f.Store.ReplaceMessageRecipients(msg, "to", []int64{participant}, []string{"Accounts"}))

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())

	rows, err := engine.Aggregate(ctx, query.ViewRecipients, query.AggregateOptions{
		SearchQuery: "muller",
		Limit:       10,
	})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "müller@example.test", rows[0].Key)
	assert.Equal(t, int64(1), rows[0].Count)

	stats, err := engine.GetTotalStats(ctx, query.StatsOptions{
		GroupBy:     query.ViewRecipients,
		SearchQuery: "muller",
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.MessageCount)
}
