package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	relOwnerID      = int64(1)
	relAliceID      = int64(2)
	relAlice2ID     = int64(3)
	relNewsletterID = int64(4)
)

const relationshipIdentityIdentifier = "z-owner@example.test"

type recordingRelationshipEngine struct {
	*query.DuckDBEngine

	relationshipsCalls    int
	relationshipRequests  []query.RelationshipsRequest
	timelineCalls         int
	resolveCanonicalCalls int
}

func (e *recordingRelationshipEngine) Relationships(
	ctx context.Context,
	request query.RelationshipsRequest,
) (*query.RelationshipsResponse, error) {
	e.relationshipsCalls++
	e.relationshipRequests = append(e.relationshipRequests, request)
	return e.DuckDBEngine.Relationships(ctx, request)
}

func (e *recordingRelationshipEngine) RelationshipTimeline(
	ctx context.Context,
	request query.RelationshipTimelineRequest,
) (*query.RelationshipTimelineResponse, error) {
	e.timelineCalls++
	return e.DuckDBEngine.RelationshipTimeline(ctx, request)
}

func (e *recordingRelationshipEngine) ResolveCanonicalParticipant(
	ctx context.Context,
	participantID int64,
) (int64, error) {
	e.resolveCanonicalCalls++
	return e.DuckDBEngine.ResolveCanonicalParticipant(ctx, participantID)
}

func newRelationshipIdentityAPIServer(
	t *testing.T,
	duckDB *query.DuckDBEngine,
	participantAddresses []string,
) (*Server, *recordingMessageIdentityStore, *recordingRelationshipEngine) {
	t.Helper()
	return relationshipServerWithStore(t, testutil.NewSQLiteTestStore(t), duckDB, participantAddresses)
}

func relationshipServerWithStore(t *testing.T, st *store.Store, duckDB *query.DuckDBEngine, participantAddresses []string) (*Server, *recordingMessageIdentityStore, *recordingRelationshipEngine) {
	t.Helper()
	requirements := require.New(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.test")
	requirements.NoError(err)
	requirements.Equal(int64(1), source.ID)
	for i, address := range participantAddresses {
		participantID, err := st.EnsureParticipant(address, fmt.Sprintf("Participant %d", i+1), "example.test")
		requirements.NoError(err)
		requirements.Equal(int64(i+1), participantID)
	}
	requirements.NoError(st.AddAccountIdentity(source.ID, relationshipIdentityIdentifier, "manual"))

	identityStore := newRecordingMessageIdentityStore(st)
	engine := &recordingRelationshipEngine{DuckDBEngine: duckDB}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  identityStore,
		Engine: engine,
		Logger: testLogger(),
	})
	return srv, identityStore, engine
}

// newRelationshipsDuckDBFixture builds a real DuckDB/Parquet engine seeded
// with: an owner (relOwnerID), a reciprocal counterpart (relAliceID) linked
// into a cluster with a chat-only alias (relAlice2ID), and an inbound-only
// newsletter sender (relNewsletterID). Mirrors the scenario used by the
// query-package fixture test, built directly as Parquet since the typed
// TestDataBuilder lives in an unexported _test.go file in another package.
func newRelationshipsDuckDBFixture(t *testing.T, now time.Time) *query.DuckDBEngine {
	t.Helper()
	engine, _ := newRelationshipsDuckDBFixtureWithDir(t, now)
	return engine
}

// newRelationshipsDuckDBFixtureWithDir is newRelationshipsDuckDBFixture plus
// the analytics directory, for tests that need to mutate the committed cache
// state file directly (e.g. simulating a real identity-revision bump).
func newRelationshipsDuckDBFixtureWithDir(t *testing.T, now time.Time) (*query.DuckDBEngine, string) {
	t.Helper()
	return newRelationshipsDuckDBFixtureForParticipantCount(t, now, 4)
}

func newRelationshipsDuckDBFixtureForParticipantCount(
	t *testing.T,
	now time.Time,
	participantCount int64,
) (*query.DuckDBEngine, string) {
	t.Helper()
	requirementsForTest := require.New(t)
	requirementsForTest.GreaterOrEqual(participantCount, int64(4))
	analyticsDir := t.TempDir()
	db, err := sql.Open("duckdb", "")
	requirementsForTest.NoError(err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	var messageRows, recipientRows []string
	participantRows := []string{
		`(1::BIGINT, 'owner@example.com', 'example.com', 'Owner', '')`,
		`(2::BIGINT, 'alice@example.com', 'example.com', 'Alice', '')`,
		`(3::BIGINT, 'alice@chat.example', 'chat.example', 'Alice Chat', '')`,
		`(4::BIGINT, 'newsletter@example.com', 'example.com', 'Newsletter', '')`,
	}
	nextID := int64(1)
	addMessage := func(fromID, toID int64, isFromMe bool, messageType string, sentAt time.Time) {
		id := nextID
		nextID++
		messageRows = append(messageRows, fmt.Sprintf(
			"(%d::BIGINT, 1::BIGINT, 'm%d', %d::BIGINT, '', 'Preview %d', TIMESTAMP '%s', 10::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, %s, %v, %d, %d)",
			id, id, id, id, sentAt.Format("2006-01-02 15:04:05"), sqlQuote(messageType), isFromMe, sentAt.Year(), int(sentAt.Month())))
		recipientRows = append(recipientRows,
			fmt.Sprintf("(%d::BIGINT, %d::BIGINT, 'from', '')", id, fromID),
			fmt.Sprintf("(%d::BIGINT, %d::BIGINT, 'to', '')", id, toID))
	}
	for i := range 3 {
		addMessage(relOwnerID, relAliceID, true, "email", now.AddDate(0, 0, -(3-i)))
	}
	addMessage(relOwnerID, relAliceID, false, "meeting_transcript", now.AddDate(0, 0, -2))
	addMessage(relAlice2ID, relOwnerID, false, "imessage", now.AddDate(0, 0, -1))
	for i := range 50 {
		addMessage(relNewsletterID, relOwnerID, false, "email", now.AddDate(0, 0, -(10+i)))
	}
	for participantID := int64(5); participantID <= participantCount; participantID++ {
		participantRows = append(participantRows, fmt.Sprintf(
			"(%d::BIGINT, 'person-%d@example.test', 'example.test', 'Person %d', '')",
			participantID, participantID, participantID,
		))
		addMessage(relOwnerID, participantID, true, "email", now.AddDate(0, 0, -2))
	}
	sources := `(1::BIGINT, 'owner@example.com', 'gmail')`
	owners := `(1::BIGINT, 1::BIGINT)`

	tables := []struct {
		dir, file, columns, values string
		empty                      bool
	}{
		{dir: "mailbox_state", file: "state.parquet", columns: "message_id, inbox_state, read_state", values: `(0::BIGINT,'unknown','unknown')`, empty: true},
		{
			dir: "messages/year=2026", file: "messages.parquet",
			columns: "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, attachment_count, deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month",
			values:  strings.Join(messageRows, ",\n"),
		},
		{dir: "sources", file: "sources.parquet", columns: "id, account_email, source_type", values: sources},
		{
			dir: "participants", file: "participants.parquet", columns: "id, email_address, domain, display_name, phone_number",
			values: strings.Join(participantRows, ",\n"),
		},
		{dir: "participant_identifiers", file: "participant_identifiers.parquet", columns: "participant_id, identifier_type, identifier_value, display_value, is_primary", values: `(0::BIGINT, '', '', '', false)`, empty: true},
		{dir: "message_recipients", file: "message_recipients.parquet", columns: "message_id, participant_id, recipient_type, display_name", values: strings.Join(recipientRows, ",\n")},
		{dir: "labels", file: "labels.parquet", columns: "id, name", values: `(0::BIGINT, '')`, empty: true},
		{dir: "message_labels", file: "message_labels.parquet", columns: "message_id, label_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "attachments", file: "attachments.parquet", columns: "attachment_id, message_id, size, filename", values: `(0::BIGINT, 0::BIGINT, 0::BIGINT, '')`, empty: true},
		{dir: "conversations", file: "conversations.parquet", columns: "id, source_conversation_id, title, conversation_type", values: `(0::BIGINT, '', '', 'email')`, empty: true},
		{dir: "conversation_participants", file: "conversation_participants.parquet", columns: "conversation_id, participant_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "owner_participants", file: "owner_participants.parquet", columns: "source_id, participant_id", values: owners},
		{
			dir: "participant_clusters", file: "participant_clusters.parquet", columns: "participant_id, canonical_id",
			values: `(2::BIGINT, 2::BIGINT), (3::BIGINT, 2::BIGINT)`,
		},
		{dir: "person_display_names", file: "person_display_names.parquet", columns: "participant_id, person_id, display_name", values: `(0::BIGINT, 0::BIGINT, '')`, empty: true},
	}
	for _, table := range tables {
		dir := filepath.Join(analyticsDir, table.dir)
		requirementsForTest.NoError(os.MkdirAll(dir, 0o755))
		where := ""
		if table.empty {
			where = " WHERE false"
		}
		path := filepath.ToSlash(filepath.Join(dir, table.file))
		projection := identityFixtureProjection(table.dir)
		if strings.HasPrefix(table.dir, "messages/") {
			projection += ", false AS archive_only"
		}
		_, err := db.ExecContext(t.Context(), fmt.Sprintf("COPY (SELECT %s FROM (VALUES %s) AS t(%s)%s) TO '%s' (FORMAT PARQUET)", projection, table.values, table.columns, where, path))
		requirementsForTest.NoError(err, "write %s", table.dir)
	}

	derived, err := identityindex.Build(
		t.Context(),
		db,
		identityindex.BuildOptions{
			Mode:           identityindex.ModeFull,
			StagedBaseRoot: analyticsDir,
			OutputRoot:     analyticsDir,
		},
	)
	requirementsForTest.NoError(err)
	fingerprint, err := query.CacheDatasetFingerprint(analyticsDir)
	requirementsForTest.NoError(err)
	state, err := json.Marshal(query.CacheSyncState{
		LastMessageID: nextID - 1, LastSyncAt: now, SchemaVersion: query.CacheSchemaVersion,
		PublishedAt: now, DatasetFingerprint: fingerprint,
		ConversationParticipantsFingerprint: derived.ConversationParticipantsFingerprint,
		Stats:                               derived.Stats,
	})
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), state, 0o600))

	engine, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	requirementsForTest.NoError(err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	return engine, analyticsDir
}

func sqlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func republishRelationshipsFixture(
	t *testing.T,
	analyticsDir string,
) {
	t.Helper()
	requirementsForTest := require.New(t)
	db, err := sql.Open("duckdb", "")
	requirementsForTest.NoError(err)
	defer func() { require.NoError(t, db.Close()) }()

	derived, err := identityindex.Build(
		t.Context(),
		db,
		identityindex.BuildOptions{
			Mode:           identityindex.ModeFull,
			StagedBaseRoot: analyticsDir,
			OutputRoot:     analyticsDir,
		},
	)
	requirementsForTest.NoError(err)
	state, err := query.ReadCacheSyncState(analyticsDir)
	requirementsForTest.NoError(err)
	state.ConversationParticipantsFingerprint =
		derived.ConversationParticipantsFingerprint
	state.Stats = derived.Stats
	state.PublishedAt = state.PublishedAt.Add(time.Second)
	state.DatasetFingerprint, err = query.CacheDatasetFingerprint(analyticsDir)
	requirementsForTest.NoError(err)
	data, err := json.Marshal(state)
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), data, 0o600))
}

func TestRelationshipsRanksAndGatesOverHTTP(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	srv := newTestServerWithEngine(t, newRelationshipsDuckDBFixture(t, now))

	response := postExploreJSON(t, srv, "/api/v1/relationships", `{}`)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var page RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &page))

	require.Len(page.Rows, 1, "the newsletter must be gated out by default")
	assert.Equal(relAliceID, page.Rows[0].CanonicalID)
	assert.Equal([]int64{relAliceID, relAlice2ID}, page.Rows[0].MemberIDs)
	assert.Equal(int64(3), page.Rows[0].Signals.SentCount)
	assert.Equal(int64(1), page.Rows[0].Signals.MeetingCount)
	assert.NotEmpty(page.CacheRevision)

	showAll := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true}`)
	require.Equal(http.StatusOK, showAll.Code, showAll.Body.String())
	var allPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(showAll.Body.Bytes(), &allPage))
	assert.Len(allPage.Rows, 2, "show_all must include the gated newsletter")
	ids := []int64{allPage.Rows[0].CanonicalID, allPage.Rows[1].CanonicalID}
	assert.ElementsMatch([]int64{relAliceID, relNewsletterID}, ids)
}

func TestRelationshipsJoinsDirectoryCadenceAndFiltersBeforePaging(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	engine := newRelationshipsDuckDBFixture(t, now)
	srv, identityStore, _ := newRelationshipIdentityAPIServer(t, engine, []string{
		relationshipIdentityIdentifier,
		"alice@example.test",
		"alice-chat@example.test",
		"newsletter@example.test",
	})
	person, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAliceID)
	require.NoError(err)
	days := int64(21)
	_, err = identityStore.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugContactFrequency,
		Value: store.AttributeValue{Type: store.AttributeValueInteger, Integer: &days}, Source: store.ProvenanceUser,
	})
	require.NoError(err)

	all := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true}`)
	require.Equal(http.StatusOK, all.Code, all.Body.String())
	var allPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(all.Body.Bytes(), &allPage))
	alice := relationshipRowOf(t, allPage, relAliceID)
	require.NotNil(alice.PersonID)
	assert.Equal(person.ID, *alice.PersonID)
	require.NotNil(alice.Cadence)
	assert.Equal("A", alice.Cadence.List)
	assert.Equal(store.CadenceUnknown, alice.Cadence.Status)

	unknown := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"unknown"}`)
	require.Equal(http.StatusOK, unknown.Code, unknown.Body.String())
	var unknownPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(unknown.Body.Bytes(), &unknownPage))
	require.Len(unknownPage.Rows, 1)
	assert.Equal(relAliceID, unknownPage.Rows[0].CanonicalID)
	assert.Equal(int64(1), unknownPage.TotalCount)

	noList := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"no_list"}`)
	require.Equal(http.StatusOK, noList.Code, noList.Body.String())
	var noListPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(noList.Body.Bytes(), &noListPage))
	assert.Empty(noListPage.Rows)
	assert.Zero(noListPage.TotalCount)

	_, _, err = identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relNewsletterID)
	require.NoError(err)
	noListAfterPromotion := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"no_list","limit":1}`)
	require.Equal(http.StatusOK, noListAfterPromotion.Code, noListAfterPromotion.Body.String())
	var noListAfterPromotionPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(noListAfterPromotion.Body.Bytes(), &noListAfterPromotionPage))
	require.Len(noListAfterPromotionPage.Rows, 1)
	assert.Equal(relNewsletterID, noListAfterPromotionPage.Rows[0].CanonicalID)
	assert.Equal(int64(1), noListAfterPromotionPage.TotalCount)

	invalid := postExploreJSON(t, srv, "/api/v1/relationships", `{"cadence":"overdue","due_within_days":7}`)
	assert.Equal(http.StatusBadRequest, invalid.Code)
}

func TestPeopleRowsMarkAProfileSharedAfterUnlink(t *testing.T) {
	for _, tc := range []struct {
		name   string
		peer   int64
		shared bool
	}{
		{"another row", relNewsletterID, true},
		{"unused address", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
			srv, identityStore, _ := relationshipServerWithStore(t, testutil.NewTestStore(t), newRelationshipsDuckDBFixture(t, now), []string{
				relationshipIdentityIdentifier,
				"alice@example.test",
				"alice-chat@example.test",
				"newsletter@example.test",
				"unused@example.test",
			})
			_, err := identityStore.Store.LinkParticipants(relAliceID, tc.peer)
			require.NoError(err)
			_, _, err = identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAliceID)
			require.NoError(err)
			_, err = identityStore.Store.UnlinkParticipants(relAliceID, tc.peer)
			require.NoError(err)

			ranked := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true}`)
			require.Equal(http.StatusOK, ranked.Code, ranked.Body.String())
			var rankedPage RelationshipsHTTPResponse
			require.NoError(json.Unmarshal(ranked.Body.Bytes(), &rankedPage))
			assert.Equal(tc.shared, relationshipRowOf(t, rankedPage, relAliceID).SharedProfile)
			assert.Equal(tc.shared, relationshipRowOf(t, rankedPage, relNewsletterID).SharedProfile)

			search := postExploreJSON(t, srv, "/api/v1/participants/search", `{}`)
			require.Equal(http.StatusOK, search.Code, search.Body.String())
			var searchPage ParticipantSearchHTTPResponse
			require.NoError(json.Unmarshal(search.Body.Bytes(), &searchPage))
			marked := map[int64]bool{}
			for _, row := range searchPage.Rows {
				marked[row.ID] = row.SharedProfile
			}
			assert.Contains(marked, relAliceID)
			assert.Contains(marked, relNewsletterID)
			assert.Equal(tc.shared, marked[relAliceID])
			assert.Equal(tc.shared, marked[relNewsletterID])

			filtered := postExploreJSON(t, srv, "/api/v1/participants/search", `{"identity_query":"alice","limit":1}`)
			require.Equal(http.StatusOK, filtered.Code, filtered.Body.String())
			var filteredPage ParticipantSearchHTTPResponse
			require.NoError(json.Unmarshal(filtered.Body.Bytes(), &filteredPage))
			require.Len(filteredPage.Rows, 1)
			assert.Equal(tc.shared, filteredPage.Rows[0].SharedProfile)
		})
	}
}

func TestRelationshipCadenceDueFilterIncludesTheWholeUTCDate(t *testing.T) {
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	dueAt := time.Date(2026, 8, 20, 23, 59, 0, 0, time.UTC)
	row := query.RelationshipRow{Cadence: &query.RelationshipCadence{DueAt: &dueAt}}

	assert.True(t, relationshipRowMatchesCadence(row, "due", nil, now))
}

func TestRelationshipsCadenceCursorPinsDirectoryEvaluationTime(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	current := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	engine := newRelationshipsDuckDBFixture(t, current)
	srv, identityStore, _ := newRelationshipIdentityAPIServer(t, engine, []string{
		relationshipIdentityIdentifier,
		"alice@example.test",
		"alice-chat@example.test",
		"newsletter@example.test",
	})
	srv.clock = func() time.Time { return current }
	directoryStore := &recordingRelationshipDirectoryClockStore{
		Store: identityStore.Store, base: identityStore.Store,
	}
	srv.store = directoryStore

	alice, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAliceID)
	require.NoError(err)
	newsletter, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relNewsletterID)
	require.NoError(err)
	days := int64(21)
	for _, personID := range []int64{alice.ID, newsletter.ID} {
		_, err = identityStore.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: store.AttributeSlugContactFrequency,
			Value: store.AttributeValue{Type: store.AttributeValueInteger, Integer: &days}, Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}

	first := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"unknown","limit":1}`)
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	require.NotEmpty(firstPage.NextCursor)

	current = current.Add(24 * time.Hour)
	secondRequest, err := json.Marshal(struct {
		ShowAll bool   `json:"show_all"`
		Cadence string `json:"cadence"`
		Limit   int    `json:"limit"`
		Cursor  string `json:"cursor"`
	}{ShowAll: true, Cadence: "unknown", Limit: 1, Cursor: firstPage.NextCursor})
	require.NoError(err)
	second := postExploreJSON(t, srv, "/api/v1/relationships", string(secondRequest))
	require.Equal(http.StatusOK, second.Code, second.Body.String())

	require.Len(directoryStore.evaluatedAt, 2)
	want := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	assert.Equal(want, directoryStore.evaluatedAt[0])
	assert.Equal(want, directoryStore.evaluatedAt[1])

	payload, _, ok := strings.Cut(firstPage.NextCursor, ".")
	require.True(ok)
	decoded, err := base64.RawURLEncoding.DecodeString(payload)
	require.NoError(err)
	var cursor map[string]any
	require.NoError(json.Unmarshal(decoded, &cursor))
	assert.Equal(want.Format(time.RFC3339Nano), cursor["cadence_evaluated_at"])
}

func TestRelationshipsCadenceCursorRejectsChangedDirectoryCadence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	engine := newRelationshipsDuckDBFixture(t, now)
	srv, identityStore, _ := newRelationshipIdentityAPIServer(t, engine, []string{
		relationshipIdentityIdentifier,
		"alice@example.test",
		"alice-chat@example.test",
		"newsletter@example.test",
	})
	alice, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAliceID)
	require.NoError(err)
	newsletter, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relNewsletterID)
	require.NoError(err)
	days := int64(21)
	for _, personID := range []int64{alice.ID, newsletter.ID} {
		_, err = identityStore.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: store.AttributeSlugContactFrequency,
			Value: store.AttributeValue{Type: store.AttributeValueInteger, Integer: &days}, Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}

	first := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"unknown","limit":1}`)
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	require.NotEmpty(firstPage.NextCursor)

	changedDays := int64(30)
	_, err = identityStore.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: newsletter.ID, DefinitionSlug: store.AttributeSlugContactFrequency,
		Value: store.AttributeValue{Type: store.AttributeValueInteger, Integer: &changedDays}, Source: store.ProvenanceUser,
	})
	require.NoError(err)
	secondRequest, err := json.Marshal(struct {
		ShowAll bool   `json:"show_all"`
		Cadence string `json:"cadence"`
		Limit   int    `json:"limit"`
		Cursor  string `json:"cursor"`
	}{ShowAll: true, Cadence: "unknown", Limit: 1, Cursor: firstPage.NextCursor})
	require.NoError(err)
	second := postExploreJSON(t, srv, "/api/v1/relationships", string(secondRequest))
	require.Equal(http.StatusConflict, second.Code, second.Body.String())
	var apiErr ErrorResponse
	require.NoError(json.Unmarshal(second.Body.Bytes(), &apiErr))
	assert.Equal("cadence_revision_changed", apiErr.Error)
}

func TestRelationshipsCadenceFilterRanksAllRowsInOneAnalyzerCall(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	const participantCount = 12
	engine, _ := newRelationshipsDuckDBFixtureForParticipantCount(
		t, time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC), participantCount,
	)
	addresses := []string{
		relationshipIdentityIdentifier,
		"alice@example.test",
		"alice-chat@example.test",
		"newsletter@example.test",
	}
	for participantID := int64(5); participantID <= participantCount; participantID++ {
		addresses = append(addresses, fmt.Sprintf("person-%d@example.test", participantID))
	}
	srv, identityStore, analyzer := newRelationshipIdentityAPIServer(t, engine, addresses)
	person, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAliceID)
	requirements.NoError(err)
	days := int64(21)
	_, err = identityStore.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugContactFrequency,
		Value: store.AttributeValue{Type: store.AttributeValueInteger, Integer: &days}, Source: store.ProvenanceUser,
	})
	requirements.NoError(err)

	response := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"unknown","limit":1}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal(1, analyzer.relationshipsCalls)
	requirements.Len(analyzer.relationshipRequests, 1)
	assertions.True(analyzer.relationshipRequests[0].AllRows)
	var page RelationshipsHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &page))
	requirements.Len(page.Rows, 1)
	requirements.NotNil(page.Rows[0].PersonID)
	assertions.Equal(person.ID, *page.Rows[0].PersonID)
	assertions.Equal(int64(1), page.TotalCount)
}

type recordingRelationshipDirectoryClockStore struct {
	*store.Store

	base        *store.Store
	evaluatedAt []time.Time
}

func (s *recordingRelationshipDirectoryClockStore) DirectoryPeopleForParticipantsAtContext(
	ctx context.Context, participantIDs []int64, evaluatedAt time.Time,
) (map[int64]store.DirectoryPersonSummary, error) {
	s.evaluatedAt = append(s.evaluatedAt, evaluatedAt)
	return s.base.DirectoryPeopleForParticipantsAtContext(ctx, participantIDs, evaluatedAt)
}

type relationshipDirectoryErrorStore struct {
	*store.Store

	err error
}

func (s *relationshipDirectoryErrorStore) DirectoryPeopleForParticipantsAtContext(
	ctx context.Context, participantIDs []int64, evaluatedAt time.Time,
) (map[int64]store.DirectoryPersonSummary, error) {
	return nil, s.err
}

func TestRelationshipsDirectoryJoinSurfacesUnavailableProjection(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		code string
	}{
		{name: "stale", err: store.ErrDirectoryProjectionStale, code: "directory_projection_stale"},
		{name: "unavailable", err: errors.New("synthetic directory failure"), code: "directory_unavailable"},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv, identityStore, _ := newRelationshipIdentityAPIServer(
				t, newRelationshipsDuckDBFixture(t, time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)),
				[]string{relationshipIdentityIdentifier, "alice@example.test", "alice-chat@example.test", "newsletter@example.test"},
			)
			srv.store = &relationshipDirectoryErrorStore{Store: identityStore.Store, err: test.err}

			plain := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true}`)
			require.Equal(t, http.StatusOK, plain.Code, plain.Body.String())
			var plainPage RelationshipsHTTPResponse
			require.NoError(t, json.Unmarshal(plain.Body.Bytes(), &plainPage))
			require.Len(t, plainPage.Rows, 2)
			for _, row := range plainPage.Rows {
				assert.Nil(t, row.PersonID)
				assert.Nil(t, row.Cadence)
			}

			filtered := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"overdue"}`)
			require.Equal(t, http.StatusServiceUnavailable, filtered.Code, filtered.Body.String())
			var apiErr ErrorResponse
			require.NoError(t, json.Unmarshal(filtered.Body.Bytes(), &apiErr))
			assert.Equal(t, test.code, apiErr.Error)
		})
	}
}

func TestRelationshipsUnfilteredOmitsCadenceForMultiPersonCluster(t *testing.T) {
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	srv, identityStore, _ := newRelationshipIdentityAPIServer(
		t, newRelationshipsDuckDBFixture(t, now),
		[]string{relationshipIdentityIdentifier, "alice@example.test", "alice-chat@example.test", "newsletter@example.test"},
	)
	_, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAliceID)
	require.NoError(t, err)
	_, _, err = identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relAlice2ID)
	require.NoError(t, err)
	newsletter, _, err := identityStore.Store.CreatePersonFromParticipantContext(t.Context(), relNewsletterID)
	require.NoError(t, err)

	plain := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true}`)
	require.Equal(t, http.StatusOK, plain.Code, plain.Body.String())
	var plainPage RelationshipsHTTPResponse
	require.NoError(t, json.Unmarshal(plain.Body.Bytes(), &plainPage))
	aliceRow := relationshipRowOf(t, plainPage, relAliceID)
	assert.Nil(t, aliceRow.PersonID)
	assert.Nil(t, aliceRow.Cadence)
	newsletterRow := relationshipRowOf(t, plainPage, relNewsletterID)
	require.NotNil(t, newsletterRow.PersonID)
	assert.Equal(t, newsletter.ID, *newsletterRow.PersonID)
	assert.NotNil(t, newsletterRow.Cadence)

	filtered := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"cadence":"no_list"}`)
	require.Equal(t, http.StatusServiceUnavailable, filtered.Code, filtered.Body.String())
	var apiErr ErrorResponse
	require.NoError(t, json.Unmarshal(filtered.Body.Bytes(), &apiErr))
	assert.Equal(t, "directory_unavailable", apiErr.Error)
}

func TestRelationshipCadenceFingerprintIgnoresLastContactChannel(t *testing.T) {
	personID := int64(42)
	days := int64(14)
	row := query.RelationshipRow{
		CanonicalID:        relAliceID,
		PersonID:           &personID,
		Cadence:            &query.RelationshipCadence{FrequencyDays: &days, List: "A", Status: store.CadenceUnknown},
		LastContactChannel: "email",
	}
	before := relationshipCadenceFingerprint([]query.RelationshipRow{row})
	row.LastContactChannel = "imessage"
	after := relationshipCadenceFingerprint([]query.RelationshipRow{row})
	assert.Equal(t, before, after)
}

func TestRelationshipsResolvesSourceScopedIdentityBeforeRanking(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	srv, identityStore, engine := newRelationshipIdentityAPIServer(
		t,
		newRelationshipsDuckDBFixture(t, now),
		[]string{
			relationshipIdentityIdentifier,
			"alice@example.test",
			"alice-chat@example.test",
			"newsletter@example.test",
		},
	)

	baseline := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true}`)
	requirements.Equal(http.StatusOK, baseline.Code, baseline.Body.String())
	var baselinePage RelationshipsHTTPResponse
	requirements.NoError(json.Unmarshal(baseline.Body.Bytes(), &baselinePage))
	requirements.Len(baselinePage.Rows, 2)
	assertions.Equal(1, engine.relationshipsCalls)
	assertions.Zero(identityStore.resolveCalls)

	filtered := postExploreJSON(t, srv, "/api/v1/relationships", `{
		"show_all":true,
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","z-owner@example.test","sender"]}
		]
	}`)
	requirements.Equal(http.StatusOK, filtered.Code, filtered.Body.String())
	var filteredPage RelationshipsHTTPResponse
	requirements.NoError(json.Unmarshal(filtered.Body.Bytes(), &filteredPage))
	requirements.Len(filteredPage.Rows, 1, "the resolved sender identity must remove the inbound-only newsletter")
	assertions.Equal(relAliceID, filteredPage.Rows[0].CanonicalID)
	assertions.Equal(1, identityStore.resolveCalls, "the shared identity resolver runs once per request")
	assertions.Equal(2, engine.relationshipsCalls)

	invalid := postExploreJSON(t, srv, "/api/v1/relationships", `{
		"show_all":true,
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","private-provider-token@example.test","sender"]}
		]
	}`)
	requirements.Equal(http.StatusBadRequest, invalid.Code, invalid.Body.String())
	var apiErr ErrorResponse
	requirements.NoError(json.Unmarshal(invalid.Body.Bytes(), &apiErr))
	assertions.Equal("invalid_identity_filter", apiErr.Error)
	assertions.Equal("identity filter is malformed, unconfirmed, or does not match the selected source", apiErr.Message)
	assertions.NotContains(invalid.Body.String(), "private-provider-token")
	assertions.Equal(2, identityStore.resolveCalls)
	assertions.Equal(2, engine.relationshipsCalls, "invalid identity input must stop before ranking")
}

func TestRelationshipsCursorConflictsOnRevisionDrift(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	srv := newTestServerWithEngine(t, newRelationshipsDuckDBFixture(t, now))

	first := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"limit":1}`)
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var page RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(page.NextCursor, "the first page must offer a cursor into the second row")

	// Legitimate cursor still works for pagination.
	second := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"limit":1,"cursor":"`+page.NextCursor+`"}`)
	assert.Equal(http.StatusOK, second.Code, second.Body.String())

	// Doctor a decoded copy of the cursor with a stale revision, re-signed by
	// the real server key, and confirm it is rejected as drifted rather than
	// silently accepted.
	decoded, err := srv.decodeExploreCursor(page.NextCursor)
	require.NoError(err)
	decoded.Revision = "cache-doctored"
	doctored := srv.encodeExploreCursor(decoded)
	conflict := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"limit":1,"cursor":"`+doctored+`"}`)
	assert.Equal(http.StatusConflict, conflict.Code, conflict.Body.String())
	assert.Contains(conflict.Body.String(), "archive_revision_changed")

	decoded.Revision = page.CacheRevision
	decoded.IdentityRevision = page.IdentityRevision + 1
	doctoredIdentity := srv.encodeExploreCursor(decoded)
	identityConflict := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"limit":1,"cursor":"`+doctoredIdentity+`"}`)
	assert.Equal(http.StatusConflict, identityConflict.Code, identityConflict.Body.String())
	assert.Contains(identityConflict.Body.String(), "identity_revision_changed")
}

// TestRelationshipsCursorReportsIdentityDriftDistinctlyFromArchiveDrift
// covers the 409 code precedence: CacheSyncState.Revision() folds
// IdentityRevision into its hash, so a real identity-only refresh (a
// link/unlink/merge, never touching PublishedAt or the message shards)
// changes CacheRevision too, alongside IdentityRevision. The two prior
// doctored-cursor cases above only vary Revision or only vary
// IdentityRevision in isolation, so neither exercises this: they never
// prove which code wins when both actually drift together, as they do on a
// real refresh. Simulating that refresh by bumping IdentityRevision alone in
// the committed cache state must still report identity_revision_changed,
// not archive_revision_changed.
func TestRelationshipsCursorReportsIdentityDriftDistinctlyFromArchiveDrift(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	engine, analyticsDir := newRelationshipsDuckDBFixtureWithDir(t, now)
	srv := newTestServerWithEngine(t, engine)

	first := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"limit":1}`)
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var page RelationshipsHTTPResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(page.NextCursor, "the first page must offer a cursor into the second row")

	state, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(err, "ReadCacheSyncState")
	state.IdentityRevision++
	data, err := json.Marshal(state)
	require.NoError(err)
	require.NoError(os.WriteFile(query.CacheStatePath(analyticsDir), data, 0o600))

	resp := postExploreJSON(t, srv, "/api/v1/relationships", `{"show_all":true,"limit":1,"cursor":"`+page.NextCursor+`"}`)
	assert.Equal(http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(resp.Body.String(), "identity_revision_changed")
	assert.NotContains(resp.Body.String(), "archive_revision_changed")
}

func TestRelationshipsCursorConflictsOnAnchorDrift(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	engine, analyticsDir := newRelationshipsDuckDBFixtureWithDir(t, now)
	srv := newTestServerWithEngine(t, engine)

	first := postExploreJSON(
		t,
		srv,
		"/api/v1/relationships",
		`{"show_all":true,"limit":1}`,
	)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var page RelationshipsHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	requirements.NotEmpty(page.NextCursor)

	republishRelationshipsFixture(t, analyticsDir)

	response := postExploreJSON(
		t,
		srv,
		"/api/v1/relationships",
		`{"show_all":true,"limit":1,"cursor":"`+page.NextCursor+`"}`,
	)
	assertions.Equal(http.StatusConflict, response.Code, response.Body.String())
	assertions.Contains(response.Body.String(), "archive_revision_changed")
}

// relationshipsPage POSTs /api/v1/relationships with the given body and
// decodes the 200 response, halting the test on any other status.
func relationshipsPage(t *testing.T, srv *Server, body string) RelationshipsHTTPResponse {
	t.Helper()
	response := postExploreJSON(t, srv, "/api/v1/relationships", body)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var page RelationshipsHTTPResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	return page
}

// relationshipRowOf returns the row with the given canonical ID, halting the
// test if the page has no such row.
func relationshipRowOf(t *testing.T, page RelationshipsHTTPResponse, canonicalID int64) query.RelationshipRow {
	t.Helper()
	for _, row := range page.Rows {
		if row.CanonicalID == canonicalID {
			return row
		}
	}
	require.Failf(t, "row not found", "no row with canonical ID %d", canonicalID)
	return query.RelationshipRow{}
}

func TestRelationshipsPaginationPinsDecayDateAcrossUTCMidnight(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	beforeMidnight := time.Date(2026, 1, 10, 23, 58, 0, 0, time.UTC)
	srv := newTestServerWithEngine(t, newRelationshipsDuckDBFixture(t, beforeMidnight))
	current := beforeMidnight
	srv.clock = func() time.Time { return current }

	baseline := relationshipsPage(t, srv, `{"show_all":true}`)
	require.Len(baseline.Rows, 2)
	first := relationshipsPage(t, srv, `{"show_all":true,"limit":1}`)
	require.Len(first.Rows, 1)
	require.NotEmpty(first.NextCursor)
	assert.Equal(baseline.Rows[0].CanonicalID, first.Rows[0].CanonicalID)

	decoded, err := srv.decodeExploreCursor(first.NextCursor)
	require.NoError(err)
	assert.Equal("2026-01-10", decoded.DecayDate, "the first page must pin its UTC decay date into the cursor")

	// Cross UTC midnight, then fetch page 2 with the pinned cursor: it must
	// rank with the first page's decay date, not the new clock date.
	current = time.Date(2026, 1, 11, 0, 2, 0, 0, time.UTC)
	second := relationshipsPage(t, srv, `{"show_all":true,"limit":1,"cursor":"`+first.NextCursor+`"}`)
	require.Len(second.Rows, 1)
	assert.Equal(baseline.Rows[1].CanonicalID, second.Rows[0].CanonicalID,
		"pages must cover the baseline listing exactly, with no duplicated or skipped rows")
	assert.Equal(baseline.Rows[1], second.Rows[0],
		"page 2 must reuse the decay date pinned before midnight")

	// Guard: a fresh listing on the new date scores differently, so the
	// equality above genuinely proves the cursor date was used.
	fresh := relationshipsPage(t, srv, `{"show_all":true}`)
	assert.NotEqual(
		relationshipRowOf(t, baseline, second.Rows[0].CanonicalID).Score,
		relationshipRowOf(t, fresh, second.Rows[0].CanonicalID).Score,
		"advancing the clock a day must change decay scores")
}

func TestRelationshipsCursorWithoutDecayDateFallsBackToCurrentDate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	beforeMidnight := time.Date(2026, 1, 10, 23, 58, 0, 0, time.UTC)
	srv := newTestServerWithEngine(t, newRelationshipsDuckDBFixture(t, beforeMidnight))
	current := beforeMidnight
	srv.clock = func() time.Time { return current }

	first := relationshipsPage(t, srv, `{"show_all":true,"limit":1}`)
	require.NotEmpty(first.NextCursor)

	// Simulate a cursor minted before DecayDate existed: strip the field and
	// re-sign with the real server key.
	decoded, err := srv.decodeExploreCursor(first.NextCursor)
	require.NoError(err)
	decoded.DecayDate = ""
	legacy := srv.encodeExploreCursor(decoded)

	current = time.Date(2026, 1, 11, 0, 2, 0, 0, time.UTC)
	second := relationshipsPage(t, srv, `{"show_all":true,"limit":1,"cursor":"`+legacy+`"}`)
	require.Len(second.Rows, 1)

	fresh := relationshipsPage(t, srv, `{"show_all":true}`)
	assert.Equal(
		relationshipRowOf(t, fresh, second.Rows[0].CanonicalID), second.Rows[0],
		"a cursor without a decay date must fall back to ranking with the current date")
}

func TestRelationshipsCursorRejectsInvalidDecayDate(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 10, 23, 58, 0, 0, time.UTC)
	srv := newTestServerWithEngine(t, newRelationshipsDuckDBFixture(t, now))
	srv.clock = func() time.Time { return now }

	first := relationshipsPage(t, srv, `{"show_all":true,"limit":1}`)
	require.NotEmpty(t, first.NextCursor)
	decoded, err := srv.decodeExploreCursor(first.NextCursor)
	require.NoError(t, err)

	tests := []struct {
		name, decayDate string
	}{
		{"malformed", "not-a-date"},
		{"beyond clock skew tolerance", "2026-01-12"},
		{"before the Unix epoch", "1969-12-31"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doctored := decoded
			doctored.DecayDate = tt.decayDate
			response := postExploreJSON(t, srv, "/api/v1/relationships",
				`{"show_all":true,"limit":1,"cursor":"`+srv.encodeExploreCursor(doctored)+`"}`)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "invalid_cursor")
		})
	}
}

func TestRelationshipsRejectsOutOfRangeLimit(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	now := time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)
	srv := newTestServerWithEngine(t, newRelationshipsDuckDBFixture(t, now))

	response := postExploreJSON(t, srv, "/api/v1/relationships", fmt.Sprintf(`{"limit":%d}`, exploreMaxLimit+1))
	require.Equal(http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "invalid_limit")
}

func TestRelationshipsUnavailableUnderNonAnalyzerEngine(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	srv := newTestServerWithEngine(t, &querytest.MockEngine{})
	response := postExploreJSON(t, srv, "/api/v1/relationships", `{}`)
	require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	assert.Contains(response.Body.String(), "analytical_cache_unavailable")
}

func TestServerOptionsClockPinsRelationshipDecayDate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixed := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	engine := newRelationshipsDuckDBFixture(t, fixed)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg,
		Engine: engine,
		Logger: slog.New(slog.DiscardHandler),
		Clock:  func() time.Time { return fixed },
	})

	page := relationshipsPage(t, srv, `{"show_all":true,"limit":1}`)
	require.NotEmpty(page.NextCursor)
	decoded, err := srv.decodeExploreCursor(page.NextCursor)
	require.NoError(err)
	assert.Equal("2026-01-15", decoded.DecayDate)
}
