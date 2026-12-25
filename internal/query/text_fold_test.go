package query_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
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
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestTextFoldExamples runs the shared examples through the SQL that filters
// use: the selected test store's and DuckDB's.
func TestTextFoldExamples(t *testing.T) {
	t.Parallel()
	examples := textmatchtest.Examples()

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
			stmt := backend.rebind(`SELECT COUNT(*) FROM fold_examples WHERE id = ? AND ` +
				backend.fold("body") + ` LIKE ` + backend.fold("?") + ` ESCAPE '\'`)
			for i, e := range examples {
				var count int
				require.NoError(t, backend.db.QueryRowContext(t.Context(), stmt, i, "%"+e.Query+"%").Scan(&count))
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
	//nolint:kennlint // benchtest: agreeing on every code point is the behavior under test
	rows, err := st.DB().QueryContext(t.Context(), `SELECT body, `+dialect.FoldExpression("body")+`, `+
		strings.Replace(dialect.FoldExpression("?"), "?", "body", 1)+` FROM (
			SELECT before || chr(code) || after AS body
			FROM generate_series(1, 1114111) AS code
			CROSS JOIN (VALUES ('', ''), ('a', ''), ('', 'b')) AS form(before, after)
			WHERE code NOT BETWEEN 55296 AND 57343
			UNION ALL SELECT U&'\0435\0323\0308'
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
	assert.Equal(t, 3*(int(unicode.MaxRune)-2048)+1, checked)
	assert.Empty(t, wrong)
}

// wholeNames are the cases for filters that don't match mid-word.
var wholeNames = []textmatchtest.Example{
	{Query: "muller", Text: "Müller", Match: true},
	{Query: "отчет", Text: "ОТЧЁТ", Match: true},
	{Query: "strasse", Text: "Straße", Match: true},
	{Query: "и", Text: "Зайка", Match: false},
}

// TestTextFoldFilters gives each field its own message, so every filter has to
// find the text where it is.
func TestTextFoldFilters(t *testing.T) {
	t.Parallel()
	// The other fields and the addresses hold no example query.
	const filler, address = "zz", "x@z.zz"
	for _, tc := range textmatchtest.Examples() {
		t.Run(fmt.Sprintf("%+q in %+q", tc.Query, tc.Text), func(t *testing.T) {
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
					tc.Query, tc.Text, tc.Match, [5]int64{subject, preview, sender, label, file})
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
				assertTextFoldFilters(t, query.BuildEngine(b), tc.Query, tc.Text, tc.Match, ids)
			})
		})
	}
}

// assertTextFoldFilters checks ids holding the text in, in order, the subject,
// preview, sender name, label and file name.
func assertTextFoldFilters(t *testing.T, engine query.Engine, term, text string, match bool, ids [5]int64) {
	t.Helper()
	subject, preview, sender, label, file := ids[0], ids[1], ids[2], ids[3], ids[4]
	for filter, holders := range map[string][]int64{
		term:               {subject, preview, sender},
		"subject:" + term:  {subject},
		"from:" + term:     {sender},
		"label:" + term:    {label},
		"filename:" + term: {file},
	} {
		if !match {
			holders = nil
		}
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
		if match {
			assert.Contains(t, keys, text, "view %v", view)
		} else {
			assert.Empty(t, keys, "view %v", view)
		}
	}
}

// These name searches match mid-word.
func TestPeopleFiltersFoldText(t *testing.T) {
	t.Parallel()
	examples := append(textmatchtest.Examples(), textmatchtest.Example{Query: "йк", Text: "Зайка", Match: true})
	for _, tc := range examples {
		t.Run(fmt.Sprintf("%+q in %+q", tc.Query, tc.Text), func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			person := createNamedPerson(t, st, tc.Text)
			want := []int64{}
			if tc.Match {
				want = []int64{person.ID}
			}

			page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Query: tc.Query})
			require.NoError(err)
			assert.ElementsMatch(t, want, directoryIDs(page), "directory")

			candidates, err := st.FindContactCandidatesContext(ctx, store.ContactCandidateQuery{Query: tc.Query})
			require.NoError(err)
			assert.Len(t, candidates.Candidates, len(want), "contact candidates")

			timeline, err := st.ResolveTimelinePersonContext(ctx, "name", tc.Query, 10)
			require.NoError(err)
			assert.Len(t, timeline, len(want), "timeline name")

			completions, err := st.CompletePersonProfilesContext(ctx, store.PersonCompletionQuery{Query: tc.Query, Limit: 8})
			require.NoError(err)
			assert.Equal(t, tc.Match, len(completions) > 0, "completion")
		})
	}
}

// Category and organization filters take a whole name, and organization lookup
// the start of one.
func TestOrganizationFiltersFoldText(t *testing.T) {
	t.Parallel()
	for _, tc := range wholeNames {
		t.Run(tc.Query, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			person := createNamedPerson(t, st, tc.Text)
			want := []int64{}
			if tc.Match {
				want = []int64{person.ID}
			}

			for name, filter := range map[string]store.DirectoryPeopleQuery{
				"category":     {Category: tc.Query},
				"organization": {Organization: tc.Query},
			} {
				page, err := st.DirectoryPeoplePageContext(ctx, filter)
				require.NoError(err, name)
				assert.ElementsMatch(t, want, directoryIDs(page), name)
			}

			organizations, err := st.ListOrganizationsContext(ctx, store.OrganizationFilter{Query: tc.Query})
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

// An archive written under the previous folding kept ё in both stored copies.
func TestTextFoldUpgradeRebuildsStoredNames(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	st := testutil.NewSQLiteTestStore(t)

	participantID, err := st.EnsureParticipantByIdentifier("email", "person@example.test", "ОТЧЁТ")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, participantID)
	require.NoError(err)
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
		`UPDATE directory_person_tokens SET token_key = '` + hex.EncodeToString([]byte("отчёт")) + `' WHERE token_key = '` + hex.EncodeToString([]byte("отчет")) + `'`,
		`UPDATE filename_discovery_tokens SET token_key = '` + hex.EncodeToString([]byte("отчёт")) + `' WHERE token_key = '` + hex.EncodeToString([]byte("отчет")) + `'`,
		`UPDATE filename_discovery_entries SET normalized_name = 'отчёт.pdf'`,
		`UPDATE applied_migrations SET version = 2 WHERE name = 'directory_projection_v1'`,
		`DELETE FROM applied_migrations WHERE name = 'filename_discovery_text_fold'`,
	} {
		result, err := st.DB().ExecContext(ctx, statement)
		require.NoError(err, statement)
		changed, err := result.RowsAffected()
		require.NoError(err, statement)
		require.Positive(changed, statement)
	}
	require.NoError(st.InitSchema())

	page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Query: "отчет"})
	require.NoError(err)
	require.Len(page.People, 1)
	assert.Equal(t, person.ID, page.People[0].ID)
	status, err := st.FilenameDiscoveryStatusContext(ctx)
	require.NoError(err)
	assert.Equal(t, "bootstrap", status.Phase)
	drain()
	candidates, err := st.FilenameCandidatesContext(ctx, query, store.FilenameSuggestionScope{})
	require.NoError(err)
	assert.Len(t, candidates.IDs, 1)
}
