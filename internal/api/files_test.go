package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector/visual"
)

type fixedFileBlobStore struct{ content []byte }

func (s fixedFileBlobStore) OpenStream(context.Context, string) (io.ReadCloser, int64, error) {
	return io.NopCloser(bytes.NewReader(s.content)), int64(len(s.content)), nil
}

// packedFileBlobStore mimics the packed-CAS resolver: content is served by
// hash alone and misses satisfy errors.Is(err, fs.ErrNotExist).
type packedFileBlobStore struct{ blobs map[string][]byte }

func (s packedFileBlobStore) OpenStream(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	content, ok := s.blobs[hash]
	if !ok {
		return nil, 0, fmt.Errorf("open packed blob %s: %w", hash, os.ErrNotExist)
	}
	return io.NopCloser(bytes.NewReader(content)), int64(len(content)), nil
}

type countingFileBlobStore struct{ calls int }

func (s *countingFileBlobStore) OpenStream(context.Context, string) (io.ReadCloser, int64, error) {
	s.calls++
	return nil, 0, os.ErrPermission
}

type fileSearchEngine struct {
	*querytest.MockEngine

	request      query.FileSearchRequest
	result       *query.FileSearchResponse
	groupRequest query.FileGroupRequest
	groupResult  *query.ExploreGroupResponse
	groupErr     error
}

func (e *fileSearchEngine) SearchFiles(_ context.Context, request query.FileSearchRequest) (*query.FileSearchResponse, error) {
	e.request = request
	return e.result, nil
}

func (e *fileSearchEngine) GroupFiles(_ context.Context, request query.FileGroupRequest) (*query.ExploreGroupResponse, error) {
	e.groupRequest = request
	return e.groupResult, e.groupErr
}

type fileCatalogStore struct {
	*mockStore

	files      map[int64]store.FileMetadata
	batchCalls int
	batchIDs   []int64
}

type clusterFileCatalogStoreBackend interface {
	MessageStore
	ClusterLookupStore
	PersonProfileStore
}

type clusterFileCatalogStore struct {
	clusterFileCatalogStoreBackend

	files map[int64]store.FileMetadata
}

func (s *clusterFileCatalogStore) GetFileMetadata(_ context.Context, id int64) (*store.FileMetadata, error) {
	file, ok := s.files[id]
	if !ok {
		return nil, nil //nolint:nilnil // not-found is the expected catalog contract
	}
	return &file, nil
}

func (s *clusterFileCatalogStore) GetFileMetadataBatch(_ context.Context, ids []int64) (map[int64]store.FileMetadata, error) {
	result := make(map[int64]store.FileMetadata, len(ids))
	for _, id := range ids {
		if file, ok := s.files[id]; ok {
			result[id] = file
		}
	}
	return result, nil
}

func (s *fileCatalogStore) GetFileMetadata(_ context.Context, id int64) (*store.FileMetadata, error) {
	file, ok := s.files[id]
	if !ok {
		return nil, nil //nolint:nilnil // not-found is the expected catalog contract
	}
	return &file, nil
}

func (s *fileCatalogStore) GetFileMetadataBatch(_ context.Context, ids []int64) (map[int64]store.FileMetadata, error) {
	s.batchCalls++
	s.batchIDs = append([]int64(nil), ids...)
	result := make(map[int64]store.FileMetadata, len(ids))
	for _, id := range ids {
		if file, ok := s.files[id]; ok {
			result[id] = file
		}
	}
	return result, nil
}

func TestFilesSearchUsesAnalyticalQueryAndOneCatalogBatch(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	now := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files: []query.FileRow{
			{ID: 1, Key: "file:1", EntryKey: "message:1", MessageID: 11, SenderLabel: "Zoe Sender", ConversationID: 21, OccurredAt: now, Filename: "local.png", MimeType: "image/png", MIMEFamily: query.FileMIMEImage},
			{ID: 2, Key: "file:2", EntryKey: "message:2", MessageID: 12, ConversationID: 22, OccurredAt: now, Filename: "remote.pdf", MimeType: "application/pdf", MIMEFamily: query.FileMIMEPDF},
			{ID: 3, Key: "file:3", EntryKey: "message:3", MessageID: 13, ConversationID: 23, OccurredAt: now, Filename: "missing.bin"},
			{ID: 4, Key: "file:4", EntryKey: "message:4", MessageID: 14, ConversationID: 24, OccurredAt: now, Filename: "metadata.txt"},
		},
		TotalCount: 4, CacheRevision: "cache-files", SearchProvenance: query.SearchProvenance{},
	}}
	hash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		1: {ID: 1, MessageID: 11, ConversationID: 21, Filename: "local.png", MimeType: "image/png", ContentHash: hash, StoragePath: "aa/" + hash},
		2: {ID: 2, MessageID: 12, ConversationID: 22, Filename: "remote.pdf", MimeType: "application/pdf", URL: "https://files.example/remote.pdf"},
		3: {ID: 3, MessageID: 13, ConversationID: 23, Filename: "missing.bin", ContentHash: strings.Repeat("cc", 32), StoragePath: ""},
		4: {ID: 4, MessageID: 14, ConversationID: 24, Filename: "metadata.txt"},
	}}
	blobs := &countingFileBlobStore{}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(), BlobStore: blobs,
	})

	body := bytes.NewBufferString(`{"predicate":{"filters":[{"dimension":"source","values":["7"]}]},"filename_query":"report","mime_families":["image","pdf"],"sort":{"field":"size","direction":"asc"},"limit":25}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", body)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var result FileSearchHTTPResponse
	requirements.NoError(json.NewDecoder(response.Body).Decode(&result))
	requirements.Len(result.Files, 4)
	assertions.Equal([]int64{1, 2, 3, 4}, catalog.batchIDs)
	assertions.Equal(1, catalog.batchCalls)
	assertions.Zero(blobs.calls)
	assertions.Equal("Zoe Sender", result.Files[0].SenderLabel)
	assertions.Equal(FileContentState("unverified"), result.Files[0].ContentState)
	assertions.Nil(result.Files[0].ContentAvailable)
	assertions.Equal(FileContentURLOnly, result.Files[1].ContentState)
	requirements.NotNil(result.Files[1].ContentAvailable)
	assertions.False(*result.Files[1].ContentAvailable)
	assertions.Equal(FileContentMetadataOnly, result.Files[3].ContentState)
	requirements.NotNil(result.Files[3].ContentAvailable)
	assertions.False(*result.Files[3].ContentAvailable)
	assertions.Equal([]int64{7}, engine.request.Explore.Context.SourceIDs)
	assertions.Equal("report", engine.request.FilenameQuery)
	assertions.Equal([]query.FileMIMEFamily{query.FileMIMEImage, query.FileMIMEPDF}, engine.request.MIMEFamilies)
	assertions.Equal(query.SortSpec{Field: "size", Direction: "asc"}, engine.request.Sort)

	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", bytes.NewBufferString(`{"predicate":{}}`))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.False(engine.request.Explore.SentOnly)
}

func TestFileAdaptersResolveIdentityFilterOncePerRequest(t *testing.T) {
	t.Parallel()
	t.Run("search", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newExploreIdentityAPIFixture(t)

		response := postExploreJSON(t, fixture.server, "/api/v1/files/search", `{
			"predicate":{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
			]}
		}`)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body FileSearchHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		requirements.Len(body.Files, 1)
		assertions.Equal(int64(2), body.Files[0].MessageID)
		assertions.Equal(1, fixture.store.resolveCalls)
	})

	t.Run("groups", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		fixture := newExploreIdentityAPIFixture(t)

		response := postExploreJSON(t, fixture.server, "/api/v1/files/groups", `{
			"predicate":{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
			]},
			"grouping":["message_type"]
		}`)

		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body FileGroupsHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		requirements.Len(body.Rows, 1)
		assertions.Equal("email", body.Rows[0].Key)
		assertions.Equal(int64(1), body.Rows[0].Count)
		assertions.Equal(1, fixture.store.resolveCalls)
	})
}

func TestFileSearchRejectsUnconfirmedOrSourceMismatchedIdentity(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		identifier string
		filters    string
	}{
		{
			name:       "unconfirmed",
			identifier: "unconfirmed-private@example.test",
			filters: `[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","unconfirmed-private@example.test","any"]}
			]`,
		},
		{
			name:       "source mismatch",
			identifier: "source-two@example.test",
			filters: `[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["2","source-two@example.test","any"]}
			]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newExploreIdentityAPIFixture(t)
			response := postExploreJSON(t, fixture.server, "/api/v1/files/search", `{
				"predicate":{"filters":`+tt.filters+`}
			}`)

			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "invalid_identity_filter")
			assert.NotContains(t, response.Body.String(), tt.identifier)
		})
	}
}

// TestPersonFilesSearchWidensScopeToIdentityCluster covers the identity
// consistency between the Relationships hub panes: the person-scoped files
// search must see the same cluster the person detail header and relationship
// timeline report, so files attached only to a linked alias's messages are
// found. An unlinked participant stays scoped to its own ID.
func TestPersonFilesSearchWidensScopeToIdentityCluster(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	primary, err := st.EnsureParticipant("primary@example.com", "Primary", "example.com")
	requirements.NoError(err)
	secondary, err := st.EnsureParticipant("secondary@example.com", "Secondary", "example.com")
	requirements.NoError(err)
	solo, err := st.EnsureParticipant("solo@example.com", "Solo", "example.com")
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)

	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files: []query.FileRow{}, TotalCount: 0, CacheRevision: "cache-files",
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})
	search := func(participantID int64) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			fmt.Sprintf("/api/v1/participants/%d/files/search", participantID), bytes.NewBufferString(`{"predicate":{}}`))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	}

	search(primary)
	assertions.True(engine.request.Explore.SentOnly)
	requirements.NotNil(engine.request.Person)
	assertions.ElementsMatch([]int64{primary, secondary}, engine.request.Person.ParticipantIDs,
		"a linked participant's files search must scope to every cluster member")
	assertions.Equal([]query.PersonFileDirection{
		query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup,
	}, engine.request.Person.Directions)
	assertions.True(engine.request.Person.IncludeUnclassifiedRosterRows,
		"an omitted direction preserves roster-only rows from unclassified conversations")
	assertions.Empty(engine.request.Explore.Context.ParticipantIDs,
		"the exact person scope must not degrade into the broad participant filter")

	search(secondary)
	requirements.NotNil(engine.request.Person)
	assertions.ElementsMatch([]int64{primary, secondary}, engine.request.Person.ParticipantIDs,
		"any cluster member resolves the same scope")

	_, err = st.UnlinkParticipants(primary, secondary)
	requirements.NoError(err)
	search(primary)
	requirements.NotNil(engine.request.Person)
	assertions.Equal([]int64{primary}, engine.request.Person.ParticipantIDs,
		"splitting identities updates gallery membership without moving files")

	search(solo)
	requirements.NotNil(engine.request.Person)
	assertions.Equal([]int64{solo}, engine.request.Person.ParticipantIDs,
		"an unlinked participant stays scoped to its own ID")
}

func TestPersonFilesSearchUsesOnePopulationForDurableAndParticipantReferences(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	primary, err := st.EnsureParticipant("scope-primary@example.test", "Primary", "example.test")
	requirements.NoError(err)
	secondary, err := st.EnsureParticipant("scope-secondary@example.test", "Secondary", "example.test")
	requirements.NoError(err)
	_, err = st.LinkParticipants(primary, secondary)
	requirements.NoError(err)
	person, created, err := st.CreatePersonFromParticipant(primary)
	requirements.NoError(err)
	requirements.True(created)
	_, err = st.UnlinkParticipants(primary, secondary)
	requirements.NoError(err)

	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files: []query.FileRow{}, TotalCount: 0, CacheRevision: "cache-person-files",
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})
	search := func(path string) []int64 {
		response := postExploreJSON(t, srv, path, `{"predicate":{},"directions":["from_person"]}`)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		requirements.NotNil(engine.request.Person)
		return append([]int64(nil), engine.request.Person.ParticipantIDs...)
	}

	durableIDs := search(fmt.Sprintf("/api/v1/people/%d/files/search", person.ID))
	participantIDs := search(fmt.Sprintf("/api/v1/participants/%d/files/search", primary))
	assertions.Equal([]int64{primary, secondary}, durableIDs,
		"a durable person keeps every explicit binding after its observed cluster splits")
	assertions.Equal(durableIDs, participantIDs,
		"a bound participant translates through the durable root instead of silently narrowing")
}

func TestPersonFilesSearchNormalizesDirectionsAndSerializesProvenance(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	person, err := st.EnsureParticipant("person@example.com", "Person", "example.com")
	requirements.NoError(err)
	now := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)
	provenance := &query.PersonFileProvenance{
		ParticipantIDs: []int64{person},
		Roles: []query.PersonFileRole{
			query.PersonFileRoleFrom, query.PersonFileRoleConversationMember,
		},
		Directions: []query.PersonFileDirection{query.PersonFileFromPerson, query.PersonFileGroup},
	}
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files: []query.FileRow{{
			ID: 17, Key: "file:17", EntryKey: "message:11", MessageID: 11, ConversationID: 21,
			OccurredAt: now, Filename: "photo.png", MimeType: "image/png", MIMEFamily: query.FileMIMEImage,
			PersonProvenance: provenance,
		}},
		TotalCount: 1, CacheRevision: "cache-person-files",
	}}
	catalog := &clusterFileCatalogStore{clusterFileCatalogStoreBackend: st, files: map[int64]store.FileMetadata{
		17: {ID: 17, MessageID: 11, ConversationID: 21, Filename: "photo.png", MimeType: "image/png"},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv,
		fmt.Sprintf("/api/v1/participants/%d/files/search", person), `{
			"predicate":{},"directions":["group","from_person","group","to_person"]
		}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	requirements.NotNil(engine.request.Person)
	assertions.Equal([]query.PersonFileDirection{
		query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup,
	}, engine.request.Person.Directions)
	assertions.False(engine.request.Person.IncludeUnclassifiedRosterRows,
		"explicit directions retain their exact typed scope")

	var body PersonFileSearchHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Files, 1)
	assertions.Equal(*provenance, body.Files[0].PersonProvenance)
	assertions.Equal(int64(17), body.Files[0].ID)

	generic := postExploreJSON(t, srv, "/api/v1/files/search", `{"predicate":{}}`)
	requirements.Equal(http.StatusOK, generic.Code, generic.Body.String())
	assertions.NotContains(generic.Body.String(), "person_provenance",
		"archive-wide files keep their existing response contract")
}

func TestPersonFilesSearchRejectsInvalidDirections(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	person, err := st.EnsureParticipant("person@example.com", "Person", "example.com")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st,
		Engine: &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{}},
		Logger: testLogger(),
	})

	response := postExploreJSON(t, srv,
		fmt.Sprintf("/api/v1/participants/%d/files/search", person),
		`{"predicate":{},"directions":["sideways"]}`)
	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "invalid_person_file_directions")
}

func TestPersonFilesCursorBindsDirectionsAndResolvedCluster(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	person, err := st.EnsureParticipant("person@example.com", "Person", "example.com")
	requirements.NoError(err)
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files:      []query.FileRow{{ID: 1, PersonProvenance: &query.PersonFileProvenance{}}},
		TotalCount: 2, CacheRevision: "cache-person-files",
	}}
	catalog := &clusterFileCatalogStore{clusterFileCatalogStoreBackend: st, files: map[int64]store.FileMetadata{
		1: {ID: 1},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})
	path := fmt.Sprintf("/api/v1/participants/%d/files/search", person)

	firstResponse := postExploreJSON(t, srv, path,
		`{"predicate":{},"directions":["from_person"],"limit":1}`)
	requirements.Equal(http.StatusOK, firstResponse.Code, firstResponse.Body.String())
	var first PersonFileSearchHTTPResponse
	requirements.NoError(json.Unmarshal(firstResponse.Body.Bytes(), &first))
	requirements.NotEmpty(first.NextCursor)

	sameResponse := postExploreJSON(t, srv, path, fmt.Sprintf(
		`{"predicate":{},"directions":["from_person"],"limit":1,"cursor":%q}`, first.NextCursor))
	requirements.Equal(http.StatusOK, sameResponse.Code, sameResponse.Body.String())
	assert.Equal(t, query.PageSpec{Limit: 1, Offset: 1}, engine.request.Page)

	changedResponse := postExploreJSON(t, srv, path, fmt.Sprintf(
		`{"predicate":{},"directions":["to_person"],"limit":1,"cursor":%q}`, first.NextCursor))
	assert.Equal(t, http.StatusBadRequest, changedResponse.Code, changedResponse.Body.String())
	assert.Contains(t, changedResponse.Body.String(), "invalid_cursor")
}

func TestFileMetadataNamesEveryContentStateAndContainingAuthorities(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		1: {ID: 1, MessageID: 11, MessageType: "email", ConversationID: 21, Filename: "metadata.txt"},
		2: {ID: 2, MessageID: 12, MessageType: "imessage", ConversationID: 22, Filename: "remote.txt", URL: "https://files.example/remote.txt"},
		3: {ID: 3, MessageID: 13, MessageType: "imessage", ConversationID: 23, Filename: "missing.pdf", MimeType: "application/pdf", ContentHash: strings.Repeat("cc", 32), StoragePath: "legacy/missing.pdf"},
		4: {ID: 4, MessageID: 14, MessageType: "imessage", ConversationID: 24, Filename: "local.png", MimeType: "image/png", ContentHash: hash, StoragePath: "bb/" + hash},
	}}
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}, Data: config.DataConfig{DataDir: t.TempDir()}}
	requirements.NoError(os.MkdirAll(filepath.Join(cfg.AttachmentsDir(), "bb"), 0o700))
	requirements.NoError(os.WriteFile(filepath.Join(cfg.AttachmentsDir(), "bb", hash), []byte("png"), 0o600))
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg, Store: catalog,
		Engine: &querytest.MockEngine{}, Logger: testLogger(),
	})

	wants := []struct {
		id          int
		state       FileContentState
		available   bool
		messageType string
	}{
		{id: 1, state: FileContentMetadataOnly, messageType: "email"},
		{id: 2, state: FileContentURLOnly, messageType: "imessage"},
		{id: 3, state: FileContentMissingBlob, messageType: "imessage"},
		{id: 4, state: FileContentLocal, available: true, messageType: "imessage"},
	}
	for _, want := range wants {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/"+string(rune('0'+want.id)), nil)
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var metadata FileMetadataResponse
		requirements.NoError(json.NewDecoder(response.Body).Decode(&metadata))
		assertions.Equal(want.state, metadata.ContentState)
		assertions.Equal(want.available, metadata.ContentAvailable)
		assertions.Equal(int64(10+want.id), metadata.MessageID)
		assertions.Equal(int64(20+want.id), metadata.ConversationID)
		assertions.Equal(want.messageType, metadata.MessageType)
	}
}

// TestGetFileEntryKeyMatchesExploreProducedKey pins the deep-link contract:
// the metadata endpoint's entry_key must equal the entry key the committed
// DuckDB read model produces for the same attachment, in the production
// source:<source-id>:message:<source-message-id> shape, so a metadata-only
// file deep link can select the containing explore entry exactly.
func TestGetFileEntryKeyMatchesExploreProducedKey(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		11: {ID: 11, MessageID: 1, ConversationID: 101, SourceID: 1, SourceMessageID: "m1",
			MessageType: "email", ConversationType: "email", Filename: "older.txt"},
		12: {ID: 12, MessageID: 2, ConversationID: 102, SourceID: 1, SourceMessageID: "m2",
			MessageType: "email", ConversationType: "email", Filename: "newest.pdf"},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})

	search := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search",
		bytes.NewBufferString(`{"predicate":{},"limit":10}`))
	search.Header.Set("Content-Type", "application/json")
	searchResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(searchResponse, search)
	requirements.Equal(http.StatusOK, searchResponse.Code, searchResponse.Body.String())
	var searched FileSearchHTTPResponse
	requirements.NoError(json.NewDecoder(searchResponse.Body).Decode(&searched))
	requirements.Len(searched.Files, 2)

	for _, file := range searched.Files {
		metadata := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/files/%d", file.ID), nil)
		metadataResponse := httptest.NewRecorder()
		srv.Router().ServeHTTP(metadataResponse, metadata)
		requirements.Equal(http.StatusOK, metadataResponse.Code, metadataResponse.Body.String())
		var decoded FileMetadataResponse
		requirements.NoError(json.NewDecoder(metadataResponse.Body).Decode(&decoded))
		assertions.Equal(file.EntryKey, decoded.EntryKey,
			"metadata entry_key must match the explore-produced key for attachment %d", file.ID)
	}
	assertions.Equal("source:1:message:m2", searched.Files[0].EntryKey)
	assertions.Equal("source:1:message:m1", searched.Files[1].EntryKey)
}

func TestFileContentUsesSelectedAttachmentMetadata(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		7: {ID: 7, MessageID: 11, ConversationID: 21, Filename: "selected.png", MimeType: "image/png", ContentHash: hash, StoragePath: "bb/blob"},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: catalog,
		Engine: &querytest.MockEngine{}, BlobStore: fixedFileBlobStore{content: []byte("png")}, Logger: testLogger(),
	})

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/7/content", nil)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal("image/png", response.Header().Get("Content-Type"))
	assertions.Contains(response.Header().Get("Content-Disposition"), "selected.png")
	assertions.Equal("png", response.Body.String())
}

// TestPackedFileWithoutStoragePathDownloadsAndReportsAvailable is the
// regression for packed attachments that carry only a content hash: the row
// must resolve through the blob store, not be rejected as missing because its
// storage path is empty — in the download and metadata endpoint.
func TestPackedFileWithoutStoragePathDownloadsAndReportsAvailable(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := strings.Repeat("cd", 32)
	packed := []byte("packed png bytes")
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		7: {ID: 7, MessageID: 11, ConversationID: 21, Filename: "packed.png", MimeType: "image/png", ContentHash: hash},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config:    &config.Config{Server: config.ServerConfig{APIPort: 8080}, Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:     catalog,
		BlobStore: packedFileBlobStore{blobs: map[string][]byte{hash: packed}},
		Logger:    testLogger(),
	})

	download := httptest.NewRecorder()
	srv.Router().ServeHTTP(download, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/7/content", nil))
	requirements.Equal(http.StatusOK, download.Code, download.Body.String())
	assertions.Equal("image/png", download.Header().Get("Content-Type"))
	assertions.Equal(strconv.Itoa(len(packed)), download.Header().Get("Content-Length"))
	assertions.Equal(string(packed), download.Body.String())

	metadata := httptest.NewRecorder()
	srv.Router().ServeHTTP(metadata, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/7", nil))
	requirements.Equal(http.StatusOK, metadata.Code, metadata.Body.String())
	var decoded FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(FileContentLocal, decoded.ContentState)
	assertions.True(decoded.ContentAvailable)
}

// TestPackedFileMissingAndUnreadable distinguishes absent content from an
// error opening content in the metadata response.
func TestPackedFileMissingAndUnreadable(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := strings.Repeat("ef", 32)
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		8: {ID: 8, MessageID: 12, ConversationID: 22, Filename: "gone.bin", ContentHash: hash},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}, Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  catalog, Engine: &querytest.MockEngine{},
		BlobStore: packedFileBlobStore{blobs: map[string][]byte{}},
		Logger:    testLogger(),
	})

	download := httptest.NewRecorder()
	srv.Router().ServeHTTP(download, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/8/content", nil))
	assertions.Equal(http.StatusNotFound, download.Code, download.Body.String())
	assertions.Contains(download.Body.String(), "file_content_unavailable")

	metadata := httptest.NewRecorder()
	srv.Router().ServeHTTP(metadata, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/8", nil))
	requirements.Equal(http.StatusOK, metadata.Code, metadata.Body.String())
	var decoded FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(FileContentMissingBlob, decoded.ContentState)
	assertions.False(decoded.ContentAvailable)

	brokenStore := &countingFileBlobStore{}
	srv = NewServerWithOptions(ServerOptions{
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: catalog,
		BlobStore: brokenStore, Logger: testLogger(),
	})
	unreadable := httptest.NewRecorder()
	srv.Router().ServeHTTP(unreadable, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/8", nil))
	assertions.Equal(http.StatusInternalServerError, unreadable.Code)
	assertions.Equal(1, brokenStore.calls)
}

// TestLegacyLooseFileWithRecordedPathStillDownloads keeps the legacy loose-row
// contract: when the packed store misses and the loose content-addressed path
// is absent, the recorded storage path still serves the bytes.
func TestLegacyLooseFileWithRecordedPathStillDownloads(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := strings.Repeat("ab", 32)
	loose := []byte("legacy loose bytes")
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}, Data: config.DataConfig{DataDir: t.TempDir()}}
	legacyDir := filepath.Join(cfg.AttachmentsDir(), "legacy")
	requirements.NoError(os.MkdirAll(legacyDir, 0o755))
	requirements.NoError(os.WriteFile(filepath.Join(legacyDir, "report.pdf"), loose, 0o644))
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		9: {ID: 9, MessageID: 13, ConversationID: 23, Filename: "report.pdf", MimeType: "application/pdf",
			ContentHash: hash, StoragePath: "legacy/report.pdf"},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg, Store: catalog, Engine: &querytest.MockEngine{},
		BlobStore: packedFileBlobStore{blobs: map[string][]byte{}}, Logger: testLogger(),
	})

	download := httptest.NewRecorder()
	srv.Router().ServeHTTP(download, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/9/content", nil))
	requirements.Equal(http.StatusOK, download.Code, download.Body.String())
	assertions.Equal("application/pdf", download.Header().Get("Content-Type"))
	assertions.Equal(string(loose), download.Body.String())

	metadata := httptest.NewRecorder()
	srv.Router().ServeHTTP(metadata, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/9", nil))
	requirements.Equal(http.StatusOK, metadata.Code, metadata.Body.String())
	var decoded FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(FileContentLocal, decoded.ContentState)
	assertions.True(decoded.ContentAvailable)
}

// TestDuplicateContentAliasFileRecoversHashAndServesContent covers Discord
// duplicate-content aliases: schema uniqueness on (message_id, content_hash)
// leaves later aliases with an empty hash but a trusted CAS-layout storage
// path. The metadata authority must recover the hash so the metadata endpoint
// reports the alias available and the content endpoint streams its bytes,
// while a hashless row with a non-CAS path stays metadata-only.
func TestDuplicateContentAliasFileRecoversHashAndServesContent(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	hash := strings.Repeat("ad", 32)
	blob := []byte("alias png bytes")
	casPath := hash[:2] + "/" + hash
	aliasMessageID := f.CreateMessage("discord-cas-alias")
	looseMessageID := f.CreateMessage("discord-loose-hashless")
	insert := func(messageID int64, filename, storagePath string) {
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
			INSERT INTO attachments
				(message_id, filename, mime_type, storage_path, content_hash, size, created_at)
			VALUES (?, ?, ?, ?, '', ?, CURRENT_TIMESTAMP)`),
			messageID, filename, "image/png", storagePath, len(blob),
		)
		requirements.NoError(err)
	}
	insert(aliasMessageID, "alias.png", casPath)
	insert(looseMessageID, "loose.png", "legacy/loose.png")
	aliasFileID := apiSingleAttachmentID(t, f, aliasMessageID)
	looseFileID := apiSingleAttachmentID(t, f, looseMessageID)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}, Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  f.Store, Engine: &querytest.MockEngine{},
		BlobStore: packedFileBlobStore{blobs: map[string][]byte{hash: blob}},
		Logger:    testLogger(),
	})

	metadata := httptest.NewRecorder()
	srv.Router().ServeHTTP(metadata, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d", aliasFileID), nil))
	requirements.Equal(http.StatusOK, metadata.Code, metadata.Body.String())
	var decoded FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(FileContentLocal, decoded.ContentState)
	assertions.True(decoded.ContentAvailable)
	assertions.Equal(hash, decoded.ContentHash, "the alias must expose its recovered hash")

	download := httptest.NewRecorder()
	srv.Router().ServeHTTP(download, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d/content", aliasFileID), nil))
	requirements.Equal(http.StatusOK, download.Code, download.Body.String())
	assertions.Equal("image/png", download.Header().Get("Content-Type"))
	assertions.Equal(string(blob), download.Body.String())

	looseMetadata := httptest.NewRecorder()
	srv.Router().ServeHTTP(looseMetadata, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d", looseFileID), nil))
	requirements.Equal(http.StatusOK, looseMetadata.Code, looseMetadata.Body.String())
	var looseDecoded FileMetadataResponse
	requirements.NoError(json.NewDecoder(looseMetadata.Body).Decode(&looseDecoded))
	assertions.Equal(FileContentMetadataOnly, looseDecoded.ContentState,
		"a non-CAS hashless row must not be reported available")
	assertions.False(looseDecoded.ContentAvailable)
	assertions.Empty(looseDecoded.ContentHash)

	looseDownload := httptest.NewRecorder()
	srv.Router().ServeHTTP(looseDownload, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d/content", looseFileID), nil))
	assertions.Equal(http.StatusNotFound, looseDownload.Code, looseDownload.Body.String())
	assertions.Contains(looseDownload.Body.String(), "file_content_unavailable")
}

func TestFilesSearchNamesUnavailableCache(t *testing.T) {
	t.Parallel()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{}, Engine: &querytest.MockEngine{}, Logger: testLogger(),
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", bytes.NewBufferString(`{"predicate":{}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.Contains(t, response.Body.String(), "cache")
}

func TestFilesSearchPreservesLegitimateEmptyFilenameAndMIME(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files: []query.FileRow{{
			ID: 9, Key: "file:9", EntryKey: "message:9", MessageID: 9,
			ConversationID: 9, OccurredAt: time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC),
			MIMEFamily: query.FileMIMEOther,
		}},
		TotalCount: 1, CacheRevision: "cache-empty", SearchProvenance: query.SearchProvenance{},
	}}
	catalog := &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
		9: {ID: 9, MessageID: 9, ConversationID: 9},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", bytes.NewBufferString(`{"predicate":{}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var result FileSearchHTTPResponse
	requirements.NoError(json.NewDecoder(response.Body).Decode(&result))
	requirements.Len(result.Files, 1)
	assertions.Empty(result.Files[0].Filename)
	assertions.Empty(result.Files[0].MimeType)
}

func TestFileGroupsUsesFilePopulationAndForwardsEveryConstraint(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, groupResult: &query.ExploreGroupResponse{
		Rows:       []query.ExploreGroupRow{{Key: "7", Label: "Example source", Count: 2, EstimatedBytes: 300, LatestAt: now}},
		TotalCount: 1, CacheRevision: "cache-files", SearchProvenance: query.SearchProvenance{},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{}, Engine: engine, Logger: testLogger(),
	})
	body := bytes.NewBufferString(`{
		"predicate":{"filters":[{"dimension":"source","values":["7"]}]},
		"filename_query":" invoice ","mime_families":["pdf"],"grouping":["participant"],
		"sort":[{"field":"estimated_bytes","direction":"desc"}],"limit":25
	}`)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/groups", body)
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var result FileGroupsHTTPResponse
	requirements.NoError(json.NewDecoder(response.Body).Decode(&result))
	requirements.Len(result.Rows, 1)
	assertions.Equal(int64(2), result.Rows[0].Count)
	assertions.Equal([]int64{7}, engine.groupRequest.Explore.Context.SourceIDs)
	assertions.Equal("invoice", engine.groupRequest.FilenameQuery)
	assertions.Equal([]query.FileMIMEFamily{query.FileMIMEPDF}, engine.groupRequest.MIMEFamilies)
	assertions.Equal("participant", engine.groupRequest.Dimension)
	assertions.Equal(query.SortSpec{Field: "estimated_bytes", Direction: "desc"}, engine.groupRequest.Sort)
	assertions.Equal(query.PageSpec{Limit: 25}, engine.groupRequest.Page)
}

func TestFileGroupsNamesUnavailableCacheWithoutGenericFallback(t *testing.T) {
	t.Parallel()
	engine := &fileSearchEngine{
		MockEngine: &querytest.MockEngine{},
		groupErr:   &cachepub.CacheUnavailableError{Readiness: cachepub.CacheStaleSchema},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{}, Engine: engine, Logger: testLogger(),
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/groups", bytes.NewBufferString(`{
		"predicate":{},"grouping":["source"]
	}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	assert.Equal(t, http.StatusServiceUnavailable, response.Code)
	assert.Contains(t, response.Body.String(), "stale_schema")
}

func TestFileGroupsCursorBindsRequestAndCacheRevision(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, groupResult: &query.ExploreGroupResponse{
		Rows:       []query.ExploreGroupRow{{Key: "1", Label: "First", Count: 1}},
		TotalCount: 2, CacheRevision: "cache-one", SearchProvenance: query.SearchProvenance{},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{}, Engine: engine, Logger: testLogger(),
	})
	requestBody := `{"predicate":{},"filename_query":"invoice","mime_families":["pdf"],"grouping":["source"],"limit":1}`
	firstRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/groups", bytes.NewBufferString(requestBody))
	firstRequest.Header.Set("Content-Type", "application/json")
	firstResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(firstResponse, firstRequest)
	requirements.Equal(http.StatusOK, firstResponse.Code, firstResponse.Body.String())
	var first FileGroupsHTTPResponse
	requirements.NoError(json.NewDecoder(firstResponse.Body).Decode(&first))
	requirements.NotEmpty(first.NextCursor)

	secondBody := fmt.Sprintf(`{"predicate":{},"filename_query":"invoice","mime_families":["pdf"],"grouping":["source"],"limit":1,"cursor":%q}`, first.NextCursor)
	secondRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/groups", bytes.NewBufferString(secondBody))
	secondRequest.Header.Set("Content-Type", "application/json")
	secondResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(secondResponse, secondRequest)
	requirements.Equal(http.StatusOK, secondResponse.Code, secondResponse.Body.String())
	assert.Equal(t, query.PageSpec{Limit: 1, Offset: 1}, engine.groupRequest.Page)

	engine.groupResult.CacheRevision = "cache-two"
	staleRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/groups", bytes.NewBufferString(secondBody))
	staleRequest.Header.Set("Content-Type", "application/json")
	staleResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(staleResponse, staleRequest)
	assert.Equal(t, http.StatusConflict, staleResponse.Code)
	assert.Contains(t, staleResponse.Body.String(), "archive_revision_changed")
}

func TestSavedMessageAndAttachmentReadsFollowDedupVisibility(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := storetest.New(t)
	keep := f.CreateMessage("keep")
	id := f.CreateMessage("drop")
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	content := []byte("drop")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	seedAttachmentFile(t, cfg, hash, content)
	// Missing media on the visible message must never authorize another blob.
	require.NoError(t, f.Store.UpsertAttachment(ctx, keep, "missing.png", "image/png", "", "", 0))
	// Legacy rows can store an uppercase digest for a lowercase CAS path.
	require.NoError(t, f.Store.UpsertAttachment(ctx, id, "drop.txt", "text/plain", hash[:2]+"/"+hash, strings.ToUpper(hash), len(content)))
	require.NoError(t, f.Store.UpsertMessageRaw(id, rawMIMEWithInlineImage("logo", "image/png", []byte("logo"))))
	attachmentID := apiSingleAttachmentID(t, f, id)
	blobs, err := attachmentstore.New(packcatalog.New(f.Store), cfg.AttachmentsDir())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, blobs.Close()) })
	probe := &countingFileBlobStore{}
	opts := ServerOptions{Config: cfg, Store: f.Store, Logger: testLogger(), BlobStore: probe}
	fallback := NewServerWithOptions(opts)
	t.Cleanup(func() { assert.NoError(t, fallback.Shutdown(context.WithoutCancel(t.Context()))) })
	opts.BlobStore = blobs
	opts.Engine = query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	srv := NewServerWithOptions(opts)
	t.Cleanup(func() { assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	router := srv.Router()
	message := fmt.Sprintf("/api/v1/messages/%d", id)
	check := func(want int) {
		t.Helper()
		for _, path := range []string{
			message, message + "/tasks", "/api/v1/cli/message?id=drop", inlineURL(id, "logo"),
			fmt.Sprintf("/api/v1/attachments/%d", attachmentID),
			"/api/v1/attachments/" + hash + "/content",
			"/api/v1/attachments/" + strings.ToUpper(hash) + "/content",
			"/api/v1/cli/attachment?content_hash=" + hash,
			"/api/v1/cli/attachment?content_hash=" + strings.ToUpper(hash),
		} {
			w := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			req.RemoteAddr = "127.0.0.1:4242"
			router.ServeHTTP(w, req)
			assert.Equal(t, want, w.Code, "%s: %s", path, w.Body)
		}
		w := httptest.NewRecorder()
		fallback.Router().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, message, nil))
		assert.Equal(t, want, w.Code, "store fallback: %s", w.Body)
	}
	check(http.StatusOK)
	_, err = f.Store.MergeDuplicates(ctx, keep, []int64{id}, "batch")
	require.NoError(t, err)
	check(http.StatusNotFound)

	w := httptest.NewRecorder()
	fallback.Router().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/attachment?content_hash="+hash, nil))
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Zero(t, probe.calls, "hidden bytes must not be opened")

	_, err = f.Store.UndoDedup(ctx, "batch")
	require.NoError(t, err)
	check(http.StatusOK)
	require.NoError(t, f.Store.MarkMessageDeletedContext(ctx, f.Source.ID, "drop"))
	check(http.StatusOK)
}

// TestFileEndpointsReturnNotFoundForDedupHiddenMessageAttachments proves the
// by-ID metadata and content endpoints cannot resolve an attachment whose
// message was hidden by dedup (deleted_at set), while the surviving message's
// attachment — even one sharing the same content hash — still serves.
func TestFileEndpointsReturnNotFoundForDedupHiddenMessageAttachments(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	survivorID := f.CreateMessage("dedup-file-keep")
	hiddenID := f.CreateMessage("dedup-file-drop")
	requirements.NoError(f.Store.UpsertAttachment(
		t.Context(),
		survivorID, "shared.pdf", "application/pdf", "ab/"+strings.Repeat("ab", 32), strings.Repeat("ab", 32), 2048,
	))
	requirements.NoError(f.Store.UpsertAttachment(
		t.Context(),
		hiddenID, "shared.pdf", "application/pdf", "ab/"+strings.Repeat("ab", 32), strings.Repeat("ab", 32), 2048,
	))
	survivorFileID := apiSingleAttachmentID(t, f, survivorID)
	hiddenFileID := apiSingleAttachmentID(t, f, hiddenID)
	_, err := f.Store.MergeDuplicates(t.Context(), survivorID, []int64{hiddenID}, "dedup-file-batch")
	requirements.NoError(err)
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	refs, err := engine.GetAttachmentsByHash(t.Context(), strings.Repeat("ab", 32))
	requirements.NoError(err)
	requirements.Len(refs, 1)
	assertions.Equal(survivorFileID, refs[0].ID)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  f.Store, Engine: engine, BlobStore: fixedFileBlobStore{content: []byte("shared content")}, Logger: testLogger(),
	})
	t.Cleanup(func() { assertions.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })

	shared := httptest.NewRecorder()
	srv.Router().ServeHTTP(shared, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/cli/attachment?content_hash="+refs[0].ContentHash, nil))
	requirements.Equal(http.StatusOK, shared.Code, shared.Body.String())
	assertions.Equal("shared content", shared.Body.String())

	metadata := httptest.NewRecorder()
	srv.Router().ServeHTTP(metadata, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d", hiddenFileID), nil))
	assertions.Equal(http.StatusNotFound, metadata.Code, "hidden metadata: %s", metadata.Body.String())
	assertions.Contains(metadata.Body.String(), "file_not_found")

	content := httptest.NewRecorder()
	srv.Router().ServeHTTP(content, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d/content", hiddenFileID), nil))
	assertions.Equal(http.StatusNotFound, content.Code, "hidden content: %s", content.Body.String())
	assertions.Contains(content.Body.String(), "file_not_found")

	live := httptest.NewRecorder()
	srv.Router().ServeHTTP(live, httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet, fmt.Sprintf("/api/v1/files/%d", survivorFileID), nil))
	requirements.Equal(http.StatusOK, live.Code, "survivor metadata: %s", live.Body.String())
	var decoded FileMetadataResponse
	requirements.NoError(json.NewDecoder(live.Body).Decode(&decoded))
	assertions.Equal(survivorID, decoded.MessageID)
	assertions.Equal(strings.Repeat("ab", 32), decoded.ContentHash)
}

func apiSingleAttachmentID(t *testing.T, f *storetest.Fixture, messageID int64) int64 {
	t.Helper()
	var id int64
	err := f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		"SELECT id FROM attachments WHERE message_id = ?"), messageID).Scan(&id)
	require.NoError(t, err, "look up attachment for message %d", messageID)
	return id
}

func TestParticipantFileSearchAcceptsVisualQueryFields(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	person, err := st.EnsureParticipant("visual-person@example.com", "Visual Person", "example.com")
	require.NoError(err)
	engine := &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{
		Files: []query.FileRow{}, TotalCount: 0, CacheRevision: "cache-files",
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})
	// The web Files workspace sends the same visual fields to the person
	// scope as to the global one; strict decoding must accept them. Visual
	// search is not initialized here, so the request reports 503 rather
	// than 400 unknown-field.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("/api/v1/participants/%d/files/search", person),
		bytes.NewBufferString(`{"predicate":{},"visual_query":"red bicycle"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	require.Contains(response.Body.String(), "visual_search_not_ready")
}

func TestVisualCoverageScanGuardsCrossOriginAndRateLimit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: &querytest.MockEngine{}, Logger: testLogger(),
	})
	srv.SetVisualOperations(nil, nil, nil,
		func(context.Context, bool) (visual.Status, error) { return visual.Status{}, nil }, nil)
	router := srv.Router()
	get := func(origin string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	// An ambient cross-origin GET on a keyless loopback daemon must not be
	// able to trigger an archive-wide coverage scan.
	response := get("https://evil.example")
	require.Equal(http.StatusForbidden, response.Code, response.Body.String())
	require.Contains(response.Body.String(), "cross_origin_loopback")

	// Same-origin requests scan, and the dedicated limiter (burst 1) rejects
	// an immediate repeat even though the scan mutex is free again.
	response = get("")
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	response = get("")
	require.Equal(http.StatusTooManyRequests, response.Code, response.Body.String())

	// The light status path stays unmetered.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status", nil)
	light := httptest.NewRecorder()
	router.ServeHTTP(light, request)
	require.Equal(http.StatusOK, light.Code, light.Body.String())
}
