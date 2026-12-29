package filetest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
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

type catalogBackend interface {
	api.MessageStore
	api.ClusterLookupStore
	directory.PersonProfileStore
}

type fileCatalogStore struct {
	catalogBackend
	apitest.FileCatalog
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
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		1: {ID: 1, MessageID: 11, ConversationID: 21, Filename: "local.png", MimeType: "image/png", ContentHash: hash, StoragePath: "aa/" + hash},
		2: {ID: 2, MessageID: 12, ConversationID: 22, Filename: "remote.pdf", MimeType: "application/pdf", URL: "https://files.example/remote.pdf"},
		3: {ID: 3, MessageID: 13, ConversationID: 23, Filename: "missing.bin", ContentHash: strings.Repeat("cc", 32), StoragePath: ""},
		4: {ID: 4, MessageID: 14, ConversationID: 24, Filename: "metadata.txt"},
	}}
	blobs := &apitest.CountingFileBlobStore{}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(), BlobStore: blobs,
	})

	body := bytes.NewBufferString(`{"predicate":{"filters":[{"dimension":"source","values":["7"]}]},"filename_query":"report","mime_families":["image","pdf"],"sort":{"field":"size","direction":"asc"},"limit":25}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", body)
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var result api.FileSearchHTTPResponse
	requirements.NoError(json.NewDecoder(response.Body).Decode(&result))
	requirements.Len(result.Files, 4)
	assertions.Equal([]int64{1, 2, 3, 4}, catalog.BatchIDs)
	assertions.Equal(1, catalog.BatchCalls)
	assertions.Zero(blobs.Calls)
	assertions.Equal("Zoe Sender", result.Files[0].SenderLabel)
	assertions.Equal(api.FileContentState("unverified"), result.Files[0].ContentState)
	assertions.Nil(result.Files[0].ContentAvailable)
	assertions.Equal(api.FileContentURLOnly, result.Files[1].ContentState)
	requirements.NotNil(result.Files[1].ContentAvailable)
	assertions.False(*result.Files[1].ContentAvailable)
	assertions.Equal(api.FileContentMetadataOnly, result.Files[3].ContentState)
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
	srv := api.NewServerWithOptions(api.ServerOptions{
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
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})
	search := func(path string) []int64 {
		response := apitest.DoRequest(t, srv.Router(), http.MethodPost, path, []byte(`{"predicate":{},"directions":["from_person"]}`), nil)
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
	catalog := &fileCatalogStore{catalogBackend: st, Files: map[int64]store.FileMetadata{
		17: {ID: 17, MessageID: 11, ConversationID: 21, Filename: "photo.png", MimeType: "image/png"},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})

	response := apitest.DoRequest(t, srv.Router(), http.MethodPost, fmt.Sprintf("/api/v1/participants/%d/files/search", person), []byte(`{
			"predicate":{},"directions":["group","from_person","group","to_person"]
		}`), nil)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	requirements.NotNil(engine.request.Person)
	assertions.Equal([]query.PersonFileDirection{
		query.PersonFileFromPerson, query.PersonFileToPerson, query.PersonFileGroup,
	}, engine.request.Person.Directions)
	assertions.False(engine.request.Person.IncludeUnclassifiedRosterRows,
		"explicit directions retain their exact typed scope")

	var body api.PersonFileSearchHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Files, 1)
	assertions.Equal(*provenance, body.Files[0].PersonProvenance)
	assertions.Equal(int64(17), body.Files[0].ID)

	generic := apitest.DoRequest(t, srv.Router(), http.MethodPost, "/api/v1/files/search", []byte(`{"predicate":{}}`), nil)
	requirements.Equal(http.StatusOK, generic.Code, generic.Body.String())
	assertions.NotContains(generic.Body.String(), "person_provenance",
		"archive-wide files keep their existing response contract")
}

func TestPersonFilesSearchRejectsInvalidDirections(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	person, err := st.EnsureParticipant("person@example.com", "Person", "example.com")
	require.NoError(t, err)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st,
		Engine: &fileSearchEngine{MockEngine: &querytest.MockEngine{}, result: &query.FileSearchResponse{}},
		Logger: testLogger(),
	})

	response := apitest.DoRequest(t, srv.Router(), http.MethodPost, fmt.Sprintf("/api/v1/participants/%d/files/search", person), []byte(`{"predicate":{},"directions":["sideways"]}`), nil)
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
	catalog := &fileCatalogStore{catalogBackend: st, Files: map[int64]store.FileMetadata{
		1: {ID: 1},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})
	path := fmt.Sprintf("/api/v1/participants/%d/files/search", person)

	firstResponse := apitest.DoRequest(t, srv.Router(), http.MethodPost, path, []byte(`{"predicate":{},"directions":["from_person"],"limit":1}`), nil)
	requirements.Equal(http.StatusOK, firstResponse.Code, firstResponse.Body.String())
	var first api.PersonFileSearchHTTPResponse
	requirements.NoError(json.Unmarshal(firstResponse.Body.Bytes(), &first))
	requirements.NotEmpty(first.NextCursor)

	sameResponse := apitest.DoRequest(t, srv.Router(), http.MethodPost, path, []byte(fmt.Sprintf(
		`{"predicate":{},"directions":["from_person"],"limit":1,"cursor":%q}`, first.NextCursor)), nil)
	requirements.Equal(http.StatusOK, sameResponse.Code, sameResponse.Body.String())
	assert.Equal(t, query.PageSpec{Limit: 1, Offset: 1}, engine.request.Page)

	changedResponse := apitest.DoRequest(t, srv.Router(), http.MethodPost, path, []byte(fmt.Sprintf(
		`{"predicate":{},"directions":["to_person"],"limit":1,"cursor":%q}`, first.NextCursor)), nil)
	assert.Equal(t, http.StatusBadRequest, changedResponse.Code, changedResponse.Body.String())
	assert.Contains(t, changedResponse.Body.String(), "invalid_cursor")
}

func TestFileMetadataNamesEveryContentStateAndContainingAuthorities(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		1: {ID: 1, MessageID: 11, MessageType: "email", ConversationID: 21, Filename: "metadata.txt"},
		2: {ID: 2, MessageID: 12, MessageType: "imessage", ConversationID: 22, Filename: "remote.txt", URL: "https://files.example/remote.txt"},
		3: {ID: 3, MessageID: 13, MessageType: "imessage", ConversationID: 23, Filename: "missing.pdf", MimeType: "application/pdf", ContentHash: strings.Repeat("cc", 32), StoragePath: "legacy/missing.pdf"},
		4: {ID: 4, MessageID: 14, MessageType: "imessage", ConversationID: 24, Filename: "local.png", MimeType: "image/png", ContentHash: hash, StoragePath: "bb/" + hash},
	}}
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}, Data: config.DataConfig{DataDir: t.TempDir()}}
	requirements.NoError(os.MkdirAll(filepath.Join(cfg.AttachmentsDir(), "bb"), 0o700))
	requirements.NoError(os.WriteFile(filepath.Join(cfg.AttachmentsDir(), "bb", hash), []byte("png"), 0o600))
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: catalog,
		Engine: &querytest.MockEngine{}, Logger: testLogger(),
	})

	wants := []struct {
		id          int
		state       api.FileContentState
		available   bool
		messageType string
	}{
		{id: 1, state: api.FileContentMetadataOnly, messageType: "email"},
		{id: 2, state: api.FileContentURLOnly, messageType: "imessage"},
		{id: 3, state: api.FileContentMissingBlob, messageType: "imessage"},
		{id: 4, state: api.FileContentLocal, available: true, messageType: "imessage"},
	}
	for _, want := range wants {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/"+string(rune('0'+want.id)), nil)
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var metadata api.FileMetadataResponse
		requirements.NoError(json.NewDecoder(response.Body).Decode(&metadata))
		assertions.Equal(want.state, metadata.ContentState)
		assertions.Equal(want.available, metadata.ContentAvailable)
		assertions.Equal(int64(10+want.id), metadata.MessageID)
		assertions.Equal(int64(20+want.id), metadata.ConversationID)
		assertions.Equal(want.messageType, metadata.MessageType)
	}
}

func TestFileContentUsesSelectedAttachmentMetadata(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		7: {ID: 7, MessageID: 11, ConversationID: 21, Filename: "selected.png", MimeType: "image/png", ContentHash: hash, StoragePath: "bb/blob"},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: catalog,
		Engine: &querytest.MockEngine{}, BlobStore: apitest.FixedFileBlobStore{Content: []byte("png")}, Logger: testLogger(),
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
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		7: {ID: 7, MessageID: 11, ConversationID: 21, Filename: "packed.png", MimeType: "image/png", ContentHash: hash},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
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
	var decoded api.FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(api.FileContentLocal, decoded.ContentState)
	assertions.True(decoded.ContentAvailable)
}

// TestPackedFileMissingAndUnreadable distinguishes absent content from an
// error opening content in the metadata response.
func TestPackedFileMissingAndUnreadable(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hash := strings.Repeat("ef", 32)
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		8: {ID: 8, MessageID: 12, ConversationID: 22, Filename: "gone.bin", ContentHash: hash},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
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
	var decoded api.FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(api.FileContentMissingBlob, decoded.ContentState)
	assertions.False(decoded.ContentAvailable)

	brokenStore := &apitest.CountingFileBlobStore{}
	srv = api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: catalog,
		BlobStore: brokenStore, Logger: testLogger(),
	})
	unreadable := httptest.NewRecorder()
	srv.Router().ServeHTTP(unreadable, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/files/8", nil))
	assertions.Equal(http.StatusInternalServerError, unreadable.Code)
	assertions.Equal(1, brokenStore.Calls)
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
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		9: {ID: 9, MessageID: 13, ConversationID: 23, Filename: "report.pdf", MimeType: "application/pdf",
			ContentHash: hash, StoragePath: "legacy/report.pdf"},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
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
	var decoded api.FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(api.FileContentLocal, decoded.ContentState)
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
	srv := api.NewServerWithOptions(api.ServerOptions{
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
	var decoded api.FileMetadataResponse
	requirements.NoError(json.NewDecoder(metadata.Body).Decode(&decoded))
	assertions.Equal(api.FileContentLocal, decoded.ContentState)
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
	var looseDecoded api.FileMetadataResponse
	requirements.NoError(json.NewDecoder(looseMetadata.Body).Decode(&looseDecoded))
	assertions.Equal(api.FileContentMetadataOnly, looseDecoded.ContentState,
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
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  testutil.NewTestStore(t), Engine: &querytest.MockEngine{}, Logger: testLogger(),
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
	catalog := &fileCatalogStore{catalogBackend: testutil.NewTestStore(t), Files: map[int64]store.FileMetadata{
		9: {ID: 9, MessageID: 9, ConversationID: 9},
	}}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  catalog, Engine: engine, Logger: testLogger(),
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", bytes.NewBufferString(`{"predicate":{}}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var result api.FileSearchHTTPResponse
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
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  testutil.NewTestStore(t), Engine: engine, Logger: testLogger(),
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
	var result api.FileGroupsHTTPResponse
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
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  testutil.NewTestStore(t), Engine: engine, Logger: testLogger(),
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
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  testutil.NewTestStore(t), Engine: engine, Logger: testLogger(),
	})
	requestBody := `{"predicate":{},"filename_query":"invoice","mime_families":["pdf"],"grouping":["source"],"limit":1}`
	firstRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/groups", bytes.NewBufferString(requestBody))
	firstRequest.Header.Set("Content-Type", "application/json")
	firstResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(firstResponse, firstRequest)
	requirements.Equal(http.StatusOK, firstResponse.Code, firstResponse.Body.String())
	var first api.FileGroupsHTTPResponse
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
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: f.Store, BlobStore: apitest.FixedFileBlobStore{Content: []byte("shared content")}, Logger: testLogger()})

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
	var decoded api.FileMetadataResponse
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
	srv := api.NewServerWithOptions(api.ServerOptions{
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
