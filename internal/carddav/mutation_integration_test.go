package carddav

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/vcard"
)

type mutationFixture struct {
	mu                  sync.Mutex
	body                []byte
	etag                string
	puts                int
	deletes             int
	gets                int
	reports             int
	timeout             bool
	throttle            bool
	throttleGets        int
	throttleReport      bool
	reportNoChanges     bool
	reportCurrent       bool
	missingStatus       int
	deleteMissingStatus int
	deleteTimeout       bool
	throttleDeletes     int
	putStatus           int
	putRetryAfter       string
	deleteStatus        int
	putFailures         int
	rewritePut          *strings.Replacer
	href                string
	exactGet            bool
}

func (f *mutationFixture) handler(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			f.puts++
			f.href = r.URL.EscapedPath()
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.Equal(t, "text/vcard; charset=utf-8", r.Header.Get("Content-Type"))
			assert.NotContains(t, string(body), "PRODID:")
			assert.NotContains(t, string(body), "LAST-MODIFIED:")
			if f.throttle {
				w.Header().Set("Retry-After", "7200")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if f.putFailures > 0 {
				f.putFailures--
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if len(f.body) == 0 {
				assert.Equal(t, "*", r.Header.Get("If-None-Match"))
				assert.Empty(t, r.Header.Get("If-Match"))
			} else {
				assert.Equal(t, f.etag, r.Header.Get("If-Match"))
				assert.Empty(t, r.Header.Get("If-None-Match"))
			}
			if f.putStatus != 0 {
				if f.putRetryAfter != "" {
					w.Header().Set("Retry-After", f.putRetryAfter)
				}
				w.WriteHeader(f.putStatus)
				return
			}
			f.body = append([]byte(nil), body...)
			if f.rewritePut != nil {
				f.body = []byte(f.rewritePut.Replace(string(body)))
			}
			f.etag = `"remote-` + strings.Repeat("x", f.puts) + `"`
			if f.timeout {
				f.timeout = false
				f.mu.Unlock()
				<-r.Context().Done()
				f.mu.Lock()
				return
			}
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			f.gets++
			if f.throttleGets > 0 {
				f.throttleGets--
				w.Header().Set("Retry-After", "7200")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if len(f.body) == 0 {
				status := f.missingStatus
				if status == 0 {
					status = http.StatusNotFound
				}
				w.WriteHeader(status)
				return
			}
			w.Header().Set("ETag", f.etag)
			body := f.body
			if !f.exactGet {
				body = append(append([]byte(nil), f.body[:len(f.body)-len("END:VCARD\r\n")]...), []byte("PRODID:-//Server//EN\r\nEND:VCARD\r\n")...)
			}
			_, err := w.Write(body)
			assert.NoError(t, err)
		case http.MethodDelete:
			f.deletes++
			assert.Equal(t, f.etag, r.Header.Get("If-Match"))
			if f.throttleDeletes > 0 {
				f.throttleDeletes--
				w.Header().Set("Retry-After", "7200")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if f.deleteStatus != 0 {
				w.WriteHeader(f.deleteStatus)
				return
			}
			f.body = nil
			f.etag = ""
			if f.deleteTimeout {
				f.deleteTimeout = false
				f.mu.Unlock()
				<-r.Context().Done()
				f.mu.Lock()
				return
			}
			if f.deleteMissingStatus != 0 {
				w.WriteHeader(f.deleteMissingStatus)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "REPORT":
			f.reports++
			if f.throttleReport {
				w.Header().Set("Retry-After", "7200")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			if f.reportNoChanges {
				writeDAVXML(t, w, syncResponse("", "token-after-timeout"))
				return
			}
			if f.reportCurrent {
				card := strings.ReplaceAll(string(f.body), "&", "&amp;")
				card = strings.ReplaceAll(card, "<", "&lt;")
				href := f.href
				if href == "" {
					href = "/books/personal/person.vcf"
				}
				writeDAVXML(t, w, syncResponse(cardResponseRaw(
					href, f.etag, card), "token-after-timeout"))
				return
			}
			if len(f.body) == 0 {
				writeDAVXML(t, w, syncResponse("", ""))
				return
			}
			card := strings.ReplaceAll(string(f.body), "&", "&amp;")
			card = strings.ReplaceAll(card, "<", "&lt;")
			href := f.href
			if href == "" {
				href = "/books/personal/person.vcf"
			}
			writeDAVXML(t, w, syncResponse(cardResponseRaw(href, f.etag, card), ""))
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}
}

func cardResponseRaw(href, etag, card string) string {
	return `<D:response><D:href>` + href + `</D:href><D:propstat><D:prop>` +
		`<D:getetag>` + strings.ReplaceAll(etag, `"`, `&quot;`) + `</D:getetag>` +
		`<C:address-data>` + card + `</C:address-data></D:prop>` +
		`<D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`
}

func seededMutationService(t *testing.T, fixture *mutationFixture) (*Service, *store.Store, int64, carddavrecord.AddressBook) {
	t.Helper()
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	var personID int64
	err := st.DB().QueryRow(st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
		VALUES (?, ?) RETURNING id`), "person", "Alice Example").Scan(&personID)
	require.NoError(t, err)
	return service, st, personID, book
}

func TestPublishedLegacyGroupRejectsWrites(t *testing.T) {
	for _, operation := range []string{"update", "unpublish"} {
		t.Run(operation, func(t *testing.T) {
			fixture := &mutationFixture{}
			service, st, personID, book := seededMutationService(t, fixture)
			require.NoError(t, service.PublishPerson(t.Context(), personID))
			group := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Family\r\nKIND:group\r\nEND:VCARD\r\n")
			fixture.body = group
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_resources SET remote_body = ? WHERE address_book_id = ?`), group, book.ID)
			require.NoError(t, err)
			puts, deletes := fixture.puts, fixture.deletes
			if operation == "update" {
				addProjectedEmail(t, st, personID)
				err = service.PublishPerson(t.Context(), personID)
			} else {
				err = service.UnpublishPerson(t.Context(), personID)
			}
			require.ErrorIs(t, err, ErrGroupCard)
			assert.Equal(t, puts, fixture.puts)
			assert.Equal(t, deletes, fixture.deletes)
			assert.Equal(t, group, fixture.body)
			publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(t, err)
			assert.Empty(t, publication.PendingOperation)
		})
	}
}

func TestPublishV3CardKeepsStructuredNameCurrent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, _ := seededMutationService(t, fixture)
	names := func() []string {
		var lines []string
		for line := range strings.SplitSeq(string(fixture.body), "\r\n") {
			if strings.HasPrefix(line, "N:") || strings.HasPrefix(line, "FN:") {
				lines = append(lines, line)
			}
		}
		return lines
	}
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.ElementsMatch([]string{"N:;Alice Example;;;", "FN:Alice Example"}, names())
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(1, fixture.puts, "an unchanged person is not sent again")

	person, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	renamed := "Alice Renamed"
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), personID, person.Revision, &renamed)
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.ElementsMatch([]string{"N:;Alice Renamed;;;", "FN:Alice Renamed"}, names())

	phonetic, system := "Alis", "ipa"
	_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
		NameKind: store.PersonNamePhonetic, GivenName: &phonetic, PhoneticSystem: &system,
		OriginalValue: ";Alis;;;", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.ElementsMatch([]string{"N:;Alice Renamed;;;", "FN:Alice Renamed"}, names(), "a pronunciation is not the name")
	puts := fixture.puts
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(puts, fixture.puts)

	given, family := "Alice", "Renamed"
	_, err = st.AddPersonNameContext(t.Context(), personID, store.PersonNameInput{
		NameKind: store.PersonNameStructured, GivenName: &given, FamilyName: &family,
		OriginalValue: "Renamed;Alice;;;", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.ElementsMatch([]string{"N:Renamed;Alice;;;", "FN:Alice Renamed"}, names())
}

func TestPublishPersonCreatesConditionallyAndCommitsCanonicalCard(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)

	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(1, fixture.puts)
	assert.Equal(1, fixture.gets)
	assert.Contains(string(fixture.body), "VERSION:3.0")

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(personID, *resource.PersonID)
	assert.Contains(string(resource.RemoteBody), "PRODID:-//Server//EN")
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.True(publication.Desired)
	assert.Empty(publication.PendingOperation)
}

func TestPublishThenSyncAcceptsEscapedUIDChild(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	_, err := st.DB().Exec(st.Rebind(`UPDATE persons SET vcard_uid = ? WHERE id = ?`),
		"a/b?c#d", personID)
	require.NoError(err)

	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal("/books/personal/a%2Fb%3Fc%23d.vcf", fixture.href)
	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)

	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID,
		book.CanonicalURL+"a%2Fb%3Fc%23d.vcf")
	require.NoError(err)
	require.NotNil(resource.PersonID)
	assert.Equal(personID, *resource.PersonID)
}

func TestPublishPersonSkipsSemanticallyUnchangedMappedCard(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	puts, gets := fixture.puts, fixture.gets

	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(puts, fixture.puts)
	assert.Equal(gets, fixture.gets)
	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, before.Href)
	require.NoError(err)
	assert.Equal(before.MappingRevision, after.MappingRevision)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.True(publication.Desired)
	assert.Empty(publication.PendingOperation)
}

func TestTimedOutUpdatePersistsIntentAndSyncRecoveryDoesNotReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	addProjectedEmail(t, st, personID)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books SET
		supports_sync_collection = TRUE, sync_token = ? WHERE id = ?`), "token-before-timeout", book.ID)
	require.NoError(err)
	fixture.timeout = true

	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	err = service.PublishPerson(t.Context(), personID)
	require.Error(err)
	assert.Equal(2, fixture.puts)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(carddavrecord.MutationUpdate, publication.PendingOperation)

	// Only the ambiguous write needs the fixture's short deadline. Recovery
	// must not depend on normal HTTP reads finishing within 250 milliseconds.
	service.dav().client.requestTimeout = defaultRequestTimeout
	fixture.reportCurrent = true
	_, err = service.Sync(t.Context(), SyncOptions{})
	require.NoError(err)
	assert.Equal(2, fixture.puts, "mapped recovery must be read-only")
	publication, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Empty(publication.PendingOperation)
}

func TestTimedOutCreateRecoveryProvesCanonicalResourceWithoutReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{timeout: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	_, err := st.DB().Exec(st.Rebind(`UPDATE persons SET display_name = ? WHERE id = ?`), "Alice\nExample", personID)
	require.NoError(err)

	err = service.PublishPerson(t.Context(), personID)
	require.Error(err)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Equal(carddavrecord.MutationCreate, publication.PendingOperation)
	assert.Equal(1, fixture.puts)
	fixture.mu.Lock()
	fixture.body = bytes.ReplaceAll(fixture.body, []byte(`\n`), []byte(`\N`))
	fixture.body = bytes.Replace(fixture.body, []byte("FN:"), []byte("FN;VALUE=text:"), 1)
	fixture.mu.Unlock()

	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(1, fixture.puts, "a semantically equivalent canonical GET proved the timed-out create")
	publication, getErr = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Empty(publication.PendingOperation)
}

func TestTimedOutCreateRecoveryAdoptsResourceMaterializedByPull(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{timeout: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery

	require.Error(service.PublishPerson(t.Context(), personID))
	assert.Equal(1, fixture.puts)
	service.dav().client.requestTimeout = 2 * time.Second
	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(1, fixture.puts, "create recovery after pull must not replay PUT")
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Empty(publication.PendingOperation)
}

func TestCreateRecoveryAcceptsOneConditional412OnlyAfterCanonicalProof(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	var mu sync.Mutex
	var body []byte
	puts, gets := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			puts++
			attempted, err := io.ReadAll(r.Body)
			assert.NoError(err)
			assert.Equal("*", r.Header.Get("If-None-Match"))
			if puts == 1 {
				mu.Unlock()
				<-r.Context().Done()
				mu.Lock()
				return
			}
			body = attempted
			w.WriteHeader(http.StatusPreconditionFailed)
		case http.MethodGet:
			gets++
			if len(body) == 0 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("ETag", `"raced-create"`)
			_, err := w.Write(body)
			assert.NoError(err)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	service, st, personID, _ := seededMutationServiceForServer(t, server)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the first create response must expire before a conditional retry proves the canonical resource

	require.Error(service.PublishPerson(t.Context(), personID))
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(2, puts)
	assert.Equal(2, gets)
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Empty(publication.PendingOperation)
}

func TestCreateRecoveryRetriesAfterRepeatedTransientFailures(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{putFailures: 2}
	service, st, personID, _ := seededMutationService(t, fixture)

	require.Error(service.PublishPerson(t.Context(), personID))
	require.Error(service.PublishPerson(t.Context(), personID))
	require.NoError(service.PublishPerson(t.Context(), personID))
	assert.Equal(3, fixture.puts)
	assert.Equal(3, fixture.gets,
		"each recovery attempt must prove absence and a successful retry must read the canonical card")
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Empty(publication.PendingOperation)
}

func TestDefinitiveCreateRejectionClearsPendingIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{putStatus: http.StatusForbidden}
	service, st, personID, _ := seededMutationService(t, fixture)

	err := service.PublishPerson(t.Context(), personID)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusForbidden, status.StatusCode)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(getErr, carddavrecord.ErrPublicationNotFound)
	assert.Nil(publication)

	fixture.putStatus = 0
	require.NoError(service.PublishPerson(t.Context(), personID))
}

func TestDefinitiveMappedMutationRejectionRestoresFence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *mutationFixture, *Service, *store.Store, int64) error
	}{
		{
			name: "update",
			mutate: func(t *testing.T, fixture *mutationFixture, service *Service, st *store.Store, personID int64) error {
				t.Helper()
				addProjectedEmail(t, st, personID)
				fixture.putStatus = http.StatusMethodNotAllowed
				return service.PublishPerson(t.Context(), personID)
			},
		},
		{
			name: "delete",
			mutate: func(t *testing.T, fixture *mutationFixture, service *Service, _ *store.Store, personID int64) error {
				t.Helper()
				fixture.deleteStatus = http.StatusForbidden
				return service.UnpublishPerson(t.Context(), personID)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			assert := assert.New(t)
			require := require.New(t)
			fixture := &mutationFixture{}
			service, st, personID, book := seededMutationService(t, fixture)
			require.NoError(service.PublishPerson(t.Context(), personID))
			before, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
			require.NoError(err)

			err = test.mutate(t, fixture, service, st, personID)
			var status *StatusError
			require.ErrorAs(err, &status)
			publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(getErr)
			assert.True(publication.Desired)
			assert.Empty(publication.PendingOperation)
			after, getErr := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, before.Href)
			require.NoError(getErr)
			assert.Equal(before.MappingRevision, after.MappingRevision)
		})
	}
}

func TestDefinitiveCreateRecoveryRejectionClearsPendingIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{putFailures: 1, putStatus: http.StatusForbidden}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.Error(service.PublishPerson(t.Context(), personID))

	err := service.PublishPerson(t.Context(), personID)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusForbidden, status.StatusCode)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(getErr, carddavrecord.ErrPublicationNotFound)
	assert.Nil(publication)
}

func TestMutationRejectsExplicitlyDeniedCapabilityBeforeNetwork(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		capability string
		prepare    func(*testing.T, *Service, *store.Store, int64)
		mutate     func(*testing.T, *Service, int64) error
	}{
		{
			name: "create", capability: "can_create",
			prepare: func(t *testing.T, _ *Service, _ *store.Store, _ int64) { t.Helper() },
			mutate: func(t *testing.T, service *Service, personID int64) error {
				t.Helper()
				return service.PublishPerson(t.Context(), personID)
			},
		},
		{
			name: "update", capability: "can_update",
			prepare: func(t *testing.T, service *Service, st *store.Store, personID int64) {
				t.Helper()
				require.NoError(t, service.PublishPerson(t.Context(), personID))
				addProjectedEmail(t, st, personID)
			},
			mutate: func(t *testing.T, service *Service, personID int64) error {
				t.Helper()
				return service.PublishPerson(t.Context(), personID)
			},
		},
		{
			name: "delete", capability: "can_delete",
			prepare: func(t *testing.T, service *Service, _ *store.Store, personID int64) {
				t.Helper()
				require.NoError(t, service.PublishPerson(t.Context(), personID))
			},
			mutate: func(t *testing.T, service *Service, personID int64) error {
				t.Helper()
				return service.UnpublishPerson(t.Context(), personID)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			fixture := &mutationFixture{}
			service, st, personID, book := seededMutationService(t, fixture)
			test.prepare(t, service, st, personID)
			requestsBefore := fixture.puts + fixture.deletes
			_, err := st.DB().Exec(st.Rebind(
				"UPDATE carddav_address_books SET "+test.capability+" = FALSE WHERE id = ?"), book.ID)
			require.NoError(t, err)

			err = test.mutate(t, service, personID)
			require.ErrorIs(t, err, store.ErrCardDAVReadOnlyAddressBook)
			assert.Equal(t, requestsBefore, fixture.puts+fixture.deletes)
		})
	}
}

func TestConditionalCreateCollisionRecordsResolvableConflict(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	remoteBody := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-owner\r\nFN:Remote Owner\r\nEND:VCARD\r\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			assert.Equal("*", r.Header.Get("If-None-Match"))
			w.WriteHeader(http.StatusPreconditionFailed)
		case http.MethodGet:
			w.Header().Set("ETag", `"remote-owner"`)
			_, err := w.Write(remoteBody)
			assert.NoError(err)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)

	err := service.PublishPerson(t.Context(), personID)
	var conflictErr *ConflictError
	require.ErrorAs(err, &conflictErr)
	assert.Positive(conflictErr.ID)
	conflicts, listErr := service.ListConflicts(t.Context())
	require.NoError(listErr)
	require.Len(conflicts, 1)
	assert.Contains(string(conflicts[0].RemoteBody), "UID:remote-owner")
	assert.NotEmpty(conflicts[0].LocalBody)
	mapping, getErr := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(getErr)
	require.NotNil(mapping.PersonID)
	assert.Equal(personID, *mapping.PersonID)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Empty(publication.PendingOperation)
}

func TestTimedOutCreateRecoveryRoutesDivergentCanonicalCardToConflict(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	fixture := &mutationFixture{timeout: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	require.Error(service.PublishPerson(t.Context(), personID))
	remoteBody := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Remote Owner\r\nEND:VCARD\r\n")
	fixture.mu.Lock()
	fixture.body = remoteBody
	fixture.etag = `"remote-owner"`
	fixture.mu.Unlock()

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	conflicts, listErr := service.ListConflicts(t.Context())
	require.NoError(listErr)
	require.Len(conflicts, 1)
	assert.Contains(string(conflicts[0].RemoteBody), "FN:Remote Owner")
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Empty(publication.PendingOperation)
}

func TestRemoteDeleteUnpublishesPerson(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	linkTelegramHandle(t, st, personID)
	require.NoError(service.SetBookRoles(t.Context(), book.ID, BookRoles{
		WriteTarget: true, Subscribed: true, ChatHandles: new(true),
	}))
	appendInferenceReviewNote(t, st, personID, "Extracted detail")
	preview, err := service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	require.NoError(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
	require.Contains(string(fixture.body), "type=telegram;x-user=alice:x-apple:alice")
	fixture.setRemote(nil, "")

	result, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(t, 1, result.Removed)
	assert.Equal(t, 1, fixture.puts)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	require.ErrorIs(service.PublishPerson(t.Context(), personID), store.ErrCardDAVInferenceReviewRequired)
	assert.Equal(t, 1, fixture.puts)

	preview, err = service.PreviewPublication(t.Context(), personID)
	require.NoError(err)
	require.NoError(service.PublishReviewedPerson(t.Context(), personID, preview.ApprovalToken))
	assert.Equal(t, 2, fixture.puts)
	assert.Contains(t, string(fixture.body), "type=telegram;x-user=alice:x-apple:alice")
}

func TestUnpublishPersonDeletesConditionallyButKeepsPerson(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))

	require.NoError(service.UnpublishPerson(t.Context(), personID))
	assert.Equal(t, 1, fixture.deletes)
	_, err := st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
	_, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.ErrorIs(err, carddavrecord.ErrResourceNotFound)
}

func TestUnpublishUnknownPersonWithTarget(t *testing.T) {
	t.Parallel()
	svc, _, book := newPolicyService(t)
	require.True(t, book.IsWriteTarget)
	require.ErrorIs(t, svc.UnpublishPerson(t.Context(), 999999), store.ErrPersonNotFound)
}

func TestUnpublishRemoteImportWithoutPublicationPreservesSource(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	remoteBody := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-import\r\nFN:Remote Import\r\nEND:VCARD\r\n")
	fixture := &mutationFixture{body: remoteBody, etag: `"remote-import"`}
	service, st, _, book := seededMutationService(t, fixture)
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	href := book.CanonicalURL + "remote-import.vcf"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true,
		Upserts: []carddavrecord.RemoteResource{{
			Href: href, RemoteUID: "remote-import", RemoteETag: fixture.etag,
			RemoteBody: remoteBody, SemanticHash: "semantic-remote-import",
			DisplayName: "Remote Import",
		}},
	})
	require.NoError(err)
	resource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(resource.PersonID)
	personID := *resource.PersonID
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)

	require.NoError(service.UnpublishPerson(t.Context(), personID))
	assert.Zero(fixture.deletes)
	preserved, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	require.NotNil(preserved.PersonID)
	assert.Equal(personID, *preserved.PersonID)
	assert.Equal(remoteBody, preserved.RemoteBody)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestUnpublishPersonTreatsAbsentRemoteAsComplete(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			fixture := &mutationFixture{}
			service, _, personID, _ := seededMutationService(t, fixture)
			require.NoError(t, service.PublishPerson(t.Context(), personID))
			fixture.deleteMissingStatus = status

			require.NoError(t, service.UnpublishPerson(t.Context(), personID))
			assert.Equal(t, 1, fixture.deletes)
		})
	}
}

func TestTimedOutDeleteRecoveryAcceptsPullTombstoneWithoutReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.deleteTimeout = true

	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	err := service.UnpublishPerson(t.Context(), personID)
	require.Error(err)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Equal(carddavrecord.MutationDelete, publication.PendingOperation)
	assert.Equal(1, fixture.deletes)

	_, err = service.Sync(t.Context(), SyncOptions{Full: true})
	require.NoError(err)
	assert.Equal(1, fixture.deletes, "delete recovery must be read-only")
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
	_, err = st.GetPersonContext(t.Context(), personID)
	require.NoError(err)
}

func TestTimedOutDeleteRecoveryAcceptsCanonicalGoneWithoutReplay(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{missingStatus: http.StatusGone}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.deleteTimeout = true

	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	require.Error(service.UnpublishPerson(t.Context(), personID))
	assert.Equal(1, fixture.deletes)
	require.NoError(service.ReconcilePublications(t.Context()))
	assert.Equal(1, fixture.deletes, "410 recovery must prove absence without replaying DELETE")
	_, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestPublishPersonUsesV4ForV4OnlyWriteTarget(t *testing.T) {
	t.Parallel()
	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_address_books
		SET supported_vcard_versions = ? WHERE id = ?`), `["4.0"]`, book.ID)
	require.NoError(t, err)

	_, err = st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressPhone, OriginalValue: "020 7946 0018",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	require.NoError(t, service.PublishPerson(t.Context(), personID))
	assert.Contains(t, string(fixture.body), "VERSION:4.0")
	assert.Contains(t, string(fixture.body), "TEL:020 7946 0018\r\n")
}

func TestPublishPersonRejectsWildcardStoredETagBeforeNetwork(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	_, err := st.DB().Exec(st.Rebind(`UPDATE carddav_resources
		SET remote_etag = ? WHERE address_book_id = ? AND person_id = ?`), " * ", book.ID, personID)
	require.NoError(err)

	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrInvalidPlan)
	assert.Equal(t, 1, fixture.puts)
}

func TestRetryAfterRollsBackIntentAndClampsGateToOneHour(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{throttle: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	before := time.Now()

	err := service.PublishPerson(t.Context(), personID)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusTooManyRequests, status.StatusCode)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Empty(publication.PendingOperation)
	gate, getErr := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(getErr)
	require.NotNil(gate)
	assert.WithinDuration(before.Add(time.Hour), *gate, 5*time.Second)

	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrRetryAfter)
	assert.Equal(1, fixture.puts)
}

func TestNon429RetryAfterRollsBackIntentAndPersistsGate(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	required := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, _ := seededMutationService(t, fixture)
	required.NoError(service.PublishPerson(t.Context(), personID))
	addProjectedEmail(t, st, personID)
	fixture.putStatus = http.StatusServiceUnavailable
	fixture.putRetryAfter = "17"
	putsBefore := fixture.puts
	before := time.Now()

	err := service.PublishPerson(t.Context(), personID)
	var status *StatusError
	required.ErrorAs(err, &status)
	assertions.Equal(http.StatusServiceUnavailable, status.StatusCode)
	assertions.Equal(putsBefore+1, fixture.puts)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	required.NoError(getErr)
	assertions.Empty(publication.PendingOperation)
	gate, getErr := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	required.NoError(getErr)
	required.NotNil(gate)
	assertions.WithinDuration(before.Add(17*time.Second), *gate, 5*time.Second)
}

func TestThrottledUnpublishRetriesAfterGateExpires(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{throttleDeletes: 1}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))

	err := service.UnpublishPerson(t.Context(), personID)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusTooManyRequests, status.StatusCode)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.False(publication.Desired)
	assert.Empty(publication.PendingOperation)
	assert.Equal(1, fixture.deletes)

	err = service.ReconcilePublications(t.Context())
	require.ErrorIs(err, carddavrecord.ErrRetryAfter)
	assert.Equal(1, fixture.deletes)

	setRetryGate(t, st, time.Now().Add(-time.Minute))
	require.NoError(service.ReconcilePublications(t.Context()))
	assert.Equal(2, fixture.deletes)
	_, err = carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrPublicationNotFound)
}

func TestActiveRetryGateStopsSyncBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	fixture := &mutationFixture{}
	service, st, _, _ := seededMutationService(t, fixture)
	setRetryGate(t, st, time.Now().Add(time.Hour))

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	require.ErrorIs(t, err, carddavrecord.ErrRetryAfter)
	assert.Equal(t, 0, fixture.puts+fixture.gets+fixture.deletes+fixture.reports)
}

func TestActiveRetryGateStopsPendingRecoveryBeforeAnyRequest(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{timeout: true}
	service, st, personID, _ := seededMutationService(t, fixture)
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	require.Error(service.PublishPerson(t.Context(), personID))
	setRetryGate(t, st, time.Now().Add(time.Hour))
	requestsBefore := fixture.puts + fixture.gets + fixture.deletes + fixture.reports

	err := service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrRetryAfter)
	assert.Equal(requestsBefore, fixture.puts+fixture.gets+fixture.deletes+fixture.reports)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Equal(carddavrecord.MutationCreate, publication.PendingOperation)
}

func TestCanonicalGet429PersistsGateAndPreservesAmbiguousUpdateIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, book := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	addProjectedEmail(t, st, personID)
	beforeResource, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(err)
	fixture.throttleGets = 1
	before := time.Now()

	err = service.PublishPerson(t.Context(), personID)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusTooManyRequests, status.StatusCode)
	assert.Equal(2, fixture.puts)
	assert.Equal(2, fixture.gets)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Equal(carddavrecord.MutationUpdate, publication.PendingOperation)
	assert.NotEmpty(publication.OutgoingBody)
	assert.Equal(beforeResource.MappingRevision, publication.PreviousMappingRevision)
	resource, getErr := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, book.CanonicalURL+"person.vcf")
	require.NoError(getErr)
	assert.Equal(beforeResource.MappingRevision+1, resource.MappingRevision)
	gate, getErr := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(getErr)
	require.NotNil(gate)
	assert.WithinDuration(before.Add(time.Hour), *gate, 5*time.Second)
	requestsBefore := fixture.puts + fixture.gets + fixture.deletes + fixture.reports

	err = service.PublishPerson(t.Context(), personID)
	require.ErrorIs(err, carddavrecord.ErrRetryAfter)
	assert.Equal(requestsBefore, fixture.puts+fixture.gets+fixture.deletes+fixture.reports)
}

func TestRecoveryGet429PersistsGateAndPreservesPendingIntent(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	service, st, personID, _ := seededMutationService(t, fixture)
	require.NoError(service.PublishPerson(t.Context(), personID))
	addProjectedEmail(t, st, personID)
	fixture.timeout = true
	service.dav().client.requestTimeout = 250 * time.Millisecond //nolint:kennlint // deadlinetest: the fixture withholds mutation replies until expiry to test ambiguous write recovery
	require.Error(service.PublishPerson(t.Context(), personID))
	fixture.throttleGets = 1
	before := time.Now()
	putsBefore := fixture.puts

	err := service.PublishPerson(t.Context(), personID)
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusTooManyRequests, status.StatusCode)
	assert.Equal(putsBefore, fixture.puts, "mapped recovery must remain read-only")
	assert.Equal(2, fixture.gets)
	publication, getErr := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(getErr)
	assert.Equal(carddavrecord.MutationUpdate, publication.PendingOperation)
	assert.NotEmpty(publication.OutgoingBody)
	gate, getErr := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(getErr)
	require.NotNil(gate)
	assert.WithinDuration(before.Add(time.Hour), *gate, 5*time.Second)
}

func TestPull429PersistsAccountRetryGate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{throttleReport: true}
	service, st, _, _ := seededMutationService(t, fixture)
	before := time.Now()

	_, err := service.Sync(t.Context(), SyncOptions{Full: true})
	var status *StatusError
	require.ErrorAs(err, &status)
	assert.Equal(http.StatusTooManyRequests, status.StatusCode)
	assert.Equal(1, fixture.reports)
	gate, getErr := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(getErr)
	require.NotNil(gate)
	assert.WithinDuration(before.Add(time.Hour), *gate, 5*time.Second)
}

func TestConcurrent429sPreserveLongestAccountRetryGate(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	shortStarted := make(chan struct{})
	releaseShort := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseShort) }) })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/short.vcf"):
			close(shortStarted)
			<-releaseShort
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasSuffix(r.URL.Path, "/long.vcf"):
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	service, st, book := newPullService(t, server, false)
	shortResult := make(chan error, 1)
	go func() {
		_, _, err := service.fetchCanonical(t.Context(), book.CanonicalURL+"short.vcf")
		shortResult <- err
	}()
	<-shortStarted
	before := time.Now()

	_, _, longErr := service.fetchCanonical(t.Context(), book.CanonicalURL+"long.vcf")
	var longStatus *StatusError
	require.ErrorAs(longErr, &longStatus)
	assert.Equal(http.StatusTooManyRequests, longStatus.StatusCode)
	releaseOnce.Do(func() { close(releaseShort) })
	shortErr := <-shortResult
	var shortStatus *StatusError
	require.ErrorAs(shortErr, &shortStatus)
	assert.Equal(http.StatusTooManyRequests, shortStatus.StatusCode)

	gate, err := carddavrepo.New(st.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	require.NotNil(gate)
	assert.WithinDuration(before.Add(time.Hour), *gate, 5*time.Second)
}

func setRetryGate(t *testing.T, st *store.Store, retryAfter time.Time) {
	t.Helper()
	_, err := st.DB().Exec(st.Rebind(`INSERT INTO carddav_retry_gate (account_id, retry_after_at, updated_at)
		VALUES (1, ?, CURRENT_TIMESTAMP) ON CONFLICT(account_id) DO UPDATE SET
		retry_after_at = excluded.retry_after_at, updated_at = CURRENT_TIMESTAMP`), retryAfter.UTC())
	require.NoError(t, err)
}

func seededMutationServiceForServer(t *testing.T, server *httptest.Server) (*Service, *store.Store, int64, carddavrecord.AddressBook) {
	t.Helper()
	service, st, book := newPullService(t, server, false)
	var personID int64
	err := st.DB().QueryRow(st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
		VALUES (?, ?) RETURNING id`), "person", "Alice Example").Scan(&personID)
	require.NoError(t, err)
	return service, st, personID, book
}

func addProjectedEmail(t *testing.T, st *store.Store, personID int64) {
	t.Helper()
	_, err := st.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice.updated@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
}

func TestUnpublishFromApprovedBookRefusesRepublishedPerson(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, approved := seededMutationServiceForServer(t, server)
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: approved.CanonicalURL, DisplayName: "Personal", SupportsMultiget: true, CanCreate: &allowed},
			{CanonicalURL: server.URL + "/books/work/", DisplayName: "Work", SupportsMultiget: true, CanCreate: &allowed},
		},
	})
	require.NoError(err)
	require.Len(books, 2)
	require.Equal(approved.ID, books[0].ID)
	require.NoError(service.PublishPerson(t.Context(), personID))

	// The owner approves unpublishing from Personal. Meanwhile another client
	// unpublishes, moves the write target to Work, and publishes there.
	require.NoError(service.UnpublishPerson(t.Context(), personID))
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), books[1].ID, store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true}, nil))
	require.NoError(service.PublishPerson(t.Context(), personID))
	fixture.mu.Lock()
	deletes := fixture.deletes
	fixture.mu.Unlock()

	require.ErrorIs(service.UnpublishPersonFromBook(t.Context(), personID, approved.ID), carddavrecord.ErrPublicationChanged)
	fixture.mu.Lock()
	assert.Equal(deletes, fixture.deletes)
	fixture.mu.Unlock()
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	assert.Equal(books[1].ID, publication.AddressBookID)
	assert.True(publication.Desired)

	require.NoError(service.UnpublishPersonFromBook(t.Context(), personID, books[1].ID))
	fixture.mu.Lock()
	assert.Equal(deletes+1, fixture.deletes)
	fixture.mu.Unlock()
}

func TestUnpublishFromApprovedBookRefusesWriteTargetDrift(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, approved := seededMutationServiceForServer(t, server)
	allowed := true
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: server.URL, Username: "alice", PrincipalURL: server.URL + "/principal/", HomeURL: server.URL + "/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: approved.CanonicalURL, DisplayName: "Personal", SupportsMultiget: true, CanCreate: &allowed},
			{CanonicalURL: server.URL + "/books/work/", DisplayName: "Work", SupportsMultiget: true, CanCreate: &allowed},
		},
	})
	require.NoError(err)
	require.Len(books, 2)
	require.NoError(service.PublishPerson(t.Context(), personID))
	publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
	require.NoError(err)
	require.Equal(approved.ID, publication.AddressBookID)

	// The write target cannot move while the publication still names it.
	require.ErrorIs(st.SetCardDAVBookRolesContext(t.Context(), books[1].ID, store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true}, nil), store.ErrCardDAVRoleChangePending)

	// Below the service check, the locked prepare refuses an approval that
	// names a book other than the publication's.
	_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: personID, AddressBookID: approved.ID, Href: publication.Href, ExpectedAddressBookID: books[1].ID,
	})
	require.ErrorIs(err, carddavrecord.ErrPublicationChanged)
	fixture.mu.Lock()
	deletes := fixture.deletes
	fixture.mu.Unlock()
	require.NoError(service.UnpublishPersonFromBook(t.Context(), personID, approved.ID))
	fixture.mu.Lock()
	assert.Equal(deletes+1, fixture.deletes)
	fixture.mu.Unlock()
}

func TestKeepLocalConflictResolutionRefusesStaleReviewRevisionWithoutRemoteWrite(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	fixture := &mutationFixture{}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, personID, book := seededMutationServiceForServer(t, server)
	require.NoError(service.PublishPerson(t.Context(), personID))
	href := book.CanonicalURL + "person.vcf"
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, href)
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	localBody := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Alice Local\r\nEND:VCARD\r\n")
	remoteV1 := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Alice Remote One\r\nEND:VCARD\r\n")
	remoteV2 := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:person\r\nFN:Alice Remote Two\r\nEND:VCARD\r\n")
	fixture.mu.Lock()
	fixture.etag = `"remote-2"`
	fixture.body = remoteV2
	fixture.mu.Unlock()
	capture := carddavrecord.ConflictCapture{
		AddressBookID: book.ID, Href: href, ExpectedMappingRevision: mapping.MappingRevision,
		BaseLocalHash: mapping.LocalHash, LocalHash: snapshot.Fingerprint,
		BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag,
		RemoteETag: `"remote-1"`, LocalBody: localBody, RemoteBody: remoteV1,
	}
	approved, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	capture.ExpectedMappingRevision = approved.MappingRevision
	capture.RemoteETag = `"remote-2"`
	capture.RemoteBody = remoteV2
	current, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	require.Equal(approved.ID, current.ID)
	require.NotEqual(approved.ReviewRevision, current.ReviewRevision)

	fixture.mu.Lock()
	putsBefore, deletesBefore := fixture.puts, fixture.deletes
	fixture.mu.Unlock()
	err = service.ResolveConflictAtRevision(t.Context(), current.ID, ResolutionKeepLocal, &approved.ReviewRevision)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)
	fixture.mu.Lock()
	assert.Equal(putsBefore, fixture.puts)
	assert.Equal(deletesBefore, fixture.deletes)
	fixture.mu.Unlock()

	require.NoError(service.ResolveConflictAtRevision(t.Context(), current.ID, ResolutionKeepLocal, &current.ReviewRevision))
	fixture.mu.Lock()
	assert.Equal(putsBefore+1, fixture.puts)
	assert.Equal(deletesBefore, fixture.deletes)
	fixture.mu.Unlock()
}

func TestPublishPromotedPersonIncludesBoundContacts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fixture := &mutationFixture{reportCurrent: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)
	email, err := st.EnsureParticipant("alex@example.com", "Alex Example", "example.com")
	require.NoError(t, err)
	phone, err := st.EnsurePhoneParticipantContext(ctx, "+12025550100", "Alex Example")
	require.NoError(t, err)
	_, err = st.LinkParticipants(email, phone)
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, email)
	require.NoError(t, err)

	initial, err := st.LoadPersonVCardSnapshotContext(ctx, person.ID)
	require.NoError(t, err)
	preview, err := service.PreviewPublication(ctx, person.ID)
	require.NoError(t, err)
	assert.Contains(t, preview.VCard, "EMAIL:alex@example.com\r\n")
	assert.Contains(t, preview.VCard, "TEL:+12025550100\r\n")
	require.NoError(t, service.PublishReviewedPerson(ctx, person.ID, preview.ApprovalToken))
	assert.Equal(t, preview.VCard, string(fixture.body))
	published, err := st.LoadPersonVCardSnapshotContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, initial.Fingerprint, published.Fingerprint)
	assert.Empty(t, published.Profile.ContactPoints)

	// A later link cannot extend an already published card during reconciliation.
	later, err := st.EnsureParticipant("later@example.com", "", "example.com")
	require.NoError(t, err)
	_, err = st.LinkParticipants(email, later)
	require.NoError(t, err)
	_, _, err = st.CreatePersonFromParticipantWithDisplayNameContext(ctx, later, nil)
	require.NoError(t, err)
	require.NoError(t, service.ReconcilePublications(ctx))
	assert.NotContains(t, string(fixture.body), "later@example.com")

	require.NoError(t, service.UnpublishPerson(ctx, person.ID))
	require.NoError(t, service.PublishPerson(ctx, person.ID))
	recreated := strings.ToLower(string(fixture.body))
	assert.Equal(t, 1, strings.Count(recreated, "later@example.com"))
	assert.Equal(t, 1, strings.Count(recreated, "+12025550100"))
}

func TestPublishedParticipantContactCanBeEditedRemotely(t *testing.T) {
	const tel = "TEL:+12025550100\r\n"
	for _, tc := range []struct {
		name, replacement, savedValue string
		conflict                      bool
	}{
		{name: "pull deletion"},
		{name: "keep remote deletion", conflict: true},
		{name: "reformatted phone", replacement: "TEL:+1 (202) 555-0100\r\n", savedValue: "+12025550100"},
		{name: "unrelated edit", replacement: tel + "EMAIL:remote@example.com\r\n", savedValue: "remote@example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fixture := &mutationFixture{reportCurrent: true, exactGet: true}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, _ := newPullService(t, server, false)
			id, err := st.EnsurePhoneParticipantContext(ctx, "+12025550100", "Alex Example")
			require.NoError(t, err)
			person, _, err := st.CreatePersonFromParticipantContext(ctx, id)
			require.NoError(t, err)
			require.NoError(t, service.PublishPerson(ctx, person.ID))
			edited := bytes.Replace(fixture.body, []byte(tel), []byte(tc.replacement), 1)
			require.NotEqual(t, fixture.body, edited)
			fixture.setRemote(edited, `"remote-2"`)
			if tc.conflict {
				addProjectedEmail(t, st, person.ID)
			}
			_, err = service.Sync(ctx, SyncOptions{Full: true})
			require.NoError(t, err)
			conflicts, err := service.ListConflicts(ctx)
			require.NoError(t, err)
			if tc.conflict {
				require.Len(t, conflicts, 1)
				require.NoError(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
			} else {
				require.Empty(t, conflicts)
			}
			preview, err := service.PreviewPublication(ctx, person.ID)
			require.NoError(t, err)
			if tc.replacement == "" {
				assert.NotContains(t, preview.VCard, "TEL:")
			} else {
				assert.Equal(t, 1, strings.Count(preview.VCard, "TEL:"))
				points, err := st.ListPersonContactPointsContext(ctx, person.ID, true)
				require.NoError(t, err)
				require.Len(t, points, 1)
				assert.Equal(t, tc.savedValue, points[0].NormalizedValue)
			}
			saved, err := st.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			assert.Equal(t, []int64{id}, saved.ParticipantIDs)
		})
	}
}

func TestPublishedParticipantContactComparedWithSavedEmail(t *testing.T) {
	for _, tc := range []struct {
		name string
		uri  *string
		want string
	}{
		{name: "matching address", want: "EMAIL;TYPE=work:Alex@example.test"},
		{name: "different exported address", uri: new("mailto:other@example.test"), want: "EMAIL;TYPE=work:mailto:other@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			fixture := &mutationFixture{reportCurrent: true}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, _ := newPullService(t, server, false)
			id, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
			require.NoError(t, err)
			person, _, err := st.CreatePersonFromParticipantContext(ctx, id)
			require.NoError(t, err)
			require.NoError(t, service.PublishPerson(ctx, person.ID))
			require.Contains(t, string(fixture.body), "EMAIL:alex@example.test")
			_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "Alex@example.test", URI: tc.uri,
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeTokens: []string{"work"}},
			})
			require.NoError(t, err)
			require.NoError(t, service.ReconcilePublications(ctx))
			body := string(fixture.body)
			assert.Contains(t, body, tc.want)
			assert.Equal(t, 1, strings.Count(strings.ToLower(body), "alex@example.test"))
		})
	}
}

func TestPublishUneditedImportKeepsPhoneLines(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		version     string
		phones      []string
		input, want []string
	}{
		{"3.0", []string{"TEL:1800555,,123", "TEL:020 7946 0018", "TEL:+1 604 555 0102 ext. 5", "TEL:+1 604 555 0102 ext. 12345"}, []string{"TEL:020 7946 0018;ext=5"}, []string{`TEL:02079460018\;ext=5`}},
		{"4.0", []string{
			"TEL;VALUE=uri:tel:+16045550009", "TEL:+16045550008",
			`TEL;VALUE=text:1800555\,\,123`, `TEL:1800556\,\,123`,
			"TEL;VALUE=text:office:1234", `TEL;VALUE=text:1800557\\\,123`,
			`TEL;VALUE=text:tel:020 7946 0018\;ext=5`,
		}, []string{
			"TEL;VALUE=text:tel:+16045550111",
			`TEL;VALUE=text:tel:+16045550112\;ext=5`,
		}, []string{"TEL;VALUE=uri:tel:+16045550111", "TEL;VALUE=uri:tel:+16045550112;ext=5"}},
	} {
		t.Run(tc.version, func(t *testing.T) {
			body := importedContactCard(tc.version, "FN:Ann Diaz\r\n"+strings.Join(append(tc.phones, tc.input...), "\r\n"))
			fixture, _, st, personID := publishedImportFixture(t, body)
			if tc.version == "4.0" {
				points, err := st.ListPersonContactPointsContext(t.Context(), personID, true)
				require.NoError(t, err)
				var numbers []string
				for _, point := range points {
					numbers = append(numbers, point.OriginalValue)
				}
				assert.Contains(t, numbers, "+16045550111")
				assert.Contains(t, numbers, "1800556,,123")
			}
			var got []string
			for line := range strings.SplitSeq(strings.ReplaceAll(string(fixture.body), "\r\n", "\n"), "\n") {
				if strings.HasPrefix(line, "TEL") {
					got = append(got, line)
				}
			}
			assert.ElementsMatch(t, append(tc.phones, tc.want...), got)
		})
	}
}

func TestUnpublishPreservesPhoneDetailsAcrossRepublishAndMerge(t *testing.T) {
	t.Run("single person unpublish and republish keeps phone details", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("ann@example.test", "Ann Example", "example.test")
		require.NoError(t, err)
		ann, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)
		extraEmail, err := st.AddPersonContactPointContext(ctx, ann.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "old@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, ann.ID))

		// Simulate the user adding birthday, postal address, photo, and note on their phone.
		phoneCard := strings.Replace(
			string(fixture.body),
			"END:VCARD\r\n",
			"BDAY:1990-05-20\r\n"+
				"ADR;TYPE=HOME:;;123 Main St;Springfield;IL;62701;USA\r\n"+
				"PHOTO;ENCODING=b;TYPE=JPEG:AQIDBA==\r\n"+
				"NOTE:Met at the conference\r\n"+
				"END:VCARD\r\n",
			1,
		)
		fixture.setRemote([]byte(phoneCard), `"phone-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)

		require.NoError(t, service.UnpublishPerson(ctx, ann.ID))
		// Removing a local email while unpublished must not resurrect it on republish.
		require.NoError(t, st.SupersedePersonContactPointContext(ctx, ann.ID, extraEmail.Envelope.ID, nil))

		preview, err := service.PreviewPublication(ctx, ann.ID)
		require.NoError(t, err)
		assert.Contains(t, preview.VCard, "BDAY:1990-05-20")
		assert.Contains(t, preview.VCard, "123 Main St")
		assert.Contains(t, preview.VCard, "AQIDBA==")
		assert.Contains(t, preview.VCard, "NOTE:Met at the conference")
		assert.NotContains(t, preview.VCard, "old@example.test")

		require.NoError(t, service.PublishPerson(ctx, ann.ID))
		republished := string(fixture.body)
		assert.Contains(t, republished, "BDAY:1990-05-20")
		assert.Contains(t, republished, "123 Main St")
		assert.Contains(t, republished, "AQIDBA==")
		assert.Contains(t, republished, "NOTE:Met at the conference")
		assert.NotContains(t, republished, "old@example.test")
	})

	t.Run("merging two unpublished people restores phone details from both cards", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		p1, err := st.EnsureParticipant("ann-one@example.test", "Ann Example", "example.test")
		require.NoError(t, err)
		ann1, _, err := st.CreatePersonFromParticipantContext(ctx, p1)
		require.NoError(t, err)

		p2, err := st.EnsureParticipant("ann-two@example.test", "Ann Example", "example.test")
		require.NoError(t, err)
		ann2, _, err := st.CreatePersonFromParticipantContext(ctx, p2)
		require.NoError(t, err)

		// Publish Ann 1, add birthday + grouped address on phone, sync, unpublish.
		require.NoError(t, service.PublishPerson(ctx, ann1.ID))
		card1 := strings.Replace(
			string(fixture.body),
			"END:VCARD\r\n",
			"BDAY:1990-05-20\r\n"+
				"item1.ADR:;;123 Main St;Springfield;IL;62701;USA\r\n"+
				"item1.X-ABLabel:Home\r\n"+
				"END:VCARD\r\n",
			1,
		)
		fixture.setRemote([]byte(card1), `"ann1-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, ann1.ID))

		// Publish Ann 2, add photo + note + duplicate BDAY + colliding item1 group, sync, unpublish.
		require.NoError(t, service.PublishPerson(ctx, ann2.ID))
		card2 := strings.Replace(
			string(fixture.body),
			"END:VCARD\r\n",
			"BDAY:1990-05-20\r\n"+
				"PHOTO;ENCODING=b;TYPE=JPEG:AQIDBA==\r\n"+
				"NOTE:Prefers afternoon calls\r\n"+
				"item1.URL:https://ann.example.test\r\n"+
				"item1.X-ABLabel:Blog\r\n"+
				"END:VCARD\r\n",
			1,
		)
		fixture.setRemote([]byte(card2), `"ann2-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, ann2.ID))

		// Merge Ann 2 into Ann 1 and publish the merged profile.
		ann1Current, err := st.GetPersonContext(ctx, ann1.ID)
		require.NoError(t, err)
		ann2Current, err := st.GetPersonContext(ctx, ann2.ID)
		require.NoError(t, err)
		_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: ann1Current.ID, AbsorbedID: ann2Current.ID,
			ExpectedSurvivorRevision: ann1Current.Revision, ExpectedAbsorbedRevision: ann2Current.Revision,
			IdempotencyKey: "merge-unpublished-phone-details", Actor: "test",
		})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, ann1.ID))
		merged := string(fixture.body)
		assert.Equal(t, 1, strings.Count(merged, "BDAY:1990-05-20"))
		assert.Contains(t, merged, "123 Main St")
		assert.Contains(t, merged, "AQIDBA==")
		assert.Contains(t, merged, "NOTE:Prefers afternoon calls")
		assert.Contains(t, merged, "https://ann.example.test")
		assert.Contains(t, merged, "X-ABLabel:Home")
		assert.Contains(t, merged, "X-ABLabel:Blog")
		// Colliding item1 groups from the two cards must not share the same group prefix.
		assert.Contains(t, merged, "item1.ADR")
		assert.NotContains(t, merged, "item1.URL")
	})

	t.Run("merge publish unpublish split restores each side's original card residue", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		p1, err := st.EnsureParticipant("split-a@example.test", "Split A", "example.test")
		require.NoError(t, err)
		personA, _, err := st.CreatePersonFromParticipantContext(ctx, p1)
		require.NoError(t, err)

		p2, err := st.EnsureParticipant("split-b@example.test", "Split B", "example.test")
		require.NoError(t, err)
		personB, _, err := st.CreatePersonFromParticipantContext(ctx, p2)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personA.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=HOME:;;111 First St;Boston;MA;02101;USA\r\nEND:VCARD\r\n", 1)), `"a-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personA.ID))

		require.NoError(t, service.PublishPerson(ctx, personB.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=WORK:;;222 Second Ave;Seattle;WA;98101;USA\r\nEND:VCARD\r\n", 1)), `"b-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personB.ID))

		curA, err := st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		curB, err := st.GetPersonContext(ctx, personB.ID)
		require.NoError(t, err)
		merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: curA.ID, AbsorbedID: curB.ID,
			ExpectedSurvivorRevision: curA.Revision, ExpectedAbsorbedRevision: curB.Revision,
			IdempotencyKey: "merge-pub-unpub-split", Actor: "test",
		})
		require.NoError(t, err)

		// Publish merged person, then unpublish, then reverse the merge via split.
		require.NoError(t, service.PublishPerson(ctx, curA.ID))
		assert.Contains(t, string(fixture.body), "111 First St")
		assert.Contains(t, string(fixture.body), "222 Second Ave")
		require.NoError(t, service.UnpublishPerson(ctx, curA.ID))

		curMerged, err := st.GetPersonContext(ctx, curA.ID)
		require.NoError(t, err)
		split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: curA.ID, MergeID: merged.Merge.ID,
			ParticipantIDs: []int64{p2}, ExpectedSourceRevision: curMerged.Revision,
			IdempotencyKey: "split-after-pub-unpub", Actor: "test",
		})
		require.NoError(t, err)
		assert.True(t, split.ExactReversal)
		assert.Empty(t, split.UnrestoredRows)

		// Republishing each person restores only their own original address.
		previewA, err := service.PreviewPublication(ctx, curA.ID)
		require.NoError(t, err)
		assert.Contains(t, previewA.VCard, "111 First St")
		assert.NotContains(t, previewA.VCard, "222 Second Ave")

		previewB, err := service.PreviewPublication(ctx, split.NewPerson.ID)
		require.NoError(t, err)
		assert.Contains(t, previewB.VCard, "222 Second Ave")
		assert.NotContains(t, previewB.VCard, "111 First St")
	})

	t.Run("concurrent split invalidates reviewed token carrying merged archived notes", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		p1, err := st.EnsureParticipant("fence-a@example.test", "Fence A", "example.test")
		require.NoError(t, err)
		personA, _, err := st.CreatePersonFromParticipantContext(ctx, p1)
		require.NoError(t, err)
		p2, err := st.EnsureParticipant("fence-b@example.test", "Fence B", "example.test")
		require.NoError(t, err)
		personB, _, err := st.CreatePersonFromParticipantContext(ctx, p2)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personA.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Private A\r\nEND:VCARD\r\n", 1)), `"fa-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personA.ID))

		require.NoError(t, service.PublishPerson(ctx, personB.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Private B\r\nEND:VCARD\r\n", 1)), `"fb-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personB.ID))

		curA, err := st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		curB, err := st.GetPersonContext(ctx, personB.ID)
		require.NoError(t, err)
		merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: curA.ID, AbsorbedID: curB.ID,
			ExpectedSurvivorRevision: curA.Revision, ExpectedAbsorbedRevision: curB.Revision,
			IdempotencyKey: "merge-fence-test", Actor: "test",
		})
		require.NoError(t, err)

		preview, err := service.PreviewPublication(ctx, curA.ID)
		require.NoError(t, err)
		assert.Contains(t, preview.VCard, "Private A")
		assert.Contains(t, preview.VCard, "Private B")

		curMerged, err := st.GetPersonContext(ctx, curA.ID)
		require.NoError(t, err)
		_, err = st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: curA.ID, MergeID: merged.Merge.ID,
			ParticipantIDs: []int64{p2}, ExpectedSourceRevision: curMerged.Revision,
			IdempotencyKey: "split-before-reviewed-publish", Actor: "test",
		})
		require.NoError(t, err)

		require.ErrorIs(t, service.PublishReviewedPerson(ctx, curA.ID, preview.ApprovalToken), store.ErrCardDAVReviewStale)
	})

	t.Run("unpublish conflict keep_local preserves synced note", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		var deleteCollided bool
		baseHandler := fixture.handler(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				fixture.mu.Lock()
				shouldCollide := !deleteCollided
				deleteCollided = true
				fixture.mu.Unlock()
				if shouldCollide {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("delconflict@example.test", "Del Conflict", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, person.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Synced before conflict\r\nEND:VCARD\r\n", 1)), `"dc-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)

		// Advance remote ETag before unpublishing so DELETE hits 412 conflict.
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ORG:Remote Edit\r\nEND:VCARD\r\n", 1)), `"dc-v3"`)
		_ = service.UnpublishPerson(ctx, person.ID)

		conflicts, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		require.Len(t, conflicts, 1)
		require.NoError(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))

		preview, err := service.PreviewPublication(ctx, person.ID)
		require.NoError(t, err)
		assert.Contains(t, preview.VCard, "NOTE:Synced before conflict")
	})

	t.Run("vCard 4 card preserves text BDAY and ANNIVERSARY across unpublish and republish", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		v4Card := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:v4-preserve-uid\r\nFN:V4 Example\r\nN:Example;V4;;;\r\nEMAIL:v4@example.test\r\nBDAY;VALUE=text:circa 1980\r\nANNIVERSARY:20200615\r\nEND:VCARD\r\n")
		fixture, service, _, personID := publishedImportFixture(t, v4Card)

		require.NoError(t, service.UnpublishPerson(ctx, personID))
		require.NoError(t, service.PublishPerson(ctx, personID))
		republished := string(fixture.body)
		assert.Contains(t, republished, "VERSION:4.0\r\n")
		assert.Contains(t, republished, "circa 1980")
		assert.Contains(t, republished, "ANNIVERSARY")
		assert.Contains(t, republished, "20200615")
	})

	t.Run("archived note does not leak across different address books", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, book1 := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("crossbook@example.test", "Cross Book", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, person.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Personal Only Secret\r\nEND:VCARD\r\n", 1)), `"cb-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		// Add a second address book (Work) and switch the write target to it.
		_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET is_write_target = FALSE WHERE id = ?`), book1.ID)
		require.NoError(t, err)
		var book2ID int64
		require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO carddav_address_books (
			account_id, canonical_url, display_name, discovery_index,
			supports_sync_collection, supports_multiget, supported_vcard_versions,
			can_create, can_update, can_delete, is_write_target, is_subscribed, last_seen_revision
		) VALUES (?, ?, 'Work', 2, TRUE, TRUE, '["3.0","4.0"]', TRUE, TRUE, TRUE, TRUE, TRUE, 1) RETURNING id`),
			book1.AccountID, server.URL+"/books/work/").Scan(&book2ID))

		preview, err := service.PreviewPublication(ctx, person.ID)
		require.NoError(t, err)
		assert.NotContains(t, preview.VCard, "Personal Only Secret", "Personal book's archived note must not leak to Work book")
	})

	t.Run("preserves native group labels, avoids group collisions, and enforces v4 BDAY and PROP-ID uniqueness", func(t *testing.T) {
		t.Parallel()
		// Direct envelope merge test covering Findings #6 and #7.
		target, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:merge-v4\r\nFN:Alex Example\r\nitem1.EMAIL:alex@example.test\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		for _, occ := range target.PropertyTree {
			if occ.Property.Name == "EMAIL" {
				target.NativeMappings = []vcard.NativeMapping{{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 42, Field: "value", Kind: vcard.HandlingNative,
				}}
			}
		}

		cardA, err := vcard.ParseResourceEnvelope([]byte(
			"BEGIN:VCARD\r\nVERSION:4.0\r\nUID:a\r\nFN:Alex\r\n" +
				"item1.EMAIL:alex@example.test\r\nitem1.X-ABLabel:WorkEmail\r\n" +
				"BDAY:19900520\r\nURL;PROP-ID=foo:https://a.example.test\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		for _, occ := range cardA.PropertyTree {
			if occ.Property.Name == "EMAIL" {
				cardA.NativeMappings = []vcard.NativeMapping{{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 42, Field: "value", Kind: vcard.HandlingNative,
				}}
			}
		}

		// Card B has item2 before colliding item1, a different BDAY, and a duplicate PROP-ID=foo.
		cardB, err := vcard.ParseResourceEnvelope([]byte(
			"BEGIN:VCARD\r\nVERSION:4.0\r\nUID:b\r\nFN:Alex\r\n" +
				"item2.ADR:;;789 Pine Rd;Austin;TX;78701;USA\r\nitem2.X-ABLabel:Cabin\r\n" +
				"item1.URL;PROP-ID=foo:https://b.example.test\r\nitem1.X-ABLabel:Site\r\n" +
				"BDAY:19920810\r\nEND:VCARD\r\n"))
		require.NoError(t, err)

		merged, err := appendPreservedUnpublishedProperties(target, []store.VCardResourceEnvelopeRecord{
			{ID: 1, ResourceEnvelope: cardA},
			{ID: 2, ResourceEnvelope: cardB},
		})
		require.NoError(t, err)
		rendered, err := merged.PrepareWireRender(vcard.Version40)
		require.NoError(t, err)
		body := string(rendered.StoredBody)

		// item1.EMAIL keeps its companion item1.X-ABLabel:WorkEmail.
		assert.Contains(t, body, "item1.EMAIL:alex@example.test")
		assert.Contains(t, body, "item1.X-ABLabel:WorkEmail")
		// Card B's item2 stays item2, while Card B's colliding item1 moves to item3 (NOT item2!).
		assert.Contains(t, body, "item2.ADR:;;789 Pine Rd")
		assert.Contains(t, body, "item2.X-ABLabel:Cabin")
		assert.Contains(t, body, "item3.URL:https://b.example.test")
		assert.Contains(t, body, "item3.X-ABLabel:Site")
		// Only one BDAY and at most one PROP-ID=foo on URL.
		assert.Equal(t, 1, strings.Count(body, "BDAY:"))
		assert.Equal(t, 1, strings.Count(strings.ToUpper(body), "PROP-ID=FOO"))
	})

	t.Run("republish collision keep_local preserves native mappings and does not resurrect removed email", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		var collideCreate bool
		baseHandler := fixture.handler(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
				fixture.mu.Lock()
				shouldCollide := collideCreate
				collideCreate = false
				fixture.mu.Unlock()
				if shouldCollide {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("collision-keep@example.test", "Collision Keep", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)
		removable, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "remove-me@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, person.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Archived keep note\r\nEND:VCARD\r\n", 1)), `"ck-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		// Simulate a colliding remote card at the same href during republish.
		fixture.mu.Lock()
		collideCreate = true
		fixture.href = "/books/personal/" + person.VCardUID + ".vcf"
		fixture.etag = `"ck-remote-collision"`
		fixture.body = []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + person.VCardUID + "\r\nFN:Collision Keep\r\nN:Keep;Collision;;;\r\nEND:VCARD\r\n")
		fixture.mu.Unlock()

		_ = service.PublishPerson(ctx, person.ID)
		conflicts, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		require.Len(t, conflicts, 1)
		require.NoError(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))
		assert.Contains(t, string(fixture.body), "NOTE:Archived keep note")
		assert.Contains(t, string(fixture.body), "remove-me@example.test")

		// Unpublish again, remove the local email, and republish: the removed
		// email must NOT resurrect (proving native mappings survived keep_local),
		// while the archived note stays preserved.
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))
		require.NoError(t, st.SupersedePersonContactPointContext(ctx, person.ID, removable.Envelope.ID, nil))
		require.NoError(t, service.PublishPerson(ctx, person.ID))
		republished := string(fixture.body)
		assert.Contains(t, republished, "NOTE:Archived keep note")
		assert.NotContains(t, republished, "remove-me@example.test")
	})

	t.Run("refreshed republish conflict keeps archived note and native mappings", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		var collideCreate bool
		baseHandler := fixture.handler(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
				fixture.mu.Lock()
				shouldCollide := collideCreate
				collideCreate = false
				fixture.mu.Unlock()
				if shouldCollide {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("refresh-keep@example.test", "Refresh Keep", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)
		removable, err := st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "drop-after-refresh@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, person.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Refresh Archived Note\r\nEND:VCARD\r\n", 1)), `"rk-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		fixture.mu.Lock()
		collideCreate = true
		fixture.href = "/books/personal/" + person.VCardUID + ".vcf"
		fixture.etag = `"rk-remote-1"`
		fixture.body = []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + person.VCardUID + "\r\nFN:Refresh Keep\r\nN:Keep;Refresh;;;\r\nEND:VCARD\r\n")
		fixture.mu.Unlock()

		_ = service.PublishPerson(ctx, person.ID)
		conflicts, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		require.Len(t, conflicts, 1)

		// Another remote edit arrives, forcing conflict refresh before keep_local.
		fixture.setRemote([]byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:"+person.VCardUID+"\r\nFN:Refresh Keep Remote2\r\nN:Keep;Refresh;;;\r\nEND:VCARD\r\n"), `"rk-remote-2"`)
		err = service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal)
		require.ErrorIs(t, err, carddavrecord.ErrConflictStale)

		refreshed, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		require.Len(t, refreshed, 1)
		assert.Contains(t, string(refreshed[0].LocalBody), "NOTE:Refresh Archived Note",
			"refreshed conflict must retain archived unpublished note")

		require.NoError(t, service.ResolveConflict(ctx, refreshed[0].ID, ResolutionKeepLocal))
		assert.Contains(t, string(fixture.body), "NOTE:Refresh Archived Note")

		// Unpublish, remove the email, and republish: native mappings must have
		// survived conflict refresh + keep_local so the removed email stays gone.
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))
		require.NoError(t, st.SupersedePersonContactPointContext(ctx, person.ID, removable.Envelope.ID, nil))
		require.NoError(t, service.PublishPerson(ctx, person.ID))
		assert.Contains(t, string(fixture.body), "NOTE:Refresh Archived Note")
		assert.NotContains(t, string(fixture.body), "drop-after-refresh@example.test")
	})

	t.Run("republish conflict keep_remote retires archived note so next sync does not upload it", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		var collideCreate bool
		baseHandler := fixture.handler(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
				fixture.mu.Lock()
				shouldCollide := collideCreate
				collideCreate = false
				fixture.mu.Unlock()
				if shouldCollide {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("keep-remote@example.test", "Keep Remote", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, person.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Rejected Private Note\r\nEND:VCARD\r\n", 1)), `"kr-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		fixture.mu.Lock()
		collideCreate = true
		fixture.href = "/books/personal/" + person.VCardUID + ".vcf"
		fixture.etag = `"kr-remote-1"`
		fixture.body = []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + person.VCardUID + "\r\nFN:Keep Remote\r\nN:Remote;Keep;;;\r\nNOTE:Remote Canonical Note\r\nEND:VCARD\r\n")
		fixture.mu.Unlock()

		_ = service.PublishPerson(ctx, person.ID)
		conflicts, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		require.Len(t, conflicts, 1)

		// Immediate keep_remote (without another remote edit) must succeed and
		// retire archived unpublished details so the next sync stays clean.
		require.NoError(t, service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		assert.Contains(t, string(fixture.body), "NOTE:Remote Canonical Note")
		assert.NotContains(t, string(fixture.body), "NOTE:Rejected Private Note",
			"keep_remote must retire archived unpublished details")
	})

	t.Run("standalone profile merge without participants preserves exact split reversal", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		personA, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Standalone A"})
		require.NoError(t, err)
		personB, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Standalone B"})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personA.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=home:;;11 Standalone Way;Boston;MA;02101;USA\r\nEND:VCARD\r\n", 1)), `"sa-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personA.ID))

		require.NoError(t, service.PublishPerson(ctx, personB.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=work:;;22 Office Plaza;Seattle;WA;98101;USA\r\nEND:VCARD\r\n", 1)), `"sb-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personB.ID))

		personA, err = st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		personB, err = st.GetPersonContext(ctx, personB.ID)
		require.NoError(t, err)
		merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: personA.ID, AbsorbedID: personB.ID,
			ExpectedSurvivorRevision: personA.Revision, ExpectedAbsorbedRevision: personB.Revision,
			IdempotencyKey: "standalone-merge", Actor: "test",
		})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personA.ID))
		require.NoError(t, service.UnpublishPerson(ctx, personA.ID))

		personA, err = st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		splitRes, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: personA.ID, MergeID: merged.Merge.ID,
			ExpectedSourceRevision: personA.Revision,
			IdempotencyKey:         "standalone-split", Actor: "test",
		})
		require.NoError(t, err)
		require.True(t, splitRes.ExactReversal)

		previewA, err := service.PreviewPublication(ctx, personA.ID)
		require.NoError(t, err)
		assert.Contains(t, previewA.VCard, "11 Standalone Way")
		assert.NotContains(t, previewA.VCard, "22 Office Plaza")

		previewB, err := service.PreviewPublication(ctx, splitRes.NewPerson.ID)
		require.NoError(t, err)
		assert.Contains(t, previewB.VCard, "22 Office Plaza")
		assert.NotContains(t, previewB.VCard, "11 Standalone Way")
	})

	t.Run("partial split does not transfer consumed archived card and exact split keeps post-merge note", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pidA, err := st.EnsureParticipant("surv-pm@example.test", "Survivor PM", "example.test")
		require.NoError(t, err)
		personA, _, err := st.CreatePersonFromParticipantContext(ctx, pidA)
		require.NoError(t, err)
		pidB1, err := st.EnsureParticipant("abs-b1@example.test", "Absorbed B", "example.test")
		require.NoError(t, err)
		pidB2, err := st.EnsureParticipant("abs-b2@example.test", "Absorbed B", "example.test")
		require.NoError(t, err)
		_, err = st.LinkParticipants(pidB1, pidB2)
		require.NoError(t, err)
		personB, _, err := st.CreatePersonFromParticipantContext(ctx, pidB1)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personA.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=home:;;100 Survivor Ave;Denver;CO;80201;USA\r\nEND:VCARD\r\n", 1)), `"pm-a2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personA.ID))

		require.NoError(t, service.PublishPerson(ctx, personB.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=work:;;200 Absorbed Blvd;Miami;FL;33101;USA\r\nEND:VCARD\r\n", 1)), `"pm-b2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personB.ID))

		personA, err = st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		personB, err = st.GetPersonContext(ctx, personB.ID)
		require.NoError(t, err)
		merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: personA.ID, AbsorbedID: personB.ID,
			ExpectedSurvivorRevision: personA.Revision, ExpectedAbsorbedRevision: personB.Revision,
			IdempotencyKey: "partial-and-postmerge-merge", Actor: "test",
		})
		require.NoError(t, err)

		// Publish merged card, add a NEW post-merge note on the phone, sync, then unpublish.
		require.NoError(t, service.PublishPerson(ctx, personA.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Newly Synced Post-Merge Note\r\nEND:VCARD\r\n", 1)), `"pm-merged-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personA.ID))

		// Partial split selecting ONLY pidB1 (leaving pidB2 on survivor): must NOT
		// transfer personB's entire consumed archived card to the partial split person.
		personA, err = st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		partialSplit, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: personA.ID, MergeID: merged.Merge.ID,
			ExpectedSourceRevision: personA.Revision,
			ParticipantIDs:         []int64{pidB1},
			IdempotencyKey:         "partial-split-b1", Actor: "test",
		})
		require.NoError(t, err)
		require.False(t, partialSplit.ExactReversal)

		previewPartial, err := service.PreviewPublication(ctx, partialSplit.NewPerson.ID)
		require.NoError(t, err)
		assert.NotContains(t, previewPartial.VCard, "200 Absorbed Blvd",
			"partial split must not silently transfer ambiguous absorbed archived card")

		// Now split the remaining participant (pidB2) on a fresh exact-reversal
		// fixture to verify newly synced post-merge notes survive exact splits.
		pidC, err := st.EnsureParticipant("exact-surv@example.test", "Exact Surv", "example.test")
		require.NoError(t, err)
		personC, _, err := st.CreatePersonFromParticipantContext(ctx, pidC)
		require.NoError(t, err)
		pidD, err := st.EnsureParticipant("exact-abs@example.test", "Exact Abs", "example.test")
		require.NoError(t, err)
		personD, _, err := st.CreatePersonFromParticipantContext(ctx, pidD)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personC.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "item1.ADR;TYPE=home:;;300 Exact Surv St;Chicago;IL;60601;USA\r\nitem1.X-ABLabel:Office\r\nEND:VCARD\r\n", 1)), `"pm-c2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personC.ID))

		require.NoError(t, service.PublishPerson(ctx, personD.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "item1.ADR;TYPE=work:;;400 Exact Abs Rd;Portland;OR;97201;USA\r\nEND:VCARD\r\n", 1)), `"pm-d2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personD.ID))

		personC, err = st.GetPersonContext(ctx, personC.ID)
		require.NoError(t, err)
		personD, err = st.GetPersonContext(ctx, personD.ID)
		require.NoError(t, err)
		mergedCD, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: personC.ID, AbsorbedID: personD.ID,
			ExpectedSurvivorRevision: personC.Revision, ExpectedAbsorbedRevision: personD.Revision,
			IdempotencyKey: "exact-postmerge-merge", Actor: "test",
		})
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personC.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Post-Merge Conference Note\r\nitem9.ADR;TYPE=work:;;500 New Post-Merge Plaza;Denver;CO;80202;USA\r\nitem9.X-ABLabel:Office\r\nEND:VCARD\r\n", 1)), `"pm-cd-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personC.ID))

		personC, err = st.GetPersonContext(ctx, personC.ID)
		require.NoError(t, err)
		exactCD, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: personC.ID, MergeID: mergedCD.Merge.ID,
			ExpectedSourceRevision: personC.Revision,
			ParticipantIDs:         []int64{pidD},
			IdempotencyKey:         "exact-postmerge-split", Actor: "test",
		})
		require.NoError(t, err)
		require.True(t, exactCD.ExactReversal)

		previewC, err := service.PreviewPublication(ctx, personC.ID)
		require.NoError(t, err)
		assert.Contains(t, previewC.VCard, "300 Exact Surv St")
		assert.Contains(t, previewC.VCard, "Post-Merge Conference Note",
			"exact split must preserve newly synced post-merge notes on survivor")
		assert.Contains(t, previewC.VCard, "500 New Post-Merge Plaza")
		assert.Equal(t, 2, strings.Count(previewC.VCard, "X-ABLabel:Office"),
			"exact split must preserve the shared label on the new post-merge address")
		assert.NotContains(t, previewC.VCard, "400 Exact Abs Rd",
			"exact split must not leak absorbed pre-merge address onto survivor")

		previewD, err := service.PreviewPublication(ctx, exactCD.NewPerson.ID)
		require.NoError(t, err)
		assert.Contains(t, previewD.VCard, "400 Exact Abs Rd")
		assert.NotContains(t, previewD.VCard, "300 Exact Surv St")
		assert.NotContains(t, previewD.VCard, "Post-Merge Conference Note")
	})

	t.Run("conflict preview against v3 card preserves archived v4 text dates and initial participant email", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		var collideCreate bool
		baseHandler := fixture.handler(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
				fixture.mu.Lock()
				shouldCollide := collideCreate
				collideCreate = false
				fixture.mu.Unlock()
				if shouldCollide {
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(server.Close)
		service, st, book := newPullService(t, server, false)
		_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = '["3.0","4.0"]' WHERE id = ?`), book.ID)
		require.NoError(t, err)

		pid, err := st.EnsureParticipant("v4-conflict-initial@example.test", "V4 Conflict", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)

		// Publish then sync a v4 card with text BDAY and ANNIVERSARY, then unpublish it.
		require.NoError(t, service.PublishPerson(ctx, person.ID))
		href := "/books/personal/" + person.VCardUID + ".vcf"
		v4Card := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + person.VCardUID +
			"\r\nFN:V4 Conflict\r\nBDAY;VALUE=text:circa 1982\r\nANNIVERSARY;VALUE=date:20190910\r\nEND:VCARD\r\n")
		fixture.setRemote(v4Card, `"v4c-2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		// Collide on republish with a v3 remote card that omits the participant email.
		fixture.mu.Lock()
		collideCreate = true
		fixture.href = href
		fixture.etag = `"v4c-remote-v3"`
		fixture.body = []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + person.VCardUID + "\r\nFN:V4 Conflict Remote\r\nN:Conflict;V4;;;\r\nEND:VCARD\r\n")
		fixture.mu.Unlock()
		_ = service.PublishPerson(ctx, person.ID)

		conflicts, err := service.ListConflicts(ctx)
		require.NoError(t, err)
		require.Len(t, conflicts, 1)
		preview, err := service.PreviewConflictPublication(ctx, conflicts[0].ID)
		require.NoError(t, err)
		assert.Contains(t, preview.VCard, "VERSION:4.0")
		assert.Contains(t, preview.VCard, "circa 1982")
		assert.Contains(t, preview.VCard, "ANNIVERSARY")
		assert.Contains(t, preview.VCard, "v4-conflict-initial@example.test")

		// A v3-only book must never emit VERSION:4.0 even with an archived v4 envelope.
		_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = '["3.0"]' WHERE id = ?`), book.ID)
		require.NoError(t, err)
		v3Preview, err := service.PreviewConflictPublication(ctx, conflicts[0].ID)
		require.NoError(t, err)
		assert.Contains(t, v3Preview.VCard, "VERSION:3.0")
		assert.NotContains(t, v3Preview.VCard, "VERSION:4.0")

		// Case-insensitive contact deduplication against a domain-capitalized
		// existing email must not emit a duplicate EMAIL property.
		envWithCap, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:dedup\r\nFN:Dedup\r\nEMAIL:v4-conflict-initial@Example.TEST\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		deduped, err := appendParticipantContacts(envWithCap, []store.CardDAVParticipantContact{{
			ParticipantID: pid, Kind: store.ContactAddressEmail, Value: "v4-conflict-initial@example.test",
		}})
		require.NoError(t, err)
		dedupRendered, err := deduped.PrepareWireRender(vcard.Version40)
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(dedupRendered.StoredBody), "EMAIL:"))
	})

	t.Run("splits shared target native groups and enforces RFC 6350 ALTID singletons", func(t *testing.T) {
		t.Parallel()
		target, err := vcard.ParseResourceEnvelope([]byte(
			"BEGIN:VCARD\r\nVERSION:4.0\r\nUID:split-group\r\nFN:Group Test\r\n" +
				"item1.EMAIL:first@example.test\r\nitem1.EMAIL:second@example.test\r\n" +
				"BDAY:19900101\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		rowID := int64(10)
		for _, occ := range target.PropertyTree {
			if occ.Property.Name == "EMAIL" {
				target.NativeMappings = append(target.NativeMappings, vcard.NativeMapping{
					Identity: occ.Identity, Table: "person_contact_points", RowID: rowID, Field: "value", Kind: vcard.HandlingNative,
				})
				rowID++
			}
		}

		cardA, err := vcard.ParseResourceEnvelope([]byte(
			"BEGIN:VCARD\r\nVERSION:4.0\r\nUID:a\r\nFN:Group Test\r\n" +
				"item1.EMAIL:first@example.test\r\nitem1.X-ABLabel:WorkLabel\r\n" +
				"BDAY;ALTID=1:19910202\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		for _, occ := range cardA.PropertyTree {
			if occ.Property.Name == "EMAIL" {
				cardA.NativeMappings = []vcard.NativeMapping{{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 10, Field: "value", Kind: vcard.HandlingNative,
				}}
			}
		}
		cardB, err := vcard.ParseResourceEnvelope([]byte(
			"BEGIN:VCARD\r\nVERSION:4.0\r\nUID:b\r\nFN:Group Test\r\n" +
				"item1.EMAIL:second@example.test\r\nitem1.X-ABLabel:HomeLabel\r\n" +
				"ANNIVERSARY;ALTID=1;LANGUAGE=en:20200615\r\n" +
				"ANNIVERSARY;ALTID=1;LANGUAGE=fr:20200615\r\n" +
				"ANNIVERSARY;ALTID=2:20210716\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		for _, occ := range cardB.PropertyTree {
			if occ.Property.Name == "EMAIL" {
				cardB.NativeMappings = []vcard.NativeMapping{{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 11, Field: "value", Kind: vcard.HandlingNative,
				}}
			}
		}
		cardC, err := vcard.ParseResourceEnvelope([]byte(
			"BEGIN:VCARD\r\nVERSION:4.0\r\nUID:c\r\nFN:Group Test\r\n" +
				"ANNIVERSARY;ALTID=1:20150505\r\nEND:VCARD\r\n"))
		require.NoError(t, err)

		merged, err := appendPreservedUnpublishedProperties(target, []store.VCardResourceEnvelopeRecord{
			{ID: 1, ResourceEnvelope: cardA},
			{ID: 2, ResourceEnvelope: cardB},
			{ID: 3, ResourceEnvelope: cardC},
		})
		require.NoError(t, err)
		rendered, err := merged.PrepareWireRender(vcard.Version40)
		require.NoError(t, err)
		body := string(rendered.StoredBody)

		// Target has two shared item1.EMAIL properties; each gets its own distinct
		// group when preserved companions attach, including a one-sided label.
		assert.Contains(t, body, "item2.EMAIL:first@example.test")
		assert.Contains(t, body, "item2.X-ABLabel:WorkLabel")
		assert.Contains(t, body, "item3.EMAIL:second@example.test")
		assert.Contains(t, body, "item3.X-ABLabel:HomeLabel")
		// BDAY already on target -> BDAY;ALTID=1 must NOT be added.
		assert.Equal(t, 1, strings.Count(body, "BDAY"))
		assert.NotContains(t, body, "19910202")
		// Card B's ALTID=1 pair is allowed, ALTID=2 is dropped, and Card C's colliding ALTID=1 is dropped.
		assert.Contains(t, body, "20200615")
		assert.NotContains(t, body, "20210716")
		assert.NotContains(t, body, "20150505")

		// One-sided label only on first@ must split first@ away from second@.
		oneSided, err := appendPreservedUnpublishedProperties(target, []store.VCardResourceEnvelopeRecord{
			{ID: 1, ResourceEnvelope: cardA},
		})
		require.NoError(t, err)
		oneSidedWire, err := oneSided.PrepareWireRender(vcard.Version40)
		require.NoError(t, err)
		oneSidedBody := string(oneSidedWire.StoredBody)
		assert.Contains(t, oneSidedBody, "item2.EMAIL:first@example.test")
		assert.Contains(t, oneSidedBody, "item2.X-ABLabel:WorkLabel")
		assert.Contains(t, oneSidedBody, "item1.EMAIL:second@example.test")
		assert.NotContains(t, oneSidedBody, "item1.X-ABLabel")
	})
}
