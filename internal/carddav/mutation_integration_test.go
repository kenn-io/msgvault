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

func TestPublishNewPersonCreateConflictKeepLocalAndKeepRemote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		syncFirst   bool
		choice      ResolutionChoice
		wantNote    bool
		wantOrgOnce bool
	}{
		{name: "sync then keep_local does not double lines", syncFirst: true, choice: ResolutionKeepLocal, wantOrgOnce: true},
		{name: "keep_remote before sync succeeds", syncFirst: false, choice: ResolutionKeepRemote, wantNote: true},
		{name: "keep_remote after sync succeeds", syncFirst: true, choice: ResolutionKeepRemote, wantNote: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			ctx := t.Context()
			fixture := &mutationFixture{
				reportCurrent: true,
				exactGet:      true,
				rewritePut: strings.NewReplacer(
					"END:VCARD\r\n", "NOTE:Added by server\r\nEND:VCARD\r\n",
				),
			}
			server := httptest.NewServer(fixture.handler(t))
			t.Cleanup(server.Close)
			service, st, _ := newPullService(t, server, false)

			person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Sam Low"})
			require.NoError(err)
			_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "sam@example.com",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeTokens: []string{"home"}},
			})
			require.NoError(err)
			_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550802",
				Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeTokens: []string{"cell"}},
			})
			require.NoError(err)
			org, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: "Acme"})
			require.NoError(err)
			_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{
				PersonID: person.ID, OrganizationID: org.ID,
				IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
			})
			require.NoError(err)

			err = service.PublishPerson(ctx, person.ID)
			require.ErrorIs(err, ErrCardDAVConflictPending)

			if tc.syncFirst {
				_, err = service.Sync(ctx, SyncOptions{Full: true})
				require.NoError(err)
			}

			conflicts, err := service.ListConflicts(ctx)
			require.NoError(err)
			require.Len(conflicts, 1)

			// Verify conflict detail exposes the differing NOTE property even though FN/EMAIL/TEL match.
			view, err := service.GetConflictView(ctx, conflicts[0].ID)
			require.NoError(err)
			require.NotEmpty(view.Differences)
			assert.Equal("NOTE", view.Differences[0].Property)
			assert.Empty(view.Differences[0].Local)
			assert.Equal([]string{"Added by server"}, view.Differences[0].Remote)

			// Clear rewritePut before resolving keep_local so the server stores what keep_local sends.
			fixture.mu.Lock()
			fixture.rewritePut = nil
			fixture.mu.Unlock()

			require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, tc.choice))
			remaining, err := service.ListConflicts(ctx)
			require.NoError(err)
			assert.Empty(remaining)

			body := string(fixture.body)
			assert.Equal(1, strings.Count(body, "sam@example.com"), "EMAIL must not be doubled:\n%s", body)
			assert.Equal(1, strings.Count(body, "+12025550802"), "TEL must not be doubled:\n%s", body)
			assert.Equal(1, strings.Count(body, "ORG:Acme"), "ORG must not be doubled:\n%s", body)
			assert.Equal(1, strings.Count(body, "FN:Sam Low"), "FN must not be doubled:\n%s", body)
			if tc.wantNote {
				assert.Contains(body, "NOTE:Added by server")
			}
		})
	}
}

func TestPublishReplacesImportedJobBirthdayAndPreservesImportedNote(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	card := importedContactCard("4.0",
		"FN:Ann Diaz\r\nORG:Acme\r\nTITLE:Lead\r\nBDAY;VALUE=date:19900101\r\nNOTE:Old note")
	fixture, service, st, personID := publishedImportFixture(t, card)

	org, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: "Globex"})
	require.NoError(err)
	_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{
		PersonID: personID, OrganizationID: org.ID, Title: new("Director"),
		IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.AddPersonDateContext(ctx, personID, store.PersonDateInput{
		DateKind: store.PersonDateBirthday,
		Date:     store.PartialDate{Year: new(1991), Month: new(2), Day: new(2)},
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("New note")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)

	require.NoError(service.ReconcilePublications(ctx))
	body := string(fixture.body)
	assert.Contains(body, "ORG:Globex\r\n")
	assert.NotContains(body, "ORG:Acme")
	assert.Contains(body, "TITLE:Director\r\n")
	assert.NotContains(body, "TITLE:Lead")
	assert.Equal(1, strings.Count(body, "BDAY"))
	assert.Contains(body, "19910202")
	assert.NotContains(body, "19900101")
	assert.Contains(body, "NOTE:New note\r\n")
	assert.Contains(body, "NOTE:Old note\r\n", "publishing a local note must not overwrite an unmapped imported NOTE")
}

func TestPublishRenameClearsStaleNAndV3AddsN(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	renameProfile := func(t *testing.T, st *store.Store, personID int64, nextName string) {
		t.Helper()
		require := require.New(t)
		profile, err := st.GetPersonProfileContext(ctx, personID)
		require.NoError(err)
		var supersede []int64
		for _, n := range profile.Names {
			if n.NameKind == store.PersonNameFormatted {
				supersede = append(supersede, n.Envelope.ID)
			}
		}
		_, err = st.ApplyPersonProfilePatchContext(ctx, personID, profile.Person.Revision, store.PersonProfilePatch{
			Names: &store.PersonNamePatch{
				Add: []store.PersonNameInput{{
					NameKind:      store.PersonNameFormatted,
					Formatted:     &nextName,
					OriginalValue: nextName,
					Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				}},
				Supersede: supersede,
			},
		})
		require.NoError(err)
	}

	t.Run("vCard 3.0 rename updates stale N", func(t *testing.T) {
		t.Parallel()
		require := require.New(t)
		assert := assert.New(t)
		card := importedContactCard("3.0", "FN:Ann Diaz\r\nN:Diaz;Ann;;;")
		fixture, service, st, personID := publishedImportFixture(t, card)

		renameProfile(t, st, personID, "Ann Smith")

		require.NoError(service.ReconcilePublications(ctx))
		body := string(fixture.body)
		assert.Contains(body, "FN:Ann Smith\r\n")
		assert.Contains(body, "N:;Ann Smith;;;\r\n")
		assert.NotContains(body, "Diaz")
	})

	t.Run("vCard 4.0 rename removes stale N", func(t *testing.T) {
		t.Parallel()
		require := require.New(t)
		assert := assert.New(t)
		card := importedContactCard("4.0", "FN:Ann Diaz\r\nN:Diaz;Ann;;;")
		fixture, service, st, personID := publishedImportFixture(t, card)

		renameProfile(t, st, personID, "Ann Smith")

		require.NoError(service.ReconcilePublications(ctx))
		body := string(fixture.body)
		assert.Contains(body, "FN:Ann Smith\r\n")
		assert.NotContains(body, "Diaz")
	})

	t.Run("new vCard 3.0 card includes N", func(t *testing.T) {
		t.Parallel()
		require := require.New(t)
		assert := assert.New(t)
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, book := newPullService(t, server, false)
		_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = '["3.0"]' WHERE id = ?`), book.ID)
		require.NoError(err)

		person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Ann Smith"})
		require.NoError(err)
		require.NoError(service.PublishPerson(ctx, person.ID))
		body := string(fixture.body)
		assert.Contains(body, "VERSION:3.0\r\n")
		assert.Contains(body, "FN:Ann Smith\r\n")
		assert.Contains(body, "N:;Ann Smith;;;\r\n")
	})
}

func TestCardDAVKeepRemotePreservesUnimportedOrgAndNoteAcrossFullSync(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{
		reportCurrent: true,
		exactGet:      true,
		rewritePut: strings.NewReplacer(
			"ORG:Acme", "ORG:Globex",
			"NOTE:Local note", "NOTE:Remote note",
		),
	}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Sam Low"})
	require.NoError(err)
	acme, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: "Acme"})
	require.NoError(err)
	emp, err := st.AddEmploymentContext(ctx, store.EmploymentInput{
		PersonID: person.ID, OrganizationID: acme.ID,
		IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local note")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)

	err = service.PublishPerson(ctx, person.ID)
	require.ErrorIs(err, ErrCardDAVConflictPending)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	fixture.mu.Lock()
	fixture.rewritePut = nil
	putsBefore := fixture.puts
	fixture.mu.Unlock()

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)

	fixture.mu.Lock()
	bodyAfterSync := string(fixture.body)
	putsAfterSync := fixture.puts
	fixture.mu.Unlock()
	assert.Equal(putsBefore, putsAfterSync, "keep_remote followed by full sync must not overwrite remote ORG/NOTE")
	assert.Contains(bodyAfterSync, "ORG:Globex")
	assert.Contains(bodyAfterSync, "NOTE:Remote note")
	assert.NotContains(bodyAfterSync, "ORG:Acme")
	assert.NotContains(bodyAfterSync, "NOTE:Local note")

	// A later local edit to employment replaces the accepted remote ORG in place.
	initech, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: "Initech"})
	require.NoError(err)
	_, err = st.UpdateEmploymentContext(ctx, emp.ID, emp.Revision, store.EmploymentInput{
		PersonID: person.ID, OrganizationID: initech.ID,
		IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.ReconcilePublications(ctx))

	fixture.mu.Lock()
	bodyAfterEdit := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(bodyAfterEdit, "ORG:Initech")
	assert.NotContains(bodyAfterEdit, "ORG:Globex")
	assert.Equal(1, strings.Count(bodyAfterEdit, "ORG:"))
	assert.Contains(bodyAfterEdit, "NOTE:Remote note")
}

func TestCardDAVCreateConflictLocalEditDoesNotAbsorbRemoteNote(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{
		reportCurrent: true,
		exactGet:      true,
		rewritePut: strings.NewReplacer(
			"END:VCARD\r\n", "NOTE:Server only residue\r\nEND:VCARD\r\n",
		),
	}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Sam Low"})
	require.NoError(err)
	err = service.PublishPerson(ctx, person.ID)
	require.ErrorIs(err, ErrCardDAVConflictPending)

	// Make an unrelated local edit during the unresolved create conflict.
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressURL, OriginalValue: "https://sam.example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)

	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	fixture.mu.Lock()
	fixture.rewritePut = nil
	fixture.mu.Unlock()

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))
	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "https://sam.example.test")
	assert.NotContains(body, "Server only residue", "keep_local after local edit during create conflict must not absorb remote-only NOTE")
}

func TestCardDAVKeepRemotePreservesBothNotesAndAllowsSecondRemoteEdit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	card := importedContactCard("4.0", "FN:Ann Diaz\r\nNOTE:First note\r\nNOTE:Unrelated note")
	fixture, service, st, personID := publishedImportFixture(t, card)
	fixture.mu.Lock()
	fixture.exactGet = true
	fixture.reportCurrent = true
	fixture.mu.Unlock()

	// Publish first local note (replaces "First note", preserves "Unrelated note").
	_, err := st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v1")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.ReconcilePublications(ctx))
	require.Contains(string(fixture.body), "NOTE:Local v1")
	require.Contains(string(fixture.body), "NOTE:Unrelated note")

	// Edit local note again without publishing yet, and make an unrelated remote edit.
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v2")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	remoteEdit := bytes.Replace(fixture.body, []byte("END:VCARD\r\n"), []byte("URL:https://remote.example\r\nEND:VCARD\r\n"), 1)
	fixture.setRemote(remoteEdit, `"remote-edit-1"`)

	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	body := string(fixture.body)
	assert.Contains(body, "NOTE:Local v1", "keep_remote must not delete previously published note")
	assert.Contains(body, "NOTE:Unrelated note", "keep_remote must not delete unrelated note")
	assert.NotContains(body, "NOTE:Local v2")

	// A second remote edit to the accepted note must also succeed with keep_remote (no ErrRemoteProtected).
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v3")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	remoteEdit2 := bytes.Replace(fixture.body, []byte("NOTE:Local v1"), []byte("NOTE:Remote v2"), 1)
	fixture.setRemote(remoteEdit2, `"remote-edit-2"`)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err = service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)
	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))

	// A subsequent local edit replaces the accepted note without erasing "Unrelated note".
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v4")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.ReconcilePublications(ctx))
	body = string(fixture.body)
	assert.Contains(body, "NOTE:Local v4")
	assert.Contains(body, "NOTE:First note", "subsequent local edit must preserve first imported note")
	assert.Contains(body, "NOTE:Unrelated note", "subsequent local edit must preserve unrelated note")
}

func TestCardDAVKeepRemoteDoesNotReplayRemovedOrReplacedFields(t *testing.T) {
	t.Parallel()
	t.Run("create collision removes note and email and replaces phone and url", func(t *testing.T) {
		t.Parallel()
		require := require.New(t)
		assert := assert.New(t)
		ctx := t.Context()

		fixture := &mutationFixture{
			reportCurrent: true,
			exactGet:      true,
			rewritePut: strings.NewReplacer(
				"EMAIL:local@example.test\r\n", "",
				"TEL:+12025550111\r\n", "TEL:+12025550222\r\n",
				"URL:https://local.example.test\r\n", "URL:https://remote.example.test\r\n",
				"NOTE:Local Note\r\n", "",
			),
		}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Sam Low"})
		require.NoError(err)
		_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "local@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
		_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressPhone, OriginalValue: "+12025550111",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
		_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressURL, OriginalValue: "https://local.example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
		_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
			Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local Note")},
			Source: store.ProvenanceUser,
		})
		require.NoError(err)

		err = service.PublishPerson(ctx, person.ID)
		require.ErrorIs(err, ErrCardDAVConflictPending)
		conflicts, err := service.ListConflicts(ctx)
		require.NoError(err)
		require.Len(conflicts, 1)

		fixture.mu.Lock()
		fixture.rewritePut = nil
		putsBefore := fixture.puts
		fixture.mu.Unlock()

		require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(err)

		fixture.mu.Lock()
		putsAfter := fixture.puts
		body := string(fixture.body)
		fixture.mu.Unlock()
		assert.Equal(putsBefore, putsAfter, "keep_remote followed by full sync must not replay rejected local fields")
		assert.NotContains(body, "local@example.test")
		assert.Contains(body, "TEL:+12025550222")
		assert.NotContains(body, "+12025550111")
		assert.Contains(body, "URL:https://remote.example.test")
		assert.NotContains(body, "https://local.example.test")
		assert.NotContains(body, "NOTE:")
	})

	t.Run("existing publication rejects local title and note edits", func(t *testing.T) {
		t.Parallel()
		require := require.New(t)
		assert := assert.New(t)
		ctx := t.Context()

		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Sam Low"})
		require.NoError(err)
		org, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{Name: "Acme"})
		require.NoError(err)
		emp, err := st.AddEmploymentContext(ctx, store.EmploymentInput{
			PersonID: person.ID, OrganizationID: org.ID, Title: new("Old Title"),
			IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
		})
		require.NoError(err)
		_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
			Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Old Note")},
			Source: store.ProvenanceUser,
		})
		require.NoError(err)
		require.NoError(service.PublishPerson(ctx, person.ID))

		// Local edits TITLE in place and replaces NOTE; remote adds a URL while keeping Old Title and Old Note.
		_, err = st.UpdateEmploymentContext(ctx, emp.ID, emp.Revision, store.EmploymentInput{
			PersonID: person.ID, OrganizationID: org.ID, Title: new("Rejected Local Title"),
			IsCurrent: new(true), IsPrimary: new(true), Source: store.ProvenanceUser,
		})
		require.NoError(err)
		_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
			Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Rejected Local Note")},
			Source: store.ProvenanceUser,
		})
		require.NoError(err)
		remoteCard := bytes.Replace(fixture.body, []byte("END:VCARD\r\n"), []byte("URL:https://remote.example.test\r\nEND:VCARD\r\n"), 1)
		fixture.setRemote(remoteCard, `"remote-url"`)

		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(err)
		conflicts, err := service.ListConflicts(ctx)
		require.NoError(err)
		require.Len(conflicts, 1)

		fixture.mu.Lock()
		putsBefore := fixture.puts
		fixture.mu.Unlock()

		require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(err)

		fixture.mu.Lock()
		putsAfter := fixture.puts
		body := string(fixture.body)
		fixture.mu.Unlock()
		assert.Equal(putsBefore, putsAfter, "keep_remote must not replay rejected local title/note edits")
		assert.Contains(body, "TITLE:Old Title")
		assert.NotContains(body, "Rejected Local Title")
		assert.Contains(body, "NOTE:Old Note")
		assert.NotContains(body, "Rejected Local Note")
	})
}

func TestCardDAVCreateConflictLocalEditKeepsPromotedParticipantContacts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{
		reportCurrent: true,
		exactGet:      true,
		rewritePut: strings.NewReplacer(
			"END:VCARD\r\n", "NOTE:Server only residue\r\nEND:VCARD\r\n",
		),
	}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	emailPID, err := st.EnsureParticipant("sam@example.test", "Sam Low", "example.test")
	require.NoError(err)
	phonePID, err := st.EnsurePhoneParticipantContext(ctx, "+12025550199", "Sam Low")
	require.NoError(err)
	_, err = st.LinkParticipants(emailPID, phonePID)
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, emailPID)
	require.NoError(err)

	err = service.PublishPerson(ctx, person.ID)
	require.ErrorIs(err, ErrCardDAVConflictPending)

	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressURL, OriginalValue: "https://sam.example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)

	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	fixture.mu.Lock()
	fixture.rewritePut = nil
	fixture.mu.Unlock()

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "sam@example.test", "promoted participant email must survive create-conflict keep_local")
	assert.Contains(body, "+12025550199", "promoted participant phone must survive create-conflict keep_local")
	assert.Equal(1, strings.Count(body, "https://sam.example.test"), "subsequent sync must not duplicate URL")
	assert.NotContains(body, "Server only residue")
}

func TestLegacyCustomFNMappingDoesNotBypassInferenceApproval(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{reportCurrent: true, exactGet: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name: "Curated Name", Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "inferred@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
	})
	require.NoError(err)

	// Simulate a legacy custom attribute definition bound to FN (predating #4266).
	def, err := st.CreateAttributeDefinitionContext(ctx, store.AttributeDefinitionInput{
		UniversalID:   "example.test/person/legacy_fn",
		ObjectType:    store.AttributeObjectPerson,
		Slug:          "legacy_fn",
		Label:         "Legacy FN",
		FieldType:     store.AttributeFieldText,
		ValueType:     store.AttributeValueText,
		Cardinality:   store.AttributeCardinalitySingle,
		Ownership:     store.AttributeOwnershipUser,
		APIMutable:    true,
		VCardProperty: new("X-LEGACY-FN"),
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE attribute_definitions SET vcard_property = 'FN' WHERE id = ?`), def.ID)
	require.NoError(err)
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: "legacy_fn",
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Legacy Custom FN")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)

	preview, err := service.PreviewPublication(ctx, person.ID)
	require.NoError(err)
	require.True(preview.ReviewRequired)
	require.NoError(service.PublishReviewedPerson(ctx, person.ID, preview.ApprovalToken))

	// Clear curated name so FN falls back to the inferred email address.
	p, err := st.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(ctx, person.ID, p.Revision, nil)
	require.NoError(err)
	names, err := st.ListPersonNamesContext(ctx, person.ID, true)
	require.NoError(err)
	for _, n := range names {
		require.NoError(st.SupersedePersonNameContext(ctx, person.ID, n.Envelope.ID, nil))
	}

	preview, err = service.PreviewPublication(ctx, person.ID)
	require.NoError(err)
	assert.True(preview.ReviewRequired, "removing curated name with legacy custom FN must still require fresh inference approval")
}

func TestCardDAVTwoSuccessiveNoteEditsThenKeepRemotePreservesUnrelatedNote(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	card := importedContactCard("4.0", "FN:Ann Diaz\r\nNOTE:Imported one\r\nNOTE:Unrelated note")
	fixture, service, st, personID := publishedImportFixture(t, card)
	fixture.mu.Lock()
	fixture.exactGet = true
	fixture.reportCurrent = true
	fixture.mu.Unlock()

	for _, text := range []string{"Local v1", "Local v2"} {
		_, err := st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
			Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new(text)},
			Source: store.ProvenanceUser,
		})
		require.NoError(err)
		require.NoError(service.ReconcilePublications(ctx))
	}
	require.Contains(string(fixture.body), "NOTE:Local v2")
	require.Contains(string(fixture.body), "NOTE:Unrelated note")

	// Third local edit during an unrelated remote edit, resolved with keep_remote.
	_, err := st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v3")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	remoteEdit := bytes.Replace(fixture.body, []byte("END:VCARD\r\n"), []byte("URL:https://remote.example\r\nEND:VCARD\r\n"), 1)
	fixture.setRemote(remoteEdit, `"remote-edit-after-v2"`)

	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)
	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))

	// Fourth local edit must replace "Local v2", NOT "Unrelated note".
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v4")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.ReconcilePublications(ctx))
	body := string(fixture.body)
	assert.Contains(body, "NOTE:Local v4")
	assert.Contains(body, "NOTE:Imported one", "fourth edit must preserve first imported note")
	assert.Contains(body, "NOTE:Unrelated note", "fourth edit must preserve unrelated note")
	assert.NotContains(body, "NOTE:Local v2", "fourth edit must replace the previously published note")
}

func TestCardDAVCreateConflictInferredApprovalAndSyncKeepPromotedContacts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{
		reportCurrent: true,
		exactGet:      true,
		rewritePut: strings.NewReplacer(
			"END:VCARD\r\n", "NOTE:Server only residue\r\nEND:VCARD\r\n",
		),
	}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	emailPID, err := st.EnsureParticipant("sam@example.test", "Sam Low", "example.test")
	require.NoError(err)
	phonePID, err := st.EnsurePhoneParticipantContext(ctx, "+12025550199", "Sam Low")
	require.NoError(err)
	_, err = st.LinkParticipants(emailPID, phonePID)
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, emailPID)
	require.NoError(err)

	err = service.PublishPerson(ctx, person.ID)
	require.ErrorIs(err, ErrCardDAVConflictPending)

	// Add an inferred URL during the unresolved create conflict, then approve conflict publication.
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressURL, OriginalValue: "https://sam.example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment},
	})
	require.NoError(err)
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)

	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	preview, err := service.PreviewConflictPublication(ctx, conflicts[0].ID)
	require.NoError(err)
	assert.Contains(preview.VCard, "sam@example.test")
	assert.Contains(preview.VCard, "+12025550199")
	assert.Contains(preview.VCard, "https://sam.example.test")
	assert.NotContains(preview.VCard, "Server only residue")

	fixture.mu.Lock()
	fixture.rewritePut = nil
	fixture.mu.Unlock()

	require.NoError(service.ApproveConflictPublication(ctx, conflicts[0].ID, preview.ApprovalToken))
	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepLocal))

	// A following full sync must not duplicate the URL or lose promoted contacts.
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "sam@example.test")
	assert.Contains(body, "+12025550199")
	assert.Equal(1, strings.Count(body, "https://sam.example.test"))
	assert.NotContains(body, "Server only residue")
}

func TestCardDAVKeepRemoteDoesNotReplayRejectedTypedNames(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{
		reportCurrent: true,
		exactGet:      true,
		rewritePut: strings.NewReplacer(
			"FN:Local Formatted", "FN:Remote Formatted",
			"N:;Local Formatted;;;", "N:;Remote Formatted;;;",
			"NICKNAME:LocalNick", "NICKNAME:RemoteNick",
		),
	}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Local Formatted"})
	require.NoError(err)
	_, err = st.AddPersonNameContext(ctx, person.ID, store.PersonNameInput{
		NameKind: store.PersonNameNickname, Formatted: new("LocalNick"), OriginalValue: "LocalNick",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	err = service.PublishPerson(ctx, person.ID)
	require.ErrorIs(err, ErrCardDAVConflictPending)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	fixture.mu.Lock()
	fixture.rewritePut = nil
	putsBefore := fixture.puts
	fixture.mu.Unlock()

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)

	fixture.mu.Lock()
	putsAfter := fixture.puts
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Equal(putsBefore, putsAfter, "keep_remote must not replay rejected FN or NICKNAME")
	assert.Contains(body, "FN:Remote Formatted")
	assert.NotContains(body, "Local Formatted")
	assert.Contains(body, "NICKNAME:RemoteNick")
	assert.NotContains(body, "LocalNick")
}

func TestCardDAVKeepRemotePreservesParticipantEmailWhenSavedEmailSuppressed(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{reportCurrent: true, exactGet: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	pid, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
	require.NoError(err)
	require.NoError(service.PublishPerson(ctx, person.ID))
	require.Contains(string(fixture.body), "EMAIL:alex@example.test")

	// Add a saved contact point with the same email and TYPE=work, while the
	// server receives an unrelated remote edit to trigger a conflict.
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "alex@example.test",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeTokens: []string{"work"}},
	})
	require.NoError(err)
	fixture.mu.Lock()
	fixture.body = []byte(strings.Replace(string(fixture.body), "END:VCARD", "NOTE:Remote note\r\nEND:VCARD", 1))
	fixture.etag = `"etag-remote-note"`
	fixture.mu.Unlock()

	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)

	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "EMAIL:alex@example.test", "suppressed saved email must not delete bound participant email")
}

func TestCardDAVKeepRemoteDoesNotSuppressUnreviewedPostConflictEdit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{reportCurrent: true, exactGet: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Pat Edit"})
	require.NoError(err)
	require.NoError(service.PublishPerson(ctx, person.ID))

	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Reviewed conflict note")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	fixture.mu.Lock()
	fixture.body = []byte(strings.Replace(string(fixture.body), "END:VCARD", "NOTE:Server note\r\nEND:VCARD", 1))
	fixture.etag = `"etag-server-note"`
	fixture.mu.Unlock()

	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)

	// Add a brand-new local email AFTER the conflict was recorded, then accept
	// the remote side of the reviewed conflict.
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "after-review@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))
	require.NoError(service.ReconcilePublications(ctx))

	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "NOTE:Server note")
	assert.NotContains(body, "Reviewed conflict note", "reviewed conflict note must remain suppressed")
	assert.Contains(body, "EMAIL:after-review@example.test", "local edit made after conflict capture must not be suppressed")
}

func TestCardDAVKeepRemoteCustomAttributeDoesNotStealNoteReleasedIdentity(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	fixture := &mutationFixture{reportCurrent: true, exactGet: true}
	server := httptest.NewServer(fixture.handler(t))
	t.Cleanup(server.Close)
	service, st, _ := newPullService(t, server, false)

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Nora Note"})
	require.NoError(err)
	hobbyDef, err := st.CreateAttributeDefinitionContext(ctx, store.AttributeDefinitionInput{
		UniversalID: "test:person:hobby",
		ObjectType:  store.AttributeObjectPerson, Slug: "hobby", Label: "Hobby",
		ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText,
		VCardProperty: new("X-HOBBY"), APIMutable: true, UIEditable: true,
	})
	require.NoError(err)
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v1")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: hobbyDef.Slug,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Chess")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.PublishPerson(ctx, person.ID))

	// Replace both locally and remotely so both enter keep_remote suppression,
	// with an unrelated second NOTE on the server.
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v2")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: hobbyDef.Slug,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Go")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)

	fixture.mu.Lock()
	fixture.body = []byte(strings.Replace(string(fixture.body), "END:VCARD", "NOTE:Unrelated server note\r\nEND:VCARD", 1))
	fixture.etag = `"etag-both-conflict"`
	fixture.mu.Unlock()

	_, err = service.Sync(ctx, SyncOptions{Full: true})
	require.NoError(err)
	conflicts, err := service.ListConflicts(ctx)
	require.NoError(err)
	require.Len(conflicts, 1)
	require.NoError(service.ResolveConflict(ctx, conflicts[0].ID, ResolutionKeepRemote))

	// Editing the local NOTE again must reclaim NOTE:Local v1 cleanly without
	// colliding with X-HOBBY or overwriting NOTE:Unrelated server note.
	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: person.ID, DefinitionSlug: store.AttributeSlugNotes,
		Value:  store.AttributeValue{Type: store.AttributeValueText, Text: new("Local v3")},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	require.NoError(service.ReconcilePublications(ctx))

	fixture.mu.Lock()
	body := string(fixture.body)
	fixture.mu.Unlock()
	assert.Contains(body, "NOTE:Local v3")
	assert.Contains(body, "NOTE:Unrelated server note")
	assert.NotContains(body, "NOTE:Local v1", "lifted NOTE suppression must reclaim its own released NOTE line")
	assert.Equal(2, strings.Count(body, "NOTE:"))
}
