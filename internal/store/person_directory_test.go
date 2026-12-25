package store_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"pgregory.net/rapid"
)

// This catches a directory query that ignores its typo-tolerant lexical
// matching or any of its conjunctive profile filters.
func TestDirectoryPeoplePageContextFiltersRanksAndPaginates(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	alice := createDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "Alicia Example", "alicia@example.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "Alice Other", "other@example.test", "colleague", "active", "Other Co")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
		Query: "alcie", Category: "friend", Organization: "Acme", ContactState: "active", Limit: 1,
	})
	require.NoError(err)
	require.Len(page.People, 1)
	assert.Equal(alice.ID, page.People[0].ID)
	assert.Equal([]string{"friend"}, page.People[0].Categories)
	assert.Equal([]string{"Acme"}, page.People[0].Organizations)
	assert.Empty(page.NextCursor)
}

// This catches a sort regression where one-edit typo matches outrank exact or
// prefix matches, which would make a Directory result order unpredictable.
func TestDirectoryPeoplePageContextRanksExactAndPrefixBeforeFuzzyMatches(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := createDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "active", "Acme")
	alicf := createDirectoryPerson(t, st, "Alicf Example", "alicf@example.test", "friend", "active", "Acme")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "alice"})
	require.NoError(t, err)
	require.Len(t, page.People, 2)
	assert.Equal(t, []int64{alice.ID, alicf.ID}, directoryPersonIDs(page.People))
}

// A name that starts with the typed letters lists before one that only holds
// them, and pages keep that order.
func TestDirectoryPeoplePageContextRanksPrefixBeforeMidWordMatches(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	var want []int64
	for _, name := range []string{"Zanders", "Aidan", "Joan", "Anderz", "Andres"} {
		want = append(want, createDirectoryPerson(t, st, name, strings.ToLower(name)+"@example.test", "friend", "active", "Acme").ID)
	}
	prefix := createDirectoryPerson(t, st, "Anders", "anders@example.test", "friend", "active", "Acme")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "an", Sort: store.DirectoryPeopleSortName})
	require.NoError(err)
	assert.Equal(t, []int64{prefix.ID, want[3], want[4], want[1], want[2], want[0]}, directoryPersonIDs(page.People))

	// One result a page, so the cursor crosses every tier, typos included.
	var ids []int64
	for cursor := ""; ; {
		page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
			Query: "anders", Sort: store.DirectoryPeopleSortName, Limit: 1, Cursor: cursor,
		})
		require.NoError(err)
		ids = append(ids, directoryPersonIDs(page.People)...)
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	assert.Equal(t, []int64{prefix.ID, want[0], want[3], want[4]}, ids)
}

// A vowel sign or virama is part of its word, so it doesn't split a name into
// single letters that match other names.
func TestDirectoryPeoplePageContextKeepsMarksInWords(t *testing.T) {
	st := testutil.NewTestStore(t)
	kiran := createDirectoryPerson(t, st, "किरण", "kiran@example.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "कमल", "kamal@example.test", "friend", "active", "Acme")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "कि"})
	require.NoError(t, err)
	assert.Equal(t, []int64{kiran.ID}, directoryPersonIDs(page.People))
}

// This catches backend-specific SQL lowercasing: Directory matching must use
// the same Go-canonical Unicode token representation on every backend.
func TestDirectoryPeoplePageContextMatchesUnicodeCaseFoldedTokens(t *testing.T) {
	st := testutil.NewTestStore(t)
	emile := createDirectoryPerson(t, st, "Émile Example", "emile@example.test", "friend", "active", "Acme")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "émile"})
	require.NoError(t, err)
	assert.Equal(t, []int64{emile.ID}, directoryPersonIDs(page.People))

	person := createDirectoryPerson(t, st, "Zoë Noé Núñez", "person@example.test", "friend", "active", "Acme")
	for _, q := range []string{"zoe", "noe", "nunez"} {
		page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: q})
		require.NoError(t, err)
		assert.Equal(t, []int64{person.ID}, directoryPersonIDs(page.People), q)
	}
}

// This catches canonical-equivalence regressions across every persisted key:
// composed and decomposed spellings must qualify, filter, sort, and resume
// through the same cursor sequence on the configured backend.
func TestDirectoryPeoplePageContextNormalizesCanonicalUnicodeAcrossKeys(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	composed := createDirectoryPerson(t, st, "Ålpha", "unicode-first@example.test", "Café", "active", "Ångström")
	decomposed := createDirectoryPerson(t, st, "A\u030Alpha", "unicode-second@example.test", "Cafe\u0301", "active", "A\u030Angstro\u0308m")

	for _, query := range []string{"ålpha", "a\u030alpha"} {
		page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
			Query: query, Category: "Cafe\u0301", Organization: "Ångström",
		})
		require.NoError(err)
		assert.Equal([]int64{composed.ID, decomposed.ID}, directoryPersonIDs(page.People))
	}

	first, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1})
	require.NoError(err)
	require.NotEmpty(first.NextCursor)
	second, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
		Limit: 1, Cursor: first.NextCursor,
	})
	require.NoError(err)
	assert.Equal([]int64{composed.ID, decomposed.ID},
		append(directoryPersonIDs(first.People), directoryPersonIDs(second.People)...))
}

// This catches a search path that recognizes only a fixed punctuation list
// instead of the Unicode-aware lexical token boundaries used by Directory.
func TestDirectoryPeoplePageContextMatchesPunctuationDelimitedTokens(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := createDirectoryPerson(t, st, "Alice|Example", "alice@sample.test", "friend", "active", "Acme")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "example"})
	require.NoError(t, err)
	assert.Equal(t, []int64{alice.ID}, directoryPersonIDs(page.People))
}

// This catches keyset cursors that skip or duplicate rows, and cursors that
// accidentally permit a different normalized filter set.
func TestDirectoryPeoplePageContextPaginatesAndRejectsForeignCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	alice := createDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "active", "Acme")
	bob := createDirectoryPerson(t, st, "Bob Example", "bob@example.test", "friend", "active", "Acme")
	carol := createDirectoryPerson(t, st, "Carol Example", "carol@example.test", "friend", "active", "Acme")

	first, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1})
	require.NoError(err)
	require.Len(first.People, 1)
	assert.Equal(alice.ID, first.People[0].ID)
	require.NotEmpty(first.NextCursor)

	second, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1, Cursor: first.NextCursor})
	require.NoError(err)
	require.Len(second.People, 1)
	assert.Equal(bob.ID, second.People[0].ID)
	require.NotEmpty(second.NextCursor)

	third, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1, Cursor: second.NextCursor})
	require.NoError(err)
	require.Len(third.People, 1)
	assert.Equal(carol.ID, third.People[0].ID)
	assert.Empty(third.NextCursor)

	_, err = st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "alice", Limit: 1, Cursor: first.NextCursor})
	require.ErrorIs(err, store.ErrInvalidDirectoryCursor)
	_, err = st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Cursor: "not-a-directory-cursor"})
	require.ErrorIs(err, store.ErrInvalidDirectoryCursor)
}

// This catches a cursor whose persisted SQL order key differs from the key
// encoded on page one. Unicode folding and repeated whitespace must still
// advance a limit-one sequence without a skipped row.
func TestDirectoryPeoplePageContextUsesCanonicalOrderKeyAcrossPages(t *testing.T) {
	st := testutil.NewTestStore(t)
	var ids []int64
	for i, name := range []string{"Ålice  a", "Ålice z", "Émilie", "Øyvind", "Zoë"} {
		person := createDirectoryPerson(t, st, name, fmt.Sprintf("test%d@example.test", i), "friend", "active", "Acme")
		ids = append(ids, person.ID)
	}
	q := store.DirectoryPeopleQuery{Limit: 1}
	for _, id := range ids {
		page, err := st.DirectoryPeoplePageContext(t.Context(), q)
		require.NoError(t, err)
		require.Len(t, page.People, 1)
		assert.Equal(t, id, page.People[0].ID)
		q.Cursor = page.NextCursor
	}
	assert.Empty(t, q.Cursor)
}

// This catches a cursor that becomes oversized when the persisted canonical
// order key is derived from an otherwise valid long display name.
func TestDirectoryPeoplePageContextLongNameCursorRoundTrip(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	first := createDirectoryPerson(t, st, strings.Repeat("a", 600), "long-first@sample.test", "friend", "active", "Acme")
	second := createDirectoryPerson(t, st, "Zed", "long-second@sample.test", "friend", "active", "Acme")

	pageOne, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1})
	require.NoError(err)
	require.NotEmpty(pageOne.NextCursor)
	pageTwo, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1, Cursor: pageOne.NextCursor})
	require.NoError(err)
	assert.Equal(t, []int64{first.ID, second.ID}, append(directoryPersonIDs(pageOne.People), directoryPersonIDs(pageTwo.People)...))
}

// This catches an ID-only cursor that silently resumes using an anchor whose
// persisted order key changed after the prior page was generated.
func TestDirectoryPeoplePageContextRejectsCursorAfterAnchorOrderMutation(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	first := createDirectoryPerson(t, st, "Alice", "mutation-first@sample.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "Bob", "mutation-second@sample.test", "friend", "active", "Acme")

	pageOne, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1})
	require.NoError(err)
	require.NotEmpty(pageOne.NextCursor)
	current, err := st.GetPersonContext(t.Context(), first.ID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), first.ID, current.Revision, new("Zed"))
	require.NoError(err)

	_, err = st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1, Cursor: pageOne.NextCursor})
	require.ErrorIs(err, store.ErrInvalidDirectoryCursor)
}

// This catches a projection that is not refreshed after direct bulk mutation
// paths which the dirty triggers centralize for Store reads.
func TestDirectoryPeoplePageContextRefreshesOrganizationAndContactState(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	person := createDirectoryPerson(t, st, "Alice Example", "alice@sample.test", "friend", "inactive", "Acme")
	ctx := t.Context()
	_, err := st.DB().ExecContext(ctx, `UPDATE organizations SET name = 'Renamed Org' WHERE name = 'Acme'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_contact_state (person_id, last_contact_at, last_contact_channel, interaction_count) VALUES (?, CURRENT_TIMESTAMP, 'chat', 1)`), person.ID)
	require.NoError(err)

	page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Organization: "renamed org", ContactState: "active", PrimaryChannel: "chat"})
	require.NoError(err)
	assert.Equal(t, []int64{person.ID}, directoryPersonIDs(page.People))
}

// This catches a projection refresh that inserts one organization filter per
// employment row instead of one normalized filter per person and organization.
func TestDirectoryProjectionDeduplicatesOrganizationAcrossCurrentEmployments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	person := createDirectoryPerson(t, st, "Alice Example", "alice@sample.test", "friend", "inactive", "Acme")
	employments, err := st.ListEmploymentsContext(t.Context(), store.EmploymentFilter{
		PersonID: person.ID, CurrentOnly: true,
	})
	require.NoError(err)
	require.Len(employments, 1)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO employments (
		person_id, organization_id, title, title_normalized, is_current, source
	) VALUES (?, ?, 'Advisor', 'advisor', ?, 'user')`), person.ID, employments[0].OrganizationID, true)
	require.NoError(err)
	require.NoError(st.RefreshDirectoryProjectionContext(t.Context()))
	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Organization: "Acme"})
	require.NoError(err)
	assert.Equal([]int64{person.ID}, directoryPersonIDs(page.People))
	var filterCount int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*)
		FROM directory_person_filters
		WHERE person_id = ? AND filter_kind = 'organization'`), person.ID).Scan(&filterCount))
	assert.Equal(int64(1), filterCount)
}

// This catches a query path that treats an empty qualified result as an error
// or emits a cursor without a corresponding person.
func TestDirectoryPeoplePageContextReturnsEmptyPage(t *testing.T) {
	st := testutil.NewTestStore(t)
	createDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "active", "Acme")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "no-such-person"})
	require.NoError(t, err)
	assert.Empty(t, page.People)
	assert.Empty(t, page.NextCursor)
}

// This catches a directory filter that uses a contact-point service instead
// of the primary activity channel from the contact-state projection.
func TestDirectoryPeoplePageContextFiltersPrimaryChannel(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	alice := createDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "active", "Acme")
	bob := createDirectoryPerson(t, st, "Bob Example", "bob@example.test", "friend", "active", "Acme")
	_, err := st.DB().ExecContext(ctx,
		st.Rebind(`UPDATE person_contact_state SET last_contact_channel = 'email' WHERE person_id = ?`), alice.ID)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx,
		st.Rebind(`UPDATE person_contact_state SET last_contact_channel = 'chat' WHERE person_id = ?`), bob.ID)
	require.NoError(err)

	page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{PrimaryChannel: " email "})
	require.NoError(err)
	require.Len(page.People, 1)
	assert.Equal(t, alice.ID, page.People[0].ID)
}

// This catches cursors that decode as JSON but do not contain the normalized
// ordering tuple emitted by the store.
func TestDirectoryPeoplePageContextRejectsMalformedOrderingCursor(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	createDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "Bob Example", "bob@example.test", "friend", "active", "Acme")
	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Limit: 1})
	require.NoError(err)
	require.NotEmpty(page.NextCursor)

	encoded, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	require.NoError(err)
	var cursor map[string]any
	require.NoError(json.Unmarshal(encoded, &cursor))
	cursor["display_name"] = " Alice Example "
	encoded, err = json.Marshal(cursor)
	require.NoError(err)
	_, err = st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
		Limit: 1, Cursor: base64.RawURLEncoding.EncodeToString(encoded),
	})
	require.ErrorIs(err, store.ErrInvalidDirectoryCursor)
}

// This catches a cursor whose relevance tier is changed while its person and
// display-name ordering anchor remain valid. The complete ordering tuple must
// still describe the current search projection before pagination resumes.
func TestDirectoryPeoplePageContextRejectsChangedMatchQualityCursor(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	createDirectoryPerson(t, st, "Alice", "alice-exact@example.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "Alicef", "alice-prefix@example.test", "friend", "active", "Acme")
	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "alice", Limit: 1})
	require.NoError(err)
	require.NotEmpty(page.NextCursor)

	encoded, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	require.NoError(err)
	var cursor map[string]any
	require.NoError(json.Unmarshal(encoded, &cursor))
	cursor["quality"] = float64(2)
	encoded, err = json.Marshal(cursor)
	require.NoError(err)
	_, err = st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
		Query: "alice", Limit: 1, Cursor: base64.RawURLEncoding.EncodeToString(encoded),
	})
	require.ErrorIs(err, store.ErrInvalidDirectoryCursor)
}

// A cursor issued before match quality gained its mid-word tier numbers the
// tiers differently, so it can't continue a page.
func TestDirectoryPeoplePageContextRejectsOldVersionCursor(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	createDirectoryPerson(t, st, "Alice", "alice-exact@example.test", "friend", "active", "Acme")
	createDirectoryPerson(t, st, "Alicef", "alice-prefix@example.test", "friend", "active", "Acme")
	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "alice", Limit: 1})
	require.NoError(err)
	require.NotEmpty(page.NextCursor)

	encoded, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	require.NoError(err)
	var cursor map[string]any
	require.NoError(json.Unmarshal(encoded, &cursor))
	cursor["version"] = float64(6)
	encoded, err = json.Marshal(cursor)
	require.NoError(err)
	_, err = st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
		Query: "alice", Limit: 1, Cursor: base64.RawURLEncoding.EncodeToString(encoded),
	})
	require.ErrorIs(err, store.ErrInvalidDirectoryCursor)
}

func directoryPersonIDs(people []store.DirectoryPersonSummary) []int64 {
	ids := make([]int64, 0, len(people))
	for _, person := range people {
		ids = append(ids, person.ID)
	}
	return ids
}

func createDirectoryPerson(
	t *testing.T,
	st *store.Store,
	displayName, email, category, contactState, organizationName string,
) *store.Person {
	t.Helper()
	ctx := t.Context()
	participantID, err := st.EnsureParticipantByIdentifier("email", email, displayName)
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, participantID)
	require.NoError(t, err)
	person, err = st.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, &displayName)
	require.NoError(t, err)
	_, err = st.AddPersonNameContext(ctx, person.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: &displayName, OriginalValue: displayName,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: email,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonCategoryContext(ctx, person.ID, store.PersonCategoryInput{
		OriginalValue: category, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	organization, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{
		Name: organizationName, Kind: store.OrganizationKindCompany,
	})
	require.NoError(t, err)
	_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
	})
	require.NoError(t, err)
	if contactState == "active" {
		_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_contact_state (
			person_id, last_contact_at, interaction_count
		) VALUES (?, CURRENT_TIMESTAMP, 1)`), person.ID)
		require.NoError(t, err)
	}
	return person
}

// Lookup must preserve existing ranking/cursors and must never change identity bindings.
func TestDirectoryLinearMatcherPreservesAcceptance(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	exact := createDirectoryPerson(t, st, "Alice Example", "linear-exact@example.test", "friend", "active", "Example Co")
	prefix := createDirectoryPerson(t, st, "Alicef Example", "linear-prefix@example.test", "friend", "active", "Example Co")
	typo := createDirectoryPerson(t, st, "Alcie Example", "linear-typo@example.test", "friend", "active", "Example Co")
	before := make([]*store.Person, 0, 3)
	for _, p := range []*store.Person{exact, prefix, typo} {
		got, err := st.GetPersonContext(t.Context(), p.ID)
		require.NoError(err)
		before = append(before, got)
	}
	var ids []int64
	cursor := ""
	var cursors []string
	for {
		page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "alice", Limit: 1, Cursor: cursor, Category: "friend", Organization: "Example Co"})
		require.NoError(err)
		ids = append(ids, directoryPersonIDs(page.People)...)
		cursor = page.NextCursor
		if cursor == "" {
			break
		}
		cursors = append(cursors, cursor)
	}
	assert.Equal([]int64{exact.ID, prefix.ID, typo.ID}, ids)
	first, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "alice", Limit: 1, Category: "friend", Organization: "Example Co"})
	require.NoError(err)
	require.Len(cursors, 2)
	assert.Equal(cursors[0], first.NextCursor)
	for _, p := range before {
		after, err := st.GetPersonContext(t.Context(), p.ID)
		require.NoError(err)
		assert.Equal(p, after)
	}
}

// A demoted room must stop shaping Directory contact times right away, not
// only after the activity projector recomputes contact state.
func TestDirectoryContactStateIgnoresDemotedRoomBeforeRecompute(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	person := createDirectoryPerson(t, st, "Alice Example", "alice@sample.test", "friend", "inactive", "Acme")
	source, err := st.GetOrCreateSource("slack", "T0SYNTHETIC")
	require.NoError(err)
	older := time.Date(2026, time.March, 1, 9, 0, 0, 0, time.UTC)
	middle := older.Add(24 * time.Hour)
	newer := older.Add(48 * time.Hour)
	for _, contact := range []struct {
		room string
		at   time.Time
	}{{"kept", older}, {"demoted-later", middle}, {"demoted", newer}} {
		room, err := st.EnsureConversation(t.Context(), source.ID, contact.room, contact.room)
		require.NoError(err)
		require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, contact.room, conversationpolicy.Full))
		message, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: contact.room, MessageType: "slack"})
		require.NoError(err)
		localDate := contact.at.Format("2006-01-02")
		_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO activity_events (
			message_id, ref_kind, source_id, conversation_id, channel, occurred_at, date_origin,
			date_precision, timezone, utc_offset_minutes, local_date, direction,
			owner_address, projected_last_modified, projected_identity_revision,
			projected_account_identity_revision
		) VALUES (?, 'message', ?, ?, 'chat', ?, 'sent_at', 'timestamp', 'UTC', 0, ?, 'inbound', '', ?, 1, 1)`),
			message, source.ID, room, contact.at, localDate, contact.at)
		require.NoError(err)
		_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO activity_event_persons (message_id, person_id, role, evidence, local_date)
			VALUES (?, ?, 'sender', 'direct', ?)`), message, person.ID, localDate)
		require.NoError(err)
	}
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_contact_state (person_id, last_contact_at, last_contact_channel, interaction_count)
		VALUES (?, ?, 'chat', 3)`), person.ID, newer)
	require.NoError(err)
	recent, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{LastContactAfter: &newer})
	require.NoError(err)
	require.Equal([]int64{person.ID}, directoryPersonIDs(recent.People), "the recomputed state starts with the newer contact")

	require.NoError(st.SetConversationPolicyOverride(ctx, source.ID, "demoted", conversationpolicy.Cold))
	recent, err = st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{LastContactAfter: &newer})
	require.NoError(err)
	assert.Empty(recent.People, "the demoted room's contact no longer counts")
	lastContact := func() time.Time {
		t.Helper()
		all, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Query: "alice"})
		require.NoError(err)
		require.Len(all.People, 1)
		require.NotNil(all.People[0].LastContactAt)
		return *all.People[0].LastContactAt
	}
	assert.Equal(middle, lastContact())

	// The contact state is still dirty from the first demotion; a second
	// demotion must refresh the Directory again, including when an importer's
	// sync-scoped store makes it.
	runID, err := st.StartSync(source.ID, "full")
	require.NoError(err)
	require.NoError(st.ScopedToSync(source.ID, runID).SetConversationPolicyOverride(ctx, source.ID, "demoted-later", conversationpolicy.Cold))
	assert.Equal(older, lastContact())
}

func TestDirectoryOrganizationScopeIntersectsAndBindsCursor(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)

	st := testutil.NewTestStore(t)
	ctx := t.Context()
	org := mustOrganization(t, st, "Scoped Company")
	other := mustOrganization(t, st, "Other Company")
	outsider := createDirectoryPerson(t, st, "Same Name", "outsider@example.invalid", "friend", "active", "Scoped Company")
	_, err := st.AddEmploymentContext(ctx, store.EmploymentInput{PersonID: outsider.ID, OrganizationID: other.ID, Source: store.ProvenanceUser})
	must.NoError(err)
	var members []*store.Person
	for i := range 3 {
		person := createDirectoryPerson(t, st, "Same Name", fmt.Sprintf("scoped-%d@example.invalid", i), "friend", "active", "Independent Company")
		members = append(members, person)
		_, err := st.AddEmploymentContext(ctx, store.EmploymentInput{PersonID: person.ID, OrganizationID: org.ID, Source: store.ProvenanceUser})
		must.NoError(err)
	}
	_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{PersonID: members[1].ID, OrganizationID: other.ID, Source: store.ProvenanceUser})
	must.NoError(err)
	query := store.DirectoryPeopleQuery{OrganizationID: org.ID, Query: "same", Category: "friend", ContactState: "active", Limit: 1}
	first, err := st.DirectoryPeoplePageContext(ctx, query)
	must.NoError(err)
	must.Len(first.People, 1)
	check.Equal(members[0].ID, first.People[0].ID)
	check.Equal(members[0].VCardUID, first.People[0].VCardUID)
	must.NotEmpty(first.NextCursor)
	query.Cursor = first.NextCursor
	second, err := st.DirectoryPeoplePageContext(ctx, query)
	must.NoError(err)
	must.Len(second.People, 1)
	check.Equal(members[1].ID, second.People[0].ID)
	must.NotEmpty(second.NextCursor)
	query.Cursor, query.OrganizationID = second.NextCursor, other.ID
	_, err = st.DirectoryPeoplePageContext(ctx, query)
	must.ErrorIs(err, store.ErrInvalidDirectoryCursor)
	query.Cursor, query.OrganizationID, query.Organization = "", org.ID, "Other Company"
	page, err := st.DirectoryPeoplePageContext(ctx, query)
	must.NoError(err)
	must.Len(page.People, 1)
	check.Equal(members[1].ID, page.People[0].ID)
	_, err = st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{OrganizationID: -1})
	must.ErrorIs(err, store.ErrInvalidDirectoryQuery)
	// A cursor's anchor must still qualify for this exact organization.
	employments, err := st.ListEmploymentsContext(ctx, store.EmploymentFilter{PersonID: members[0].ID, OrganizationID: org.ID, CurrentOnly: true})
	must.NoError(err)
	for _, employment := range employments {
		must.NoError(st.DeleteEmploymentContext(ctx, employment.ID, employment.Revision))
	}
	query.Cursor, query.Organization = first.NextCursor, ""
	_, err = st.DirectoryPeoplePageContext(ctx, query)
	must.ErrorIs(err, store.ErrInvalidDirectoryCursor)
}

func TestDirectoryOrganizationScopeExcludesInactiveMembership(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)

	st := testutil.NewTestStore(t)
	ctx := t.Context()
	org := mustOrganization(t, st, "Membership Company")
	for i, action := range []string{"current", "ended", "deleted", "not current"} {
		person := createDirectoryPerson(t, st, "Member", fmt.Sprintf("membership-%d@example.invalid", i), "friend", "inactive", "Independent Company")
		input := store.EmploymentInput{PersonID: person.ID, OrganizationID: org.ID, Source: store.ProvenanceUser}
		if action == "not current" {
			input.IsCurrent = new(false)
		}
		employment, err := st.AddEmploymentContext(ctx, input)
		must.NoError(err)
		if action == "current" {
			input.Title = new("Second role")
			_, err = st.AddEmploymentContext(ctx, input)
			must.NoError(err)
		}
		switch action {
		case "ended":
			_, err = st.EndEmploymentContext(ctx, employment.ID, employment.Revision, store.PartialDate{Year: new(2025)})
		case "deleted":
			err = st.DeleteEmploymentContext(ctx, employment.ID, employment.Revision)
		}
		must.NoError(err)
	}
	page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{OrganizationID: org.ID})
	must.NoError(err)
	must.Len(page.People, 1)
	ids, err := st.CurrentOrganizationMemberIDsContext(ctx, org.ID)
	must.NoError(err)
	check.Equal([]int64{page.People[0].ID}, ids)
	// Retirement and merge IDs are not redirects to active membership.
	org, err = st.GetOrganizationContext(ctx, org.ID)
	must.NoError(err)
	org, err = st.ReplaceOrganizationContext(ctx, org.ID, org.Revision, store.OrganizationInput{Name: org.Name, Kind: org.Kind}, true)
	must.NoError(err)
	page, err = st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{OrganizationID: org.ID})
	must.NoError(err)
	check.Empty(page.People)
	ids, err = st.CurrentOrganizationMemberIDsContext(ctx, org.ID)
	must.NoError(err)
	check.Empty(ids)
	org, err = st.ReplaceOrganizationContext(ctx, org.ID, org.Revision, store.OrganizationInput{Name: org.Name, Kind: org.Kind}, false)
	must.NoError(err)
	survivor := mustOrganization(t, st, "Surviving Company")
	_, err = st.MergeOrganizationsContext(ctx, survivor.ID, survivor.Revision, org.ID, org.Revision)
	must.NoError(err)
	for _, id := range []int64{org.ID, 999999} {
		page, err = st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{OrganizationID: id})
		must.NoError(err)
		check.Empty(page.People)
		ids, err = st.CurrentOrganizationMemberIDsContext(ctx, id)
		must.NoError(err)
		check.Empty(ids)
	}
}

// On a stable fixture, every generated pagination schedule must enumerate the
// exact eligible set once, including duplicate names and multiple current roles.
func TestDirectoryOrganizationScopePaginationProperty(t *testing.T) {
	must := require.New(t)

	st := testutil.NewTestStore(t)
	org := mustOrganization(t, st, "Property Company")
	var want []int64
	for i := range 9 {
		person := createDirectoryPerson(t, st, "Same Name", fmt.Sprintf("property-%d@example.invalid", i), "friend", "active", "Independent Company")
		if i%3 != 0 {
			want = append(want, person.ID)
			for role := range 2 {
				_, err := st.AddEmploymentContext(t.Context(), store.EmploymentInput{PersonID: person.ID, OrganizationID: org.ID, Title: new(fmt.Sprintf("Role %d", role)), Source: store.ProvenanceUser})
				must.NoError(err)
			}
		}
	}
	rapid.Check(t, func(rt *rapid.T) {
		check := assert.New(rt)
		must := require.New(rt)

		sort := rapid.SampledFrom([]string{
			store.DirectoryPeopleSortName,
			store.DirectoryPeopleSortLastContactAsc,
			store.DirectoryPeopleSortLastContactDesc,
		}).Draw(rt, "sort")
		query := store.DirectoryPeopleQuery{OrganizationID: org.ID, Sort: sort}
		var got []int64
		for pages := 0; ; pages++ {
			must.Less(pages, len(want)+1, "pagination must terminate")
			query.Limit = rapid.IntRange(1, store.MaxDirectoryPeopleLimit).Draw(rt, "limit")
			if rapid.Bool().Draw(rt, "narrow_limit") {
				query.Limit = rapid.IntRange(1, len(want)).Draw(rt, "page_limit")
			}
			page, err := st.DirectoryPeoplePageContext(t.Context(), query)
			must.NoError(err)
			got = append(got, directoryPersonIDs(page.People)...)
			query.Cursor = page.NextCursor
			if query.Cursor == "" {
				break
			}
		}
		check.ElementsMatch(want, got)
	})
}

func TestDirectoryGivenNames(t *testing.T) {
	st := testutil.NewTestStore(t)
	for i, tc := range []struct{ name, query string }{{"李小龙先生", "小龙"}, {"山田さくら", "さくら"}, {"김민수", "민수"}, {"山パパ", "パパ"}} {
		person := createDirectoryPerson(t, st, tc.name, fmt.Sprintf("test%d@example.test", i), "friend", "active", "Acme")
		page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: tc.query})
		require.NoError(t, err)
		assert.Equal(t, []int64{person.ID}, directoryPersonIDs(page.People))
	}
}
