package carddav

import (
	"bytes"
	"fmt"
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

	t.Run("repeated unpublish and republish follows latest synced card without resurrecting deleted note", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pid, err := st.EnsureParticipant("cycle@example.test", "Cycle Example", "example.test")
		require.NoError(t, err)
		person, _, err := st.CreatePersonFromParticipantContext(ctx, pid)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, person.ID))
		cardWithNote := strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:First Note\r\nEND:VCARD\r\n", 1)
		fixture.setRemote([]byte(cardWithNote), `"cycle-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		// Republish restores the first note, then the user replaces it on their phone.
		require.NoError(t, service.PublishPerson(ctx, person.ID))
		assert.Contains(t, string(fixture.body), "NOTE:First Note")
		cardWithoutNote := strings.Replace(string(fixture.body), "NOTE:First Note\r\n", "NOTE:Second Note\r\n", 1)
		fixture.setRemote([]byte(cardWithoutNote), `"cycle-v3"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, person.ID))

		// Republishing again must use the latest archive only, not resurrect First Note.
		require.NoError(t, service.PublishPerson(ctx, person.ID))
		republished := string(fixture.body)
		assert.Contains(t, republished, "NOTE:Second Note")
		assert.NotContains(t, republished, "NOTE:First Note")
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

		require.NoError(t, service.PublishPerson(ctx, ann1.ID))
		card1 := strings.Replace(
			string(fixture.body),
			"END:VCARD\r\n",
			"BDAY:1990-05-20\r\n"+
				"ADR;TYPE=HOME:;;123 Main St;Springfield;IL;62701;USA\r\n"+
				"END:VCARD\r\n",
			1,
		)
		fixture.setRemote([]byte(card1), `"ann1-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, ann1.ID))

		require.NoError(t, service.PublishPerson(ctx, ann2.ID))
		card2 := strings.Replace(
			string(fixture.body),
			"END:VCARD\r\n",
			"BDAY:1990-05-20\r\n"+
				"PHOTO;ENCODING=b;TYPE=JPEG:AQIDBA==\r\n"+
				"NOTE:Prefers afternoon calls\r\n"+
				"URL:https://ann.example.test\r\n"+
				"END:VCARD\r\n",
			1,
		)
		fixture.setRemote([]byte(card2), `"ann2-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, ann2.ID))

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
	})

	t.Run("exact split after merge restores absorbed archive cleanly without un-merging combined archive", func(t *testing.T) {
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

		require.NoError(t, service.PublishPerson(ctx, curA.ID))
		assert.Contains(t, string(fixture.body), "111 First St")
		assert.Contains(t, string(fixture.body), "222 Second Ave")
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Combined Post-Merge Note\r\nEND:VCARD\r\n", 1)), `"ab-v2"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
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

		// Restored person B gets only their original immutable archive (no survivor details).
		previewB, err := service.PreviewPublication(ctx, split.NewPerson.ID)
		require.NoError(t, err)
		assert.Contains(t, previewB.VCard, "222 Second Ave")
		assert.NotContains(t, previewB.VCard, "111 First St")
		assert.NotContains(t, previewB.VCard, "Combined Post-Merge Note")

		// Survivor A keeps its latest combined archive intact (never un-merged).
		previewA, err := service.PreviewPublication(ctx, curA.ID)
		require.NoError(t, err)
		assert.Contains(t, previewA.VCard, "111 First St")
		assert.Contains(t, previewA.VCard, "Combined Post-Merge Note")
	})

	t.Run("partial split does not transfer ambiguous archived card", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		fixture := &mutationFixture{reportCurrent: true, exactGet: true}
		server := httptest.NewServer(fixture.handler(t))
		t.Cleanup(server.Close)
		service, st, _ := newPullService(t, server, false)

		pidA, err := st.EnsureParticipant("partial-surv@example.test", "Partial Surv", "example.test")
		require.NoError(t, err)
		personA, _, err := st.CreatePersonFromParticipantContext(ctx, pidA)
		require.NoError(t, err)
		pidB1, err := st.EnsureParticipant("partial-b1@example.test", "Partial B", "example.test")
		require.NoError(t, err)
		pidB2, err := st.EnsureParticipant("partial-b2@example.test", "Partial B", "example.test")
		require.NoError(t, err)
		_, err = st.LinkParticipants(pidB1, pidB2)
		require.NoError(t, err)
		personB, _, err := st.CreatePersonFromParticipantContext(ctx, pidB1)
		require.NoError(t, err)

		require.NoError(t, service.PublishPerson(ctx, personB.ID))
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "ADR;TYPE=work:;;200 Absorbed Blvd;Miami;FL;33101;USA\r\nEND:VCARD\r\n", 1)), `"pb-v2"`)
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
			IdempotencyKey: "partial-split-merge", Actor: "test",
		})
		require.NoError(t, err)

		personA, err = st.GetPersonContext(ctx, personA.ID)
		require.NoError(t, err)
		partialSplit, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: personA.ID, MergeID: merged.Merge.ID,
			ExpectedSourceRevision: personA.Revision,
			ParticipantIDs:         []int64{pidB1},
			IdempotencyKey:         "partial-split-one", Actor: "test",
		})
		require.NoError(t, err)
		require.False(t, partialSplit.ExactReversal)

		previewPartial, err := service.PreviewPublication(ctx, partialSplit.NewPerson.ID)
		require.NoError(t, err)
		assert.NotContains(t, previewPartial.VCard, "200 Absorbed Blvd")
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

	t.Run("vCard 4 card preserves text BDAY and ANNIVERSARY and honors v3-only book", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		v4Card := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:v4-preserve-uid\r\nFN:V4 Example\r\nN:Example;V4;;;\r\nEMAIL:v4@example.test\r\nBDAY;VALUE=text:circa 1980\r\nANNIVERSARY:20200615\r\nEND:VCARD\r\n")
		fixture, service, st, personID := publishedImportFixture(t, v4Card)

		require.NoError(t, service.UnpublishPerson(ctx, personID))

		// v3-only book publishes v3 without mutating the immutable v4 archive.
		_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = '["3.0"]'`))
		require.NoError(t, err)
		v3Preview, err := service.PreviewPublication(ctx, personID)
		require.NoError(t, err)
		assert.Contains(t, v3Preview.VCard, "VERSION:3.0\r\n")
		assert.NotContains(t, v3Preview.VCard, "VERSION:4.0\r\n")

		// Switching back to v4-capable book restores the v4 card intact.
		_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE carddav_address_books SET supported_vcard_versions = '["3.0","4.0"]'`))
		require.NoError(t, err)
		require.NoError(t, service.PublishPerson(ctx, personID))
		republished := string(fixture.body)
		assert.Contains(t, republished, "VERSION:4.0\r\n")
		assert.Contains(t, republished, "circa 1980")
		assert.Contains(t, republished, "ANNIVERSARY")
		assert.Contains(t, republished, "20200615")
	})

	t.Run("archived note does not leak across different address books and is deleted on account replacement", func(t *testing.T) {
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

		var archivedCount int
		require.NoError(t, st.DB().QueryRowContext(ctx,
			st.Rebind(`SELECT COUNT(*) FROM vcard_resource_envelopes WHERE source_ref = ?`),
			fmt.Sprintf("carddav-unpublished:%d", book1.ID),
		).Scan(&archivedCount))
		assert.Equal(t, 1, archivedCount)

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

		// Replacing the CardDAV account identity must delete archived cards for the old books.
		allowed := true
		_, _, err = st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
			BaseURL:      "https://replacement.example.test/dav/",
			Username:     "new-user",
			PrincipalURL: "https://replacement.example.test/principal/",
			HomeURL:      "https://replacement.example.test/books/",
			Books: []store.CardDAVDiscoveredBook{{
				CanonicalURL: "https://replacement.example.test/books/new/",
				DisplayName:  "New Book",
				CanCreate:    &allowed,
			}},
		})
		require.NoError(t, err)

		require.NoError(t, st.DB().QueryRowContext(ctx,
			st.Rebind(`SELECT COUNT(*) FROM vcard_resource_envelopes WHERE source_ref = ?`),
			fmt.Sprintf("carddav-unpublished:%d", book1.ID),
		).Scan(&archivedCount))
		assert.Zero(t, archivedCount, "removing/replacing a CardDAV account must delete its archived unpublished envelopes")
	})

	t.Run("non-UUID import, remote deletion, unmapped email removal, and split pending create recovery", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		// 1. Non-UUID imported card: deleting its note after republish must not resurrect it on the next cycle.
		nonUUIDCard := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:legacy-non-uuid-123\r\nFN:Legacy Import\r\nN:Import;Legacy;;;\r\nEMAIL:legacy@example.test\r\nitem1.EMAIL:legacy@example.test\r\nNOTE:Old Imported Note\r\nEND:VCARD\r\n")
		fixture, service, _, personID := publishedImportFixture(t, nonUUIDCard)
		require.NoError(t, service.UnpublishPerson(ctx, personID))
		require.NoError(t, service.PublishPerson(ctx, personID))
		assert.Contains(t, string(fixture.body), "NOTE:Old Imported Note")

		// Remove the note on the phone, sync, unpublish, and republish -> Old Imported Note stays gone.
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "NOTE:Old Imported Note\r\n", "", 1)), `"nonuuid-v3"`)
		_, err := service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personID))
		require.NoError(t, service.PublishPerson(ctx, personID))
		assert.NotContains(t, string(fixture.body), "Old Imported Note")

		// 2. Remote deletion clears prior unpublished archives so an explicit republish starts clean.
		fixture.setRemote([]byte(strings.Replace(string(fixture.body), "END:VCARD\r\n", "NOTE:Before Remote Delete\r\nEND:VCARD\r\n", 1)), `"nonuuid-v4"`)
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.UnpublishPerson(ctx, personID))
		require.NoError(t, service.PublishPerson(ctx, personID))
		assert.Contains(t, string(fixture.body), "Before Remote Delete")

		// Delete card remotely on server and sync.
		fixture.mu.Lock()
		fixture.href = ""
		fixture.body = nil
		fixture.etag = ""
		fixture.mu.Unlock()
		_, err = service.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, service.PublishPerson(ctx, personID))
		assert.NotContains(t, string(fixture.body), "Before Remote Delete",
			"remote deletion must clear earlier unpublished archives")

		// 3. Unmapped EMAIL/TEL occurrences in an archived envelope must be
		// skipped so removed profile addresses cannot resurrect.
		targetEnv, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:no-email-resurrect\r\nFN:No Email\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		archivedWithUnmapped, err := vcard.ParseResourceEnvelope([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:no-email-resurrect\r\nFN:No Email\r\nitem9.EMAIL:removed@example.test\r\nitem9.TEL:+12025550199\r\nNOTE:Keep Only Note\r\nEND:VCARD\r\n"))
		require.NoError(t, err)
		require.Empty(t, archivedWithUnmapped.NativeMappings)
		appended, err := appendPreservedUnpublishedProperties(targetEnv, []store.VCardResourceEnvelopeRecord{
			{ID: 1, ResourceEnvelope: archivedWithUnmapped},
		})
		require.NoError(t, err)
		renderedAppended, err := appended.PrepareWireRender(vcard.Version40)
		require.NoError(t, err)
		assert.Contains(t, string(renderedAppended.StoredBody), "NOTE:Keep Only Note")
		assert.NotContains(t, string(renderedAppended.StoredBody), "removed@example.test")
		assert.NotContains(t, string(renderedAppended.StoredBody), "+12025550199")

		// 4. Exact split invalidates both automatic recovery AND a pre-split
		// pending approval token on a frozen pending create (even when only
		// participant ownership changes and no archived envelopes exist).
		fixture2 := &mutationFixture{reportCurrent: true, exactGet: true}
		var failCreate bool
		baseHandler := fixture2.handler(t)
		server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" {
				fixture2.mu.Lock()
				shouldFail := failCreate
				failCreate = false
				fixture2.mu.Unlock()
				if shouldFail {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
			baseHandler(w, r)
		}))
		t.Cleanup(server2.Close)
		svc2, st2, _ := newPullService(t, server2, false)

		pA, err := st2.EnsureParticipant("pend-a@example.test", "Pend A", "example.test")
		require.NoError(t, err)
		perA, _, err := st2.CreatePersonFromParticipantContext(ctx, pA)
		require.NoError(t, err)
		pB, err := st2.EnsureParticipant("pend-b@example.test", "Pend B", "example.test")
		require.NoError(t, err)
		perB, _, err := st2.CreatePersonFromParticipantContext(ctx, pB)
		require.NoError(t, err)

		perA, err = st2.GetPersonContext(ctx, perA.ID)
		require.NoError(t, err)
		perB, err = st2.GetPersonContext(ctx, perB.ID)
		require.NoError(t, err)
		merged2, err := st2.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: perA.ID, AbsorbedID: perB.ID,
			ExpectedSurvivorRevision: perA.Revision, ExpectedAbsorbedRevision: perB.Revision,
			IdempotencyKey: "pending-split-merge", Actor: "test",
		})
		require.NoError(t, err)

		previewMerged, err := svc2.PreviewPublication(ctx, perA.ID)
		require.NoError(t, err)
		assert.Contains(t, previewMerged.VCard, "pend-b@example.test")

		fixture2.mu.Lock()
		failCreate = true
		fixture2.mu.Unlock()
		err = svc2.PublishReviewedPerson(ctx, perA.ID, previewMerged.ApprovalToken)
		require.Error(t, err)

		// Capture pending preview token BEFORE the split (with zero archives).
		preSplitPending, err := svc2.PreviewPublication(ctx, perA.ID)
		require.NoError(t, err)
		require.Equal(t, PublicationReviewPending, preSplitPending.Kind)

		// Split B back out while the merged create is pending.
		perA, err = st2.GetPersonContext(ctx, perA.ID)
		require.NoError(t, err)
		_, err = st2.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: perA.ID, MergeID: merged2.Merge.ID,
			ParticipantIDs: []int64{pB}, ExpectedSourceRevision: perA.Revision,
			IdempotencyKey: "pending-split-undo", Actor: "test",
		})
		require.NoError(t, err)

		// Pre-split pending token must be rejected as stale via bumped mutation_revision,
		// automatic recovery must NOT upload B's email, and pending preview must require review.
		require.ErrorIs(t, svc2.PublishReviewedPerson(ctx, perA.ID, preSplitPending.ApprovalToken), store.ErrCardDAVReviewStale)
		_, _ = svc2.Sync(ctx, SyncOptions{Full: true})
		assert.NotContains(t, string(fixture2.body), "pend-b@example.test",
			"automatic recovery after split must not upload pre-split pending create")
		pendingPrev, err := svc2.PreviewPublication(ctx, perA.ID)
		require.NoError(t, err)
		assert.Equal(t, PublicationReviewPending, pendingPrev.Kind)
		assert.True(t, pendingPrev.ReviewRequired, "pending create after split must require review")

		// 5. Merging an imported (non-locally-published) card A with an earlier
		// unpublished person B (archive ID < A's envelope ID): unpublishing A
		// must not supersede B's unused archive, so republishing A keeps B's
		// note, and a later delete on the locally-published card stays deleted.
		fixture3 := &mutationFixture{reportCurrent: true, exactGet: true}
		server3 := httptest.NewServer(fixture3.handler(t))
		t.Cleanup(server3.Close)
		svc3, st3, book3 := newPullService(t, server3, false)

		pImpB, err := st3.EnsureParticipant("imp-b@example.test", "Imported B", "example.test")
		require.NoError(t, err)
		perImpB, _, err := st3.CreatePersonFromParticipantContext(ctx, pImpB)
		require.NoError(t, err)
		require.NoError(t, svc3.PublishPerson(ctx, perImpB.ID))
		fixture3.setRemote([]byte(strings.Replace(
			string(fixture3.body), "END:VCARD\r\n", "NOTE:Unpublished B Note\r\nEND:VCARD\r\n", 1,
		)), `"imp-b-2"`)
		_, err = svc3.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, svc3.UnpublishPerson(ctx, perImpB.ID))

		importedCard := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:imported-a-uid\r\nFN:Imported A\r\nN:A;Imported;;;\r\nEMAIL:imp-a@example.test\r\nEND:VCARD\r\n")
		fixture3.mu.Lock()
		fixture3.href, fixture3.etag, fixture3.body = "/books/personal/imported-a.vcf", `"imp-a-1"`, importedCard
		fixture3.mu.Unlock()
		_, err = svc3.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		resA, err := carddavrecord.FindResource(ctx, st3.Core(), book3.ID, server3.URL+"/books/personal/imported-a.vcf", "")
		require.NoError(t, err)
		require.NotNil(t, resA.PersonID)
		require.False(t, resA.LocallyPublished)
		importedAID := *resA.PersonID

		curImpA, err := st3.GetPersonContext(ctx, importedAID)
		require.NoError(t, err)
		curImpB, err := st3.GetPersonContext(ctx, perImpB.ID)
		require.NoError(t, err)
		_, err = st3.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: curImpA.ID, AbsorbedID: curImpB.ID,
			ExpectedSurvivorRevision: curImpA.Revision, ExpectedAbsorbedRevision: curImpB.Revision,
			IdempotencyKey: "merge-imported-a-and-unpublished-b", Actor: "test",
		})
		require.NoError(t, err)

		require.NoError(t, svc3.PublishPerson(ctx, curImpA.ID))
		require.NoError(t, svc3.UnpublishPerson(ctx, curImpA.ID))
		require.NoError(t, svc3.PublishPerson(ctx, curImpA.ID))
		assert.Contains(t, string(fixture3.body), "NOTE:Unpublished B Note",
			"unpublishing an imported card must not supersede an unused archive merged from B")

		// Now that the republished card IS locally published and absorbed B's
		// archive, deleting the note remotely and unpublishing supersedes it.
		fixture3.setRemote([]byte(strings.Replace(
			string(fixture3.body), "NOTE:Unpublished B Note\r\n", "", 1,
		)), `"imp-a-deleted-note"`)
		_, err = svc3.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, svc3.UnpublishPerson(ctx, curImpA.ID))
		require.NoError(t, svc3.PublishPerson(ctx, curImpA.ID))
		assert.NotContains(t, string(fixture3.body), "NOTE:Unpublished B Note",
			"once absorbed by a locally published card, deleting the note and unpublishing must supersede earlier archives")

		// 6. Remote deletion of an imported (non-locally-published) card merged
		// with an unpublished person B must not delete B's unused archive.
		fixture4 := &mutationFixture{exactGet: true}
		server4 := httptest.NewServer(fixture4.handler(t))
		t.Cleanup(server4.Close)
		svc4, st4, book4 := newPullService(t, server4, false)

		pDelB, err := st4.EnsureParticipant("remdel-b@example.test", "RemDel B", "example.test")
		require.NoError(t, err)
		perDelB, _, err := st4.CreatePersonFromParticipantContext(ctx, pDelB)
		require.NoError(t, err)
		require.NoError(t, svc4.PublishPerson(ctx, perDelB.ID))
		fixture4.setRemote([]byte(strings.Replace(
			string(fixture4.body), "END:VCARD\r\n", "NOTE:Survives Imported Remote Delete\r\nEND:VCARD\r\n", 1,
		)), `"remdel-b-2"`)
		_, err = svc4.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		require.NoError(t, svc4.UnpublishPerson(ctx, perDelB.ID))

		fixture4.mu.Lock()
		fixture4.href = "/books/personal/remdel-a.vcf"
		fixture4.etag = `"remdel-a-1"`
		fixture4.body = []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:remdel-a-uid\r\nFN:RemDel A\r\nN:A;RemDel;;;\r\nEMAIL:remdel-a@example.test\r\nEND:VCARD\r\n")
		fixture4.mu.Unlock()
		_, err = svc4.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)
		resDelA, err := carddavrecord.FindResource(ctx, st4.Core(), book4.ID, server4.URL+"/books/personal/remdel-a.vcf", "")
		require.NoError(t, err)
		require.NotNil(t, resDelA.PersonID)

		curDelA, err := st4.GetPersonContext(ctx, *resDelA.PersonID)
		require.NoError(t, err)
		curDelB, err := st4.GetPersonContext(ctx, perDelB.ID)
		require.NoError(t, err)
		mergedDel, err := st4.MergePersonsContext(ctx, store.PersonMergeRequest{
			SurvivorID: curDelA.ID, AbsorbedID: curDelB.ID,
			ExpectedSurvivorRevision: curDelA.Revision, ExpectedAbsorbedRevision: curDelB.Revision,
			IdempotencyKey: "merge-remdel-a-and-unpublished-b", Actor: "test",
		})
		require.NoError(t, err)

		// Delete imported card A remotely; B's unused archive must survive and
		// return to B when the merge is reversed.
		fixture4.mu.Lock()
		fixture4.href, fixture4.etag, fixture4.body = "", "", nil
		fixture4.mu.Unlock()
		_, err = svc4.Sync(ctx, SyncOptions{Full: true})
		require.NoError(t, err)

		curDelA, err = st4.GetPersonContext(ctx, curDelA.ID)
		require.NoError(t, err)
		splitDel, err := st4.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
			SourcePersonID: curDelA.ID, MergeID: mergedDel.Merge.ID,
			ParticipantIDs: []int64{pDelB}, ExpectedSourceRevision: curDelA.Revision,
			IdempotencyKey: "split-remdel-a-and-unpublished-b", Actor: "test",
		})
		require.NoError(t, err)
		require.NoError(t, svc4.PublishPerson(ctx, splitDel.NewPerson.ID))
		assert.Contains(t, string(fixture4.body), "NOTE:Survives Imported Remote Delete",
			"remote deletion of an imported card must not destroy an unused merged archive")
	})
}
