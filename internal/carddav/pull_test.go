package carddav

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestParseSyncPageRecognizesEquivalentAbsoluteCollectionHref(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	collection := mustParseURL(t, "https://contacts.example/books/personal/")
	resolver, _ := newFixtureResolver(t, netip.MustParseAddr("203.0.113.9"))
	client, err := NewClient(ClientOptions{CredentialOrigin: collection, Resolver: resolver})
	require.NoError(err)
	service := NewService(nil, client)

	changed, removed, token, truncated, err := service.dav().parseSyncPage(t.Context(), collection, MultiStatus{
		SyncToken: "next-token",
		Responses: []MultiStatusResponse{{
			Href:      "https://CONTACTS.example:443/books/personal",
			PropStats: []PropStat{{StatusCode: http.StatusOK}},
		}},
	})

	require.NoError(err)
	assert.Empty(changed)
	assert.Empty(removed)
	assert.Equal("next-token", token)
	assert.False(truncated)
}

func TestPullBudgetChargesHTTPErrorBodies(t *testing.T) {
	t.Parallel()
	const errorBody = "remote error response body"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, err := w.Write([]byte(errorBody))
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	service, _, _ := newPullService(t, server, false)
	budget := &Budget{remaining: int64(len(errorBody) + 1)}

	_, err := service.dav().do(t.Context(), Request{Method: http.MethodGet, URL: server.URL + "/missing-one"}, budget)
	require.Error(t, err)
	_, err = service.dav().do(t.Context(), Request{Method: http.MethodGet, URL: server.URL + "/missing-two"}, budget)
	require.ErrorIs(t, err, ErrOperationLimit)
}

func TestPullBudgetChargesPartialBodiesOnResponseLimit(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	const responseBody = "abc"
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, err := w.Write([]byte(responseBody))
		assert.NoError(err)
	}))
	t.Cleanup(server.Close)
	service, _, _ := newPullService(t, server, false)
	service.dav().client.responseBytes = 2
	service.dav().client.operationBytes = 10
	budget := &Budget{remaining: 5}

	response, err := service.dav().do(t.Context(), Request{Method: http.MethodGet, URL: server.URL + "/oversized-one"}, budget)
	require.ErrorIs(err, ErrResponseLimit)
	require.NotNil(response)
	assert.Equal([]byte(responseBody), response.Body)
	assert.Equal(int64(2), budget.remaining)

	response, err = service.dav().do(t.Context(), Request{Method: http.MethodGet, URL: server.URL + "/oversized-two"}, budget)
	require.ErrorIs(err, ErrOperationLimit)
	assert.Nil(response)
	assert.Equal(int64(-1), budget.remaining)
	assert.Equal(2, requests)
}

func TestMultigetSplitsOversizedResponses(t *testing.T) {
	for _, tc := range []struct {
		name          string
		members       int
		resourceBytes int
		responseBytes int64
		budgetBytes   int64
		wantBatches   []int
		wantErr       error
	}{
		{"split", 17, 4 << 10, 64 << 10, 1 << 20, []int{17, 8, 9}, nil},
		{"recursive split", 4, 700, 1024, 1 << 20, []int{4, 2, 1, 1, 2, 1, 1}, nil},
		{"single resource", 1, 2048, 1024, 1 << 20, []int{1}, nil},
		{"shared budget", 2, 700, 1024, 1500, []int{2, 1}, ErrOperationLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:example@example.org\r\nDTSTART:20270314T130000Z\r\nDESCRIPTION:" + strings.Repeat("x", tc.resourceBytes-160) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			var batches []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Hrefs []string `xml:"href"`
				}
				if !assertions.NoError(xml.NewDecoder(r.Body).Decode(&request)) {
					return
				}
				batches = append(batches, len(request.Hrefs))
				var body strings.Builder
				for _, href := range request.Hrefs {
					body.WriteString(testutil.DAVPropResponse(href, `<D:getetag>"v1"</D:getetag><C:calendar-data><![CDATA[`+raw+`]]></C:calendar-data>`))
				}
				w.WriteHeader(http.StatusMultiStatus)
				_, _ = io.WriteString(w, testutil.DAVMultiStatus(body.String(), "urn:ietf:params:xml:ns:caldav"))
			}))
			t.Cleanup(server.Close)
			collection := mustParseURL(t, server.URL+"/calendar/")
			client, err := NewClient(ClientOptions{CredentialOrigin: collection, ResponseBytes: tc.responseBytes})
			requirements.NoError(err)
			client.allowPrivateOrigin = true
			remote := &davRemote{client: client, calendar: true}
			hrefs := make([]string, tc.members)
			for i := range hrefs {
				hrefs[i] = fmt.Sprintf("%s%d.ics", collection, i)
			}
			members, missing, err := remote.fetchMembers(t.Context(), davCollection{SupportsMultiget: true}, collection, hrefs, &Budget{remaining: tc.budgetBytes})
			if tc.wantErr != nil {
				requirements.ErrorIs(err, tc.wantErr)
			} else {
				requirements.NoError(err)
				assertions.Empty(missing)
				requirements.Len(members, tc.members)
				for i, member := range members {
					assertions.Equal(hrefs[i], member.Href)
					if int64(tc.resourceBytes) > tc.responseBytes {
						requirements.ErrorIs(member.Err, ErrResponseLimit)
						continue
					}
					assertions.Equal(raw, string(member.Body))
				}
			}
			assertions.Equal(tc.wantBatches, batches)
		})
	}
}

func TestPullBudgetChargesRedirectResponseBodies(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path == "/start" {
			w.Header().Set("Location", "/done")
			w.WriteHeader(http.StatusFound)
			_, err := w.Write([]byte("12"))
			assert.NoError(err)
			return
		}
		_, err := w.Write([]byte("345"))
		assert.NoError(err)
	}))
	t.Cleanup(server.Close)
	service, _, _ := newPullService(t, server, false)
	budget := &Budget{remaining: 4}

	response, err := service.dav().do(t.Context(), Request{Method: http.MethodGet, URL: server.URL + "/start"}, budget)
	require.ErrorIs(err, ErrOperationLimit)
	assert.Nil(response)
	assert.Equal(int64(-1), budget.remaining)
	assert.Equal(2, requests)
}

func TestIndividualMemberFetchTreatsGoneAsMissing(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGone)
	}))
	t.Cleanup(server.Close)
	service, _, book := newPullService(t, server, false)
	collection, err := url.Parse(book.CanonicalURL)
	require.NoError(err)
	href := book.CanonicalURL + "gone.vcf"

	resources, missing, err := service.dav().fetchMembersIndividually(
		t.Context(), collection, []string{href}, &Budget{remaining: defaultOperationBytes})
	require.NoError(err)
	assert.Empty(resources)
	assert.Equal([]string{href}, missing)
}

func TestSyncPageTreatsGoneMemberAsRemoved(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	server := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(server.Close)
	service, _, book := newPullService(t, server, false)
	collection, err := url.Parse(book.CanonicalURL)
	require.NoError(err)
	href := book.CanonicalURL + "gone.vcf"

	changed, removed, token, truncated, err := service.dav().parseSyncPage(t.Context(), collection, MultiStatus{
		SyncToken: "next-token",
		Responses: []MultiStatusResponse{{Href: href, StatusCode: http.StatusGone}},
	})
	require.NoError(err)
	assert.Empty(changed)
	assert.Equal([]string{href}, removed)
	assert.Equal("next-token", token)
	assert.False(truncated)
}

func TestSyncContinuesAfterOneBookFailsAndReconcilesPublications(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	var requestedPaths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestedPaths = append(requestedPaths, r.URL.Path)
		if strings.HasPrefix(r.URL.Path, "/books/broken/") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		writeDAVXML(t, w, syncResponse("", ""))
	}))
	t.Cleanup(server.Close)

	st := testutil.NewTestStore(t)
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/",
		HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: server.URL + "/books/broken/", DisplayName: "Broken", DiscoveryIndex: 0,
				CanCreate: &allowed, CanUpdate: &allowed, CanDelete: &allowed},
			{CanonicalURL: server.URL + "/books/healthy/", DisplayName: "Healthy", DiscoveryIndex: 1,
				CanCreate: &allowed, CanUpdate: &allowed, CanDelete: &allowed},
		},
	})
	require.NoError(err)
	require.Len(books, 2)
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), books[1].ID, store.CardDAVBookRoles{
		IsWriteTarget: true, IsSubscribed: true,
	}, nil))
	var personID int64
	require.NoError(st.DB().QueryRow(`INSERT INTO persons (vcard_uid) VALUES ('local-only') RETURNING id`).Scan(&personID))
	_, err = st.DB().Exec(st.Rebind(`INSERT INTO carddav_publications (person_id, desired) VALUES (?, FALSE)`), personID)
	require.NoError(err)

	origin := mustParseURL(t, server.URL)
	client, err := NewClient(ClientOptions{
		CredentialOrigin: origin, Username: "alice", Password: "secret", AllowInsecureCredentials: true,
	})
	require.NoError(err)
	client.allowPrivateOrigin = true
	service := NewService(st, client)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.Error(err)
	assert.Equal(1, result.Books)
	assert.Equal([]string{"/books/broken/", "/books/healthy/"}, requestedPaths)
	_, publicationErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(publicationErr, carddavrecord.ErrPublicationNotFound,
		"publication reconciliation must still run after an independent book failure")
	runs, listErr := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(listErr)
	require.Len(runs, 1)
	assert.Equal(carddavrepo.SyncRunPartial, runs[0].State)
	assert.Equal(int64(result.Books), runs[0].Books)
	assert.Equal("upstream_failed", runs[0].ErrorCode)
	assert.Equal("CardDAV server request failed.", runs[0].ErrorMessage)
}

func newPullService(t *testing.T, server *httptest.Server, supportsSync bool) (*Service, *store.Store, carddavrecord.AddressBook) {
	t.Helper()
	st := testutil.NewTestStore(t)
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: server.URL + "/books/personal/", DisplayName: "Personal", SupportsSyncCollection: supportsSync, SupportsMultiget: true, CanCreate: &allowed}},
	})
	require.NoError(t, err)
	origin := mustParseURL(t, server.URL)
	client, err := NewClient(ClientOptions{
		CredentialOrigin: origin, Username: "alice", Password: "secret",
		AllowInsecureCredentials: true,
	})
	require.NoError(t, err)
	client.allowPrivateOrigin = true
	return NewService(st, client), st, books[0]
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	return parsed
}

func readRequestBody(t *testing.T, r *http.Request) string {
	t.Helper()
	body, err := io.ReadAll(r.Body)
	require.NoError(t, err)
	return string(body)
}

func requestedHrefs(body string) []string {
	decoder := xml.NewDecoder(strings.NewReader(body))
	var hrefs []string
	for {
		token, err := decoder.Token()
		if err != nil {
			break
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Space != davNamespace || start.Name.Local != "href" {
			continue
		}
		var href string
		if decoder.DecodeElement(&href, &start) == nil {
			hrefs = append(hrefs, href)
		}
	}
	return hrefs
}

func syncRequestToken(body string) string {
	decoder := xml.NewDecoder(strings.NewReader(body))
	for {
		token, err := decoder.Token()
		if err != nil {
			return ""
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Space != davNamespace || start.Name.Local != "sync-token" {
			continue
		}
		var value string
		_ = decoder.DecodeElement(&value, &start)
		return value
	}
}

func syncResponse(events, token string) string {
	return testutil.DAVMultiStatus(events+`<D:sync-token>`+token+`</D:sync-token>`, cardDAVNamespace)
}

func changedResponse(href, etag string) string {
	return testutil.DAVPropResponse(href, `<D:getetag>`+etag+`</D:getetag>`)
}

func cardResponse(href, etag, uid string) string {
	return testutil.DAVPropResponse(href, `<D:getetag>`+etag+`</D:getetag><C:address-data>BEGIN:VCARD&#13;
VERSION:4.0&#13;
UID:`+uid+`&#13;
FN:`+uid+`&#13;
EMAIL:`+uid+`@example.test&#13;
END:VCARD&#13;
</C:address-data>`)
}

func writeDAVXML(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusMultiStatus)
	_, err := w.Write([]byte(body))
	require.NoError(t, err)
}

func TestSyncRecordsOneSucceededManualRunWithExactCounters(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		if strings.Contains(body, "sync-collection") {
			writeDAVXML(t, w, syncResponse(
				changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`), "token-1",
			))
			return
		}
		writeDAVXML(t, w, syncResponse(
			cardResponse("/books/personal/alice.vcf", `&quot;one&quot;`, "alice"), "",
		))
	}))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Created: 1, BindingConflicts: new(0)}, result)

	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assert.Equal(carddavrepo.SyncTriggerManual, runs[0].Trigger)
	assert.True(runs[0].Full)
	assert.Equal(carddavrepo.SyncRunSucceeded, runs[0].State)
	assert.NotNil(runs[0].FinishedAt)
	assert.Equal(int64(result.Books), runs[0].Books)
	assert.Equal(int64(result.Created), runs[0].Created)
	assert.Equal(int64(result.Updated), runs[0].Updated)
	assert.Equal(int64(result.Removed), runs[0].Removed)
}

func TestSyncRecordsExplicitScheduledTrigger(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeDAVXML(t, w, syncResponse("", "token-1"))
	}))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)

	_, err := service.Sync(t.Context(), SyncOptions{Trigger: carddavrepo.SyncTriggerScheduled})
	require.NoError(err)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assert.Equal(t, carddavrepo.SyncTriggerScheduled, runs[0].Trigger)
}

func TestSyncCancellationFinishesRunWithUncancelledCleanupContext(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(requestStarted)
		<-releaseRequest
	}))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)
	ctx, cancel := context.WithCancel(t.Context())
	type outcome struct {
		result SyncResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := service.Sync(ctx, SyncOptions{})
		done <- outcome{result, err}
	}()
	<-requestStarted
	cancel()

	completed := <-done
	close(releaseRequest)
	require.ErrorIs(completed.err, context.Canceled)
	assert.Nil(completed.result.BindingConflicts)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assert.Equal(carddavrepo.SyncRunCancelled, runs[0].State)
	assert.Equal("cancelled", runs[0].ErrorCode)
	assert.NotNil(runs[0].FinishedAt)
}

func TestSyncActiveClaimPreventsNetworkAndSecondRun(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)
	_, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)

	_, err = service.Sync(t.Context(), SyncOptions{})
	require.ErrorIs(err, carddavrepo.ErrSyncActive)
	assert.Zero(requests)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Len(runs, 1)
}

func TestSyncTotalFailureRecordsSafeFailedTerminalState(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)

	result, err := service.Sync(t.Context(), SyncOptions{})
	require.Error(err)
	assert.Equal(SyncResult{BindingConflicts: new(0)}, result)
	assert.Equal("CardDAV server request failed.", err.Error())
	runs, listErr := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(listErr)
	require.Len(runs, 1)
	assert.Equal(carddavrepo.SyncRunFailed, runs[0].State)
	assert.Equal("upstream_failed", runs[0].ErrorCode)
	assert.Equal("CardDAV server request failed.", runs[0].ErrorMessage)
}

func TestSyncFailureProjectionRejectsPrivateMaterial(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	privateErr := errors.New("Authorization: Bearer synthetic-secret BEGIN:VCARD https://private.invalid/dav")
	finish := cardDAVSyncRunFinish(SyncResult{}, privateErr)
	returned := publicCardDAVSyncError(privateErr)
	assert.Equal("sync_failed", finish.ErrorCode)
	assert.Equal("CardDAV sync failed.", finish.ErrorMessage)
	require.Error(t, returned)
	assert.Equal("CardDAV sync failed.", returned.Error())
	for _, private := range []string{"synthetic-secret", "BEGIN:VCARD", "private.invalid"} {
		assert.NotContains(finish.ErrorMessage, private)
		assert.NotContains(returned.Error(), private)
	}
	assert.ErrorIs(returned, privateErr, "safe projection must preserve machine-readable cause semantics")
}

func TestSyncJoinsExecutionAndFinishFailuresWithoutReplay(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)
	var err error
	if st.IsPostgreSQL() {
		_, err = st.DB().Exec(`CREATE FUNCTION fail_carddav_run_finish_fn() RETURNS trigger AS $$
			BEGIN
				IF OLD.state = 'running' THEN
					RAISE EXCEPTION 'injected finish failure';
				END IF;
				RETURN NEW;
			END $$ LANGUAGE plpgsql`)
		require.NoError(err)
		_, err = st.DB().Exec(`CREATE TRIGGER fail_carddav_run_finish
			BEFORE UPDATE OF state ON carddav_sync_runs
			FOR EACH ROW EXECUTE FUNCTION fail_carddav_run_finish_fn()`)
	} else {
		_, err = st.DB().Exec(`CREATE TRIGGER fail_carddav_run_finish
			BEFORE UPDATE OF state ON carddav_sync_runs
			WHEN OLD.state = 'running'
			BEGIN SELECT RAISE(ABORT, 'injected finish failure'); END`)
	}
	require.NoError(err)

	result, err := service.Sync(t.Context(), SyncOptions{})
	require.Error(err)
	assert.Equal(SyncResult{BindingConflicts: new(0)}, result)
	var statusErr *StatusError
	require.ErrorAs(err, &statusErr, "execution error must remain inspectable")
	require.ErrorContains(err, "injected finish failure")
	assert.Equal(1, requests, "finish failure must not replay network work")
}

func TestSyncEmptyTokenReturnsMembersAndAdvancesToken(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		requests = append(requests, body)
		if strings.Contains(body, "sync-collection") {
			assert.Empty(syncRequestToken(body))
			writeDAVXML(t, w, syncResponse(changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`), "token-1"))
			return
		}
		writeDAVXML(t, w, syncResponse(cardResponse("/books/personal/alice.vcf", `&quot;one&quot;`, "alice"), ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(1, result.Created)
	assert.Len(requests, 2)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
	require.NoError(err)
	assert.Equal(`"one"`, resource.RemoteETag)
}

// One contact that cannot be used must not stop the rest of the address book,
// and must not look deleted.
func TestSyncKeepsGoingPastAnUnusableContact(t *testing.T) {
	t.Parallel()
	const (
		badHref  = "/books/personal/alice.vcf"
		goodHref = "/books/personal/bob.vcf"
	)
	card := func(uid, lines string) string {
		return "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\n" + lines + "\r\nEND:VCARD\r\n"
	}
	for _, tc := range []struct {
		name, lines string
		// applied is whether the rest of the changed card is still used.
		applied bool
	}{
		{"malformed line", "FN:Alice New\r\nno colon here", false},
		{"undecodable kind", "FN:Alice New\r\nKIND;CHARSET=X-UNKNOWN:individual", false},
		{"NUL in a phone number", "FN:Alice New\r\nTEL;ENCODING=QUOTED-PRINTABLE:+1555=00", true},
		{"NUL in an email address", "FN:Alice New\r\nEMAIL;ENCODING=QUOTED-PRINTABLE:alice=00", true},
		{"line break in a name parameter", "FN;SORT-AS=\"a^nb\":Alice New", true},
		{"control character", "FN:Alice New\r\nNOTE:page\fbreak", true},
		{"control character reference", "FN:Alice New\r\nNOTE:page&#12;break", true},
		{"punctuation-only tel URI", "FN:Alice New\r\nTEL;VALUE=uri:tel:---", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert, require := assert.New(t), require.New(t)
			round := 1
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				etag := fmt.Sprintf(`"%d"`, round)
				if strings.Contains(readRequestBody(t, r), "sync-collection") {
					writeDAVXML(t, w, syncResponse(changedResponse(badHref, etag)+changedResponse(goodHref, etag), fmt.Sprintf("token-%d", round)))
					return
				}
				alice, bob := card("alice", "FN:Alice"), card("bob", "FN:Bob")
				if round > 1 {
					alice, bob = card("alice", tc.lines), card("bob", "FN:Bob New")
				}
				writeDAVXML(t, w, syncResponse(cardResponseRaw(badHref, etag, alice)+cardResponseRaw(goodHref, etag, bob), ""))
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, true)
			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			name := func(href string) string {
				resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+href)
				require.NoError(err)
				require.NotNil(resource.PersonID)
				names, err := st.ListPersonNamesContext(t.Context(), *resource.PersonID, true)
				require.NoError(err)
				require.Len(names, 1)
				return names[0].OriginalValue
			}
			require.Equal("Alice", name(badHref))

			round = 2
			result, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			assert.Zero(result.Removed)
			assert.Equal("Bob New", name(goodHref))
			want := "Alice"
			if tc.applied {
				want = "Alice New"
			}
			assert.Equal(want, name(badHref))
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), book.AccountID)
			require.NoError(err)
			assert.Equal("token-2", books[0].SyncToken)
		})
	}
}

func TestSyncSkipsGroupCards(t *testing.T) {
	t.Parallel()
	const (
		apple    = "/books/personal/team.vcf"
		standard = "/books/personal/family.vcf"
		legacy   = "/books/personal/legacy.vcf"
		person   = "/books/personal/alice.vcf"
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "REPORT", r.Method)
		body := readRequestBody(t, r)
		if strings.Contains(body, "sync-collection") {
			events := changedResponse(apple, `"1"`) + changedResponse(standard, `"2"`) + changedResponse(legacy, `"4"`)
			if syncRequestToken(body) == "" {
				events += changedResponse(person, `"3"`)
				writeDAVXML(t, w, syncResponse(events, "initial"))
				return
			}
			assert.Equal(t, "initial", syncRequestToken(body))
			writeDAVXML(t, w, syncResponse(events, "incremental"))
			return
		}
		cards := cardResponseRaw(apple, `"1"`, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:team\r\nFN:Team\r\n"+
			"X-ADDRESSBOOKSERVER-KIND:group\r\nX-ADDRESSBOOKSERVER-MEMBER:urn:uuid:alice\r\nEND:VCARD\r\n") +
			cardResponseRaw(standard, `"2"`, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:family\r\nFN:Family\r\n"+
				"kind:GrOuP\r\nMEMBER:urn:uuid:alice\r\nEMAIL:alice@example.test\r\nEND:VCARD\r\n") +
			cardResponseRaw(legacy, `"4"`, "BEGIN:VCARD\r\nVERSION:2.1\r\nUID:legacy\r\nFN:Legacy\r\n"+
				"X-ADDRESSBOOKSERVER-KIND;ENCODING=QUOTED-PRINTABLE:=67roup\r\nEND:VCARD\r\n")
		if strings.Contains(body, person) {
			cards += cardResponseRaw(person, `"3"`, "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:alice\r\nFN:Alice\r\n"+
				"KIND:individual\r\nEMAIL:alice@example.test\r\nEND:VCARD\r\n")
		}
		writeDAVXML(t, w, syncResponse(cards, ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)
	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(t, err)
	assert.Equal(t, 1, result.Created)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), book.AccountID)
	require.NoError(t, err)
	require.Len(t, books, 1)
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), book.AccountID)
	require.NoError(t, err)
	seed := integrationRemoteResource(server.URL+apple, "team", `"old"`)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision, NextSyncToken: "initial", Upserts: []carddavrecord.RemoteResource{seed},
	})
	require.NoError(t, err)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, seed.Href)
	require.NoError(t, err)
	result, err = service.Sync(t.Context(), SyncOptions{})
	require.NoError(t, err)
	assert.Zero(t, result.Created+result.Updated)
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), book.AccountID)
	require.NoError(t, err)
	require.Len(t, books, 1)
	assert.Equal(t, "incremental", books[0].SyncToken)
	for _, href := range []string{apple, standard, legacy} {
		_, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+href)
		require.ErrorIs(t, err, carddavrecord.ErrResourceNotFound)
	}
	contact, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+person)
	require.NoError(t, err)
	assert.NotNil(t, contact.PersonID)
}

func TestPublishDoesNotAdoptGroupAtCreateHref(t *testing.T) {
	t.Parallel()
	const group = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			assert.Equal(t, "*", r.Header.Get("If-None-Match"))
			assert.Empty(t, r.Header.Get("If-Match"))
			w.WriteHeader(http.StatusPreconditionFailed)
		case http.MethodGet:
			w.Header().Set("ETag", `"group"`)
			_, _ = io.WriteString(w, group)
		default:
			assert.Fail(t, "unexpected method", "%s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	var personID int64
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
		VALUES (?, ?) RETURNING id`), "person", "Alice Example").Scan(&personID)
	require.NoError(t, err)
	require.ErrorIs(t, service.PublishPerson(t.Context(), personID), ErrGroupCard)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.ErrorIs(t, err, carddavrecord.ErrResourceNotFound)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(t, err, carddavrecord.ErrPublicationNotFound)
	require.NoError(t, service.UnpublishPerson(t.Context(), personID))
}

func TestSyncRecoversPendingGroupBeforeImport(t *testing.T) {
	for _, rollbackFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollbackFails=%t", rollbackFails), func(t *testing.T) {
			const group = "BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n"
			const contact = "/books/personal/bob.vcf"
			ready := false
			puts, reports := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodPut:
					puts++
					w.WriteHeader(http.StatusPreconditionFailed)
				case http.MethodGet:
					if !ready {
						w.WriteHeader(http.StatusGatewayTimeout)
						return
					}
					w.Header().Set("ETag", `"group"`)
					_, _ = io.WriteString(w, group)
				case "REPORT":
					reports++
					body := readRequestBody(t, r)
					if strings.Contains(body, "sync-collection") {
						writeDAVXML(t, w, syncResponse(changedResponse(contact, `"contact"`), "token"))
					} else {
						writeDAVXML(t, w, syncResponse(cardResponse(contact, `"contact"`, "bob"), ""))
					}
				default:
					assert.Fail(t, "unexpected method", "%s", r.Method)
				}
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, true)
			var personID int64
			err := st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name) VALUES (?, ?) RETURNING id`), "person", "Alice").Scan(&personID)
			require.NoError(t, err)
			require.Error(t, service.PublishPerson(t.Context(), personID))
			pending, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(t, err)
			require.Equal(t, carddavrecord.MutationCreate, pending.PendingOperation)
			if rollbackFails {
				query := `CREATE TRIGGER reject_group_rollback BEFORE DELETE ON carddav_publications BEGIN SELECT RAISE(FAIL, 'rollback rejected'); END`
				if st.IsPostgreSQL() {
					_, err = st.DB().ExecContext(t.Context(), `CREATE FUNCTION reject_group_rollback() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'rollback rejected'; END $$`)
					require.NoError(t, err)
					query = `CREATE TRIGGER reject_group_rollback BEFORE DELETE ON carddav_publications FOR EACH ROW EXECUTE FUNCTION reject_group_rollback()`
				}
				_, err = st.DB().ExecContext(t.Context(), query)
				require.NoError(t, err)
			}
			ready = true
			result, err := service.Sync(t.Context(), SyncOptions{})
			if rollbackFails {
				var syncErr *cardDAVSyncError
				require.ErrorAs(t, err, &syncErr)
				require.ErrorContains(t, syncErr.Unwrap(), "rollback rejected")
				assert.Zero(t, reports)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, result.Created)
				resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+contact)
				require.NoError(t, err)
				assert.NotNil(t, resource.PersonID)
				_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
				require.ErrorIs(t, err, carddavrecord.ErrPublicationNotFound)
			}
			assert.Equal(t, 1, puts)
		})
	}
}

func TestSyncMultigetUsesBatchesOfOneHundred(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var mu sync.Mutex
	var batchSizes []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		if strings.Contains(body, "sync-collection") {
			assert.Equal("token-before", syncRequestToken(body))
			var events strings.Builder
			for index := range 205 {
				events.WriteString(changedResponse(fmt.Sprintf("/books/personal/%03d.vcf", index), `&quot;e&quot;`))
			}
			writeDAVXML(t, w, syncResponse(events.String(), "token-205"))
			return
		}
		hrefs := requestedHrefs(body)
		count := len(hrefs)
		mu.Lock()
		batchSizes = append(batchSizes, count)
		mu.Unlock()
		var cards strings.Builder
		for _, href := range hrefs {
			uid := strings.TrimSuffix(path.Base(href), ".vcf")
			cards.WriteString(cardResponse(href, `&quot;e&quot;`, uid))
		}
		writeDAVXML(t, w, syncResponse(cards.String(), ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET sync_token = ? WHERE id = ?`), "token-before", book.ID)
	require.NoError(err)

	result, err := service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(205, result.Created)
	assert.Equal([]int{100, 100, 5}, batchSizes)
}

func TestMultigetMatchesEquivalentAbsoluteHref(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var responseHref string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/books/personal/", r.URL.Path)
		writeDAVXML(t, w, syncResponse(cardResponse(responseHref, `&quot;one&quot;`, "alice"), ""))
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	require.NoError(err)
	origin := mustParseURL(t, "http://contacts.example:"+serverURL.Port())
	responseHref = "http://CONTACTS.example:" + serverURL.Port() + "/books/personal/alice.vcf"
	resolver, _ := newFixtureResolver(t, netip.MustParseAddr("127.0.0.1"))
	client, err := NewClient(ClientOptions{CredentialOrigin: origin, Resolver: resolver})
	require.NoError(err)
	client.allowPrivateOrigin = true
	service := NewService(testutil.NewTestStore(t), client)
	collection := mustParseURL(t, origin.String()+"/books/personal/")
	requestedHref := origin.String() + "/books/personal/alice.vcf"

	resources, missing, err := service.dav().fetchMultiget(t.Context(), collection,
		[]string{requestedHref}, &Budget{remaining: defaultOperationBytes})

	require.NoError(err)
	assert.Empty(missing)
	require.Len(resources, 1)
	assert.Equal(requestedHref, resources[0].Href)
}

func TestMultigetCanonicalizesEquivalentMissingHref(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var responseHref string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/books/personal/", r.URL.Path)
		missing := `<D:response><D:href>` + responseHref +
			`</D:href><D:status>HTTP/1.1 404 Not Found</D:status></D:response>`
		writeDAVXML(t, w, syncResponse(missing, ""))
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	require.NoError(err)
	origin := mustParseURL(t, "http://contacts.example:"+serverURL.Port())
	responseHref = "http://CONTACTS.example:" + serverURL.Port() + "/books/personal/alice.vcf"
	resolver, _ := newFixtureResolver(t, netip.MustParseAddr("127.0.0.1"))
	client, err := NewClient(ClientOptions{CredentialOrigin: origin, Resolver: resolver})
	require.NoError(err)
	client.allowPrivateOrigin = true
	service := NewService(testutil.NewTestStore(t), client)
	collection := mustParseURL(t, origin.String()+"/books/personal/")
	requestedHref := origin.String() + "/books/personal/alice.vcf"

	resources, missing, err := service.dav().fetchMultiget(t.Context(), collection,
		[]string{requestedHref}, &Budget{remaining: defaultOperationBytes})

	require.NoError(err)
	assert.Empty(resources)
	assert.Equal([]string{requestedHref}, missing)
}

func TestSyncContinuesTruncated507PageWithNextToken(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	syncRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		if strings.Contains(body, "sync-collection") {
			if !assert.Equal("0", r.Header.Get("Depth")) {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			syncRequests++
			if syncRequests == 1 {
				events := changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`) +
					`<D:response><D:href>/books/personal/</D:href><D:status>HTTP/1.1 507 Insufficient Storage</D:status></D:response>`
				writeDAVXML(t, w, syncResponse(events, "page-2"))
				return
			}
			assert.Equal("page-2", syncRequestToken(body))
			writeDAVXML(t, w, syncResponse(changedResponse("/books/personal/bob.vcf", `&quot;two&quot;`), "final"))
			return
		}
		var cards strings.Builder
		for _, href := range requestedHrefs(body) {
			cards.WriteString(cardResponse(href, `&quot;card&quot;`, strings.TrimSuffix(path.Base(href), ".vcf")))
		}
		writeDAVXML(t, w, syncResponse(cards.String(), ""))
	}))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, true)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(2, result.Created)
	assert.Equal(2, syncRequests)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	assert.Equal("final", books[0].SyncToken)
}

func TestInitialSyncSendsEmptyTokenAndFallsBackToIndividualGET(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	reports, gets := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "REPORT":
			reports++
			body := readRequestBody(t, r)
			if strings.Contains(body, "addressbook-multiget") {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			assert.Contains(body, "sync-token")
			assert.Empty(syncRequestToken(body))
			writeDAVXML(t, w, syncResponse(
				changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`), "next",
			))
		case http.MethodGet:
			gets++
			w.Header().Set("ETag", `"one"`)
			_, err := w.Write(conflictCard("alice", "Alice"))
			assert.NoError(err)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET supports_multiget = FALSE WHERE id = ?`),
		book.ID)
	require.NoError(err)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(1, result.Created)
	assert.Equal(1, reports)
	assert.Equal(1, gets)
}

func TestSyncFallsBackWhenAdvertisedMultigetIsUnsupported(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			reports, gets := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "REPORT":
					reports++
					body := readRequestBody(t, r)
					if strings.Contains(body, "addressbook-multiget") {
						w.WriteHeader(status)
						return
					}
					writeDAVXML(t, w, syncResponse(
						changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`), "next",
					))
				case http.MethodGet:
					gets++
					w.Header().Set("ETag", `"one"`)
					_, err := w.Write(conflictCard("alice", "Alice"))
					assert.NoError(err)
				default:
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)
			service, _, _ := newPullService(t, server, true)

			result, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)
			assert.Equal(1, result.Created)
			assert.Equal(2, reports)
			assert.Equal(1, gets)
		})
	}
}

func TestSyncMultigetSendsAbsolutePathsNotAbsoluteURIs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		if strings.Contains(body, "sync-collection") {
			writeDAVXML(t, w, syncResponse(
				changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`)+
					changedResponse("/books/personal/bob.vcf", `&quot;two&quot;`), "next",
			))
			return
		}
		// Apple's CardDAV answers an addressbook-multiget whose DAV:href values
		// carry a scheme and host with HTTP 400.
		var cards strings.Builder
		for _, href := range requestedHrefs(body) {
			assert.NotContains(href, "://")
			if !strings.HasPrefix(href, "/") {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cards.WriteString(cardResponse(href, `&quot;card&quot;`, strings.TrimSuffix(path.Base(href), ".vcf")))
		}
		writeDAVXML(t, w, syncResponse(cards.String(), ""))
	}))
	t.Cleanup(server.Close)
	service, _, _ := newPullService(t, server, true)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(2, result.Created)
}

func TestSyncContinuesTruncated507PageAcrossEquivalentCollectionURLs(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	syncRequests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		if strings.Contains(body, "sync-collection") {
			syncRequests++
			if syncRequests == 1 {
				events := changedResponse("/books/personal/alice.vcf", `&quot;one&quot;`) +
					`<D:response><D:href>/books/personal/</D:href><D:status>HTTP/1.1 507 Insufficient Storage</D:status></D:response>`
				writeDAVXML(t, w, syncResponse(events, "page-2"))
				return
			}
			assert.Equal("page-2", syncRequestToken(body))
			writeDAVXML(t, w, syncResponse(changedResponse("/books/personal/bob.vcf", `&quot;two&quot;`), "final"))
			return
		}
		var cards strings.Builder
		for _, href := range requestedHrefs(body) {
			cards.WriteString(cardResponse(href, `&quot;card&quot;`, strings.TrimSuffix(path.Base(href), ".vcf")))
		}
		writeDAVXML(t, w, syncResponse(cards.String(), ""))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books
		SET canonical_url = ? WHERE id = ?`), server.URL+"/books/personal", book.ID)
	require.NoError(err)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(2, result.Created)
	assert.Equal(2, syncRequests)
}

func TestSyncRejectsContinuationTokenCycle(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		events := `<D:response><D:href>/books/personal/</D:href><D:status>HTTP/1.1 507 Insufficient Storage</D:status></D:response>`
		writeDAVXML(t, w, syncResponse(events, "cycle"))
	}))
	t.Cleanup(server.Close)
	service, _, _ := newPullService(t, server, true)

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.ErrorIs(t, err, ErrSyncTokenCycle)
}

func TestSyncReconcilesInvalidSyncTokenOnce(t *testing.T) {
	t.Parallel()
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, err := w.Write([]byte(`<D:error xmlns:D="DAV:"><D:valid-sync-token/></D:error>`))
			assert.NoError(t, err)
			return
		}
		assert.Empty(t, syncRequestToken(body))
		writeDAVXML(t, w, syncResponse("", "fresh-token"))
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET sync_token = ? WHERE id = ?`), "stale-token", book.ID)
	require.NoError(t, err)

	_, err = service.Sync(t.Context(), SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 2, requests)
}

func TestManualFullSyncMarksSnapshotAsCompleteReconciliation(t *testing.T) {
	t.Parallel()
	for _, supportsSync := range []bool{false, true} {
		t.Run(fmt.Sprintf("sync-collection=%t", supportsSync), func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeDAVXML(t, w, syncResponse("", "fresh-token"))
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, supportsSync)
			account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(err)
			require.NotNil(account)

			plan, err := service.fetchBookPlan(t.Context(), *account, book, SyncOptions{Full: true},
				&Budget{remaining: defaultOperationBytes}, &bookSyncState{})
			require.NoError(err)
			assert.True(plan.CompletesFullReconcile)
		})
	}
}

func TestSyncDowngradesUnsupportedSyncCollectionToSnapshot(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := readRequestBody(t, r)
				requests++
				if strings.Contains(body, "sync-collection") {
					w.WriteHeader(status)
					return
				}
				writeDAVXML(t, w, syncResponse(cardResponse("/books/personal/alice.vcf", `&quot;one&quot;`, "alice"), ""))
			}))
			t.Cleanup(server.Close)
			service, _, _ := newPullService(t, server, true)

			result, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(t, err)
			assert.Equal(t, 1, result.Created)
			assert.Equal(t, 2, requests)
		})
	}
}

func TestParseRemoteResourceRetainsPhoneEndpoint(t *testing.T) {
	t.Parallel()
	body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:schemes\r\nFN:Schemes\r\n" +
		"EMAIL:MAILTO:Alice@Example.test\r\nTEL:TeL:+1-202-555-0100\r\nEND:VCARD\r\n")

	resource, err := parseRemoteResource("https://contacts.example/schemes.vcf", `"one"`, body)
	require.NoError(t, err)
	assert.Equal(t, []string{"Alice@Example.test"}, resource.Emails)
	assert.Equal(t, []string{"TeL:+1-202-555-0100"}, resource.Phones)
}

func TestParseRemoteResourceDecodesTextContactValues(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	body := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:escaped\r\n" +
		`FN:Doe\, Jane` + "\r\n" +
		`EMAIL:local\,tag@example.test` + "\r\n" +
		`TEL:+1\,202` + "\r\nEND:VCARD\r\n")

	resource, err := parseRemoteResource("https://contacts.example/escaped.vcf", `"one"`, body)
	require.NoError(t, err)
	assert.Equal("Doe, Jane", resource.DisplayName)
	assert.Equal([]string{"local,tag@example.test"}, resource.Emails)
	assert.Equal([]string{"+1,202"}, resource.Phones)
}

func TestParseRemoteResourceDecodesLegacyTransferEncoding(t *testing.T) {
	t.Parallel()
	body := []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:legacy\r\nFN:Legacy\r\n" +
		"EMAIL;ENCODING=QUOTED-PRINTABLE:alex=40example.test\r\n" +
		"TEL;ENCODING=QUOTED-PRINTABLE:+1=20202=20555=200100\r\nEND:VCARD\r\n")

	resource, err := parseRemoteResource("https://contacts.example/legacy.vcf", `"one"`, body)
	require.NoError(t, err)
	assert.Equal(t, []string{"alex@example.test"}, resource.Emails)
	assert.Equal(t, []string{"+1 202 555 0100"}, resource.Phones)
}

func TestSyncDecodesLegacyFullName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, property, want string
	}{
		{"quoted-printable", "FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:=D0=90=D0=BD=D0=BD=D0=B0", "Анна"},
		{"declared charset", "FN;CHARSET=ISO-8859-1;ENCODING=QUOTED-PRINTABLE:Jos=E9", "José"},
		{"escaped text", `FN;ENCODING=QUOTED-PRINTABLE:Doe\, Jos=C3=A9`, "Doe, José"},
		{"unknown charset", "FN;CHARSET=X-UNKNOWN:Alex Example", "Alex Example"},
		{"invalid UTF-8", "FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:Alex=FF", "Alex=FF"},
		{"encoded NUL", "FN;ENCODING=QUOTED-PRINTABLE:Alex=00", "Alex=00"},
		{"encoded NUL in a URI value", "FN;VALUE=uri;ENCODING=QUOTED-PRINTABLE:Alex=00", "Alex=00"},
		{"encoded backslash", "FN;ENCODING=QUOTED-PRINTABLE:DOMAIN=5Cnick", `DOMAIN\nick`},
		{"plain backslash", `FN:DOMAIN\nick`, `DOMAIN\nick`},
		{"undecodable backslash", `FN;CHARSET=X-UNKNOWN:DOMAIN\nick`, `DOMAIN\nick`},
		{"encoded blank before a name", "FN;ENCODING=QUOTED-PRINTABLE:=20\r\nFN:Alex Example", "Alex Example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			const href = "/books/personal/legacy.vcf"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(readRequestBody(t, r), "sync-collection") {
					writeDAVXML(t, w, syncResponse(changedResponse(href, `"1"`), "initial"))
					return
				}
				writeDAVXML(t, w, syncResponse(cardResponseRaw(href, `"1"`,
					"BEGIN:VCARD\r\nVERSION:2.1\r\nUID:legacy\r\n"+tc.property+"\r\nEND:VCARD\r\n"), ""))
			}))
			t.Cleanup(server.Close)
			service, st, book := newPullService(t, server, true)

			_, err := service.Sync(t.Context(), SyncOptions{Full: true})
			require.NoError(err)

			resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+href)
			require.NoError(err)
			require.NotNil(resource.PersonID)
			person, err := st.GetPersonContext(t.Context(), *resource.PersonID)
			require.NoError(err)
			require.NotNil(person.DisplayName)
			assert.Equal(tc.want, *person.DisplayName)
			names, err := st.ListPersonNamesContext(t.Context(), *resource.PersonID, true)
			require.NoError(err)
			require.Len(names, 1)
			require.NotNil(names[0].Formatted)
			assert.Equal(tc.want, *names[0].Formatted)
		})
	}
}

// googleLikeState drives a fake with Google's observed CardDAV behavior:
// sync-collection rejects an empty token with a JSON 400, addressbook-query
// answers with an empty multistatus even when the book has members, and
// PROPFIND plus addressbook-multiget work normally.
type googleLikeState struct {
	mu       sync.Mutex
	requests []string
	token    string
	listing  []string          // member hrefs returned by PROPFIND Depth 1
	uids     map[string]string // href -> UID served by multiget
	etags    map[string]string // href -> escaped ETag
	changes  string            // sync-collection events for a non-empty token

	omitCollection bool            // Depth 1 listing leaves out the collection's own response
	untagged       map[string]bool // members listed with a 404 getetag and no resourcetype
}

func multiStatusBody(responses string) string {
	return testutil.DAVMultiStatus(responses, cardDAVNamespace)
}

// untaggedResponse is a member whose getetag is absent and whose resourcetype
// says nothing, which a listing must treat as a fault rather than skip.
func untaggedResponse(href string) string {
	return `<D:response><D:href>` + href + `</D:href><D:propstat><D:prop><D:getetag/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`
}

// collectionResponse is what a collection looks like in a Depth 1 listing:
// a resourcetype naming DAV:collection and no entity tag.
func collectionResponse(href string) string {
	return `<D:response><D:href>` + href + `</D:href>` +
		`<D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>` +
		`<D:propstat><D:prop><D:getetag/></D:prop><D:status>HTTP/1.1 404 Not Found</D:status></D:propstat></D:response>`
}

func newGoogleLikeHandler(t *testing.T, state *googleLikeState) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		state.mu.Lock()
		defer state.mu.Unlock()
		switch {
		case r.Method == "PROPFIND" && r.Header.Get("Depth") == "0":
			state.requests = append(state.requests, "PROPFIND 0")
			writeDAVXML(t, w, multiStatusBody(`<D:response><D:href>/books/personal/</D:href><D:propstat><D:prop><D:sync-token>`+
				state.token+`</D:sync-token></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`))
		case r.Method == "PROPFIND":
			state.requests = append(state.requests, "PROPFIND "+r.Header.Get("Depth"))
			var responses strings.Builder
			if !state.omitCollection {
				responses.WriteString(collectionResponse("/books/personal/"))
			}
			for _, href := range state.listing {
				switch {
				case strings.HasSuffix(href, "/"):
					responses.WriteString(collectionResponse(href))
				case state.untagged[href]:
					responses.WriteString(untaggedResponse(href))
				default:
					responses.WriteString(changedResponse(href, state.etags[href]))
				}
			}
			writeDAVXML(t, w, multiStatusBody(responses.String()))
		case r.Method == "REPORT" && strings.Contains(body, "sync-collection"):
			token := syncRequestToken(body)
			state.requests = append(state.requests, "REPORT sync-collection "+token)
			if token == "" {
				w.Header().Set("Content-Type", "application/json; charset=UTF-8")
				w.WriteHeader(http.StatusBadRequest)
				_, err := w.Write([]byte(`{"error": {"code": 400, "message": "Request contains an invalid argument.", "status": "INVALID_ARGUMENT"}}`))
				assert.NoError(t, err)
				return
			}
			writeDAVXML(t, w, syncResponse(state.changes, state.token))
		case r.Method == "REPORT" && strings.Contains(body, "addressbook-query"):
			state.requests = append(state.requests, "REPORT addressbook-query")
			writeDAVXML(t, w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"/>`)
		case r.Method == "REPORT" && strings.Contains(body, "addressbook-multiget"):
			hrefs := requestedHrefs(body)
			state.requests = append(state.requests, "REPORT addressbook-multiget "+strings.Join(hrefs, ","))
			var responses strings.Builder
			for _, href := range hrefs {
				responses.WriteString(cardResponse(href, state.etags[href], state.uids[href]))
			}
			writeDAVXML(t, w, multiStatusBody(responses.String()))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func newGoogleLikeState() *googleLikeState {
	return &googleLikeState{
		token:   "token-1",
		listing: []string{"/books/personal/alice.vcf", "/books/personal/bob.vcf"},
		uids:    map[string]string{"/books/personal/alice.vcf": "alice", "/books/personal/bob.vcf": "bob"},
		etags:   map[string]string{"/books/personal/alice.vcf": `&quot;a1&quot;`, "/books/personal/bob.vcf": `&quot;b1&quot;`},
	}
}

func TestInitialSyncFallsBackToEnumeratedSnapshotWhenEmptyTokenIsRejected(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	state.listing = append(state.listing, "/books/personal/nested/")
	server := httptest.NewServer(newGoogleLikeHandler(t, state))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)

	result, err := service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Created: 2, BindingConflicts: new(0)}, result)
	assert.Equal([]string{
		"REPORT sync-collection ",
		"PROPFIND 0",
		"PROPFIND 1",
		"REPORT addressbook-multiget /books/personal/alice.vcf,/books/personal/bob.vcf",
	}, state.requests)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	assert.Equal("token-1", books[0].SyncToken, "the token read before the listing must be stored")
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/bob.vcf")
	require.NoError(err)
	assert.Equal(`"b1"`, resource.RemoteETag)

	// The stored token routes the next sync through sync-collection.
	state.mu.Lock()
	state.requests = nil
	state.token = "token-2"
	state.etags["/books/personal/alice.vcf"] = `&quot;a2&quot;`
	state.changes = changedResponse("/books/personal/alice.vcf", `&quot;a2&quot;`)
	state.mu.Unlock()
	result, err = service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Updated: 1, BindingConflicts: new(0)}, result)
	assert.Equal([]string{
		"REPORT sync-collection token-1",
		"REPORT addressbook-multiget /books/personal/alice.vcf",
	}, state.requests)
	books, err = carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Equal("token-2", books[0].SyncToken)
}

func TestGoogleInitialSyncSkipsEmptyTokenSyncCollection(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	server := httptest.NewServer(newGoogleLikeHandler(t, state))
	t.Cleanup(server.Close)
	base, st, _ := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Created: 2, BindingConflicts: new(0)}, result)
	assert.Equal([]string{
		"PROPFIND 0",
		"PROPFIND 1",
		"REPORT addressbook-multiget /books/personal/alice.vcf,/books/personal/bob.vcf",
	}, state.requests, "Google never receives the empty-token sync-collection it rejects")
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	assert.Equal("token-1", books[0].SyncToken)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assert.Equal(carddavrepo.SyncRunSucceeded, runs[0].State)

	state.mu.Lock()
	state.requests = nil
	state.mu.Unlock()
	result, err = service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, BindingConflicts: new(0)}, result)
	assert.Equal([]string{"REPORT sync-collection token-1"}, state.requests)
}

func TestGoogleInvalidTokenReconcileUsesEnumeratedSnapshot(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, err := w.Write([]byte(`<D:error xmlns:D="DAV:"><D:valid-sync-token/></D:error>`))
			assert.NoError(err)
			return
		}
		newGoogleLikeHandler(t, state)(w, r)
	}))
	t.Cleanup(server.Close)
	base, st, book := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET sync_token = ? WHERE id = ?`), "stale-token", book.ID)
	require.NoError(err)

	result, err := service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Created: 2, BindingConflicts: new(0)}, result)
	assert.Equal([]string{
		"PROPFIND 0",
		"PROPFIND 1",
		"REPORT addressbook-multiget /books/personal/alice.vcf,/books/personal/bob.vcf",
	}, state.requests)
}

func TestIncrementalSyncBadRequestIsNotDowngraded(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	var mu sync.Mutex
	var requests []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := readRequestBody(t, r)
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(body, "sync-collection") {
			requests = append(requests, "REPORT sync-collection "+syncRequestToken(body))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests = append(requests, r.Method)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, true)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET sync_token = ? WHERE id = ?`), "token-1", book.ID)
	require.NoError(err)

	_, err = service.Sync(t.Context(), SyncOptions{})
	require.Error(err)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusBadRequest, status.StatusCode)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal([]string{"REPORT sync-collection token-1"}, requests)
}

func TestEnumeratedSnapshotRejectsEmptyMemberListing(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	var emptyListing atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if emptyListing.Load() && r.Method == "PROPFIND" && r.Header.Get("Depth") == "1" {
			writeDAVXML(t, w, `<?xml version="1.0"?><D:multistatus xmlns:D="DAV:"/>`)
			return
		}
		newGoogleLikeHandler(t, state)(w, r)
	}))
	t.Cleanup(server.Close)
	base, st, book := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	emptyListing.Store(true)
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.ErrorContains(err, "sync failed")
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/alice.vcf")
	require.NoError(err, "a listing that omits even the collection must not tombstone the book")
	assert.Equal(`"a1"`, resource.RemoteETag)
}

func TestEnumeratedSnapshotTreatsTruncatedListingAsTruncatedSnapshot(t *testing.T) {
	t.Parallel()
	state := newGoogleLikeState()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PROPFIND" && r.Header.Get("Depth") == "1" {
			w.WriteHeader(http.StatusInsufficientStorage)
			return
		}
		newGoogleLikeHandler(t, state)(w, r)
	}))
	t.Cleanup(server.Close)
	base, st, _ := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.ErrorIs(t, err, ErrTruncatedSnapshot)
}

func TestGoogleSnapshotNeverUsesAddressbookQuery(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	server := httptest.NewServer(newGoogleLikeHandler(t, state))
	t.Cleanup(server.Close)
	base, st, _ := newPullService(t, server, false)
	service := NewGoogleService(st, base.dav().client)

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Created: 2, BindingConflicts: new(0)}, result)
	assert.NotContains(state.requests, "REPORT addressbook-query",
		"Google's empty addressbook-query must never become a replace-all plan")
	assert.Equal([]string{
		"PROPFIND 0",
		"PROPFIND 1",
		"REPORT addressbook-multiget /books/personal/alice.vcf,/books/personal/bob.vcf",
	}, state.requests)
}

// serial: replaces the process-wide slog logger.
func TestEnumeratedSnapshotWarnsWhenCollectionOmitsSyncToken(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	state.token = ""
	server := httptest.NewServer(newGoogleLikeHandler(t, state))
	t.Cleanup(server.Close)
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	base, st, _ := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)

	result, err := service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, Created: 2, BindingConflicts: new(0)}, result)
	assert.Contains(logged.String(), "level=WARN")
	assert.Contains(logged.String(), "no sync token")
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	assert.Empty(books[0].SyncToken)

	// Without a token the next sync enumerates again rather than failing.
	state.mu.Lock()
	state.requests = nil
	state.mu.Unlock()
	result, err = service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(SyncResult{Books: 1, BindingConflicts: new(0)}, result)
	assert.Equal([]string{
		"PROPFIND 0",
		"PROPFIND 1",
		"REPORT addressbook-multiget /books/personal/alice.vcf,/books/personal/bob.vcf",
	}, state.requests)
}

func TestEnumeratedSnapshotRejectsListingThatOmitsCollection(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	server := httptest.NewServer(newGoogleLikeHandler(t, state))
	t.Cleanup(server.Close)
	base, st, book := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	state.mu.Lock()
	state.omitCollection = true
	state.listing = []string{"/books/personal/alice.vcf"}
	state.mu.Unlock()
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.ErrorContains(err, "sync failed")
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/bob.vcf")
	require.NoError(err, "a listing without the collection's own response is incomplete and must not remove members")
	assert.Equal(`"b1"`, resource.RemoteETag)
}

func TestEnumeratedSnapshotRejectsMemberWithoutETag(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	state := newGoogleLikeState()
	server := httptest.NewServer(newGoogleLikeHandler(t, state))
	t.Cleanup(server.Close)
	base, st, book := newPullService(t, server, true)
	service := NewGoogleService(st, base.dav().client)
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	state.mu.Lock()
	state.untagged = map[string]bool{"/books/personal/bob.vcf": true}
	state.mu.Unlock()
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.ErrorContains(err, "sync failed")
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, server.URL+"/books/personal/bob.vcf")
	require.NoError(err, "a member with no ETag and no resourcetype may still exist and must not be removed")
	assert.Equal(`"b1"`, resource.RemoteETag)
}

func (s *Service) dav() *davRemote {
	remote, ok := s.remote.(*davRemote)
	if !ok {
		panic("service does not use the CardDAV remote")
	}
	return remote
}

func TestCardDAVSyncPersistsBindingConflictCount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://memory.test", Username: "alice", PrincipalURL: "https://memory.test/principal/", HomeURL: "https://memory.test/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://memory.test/books/personal/", DisplayName: "Personal", CanCreate: &allowed}},
	})
	require.NoError(err)
	_, err = st.EnsureParticipant("shared@example.test", "Shared", "example.test")
	require.NoError(err)

	remote := newMemoryRemote()
	for _, uid := range []string{"first", "second"} {
		body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + uid + "\r\nFN:Person\r\nEMAIL:shared@example.test\r\nEND:VCARD\r\n")
		remote.set(books[0].CanonicalURL+uid+".vcf", body)
	}
	service := NewRemoteService(st, remote)
	result, err := service.Sync(t.Context(), SyncOptions{Trigger: carddavrepo.SyncTriggerScheduled})
	require.NoError(err)
	require.NotNil(result.BindingConflicts)
	assert.Equal(1, *result.BindingConflicts)

	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assert.Equal(new(int64(1)), runs[0].BindingConflicts)
}

func TestSyncNamesContactWithoutFormattedName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ fields, want string }{
		{"N:Diaz;Ann", "Ann Diaz"},
		{"ORG:Acme;Sales", "Acme"},
		{"FN: \r\nN:Diaz;Ann", "Ann Diaz"},
		{"FN:Annie\r\nN:Diaz;Ann", "Annie"},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			_, _, st, personID := syncedImportFixture(t, importedContactCard("4.0", tc.fields))
			person, err := st.GetPersonContext(t.Context(), personID)
			require.NoError(t, err)
			assert.Equal(t, new(tc.want), person.DisplayName)
		})
	}
}

func importedContactCard(version, fields string) []byte {
	return []byte("BEGIN:VCARD\r\nVERSION:" + version + "\r\nUID:person\r\n" + fields + "\r\nEMAIL:ann@example.test\r\nEND:VCARD\r\n")
}
