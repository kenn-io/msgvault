package query_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch"
	"go.kenn.io/kit/search/textmatch/textmatchtest"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/filenamediscovery"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"golang.org/x/text/unicode/norm"
)

// TestTextFoldExamples runs the shared examples through the SQL that filters
// use: the selected test store's, with PostgreSQL's precheck, and DuckDB's.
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
	)

	st := testutil.NewTestStore(t)
	var dialect store.Dialect = &store.SQLiteDialect{}
	precheck := func(string) string { return "" }
	if st.IsPostgreSQL() {
		dialect = &store.PostgreSQLDialect{}
		precheck = sqldialect.PostgreSQLFoldPrecheck
	}

	duck, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, duck.Close()) })
	duck.SetMaxOpenConns(1)
	require.NoError(t, duckdbutil.RegisterFold(t.Context(), duck))

	for _, backend := range []struct {
		name     string
		db       *sql.DB
		rebind   func(string) string
		fold     func(string) string
		precheck func(string) string
	}{
		{"store", st.DB(), st.Rebind, dialect.FoldExpression, precheck},
		{"duckdb", duck, func(q string) string { return q }, parquetviews.FoldExpression, func(string) string { return "" }},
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
				stmt, args := match, []any{i, "%" + like.Replace(e.Query) + "%"}
				if pattern := backend.precheck(e.Query); pattern != "" {
					stmt, args = stmt+` AND body ~ ?`, append(args, pattern)
				}
				require.NoError(t, backend.db.QueryRowContext(t.Context(), backend.rebind(stmt), args...).Scan(&count))
				assert.Equal(t, e.Match, count == 1, "%q in %q", e.Query, e.Text)
			}
		})
	}
}

// PostgreSQL can't call textmatch.Fold, so its SQL copy is checked against every
// character it can store, through both the column and the parameter form.
func TestPostgreSQLFoldMatchesTextmatch(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL only")
	}
	dialect := &store.PostgreSQLDialect{}
	// Folding every code point can take longer than the connection's statement timeout.
	tx, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, tx.Rollback()) }()
	_, err = tx.ExecContext(t.Context(), `SET LOCAL statement_timeout = 0`)
	require.NoError(t, err)
	//nolint:kennlint // benchtest: agreeing on every code point is the behavior under test
	rows, err := tx.QueryContext(t.Context(), `SELECT body, `+dialect.FoldExpression("body")+`, `+
		strings.Replace(dialect.FoldExpression("?"), "?", "body", 1)+` FROM (
			SELECT before || chr(code) || after AS body
			FROM generate_series(1, 1114111) AS code
			CROSS JOIN (VALUES ('', ''), ('a', ''), ('', 'b')) AS form(before, after)
			WHERE code NOT BETWEEN 55296 AND 57343
			UNION ALL SELECT U&'\0435\0323\0308'
			UNION ALL SELECT U&'\0401\0345\0300\0308'
			-- Full-width letters beside a common mapped letter and a rare one.
			UNION ALL SELECT U&'\FF21\00D8'
			UNION ALL SELECT U&'\FF21\0531'
		) AS inputs`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	checked, wrong := 0, []string{}
	for rows.Next() {
		var body, column, parameter string
		require.NoError(t, rows.Scan(&body, &column, &parameter))
		checked++
		if want := textmatch.Fold(body); (column != want || parameter != want) && len(wrong) < 20 {
			wrong = append(wrong, fmt.Sprintf("%+q: want %+q, column %+q, parameter %+q", body, want, column, parameter))
		}
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, 3*(int(unicode.MaxRune)-2048)+4, checked)
	assert.Empty(t, wrong)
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

	dialect := &store.PostgreSQLDialect{}
	stmt := `SELECT ` + dialect.FoldExpression("body") + `, ` +
		strings.Replace(dialect.FoldExpression("?"), "?", "body", 1) +
		` FROM (SELECT $1::text AS body) AS input`
	for _, text := range []string{"ОТЧЁТ", "Отчет", "Øyvind", "ΑΘΉΝΑ"} {
		var column, parameter string
		require.NoError(db.QueryRowContext(ctx, stmt, text).Scan(&column, &parameter))
		assert.Equal(t, textmatch.Fold(text), column, "column %q", text)
		assert.Equal(t, textmatch.Fold(text), parameter, "parameter %q", text)
	}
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
					tc.Query, tc.Text, [5]int64{subject, preview, sender, label, file})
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
				assertTextFoldFilters(t, query.BuildEngine(b), tc.Query, tc.Text, ids)
			})
		})
	}
}

// assertTextFoldFilters checks ids holding the text in, in order, the subject,
// preview, sender name, label and file name.
func assertTextFoldFilters(t *testing.T, engine query.Engine, term, text string, ids [5]int64) {
	t.Helper()
	subject, preview, sender, label, file := ids[0], ids[1], ids[2], ids[3], ids[4]
	for filter, holders := range map[string][]int64{
		term:               {subject, preview, sender},
		"subject:" + term:  {subject},
		"from:" + term:     {sender},
		"label:" + term:    {label},
		"filename:" + term: {file},
	} {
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

// Grouped views and their totals must find a message by its subject, preview or
// sender alone, and the Recipients view by a recipient's name too, whether or not
// the full-text index can be used.
func TestAggregateSearchFoldsMessageText(t *testing.T) {
	t.Parallel()
	const term, text, filler = "отчет", "ОТЧЁТ", "zz"
	// Each message has its own sender, recipient and label, named for the field
	// that holds text.
	fields := []string{"subject", "preview", "sender", "recipient", "none"}
	address := func(field string) string { return field + "@z.zz" }
	toAddress := func(field string) string { return "to-" + field + "@z.zz" }
	toName := func(field string) string {
		if field == "recipient" {
			return text
		}
		return filler
	}
	content := func(field string) (subject, snippet, name string) {
		subject, snippet, name = filler, filler, filler
		switch field {
		case "subject":
			subject = text
		case "preview":
			snippet = text
		case "sender":
			name = text
		}
		return subject, snippet, name
	}

	f := storetest.New(t)
	for _, field := range fields {
		subject, snippet, name := content(field)
		id := f.NewMessage().WithSourceMessageID(field).
			WithSubject(subject).WithSnippet(snippet).Create(t, f.Store)
		require.NoError(t, f.Store.ReplaceMessageRecipients(id, "from",
			[]int64{f.EnsureParticipant(address(field), name, "z.zz")}, []string{name}))
		require.NoError(t, f.Store.ReplaceMessageRecipients(id, "to",
			[]int64{f.EnsureParticipant(toAddress(field), toName(field), "z.zz")}, []string{toName(field)}))
		labelID, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, field, field, "user")
		require.NoError(t, err)
		require.NoError(t, f.Store.ReplaceMessageLabels(id, []int64{labelID}))
	}
	indexed := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	var dialect querydialect.Dialect = querydialect.SQLite{}
	if f.Store.IsPostgreSQL() {
		dialect = querydialect.PostgreSQL{}
	}
	unindexed := query.NewEngineWithDialect(f.Store.DB(), dialect)
	unindexed.SetFTSSearchReady(func() bool { return false })

	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.test")
	for _, field := range fields {
		subject, snippet, name := content(field)
		id := b.AddMessage(parquettest.MessageOpt{Subject: subject, Snippet: snippet})
		b.AddFrom(id, b.AddParticipant(address(field), "z.zz", name), name)
		b.AddTo(id, b.AddParticipant(toAddress(field), "z.zz", toName(field)), toName(field))
		b.AddMessageLabel(id, b.AddLabel(field))
	}

	for name, engine := range map[string]query.Engine{
		"store": indexed, "store without index": unindexed, "duckdb": query.BuildEngine(b),
	} {
		t.Run(name, func(t *testing.T) {
			for _, view := range []struct {
				view          query.ViewType
				key           func(string) string
				found, others []string
			}{
				{query.ViewLabels, func(field string) string { return field },
					[]string{"subject", "preview", "sender"}, []string{"recipient", "none"}},
				{query.ViewSenders, address,
					[]string{"subject", "preview", "sender"}, []string{"recipient", "none"}},
				{query.ViewRecipients, toAddress,
					[]string{"subject", "preview", "sender", "recipient"}, []string{"none"}},
			} {
				for expr, want := range map[string][]string{term: view.found, "-" + term: view.others} {
					rows, err := engine.Aggregate(t.Context(), view.view, query.AggregateOptions{SearchQuery: expr, Limit: 10})
					require.NoError(t, err)
					wantKeys, keys := []string{}, []string{}
					for _, field := range want {
						wantKeys = append(wantKeys, view.key(field))
					}
					for _, row := range rows {
						keys = append(keys, row.Key)
					}
					assert.ElementsMatch(t, wantKeys, keys, "%s rows in view %v", expr, view.view)

					stats, err := engine.GetTotalStats(t.Context(), query.StatsOptions{SearchQuery: expr, GroupBy: view.view})
					require.NoError(t, err)
					assert.Equal(t, int64(len(want)), stats.MessageCount, "%s count in view %v", expr, view.view)
				}
			}
		})
	}
}

// Name searches match mid-word. Category and organization filters take a whole
// name, and organization lookup the start of one.
func TestPeopleFiltersFoldText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query, text          string
		match, organizations bool
	}{
		{"отчет", "ОТЧЁТ", true, true},
		{"Müller", "Muller", true, true},
		{"йк", "Зайка", true, false},
		{"!", "！", false, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			person := createNamedPerson(t, st, tc.text)
			want := []int64{}
			if tc.match {
				want = []int64{person.ID}
			}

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
			assert.Equal(t, tc.match, len(completions) > 0, "completion")

			if !tc.organizations {
				return
			}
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
		hash.Write([]byte(textmatch.Fold(string(r))))
		hash.Write([]byte{0})
	}
	assert.Equal(t, "8169b9d106af92dc4ea35189a813a28d861e1e59e38f05551398fdac1131b1c7", hex.EncodeToString(hash.Sum(nil)),
		"textmatch.Fold changed its results: raise TextFoldVersion and SchemaVersion, then update this hash")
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
